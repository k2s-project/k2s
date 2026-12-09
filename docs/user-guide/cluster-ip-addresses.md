<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors
SPDX-License-Identifier: Apache-2.0
-->

# Assignment of Cluster IP Addresses for Services

*K2s* includes a **mutating admission webhook** that automatically assigns Cluster IPs to Services based on their target OS. You no longer need to specify `clusterIP` manually in your Service manifests.

- **Linux** services receive IPs from `172.21.0.50–254` (subnet `172.21.0.0/24`)
- **Windows** services receive IPs from `172.21.1.50–254` (subnet `172.21.1.0/24`)
- IPs up to `.49` in each subnet are reserved for *K2s* infrastructure.

## *Linux*-based workloads
Linux is the default. Simply create a Service without any special label — the webhook assigns a `172.21.0.x` Cluster IP automatically.

!!! example
    ```yaml linenums="1" title="example-service-manifest.yaml"
    apiVersion: v1
    kind: Service
    metadata:
      name: linux-example
    spec:
      selector:
        app: linux-example
      ports:
        - protocol: TCP
          port: 80
          targetPort: 80
    ```

## *Windows*-based workloads
No special label is needed. The webhook automatically detects that the Service targets a Windows workload by inspecting the `nodeSelector` of matching Deployments, StatefulSets, or DaemonSets. If the workload has `kubernetes.io/os: windows` in its `nodeSelector`, the Service receives a `172.21.1.x` Cluster IP.

!!! example
    ```yaml linenums="1" title="example-service-manifest.yaml"
    apiVersion: v1
    kind: Service
    metadata:
      name: windows-example
    spec:
      selector:
        app: windows-example
      ports:
        - protocol: TCP
          port: 80
          targetPort: 80
    ```

## How it works

The `clusterip-webhook` runs as a Deployment in the `k2s-webhook` namespace. It intercepts both **Service** and **workload** (Deployment, StatefulSet, DaemonSet) CREATE requests via two mutating admission webhooks. Only the kube-apiserver can call the webhook: it must authenticate with a client certificate issued by a dedicated CA. Services and workloads in the namespaces `kube-system` and `k2s-webhook` are never changed.

The webhook determines the target OS of a Service only from objects that are persisted in the cluster. The admission of a workload merely tells the webhook which namespace to look at.

### Service CREATE

1. If the Service already has an explicit `clusterIP`, is headless, or is of type `ExternalName`, the webhook does not assign an IP.
2. Looks up Deployments, StatefulSets, and DaemonSets in the same namespace whose pod template labels match the Service selector. If such a workload has `kubernetes.io/os: windows` in its `nodeSelector`, the Windows subnet is used.
3. If no matching workload is found, checks running Pods and their Node's `kubernetes.io/os` label as a fallback.
4. Defaults to the Linux subnet if no OS can be determined.
5. Lists existing Services to find which IPs are already in use.
6. Picks the first free IP in the target subnet range (`.50` – `.254`).
7. Returns a JSON Patch that sets `spec.clusterIP` on the Service. If the IP was defaulted to the Linux subnet in step 4, the patch also adds the signed annotation `clusterip.k2s.io/defaulted-ip`. It binds the namespace, name, ClusterIP, and selector of the Service, and only a Service with this annotation can later be moved to the Windows subnet.

Only the webhook can issue a valid `clusterip.k2s.io/defaulted-ip` annotation, and a Service is only moved if its annotation verifies for the Service. If a Service is created with this annotation, the webhook removes it and returns a warning.

Server-side dry-run requests, for example `kubectl apply --dry-run=server`, have no side effects: they neither reserve the IP nor receive the annotation.

### Workload CREATE (Deployment / StatefulSet / DaemonSet)

The webhook never changes a workload. Because a workload is persisted only after its admission, the admission merely schedules reconciliations of the workload's namespace after 1, 5, 15, and 45 seconds. Dry-run requests schedule nothing.

A reconciliation reads the Services, workloads, Pods, and Nodes from the API server. It moves a Service to the Windows subnet only if all of the following conditions hold:

- The Service carries a valid `clusterip.k2s.io/defaulted-ip` annotation that the webhook issued when the Service was created, for its current namespace, name, ClusterIP, and selector.
- The Service was created at most 5 minutes ago.
- The Service is of type `ClusterIP` or `NodePort`, has a selector and a single ClusterIP from the Linux subnet, has no finalizers, and is not being deleted.
- Every Deployment, StatefulSet, and DaemonSet whose pod template labels match the selector has `kubernetes.io/os: windows` in its `nodeSelector`, and at least one of them was created within 5 minutes of the Service.
- Every Pod that matches the selector runs on a Windows node or, if it is not scheduled yet, has `kubernetes.io/os: windows` in its `nodeSelector`.

To move the Service, the webhook first checks with a server-side dry-run request, which is never stored, that the kube-apiserver admits the new Service. If the kube-apiserver rejects it for a reason that the deletion of the old Service does not resolve, for example because the admission plugin `OwnerReferencesPermissionEnforcement` denies an owner reference with `blockOwnerDeletion`, or because a policy or another webhook denies it, or if it does not answer within 15 seconds, the webhook leaves the Service unchanged and logs a warning. A later reconciliation within the 5 minutes may still move it. Otherwise, the webhook deletes the Service, but only if the Service has not changed since the reconciliation read it. It then creates the Service again with all its fields, such as labels, annotations, owner references, ports, node ports, and traffic policies, except the ClusterIP. The admission of the new Service assigns an IP from the Windows subnet. If the new Service cannot be created because of a temporary error, for example of an unavailable or overloaded kube-apiserver, or because a ResourceQuota of the namespace stays exhausted until the quota controller accounts for the delete, the webhook retries the create for up to 12 seconds. If the create still fails, or fails for another reason, the webhook restores the Service with its original ClusterIP and retries the restore likewise for the rest of a 20-second limit. Until the Service is recreated or restored, but at most for the 20-second limit, the webhook assigns its original ClusterIP to no other Service. A Service that is created with this ClusterIP explicitly, or that is admitted without the webhook, can still take it, and a restore then fails. If another client creates a Service with the same name meanwhile, the webhook leaves that Service unchanged. If the Service can be neither recreated nor restored, the webhook logs an error and the Service must be recreated manually. The recreated Service has a new UID.

