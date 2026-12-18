<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors

SPDX-License-Identifier: Apache-2.0
-->

# ClusterIP Webhook

The ClusterIP webhook is a Kubernetes mutating admission webhook that assigns ClusterIPs from OS-specific subnets (Linux vs Windows) to Services created in the K2s cluster.

## Building the Container Image

The webhook runs as a container inside the Kubernetes cluster. The image is built from the `Dockerfile` in this directory.

### Prerequisites

- A running K2s cluster

### Build

From the repository root:

```console
k2s image build --input-folder . --dockerfile cmd/clusterip-webhook/Dockerfile --image-name ghcr.io/k2s-project/k2s-clusterip-webhook --image-tag <version>
```

### Push to registry

To push the built image to the container registry:

```console
k2s image push -n ghcr.io/k2s-project/k2s-clusterip-webhook:<version>
```

### Version Bump Checklist

When changing the webhook code, update the image tag in:

1. `lib/manifests/clusterip-webhook/deployment.yaml` — both `init-cert` and `webhook` containers
2. `lib/modules/windows/node/k2s.node.module/linuxnode/distros/common-setup.module.psm1` — image pull during cluster setup

## Operating Modes

The webhook binary supports two modes:

### Webhook Server (default)

Runs the admission webhook server:

```
/clusterip-webhook --addr=:8443 --health-addr=:8080 --tls-cert=/certs/tls.crt --tls-key=/certs/tls.key \
    --client-ca-file=/client-ca/ca.crt
```

- `--addr` serves the admission endpoints `/mutate` and `/mutate-workload`. A caller must present a client certificate that chains to a CA in `--client-ca-file`, otherwise the TLS handshake fails and no request is processed.
- `--client-ca-file` must contain nothing but valid CA certificates. The webhook exits if the file is missing or invalid.
- `--health-addr` serves `/healthz` over plain HTTP for the kubelet probes, which cannot present a client certificate.
- `--reconcile-window` (default `5m`) bounds how long after its creation a Service whose ClusterIP was defaulted to the Linux subnet may still be moved to the Windows subnet. `0` disables the markers and the reconciler: no Service is ever recreated and workload admissions are ignored. The webhook exits if the value is negative.
- `--webhook-name` (default `k2s-webhook`) is the MutatingWebhookConfiguration on which the webhook publishes its marker keys.

### Certificate Init (`--init-cert`)

Generates a self-signed TLS certificate and patches the webhook configuration. Used as an init container:

```
/clusterip-webhook --init-cert --tls-cert=/certs/tls.crt --tls-key=/certs/tls.key \
    --service-name=clusterip-webhook --namespace=k2s-webhook --webhook-name=k2s-webhook
```

This mode:
- Generates a CA certificate and server certificate (ECDSA P-256, 1-year validity)
- Writes `tls.crt` and `tls.key` to the shared emptyDir volume
- Patches the `caBundle` field in the MutatingWebhookConfiguration
- Exits after completion

## Architecture

- The Deployment uses an **emptyDir** volume for `/certs`, avoiding a dependency on a pre-existing Secret
- The **init container** generates fresh TLS certificates on every Pod creation
- The Deployment mounts the ConfigMap `clusterip-webhook-client-ca` (key `ca.crt`) for `--client-ca-file`. It holds the public certificate of the CA that issues the client certificate of the kube-apiserver. This CA is separate from the serving CA of the init container. The ConfigMap is not optional, so the Pod does not start without it
- Certificate renewal is triggered by recreating the Pod (e.g., `kubectl rollout restart`)
- `k2s system certificate renew` includes the webhook in its renewal flow
- The webhook uses `failurePolicy: Ignore` so cluster operations continue if the webhook is temporarily unavailable

### Admission and Reconciliation

The webhook does not trust an admission request beyond the object it creates. The request must be a valid `admission.k8s.io/v1` CREATE of the expected kind, resource, namespace, and name; otherwise the webhook leaves the object unchanged. Objects in `kube-system` and `k2s-webhook` are never changed.