This handles the common `kubectl apply -k` case where Services and Deployments are submitted simultaneously — Kubernetes processes Services first, before the backing workload exists. When the webhook starts, it also reconciles every namespace with a Service that may still need to be moved, so that workloads created while the webhook was restarting are not missed. It does so only after the kube-apiserver has reached the webhook, so that the moved Services are admitted by it. Until then, it sends server-side dry-run requests for a Service `clusterip-webhook-readiness-probe` in the namespace `default`, which is never stored; the kube-apiserver counts each request that it cannot deliver to the webhook in its metric `apiserver_admission_webhook_fail_open_count`.

!!! note
    A Service is only moved to the Windows subnet within 5 minutes of its creation (the default of the webhook argument `--reconcile-window`). If its Windows workload is created later, the Service keeps its Linux ClusterIP. In that case, create the workload before the Service, or delete and recreate the Service.

TLS certificates for the webhook are generated automatically by an init container on each Pod startup. The init container creates a self-signed certificate (valid for one year) and patches the webhook configuration. Certificate renewal happens automatically whenever the webhook Pod is recreated — for example, via `k2s system certificate renew`, deployment rollout, or pod deletion. `k2s system certificate renew` also renews the client certificate of the kube-apiserver when it expires within 30 days.

### Renewal of the kube-apiserver client certificate

The kube-apiserver reads its client certificate for the webhook from a file on the control-plane node. A renewal replaces this file with one atomic rename; the kube-apiserver is not restarted. When the kube-apiserver notices the new certificate, at its next TLS handshake with the webhook or at its periodic check (every five minutes), it closes all its connections to the webhook. That can also close the connection of a call that is just in progress, and the kube-apiserver does not retry admission calls. Because the Services webhook uses `failurePolicy: Ignore`, such a Service is admitted without the webhook and may receive a ClusterIP outside the subnets of K2s. A verification sent right after the renewal can also pass over a connection that was still established with the previous certificate.

Therefore, after every change of the client certificate while the kube-apiserver uses it (a renewal, the restore of a rollback, or the reissue of an invalid or expiring certificate during installation or update), the verification first settles the certificate rotation:

1. It waits until 15 seconds after the change, longer than the webhook keeps an idle connection open, so that no idle connection with the previous certificate remains.
2. It checks that the webhook refuses a TLS handshake without a client certificate and accepts the new client certificate.
3. It sends a priming server-side dry-run Service request through the kube-apiserver.
4. If this call fails the way the rotation lets it fail (a single fast fail-open or a closed connection), the rotation is considered absorbed and the final dry-run follows immediately. If it is admitted cleanly, a rotation is not claimed; the final dry-run is sent only after the periodic check of the kube-apiserver must have taken place (5.5 minutes after the change).
5. The final dry-run must be admitted by the webhook with a ClusterIP from the Linux subnet, and the admission metrics of the kube-apiserver must show only successful calls. Only one rotation-like failure is tolerated; any other failure, a second failure, or a missing clean final dry-run fails the verification.

All waits and retries are bounded. Dry-run requests persist no Service and reserve no IP. A renewal therefore takes about six minutes longer than before, and a rollback about six minutes more.

If the verification of the renewed certificate fails, the previous certificate is restored, the restore is settled the same way, and the restored state is verified. The renewal then fails with one of these results:

| Exit code of the renewal script | Meaning |
|---|---|
| 5 | The previous client certificate was restored and verified. |
| 6 | The restore or its verification failed; the recovery is not confirmed. |

If the recovery is not confirmed (exit code 6), check the kube-apiserver and the webhook Pod in the namespace `k2s-webhook`, then run `k2s system certificate renew` without `--force` after at least 5.5 minutes. For a valid certificate it renews nothing, completes the pending settlement and verifies the authentication. The previous certificate is kept as `/etc/kubernetes/k2s-webhook-auth-backup/client.crt` on the control-plane node.

The verification shows that the kube-apiserver called the webhook successfully over a connection established after the rotation had settled, and that the webhook accepts the new client certificate. It cannot show which certificate the kube-apiserver presented in that call, because the webhook does not log it. It also cannot detect a call that failed open because of another cause and looked like the rotation, but only one such failure is tolerated and the final dry-run must be clean. The settlement relies on the behavior of the Kubernetes client library in the kube-apiserver (periodic check of five minutes, closing of the connections, no retry of admission calls), on the error messages of failed webhook calls, and on the admission metrics `apiserver_admission_webhook_request_total` and `apiserver_admission_webhook_fail_open_count`; they were checked against Kubernetes v1.37.

!!! warning
    The settlement narrows, but does not close, the window in which a Service can be admitted without the webhook. While the Services webhook uses `failurePolicy: Ignore`, other Services created during a certificate rotation, or while the webhook is unavailable, can still receive a ClusterIP that the webhook did not assign. The verification reports such failed calls that it observes in the metrics as a warning.

!!! note
    You can still set `clusterIP` manually if needed (e.g., for infrastructure services in the reserved `.0–.49` range). The webhook will skip any Service that already has `clusterIP` set.