- **Service admission** detects the target OS only from persisted workloads and pods that match the selector. If it defaults the ClusterIP to the Linux subnet because nothing revealed the target OS, it adds the marker annotation `clusterip.k2s.io/defaulted-ip`: an Ed25519 signature over the namespace, name, ClusterIP, selector, and issue time of the Service. A client-supplied marker is removed with a warning. When the kube-apiserver reinvokes the webhook, a marker issued for exactly this Service within the last 30 seconds is kept. Dry-run requests receive no marker and reserve no IP.
- **Workload admission** never changes the workload and uses no field of it except to validate the request. It schedules reconciliation passes of the namespace after 1, 5, 15, and 45 seconds. Dry-run requests schedule nothing.
- **Reconciler** runs the passes in a single worker and only acts on objects read from the API server. It recreates a Service only if the Service has a marker that verifies for its persisted namespace, name, ClusterIP, and selector and was issued at its creation, the Service was created within `--reconcile-window`, and every matching persisted workload and pod targets Windows. It never recreates a Service whose `metadata.managedFields` show that a field manager set `spec.clusterIP` or `spec.clusterIPs`, or cannot be decoded: the kube-apiserver records the fields of a request before the webhook and the ClusterIP allocation run, so only a requested ClusterIP has a manager. This keeps a Service that a client recreates with the ClusterIP and marker of its deleted predecessor, e.g. with `kubectl replace --force` or from an export, while the marker still verifies; a Service whose managed fields were cleared lacks this protection. Before the delete, the reconciler sends a server-side dry-run create of the replacement without its node ports, which the Service still holds; the dry-run ends after at most 15 s, longer than the 10 s timeout of both webhooks, and on shutdown. If the kube-apiserver rejects it for any reason other than that the Service exists or uses up a ResourceQuota of the namespace, which the delete resolves, the Service is left unchanged with a warning, e.g. when `OwnerReferencesPermissionEnforcement` denies an owner reference with `blockOwnerDeletion` because the webhook may not update the finalizers of the owner, or when a policy, another webhook, or RBAC denies the create. Later passes, if any, check the Service again. The delete uses UID and resourceVersion preconditions. The create preserves all fields except identity, server-managed metadata, status, ClusterIP, and marker. The create is retried with exponential backoff (250 ms, doubling up to 2 s) after transient errors and while a ResourceQuota of the namespace is exhausted, e.g. until the quota controller accounts for the delete, as long as at least 1 s remains for the retry. If the create still fails, the webhook restores the Service with its original ClusterIP and retries the restore likewise. The delete and all creates share a budget of 20 s; the creates of the replacement end within its first 12 s and leave the rest to the restore. From the delete until the recreate ends, at most for this budget, the webhook assigns the original ClusterIP to no other Service; a Service that requests it explicitly or is admitted without the webhook can still take it, and a restore then fails. Only creates follow the delete, so a Service that another client creates with the same name meanwhile is never changed. The webhook logs whether the restore succeeded, and an error if the Service must be recreated manually. All writes use the field manager `clusterip-webhook`.
- **Startup sweep** schedules passes for every namespace that holds an eligible Service, so that triggers lost during a restart are recovered.
- **Readiness gate**: no pass runs, and the startup sweep does not start, before the webhook has received an admission request, which only the kube-apiserver can send. Until the new Pod is ready and an endpoint of the webhook Service, the kube-apiserver admits Services without the webhook, so a replacement created earlier would get a ClusterIP outside the K2s subnets. To reach this point without waiting for user traffic, the reconciler sends server-side dry-run creates of the selector-less Service `clusterip-webhook-readiness-probe` in the namespace `default` (never persisted, no marker, no reserved IP): every second for the first 30 probes, then at intervals doubling up to 30 s. Each probe sent before the kube-apiserver reaches the webhook fails open and counts in `apiserver_admission_webhook_fail_open_count`; usually a few per start. The reconciler gives up the startup sweep after `--reconcile-window` and on shutdown. Logs use the `[Readiness]` prefix.
- **Marker keys**: every webhook instance generates an Ed25519 key pair at startup. The private key exists only in memory. The public key is published in the annotation `clusterip.k2s.io/marker-keys` of the MutatingWebhookConfiguration `--webhook-name`, which keeps the 8 newest keys, so markers remain verifiable across restarts and rollouts. An instance issues markers only while its key is published. It re-reads the key set every 60 seconds and republishes its key if it is missing. Principals that can update this MutatingWebhookConfiguration can add keys; they can already redirect or disable the webhook.
