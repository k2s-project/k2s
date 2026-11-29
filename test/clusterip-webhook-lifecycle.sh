#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

# Hermetic tests of the ClusterIP webhook deployment of the native Linux lifecycle (lib/modules/linux/cluster/
# lifecycle.sh): mutual-TLS credentials are provisioned, kube-apiserver is configured and the client CA is published
# before the webhook Deployment is applied, and the deployment is verified afterwards. kubectl (k2s_kubectl) and the
# configuration (k2s_cfg) are mocked; clusterip-webhook-auth.sh is replaced by a fake below a temporary K2S_INSTALL_DIR.
# Never runs as root on purpose, never touches /etc/kubernetes or a cluster. Needs GNU userland (Linux or WSL).
# shellcheck disable=SC2317,SC2329 # mocks are invoked indirectly
set -uo pipefail
REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
LIFECYCLE="$REPO_ROOT/lib/modules/linux/cluster/lifecycle.sh"
LOGGING="$REPO_ROOT/lib/modules/linux/common/logging.sh"
DEPLOYMENT="$REPO_ROOT/lib/manifests/clusterip-webhook/deployment.yaml"
AUTH_RELATIVE='lib/modules/windows/node/k2s.node.module/linuxnode/distros/scripts/clusterip-webhook-auth.sh'

passed=0
failed=0
pass() { passed=$((passed + 1)); printf 'PASS: %s\n' "$*"; }
fail() { failed=$((failed + 1)); printf 'FAIL: %s\n' "$*"; }
check() { local desc="$1"; shift; if "$@"; then pass "$desc"; else fail "$desc"; fi; }
not() { ! "$@"; }

WORK=$(mktemp -d)
trap 'rm -rf -- "$WORK"' EXIT

# shellcheck source=SCRIPTDIR/../lib/modules/linux/common/logging.sh
source "$LOGGING"
# shellcheck source=SCRIPTDIR/../lib/modules/linux/cluster/lifecycle.sh
source "$LIFECYCLE"

# Configured service subnets (deliberately different from the manifest defaults).
k2s_cfg() {
    case "$1" in
        .smallsetup.servicesCIDRLinux) printf '%s\n' '10.99.0.0/24' ;;
        .smallsetup.servicesCIDRWindows) printf '%s\n' '10.99.1.0/24' ;;
        *) return 1 ;;
    esac
}

# Records every call in $CASE/events. MWC_EXISTS=1: the MutatingWebhookConfiguration exists. ROLLOUT_RC and
# APPLY_FAIL (basename of a manifest whose apply fails) control failures. The applied deployment is copied.
k2s_kubectl() {
    local file
    case "$1" in
        apply)
            file="$3"
            if grep -q 'kind: Deployment' -- "$file" 2>/dev/null; then
                cp -- "$file" "$CASE/deployment.applied"
                printf 'kubectl apply deployment\n' >> "$CASE/events"
                [[ "${APPLY_FAIL:-}" != deployment ]] || return 1
            else
                printf 'kubectl apply %s\n' "$(basename -- "$file")" >> "$CASE/events"
                [[ "${APPLY_FAIL:-}" != "$(basename -- "$file")" ]] || return 1
            fi ;;
        get)
            if [[ "$2" == mutatingwebhookconfiguration ]]; then
                printf 'kubectl get mutatingwebhookconfiguration\n' >> "$CASE/events"
                [[ "${MWC_EXISTS:-0}" != 1 ]] || printf '%s\n' 'mutatingwebhookconfiguration.admissionregistration.k8s.io/k2s-webhook'
            fi ;;
        -n)
            if [[ "$3" == rollout ]]; then
                printf 'kubectl rollout\n' >> "$CASE/events"
                return "${ROLLOUT_RC:-0}"
            fi
            printf 'kubectl diagnostics %s\n' "$3" >> "$CASE/events" ;;
        *) printf 'kubectl %s\n' "$*" >> "$CASE/events" ;;
    esac
}

# Fake clusterip-webhook-auth.sh: $CASE/auth.<command> holds one line per call: "<exit code> <marker|nomarker>
# [verify result]"; the last line is reused when the calls outnumber the lines. Default: 0 marker ok.
write_fake_auth() {
    mkdir -p "$(dirname -- "$1")"
    cat > "$1" <<'EOF'
#!/bin/bash
cmd="$1"
printf 'auth %s\n' "$*" >> "$CASE/events"
count_file="$CASE/count.$cmd"
count=$(( $(cat "$count_file" 2>/dev/null || printf 0) + 1 ))
printf '%s\n' "$count" > "$count_file"
spec='0 marker ok'
if [[ -f "$CASE/auth.$cmd" ]]; then
    spec=$(sed -n "${count}p" "$CASE/auth.$cmd")
    [[ -n "$spec" ]] || spec=$(tail -n 1 "$CASE/auth.$cmd")
fi
read -r rc marker result <<< "$spec"
printf '[ClusterIPWebhookAuth] fake %s\n' "$cmd"
if [[ "$cmd" == verify ]]; then printf 'K2S-WEBHOOK-AUTH-VERIFY:%s\n' "${result:-ok}"; fi
if [[ "$marker" == marker ]]; then printf 'K2S-WEBHOOK-AUTH-OK:%s\n' "$cmd"; fi
exit "$rc"
EOF
}

# new_case <name>: fresh install directory with the real manifests and the fake script; resets the controls.
new_case() {
    CASE="$WORK/$1"
    export CASE
    mkdir -p "$CASE/install/lib/manifests"
    cp -r -- "$REPO_ROOT/lib/manifests/clusterip-webhook" "$CASE/install/lib/manifests/"
    write_fake_auth "$CASE/install/$AUTH_RELATIVE"
    : > "$CASE/events"
    K2S_INSTALL_DIR="$CASE/install"
    K2S_LOG_FILE="$CASE/k2s.log"
    : > "$K2S_LOG_FILE"
    unset MWC_EXISTS ROLLOUT_RC APPLY_FAIL
}

run_deploy() {
    CASE_RC=0
    mkdir -p "$CASE/tmp"
    TMPDIR="$CASE/tmp" k2s_deploy_clusterip_webhook > "$CASE/stdout" 2> "$CASE/stderr" || CASE_RC=$?
}
tmp_is_empty() { [[ -z "$(ls -A -- "$CASE/tmp")" ]]; }

events_are() { [[ "$(cat -- "$CASE/events")" == "$1" ]]; }
has_event() { grep -qxF -- "$1" "$CASE/events"; }
rc_is() { [[ "$CASE_RC" == "$1" ]]; }
log_has() { grep -qF -- "$1" "$K2S_LOG_FILE"; }
stderr_has() { grep -qF -- "$1" "$CASE/stderr"; }
count_of() { grep -cxF -- "$1" "$CASE/events"; }

expected_full=$'kubectl apply namespace.yaml
kubectl apply rbac.yaml
auth provision
auth ensure-apiserver
auth publish
kubectl get mutatingwebhookconfiguration
kubectl apply webhook-config.yaml
kubectl apply deployment
kubectl rollout
auth verify'

# --- fresh installation ---
new_case fresh
run_deploy
check 'fresh: succeeds' rc_is 0
check 'fresh: credentials, kube-apiserver and client CA before the webhook configuration and deployment, verify last' \
    events_are "$expected_full"
check 'fresh: the deployment uses the configured Linux service subnet' grep -qF -- '--linux-subnet=10.99.0.0/24' "$CASE/deployment.applied"
check 'fresh: the deployment uses the configured Windows service subnet' grep -qF -- '--windows-subnet=10.99.1.0/24' "$CASE/deployment.applied"
check 'fresh: the deployment still requires the client CA (--client-ca-file)' grep -qF -- '--client-ca-file' "$CASE/deployment.applied"
check 'fresh: the deployment mounts the published client CA ConfigMap' grep -qF -- 'clusterip-webhook-client-ca' "$CASE/deployment.applied"
check 'fresh: the script output is logged' log_has '[ClusterIPWebhookAuth] fake provision'
check 'fresh: success is logged per command' log_has 'clusterip-webhook-auth.sh publish succeeded.'
check 'fresh: the rendered deployment is removed' tmp_is_empty

# --- idempotent rerun with an existing MutatingWebhookConfiguration (caBundle of the running webhook kept) ---
new_case existing-config
MWC_EXISTS=1
run_deploy
check 'existing config: succeeds' rc_is 0
check 'existing config: webhook-config.yaml is not reapplied' not has_event 'kubectl apply webhook-config.yaml'
check 'existing config: the deployment is still applied and verified' eval 'has_event "kubectl apply deployment" && has_event "auth verify"'

# --- failures of the credential commands stop before the deployment ---
for spec in 'provision 4 prerequisite' 'provision 1 failed' 'ensure-apiserver 3 conflict' 'ensure-apiserver 5 restored' \
    'ensure-apiserver 6 NOT' 'publish 1 failed'; do
    read -r cmd code text <<< "$spec"
    new_case "fail-$cmd-$code"
    printf '%s nomarker\n' "$code" > "$CASE/auth.$cmd"
    run_deploy
    check "$cmd exit $code: the exit code is returned" rc_is "$code"
    check "$cmd exit $code: the deployment is not applied" not has_event 'kubectl apply deployment'
    check "$cmd exit $code: the webhook configuration is not applied" not has_event 'kubectl apply webhook-config.yaml'
    check "$cmd exit $code: no verify runs" not has_event 'auth verify'
    check "$cmd exit $code: the error names the command and meaning" stderr_has "clusterip-webhook-auth.sh $cmd:"
    check "$cmd exit $code: the error explains exit code $code" stderr_has "$text"
done
new_case fail-provision-stops-chain
printf '1 nomarker\n' > "$CASE/auth.provision"
run_deploy
check 'provision failure: ensure-apiserver and publish do not run' eval 'not has_event "auth ensure-apiserver" && not has_event "auth publish"'

# --- exit code 0 without the success marker is a failure ---
new_case publish-no-marker
printf '0 nomarker\n' > "$CASE/auth.publish"
run_deploy
check 'publish without marker: fails' rc_is 1
check 'publish without marker: the deployment is not applied' not has_event 'kubectl apply deployment'
check 'publish without marker: reported' stderr_has 'ended without its success marker'

# --- missing or replaced provisioning script ---
new_case script-missing
rm -f -- "$CASE/install/$AUTH_RELATIVE"
run_deploy
check 'missing script: fails' rc_is 1
check 'missing script: the deployment is not applied' not has_event 'kubectl apply deployment'
check 'missing script: reported' stderr_has 'Provisioning script is missing'
new_case script-symlink
mv -- "$CASE/install/$AUTH_RELATIVE" "$CASE/real-auth.sh"
ln -s -- "$CASE/real-auth.sh" "$CASE/install/$AUTH_RELATIVE"
run_deploy
check 'symlinked script: refused' rc_is 1
check 'symlinked script: not executed' not has_event 'auth provision'

# --- manifest failures ---
new_case namespace-fails
APPLY_FAIL=namespace.yaml
run_deploy
check 'namespace apply failure: fails before any credential command' eval 'rc_is 1 && not has_event "auth provision"'
new_case deployment-fails
APPLY_FAIL=deployment
run_deploy
check 'deployment apply failure: fails' rc_is 1
check 'deployment apply failure: no rollout or verify' eval 'not has_event "kubectl rollout" && not has_event "auth verify"'
check 'deployment apply failure: the rendered deployment is removed' tmp_is_empty

# --- rollout ---
new_case rollout-fails
ROLLOUT_RC=1
run_deploy
check 'rollout failure: fails' rc_is 1
check 'rollout failure: diagnostics captured' has_event 'kubectl diagnostics get'
check 'rollout failure: no verify' not has_event 'auth verify'

# --- verify ---
new_case verify-fails
printf '1 nomarker ca-mismatch\n' > "$CASE/auth.verify"
run_deploy
check 'verify failure: fails' rc_is 1
check 'verify failure: not repeated' eval '[[ $(count_of "auth verify") == 1 ]]'
check 'verify failure: reported' stderr_has 'clusterip-webhook-auth.sh verify:'
new_case verify-inconclusive-once
printf '1 nomarker inconclusive\n0 marker ok\n' > "$CASE/auth.verify"
run_deploy
check 'verify inconclusive once: succeeds after one repetition' rc_is 0
check 'verify inconclusive once: exactly two runs' eval '[[ $(count_of "auth verify") == 2 ]]'
check 'verify inconclusive once: the repetition is reported' stderr_has 'inconclusive; repeating it once'
new_case verify-inconclusive-twice
printf '1 nomarker inconclusive\n' > "$CASE/auth.verify"
run_deploy
check 'verify inconclusive twice: fails' rc_is 1
check 'verify inconclusive twice: not repeated a second time' eval '[[ $(count_of "auth verify") == 2 ]]'
new_case verify-unauthenticated
printf '1 nomarker unauthenticated-accepted\n' > "$CASE/auth.verify"
run_deploy
check 'verify unauthenticated-accepted: fails without repetition' eval 'rc_is 1 && [[ $(count_of "auth verify") == 1 ]]'

# --- integration into the lifecycle ---
install_body=$(declare -f k2s_install_cluster)
check 'install: deploys the webhook through k2s_deploy_clusterip_webhook' grep -qF 'k2s_deploy_clusterip_webhook' <<< "$install_body"
check 'install: no direct apply of the webhook deployment remains' not grep -qF 'clusterip-webhook/deployment.yaml' <<< "$install_body"
check 'install: the webhook is deployed after Flannel and before the Windows worker' \
    eval '[[ $(grep -n "kube-flannel-ds" <<< "$install_body" | head -n1 | cut -d: -f1) -lt $(grep -n k2s_deploy_clusterip_webhook <<< "$install_body" | cut -d: -f1) && $(grep -n k2s_deploy_clusterip_webhook <<< "$install_body" | cut -d: -f1) -lt $(grep -n k2s_windows_worker_install <<< "$install_body" | tail -n1 | cut -d: -f1) ]]'
check 'host prerequisites: openssl is required' grep -qF 'openssl' <<< "$(declare -f k2s_require_host)"
check 'the lifecycle never disables SSH host-key checking' not grep -qiE 'StrictHostKeyChecking=(no|accept-new)' -- "$LIFECYCLE"

# --- Debian delta update: kubeadm upgrade apply keeps the kube-apiserver client-certificate patch ---
# The block that builds the kubeadm arguments is taken verbatim from apply-debian-delta.sh; only the patch
# directory is redirected below $WORK.
DELTA="$REPO_ROOT/lib/scripts/windows/host/system/package/scripts/apply-debian-delta.sh"
delta_block=$(sed -n '/^    KUBEADM_UPGRADE_ARGS=(/,/^    fi$/p' -- "$DELTA")
check 'delta: the kubeadm argument block is found' grep -qF 'K2S_KUBEADM_PATCH_DIR="/etc/kubernetes/k2s-kubeadm-patches"' <<< "$delta_block"
check 'delta: kubeadm upgrade apply uses the argument block' grep -qF 'kubeadm upgrade apply "v${KUBE_VERSION}" "${KUBEADM_UPGRADE_ARGS[@]}"' -- "$DELTA"
delta_args() {
    local patch_dir="$1"
    # shellcheck disable=SC2001 # redirect the fixed path of the script into the test directory
    local block
    block=$(sed "s#K2S_KUBEADM_PATCH_DIR=\"/etc/kubernetes/k2s-kubeadm-patches\"#K2S_KUBEADM_PATCH_DIR=\"$patch_dir\"#" <<< "$delta_block")
    (eval "$block" > /dev/null; printf '%s\n' "${KUBEADM_UPGRADE_ARGS[@]}")
}
DELTA_DIR="$WORK/delta"
mkdir -p -- "$DELTA_DIR/regular" "$DELTA_DIR/absent" "$DELTA_DIR/symlink" "$DELTA_DIR/directory"
printf '[]\n' > "$DELTA_DIR/regular/kube-apiserver+json.json"
printf '[]\n' > "$DELTA_DIR/target.json"
ln -s -- "$DELTA_DIR/target.json" "$DELTA_DIR/symlink/kube-apiserver+json.json"
mkdir -p -- "$DELTA_DIR/directory/kube-apiserver+json.json"
check 'delta: a regular patch file adds --patches <dir>' \
    eval '[[ "$(delta_args "$DELTA_DIR/regular" | tail -n 2 | paste -sd " ")" == "--patches $DELTA_DIR/regular" ]]'
check 'delta: the existing kubeadm flags are kept with the patch' \
    eval '[[ "$(delta_args "$DELTA_DIR/regular" | head -n 4 | paste -sd " ")" == "--yes --certificate-renewal=false --etcd-upgrade=false --ignore-preflight-errors=CoreDNSUnsupportedPlugins,ImagePull" ]]'
check 'delta: without a patch file the arguments are unchanged' \
    eval '[[ "$(delta_args "$DELTA_DIR/absent" | paste -sd " ")" == "--yes --certificate-renewal=false --etcd-upgrade=false --ignore-preflight-errors=CoreDNSUnsupportedPlugins,ImagePull" ]]'
check 'delta: a symlinked patch file is not used' not eval 'delta_args "$DELTA_DIR/symlink" | grep -qxF -- --patches'
check 'delta: a directory in place of the patch file is not used' not eval 'delta_args "$DELTA_DIR/directory" | grep -qxF -- --patches'

printf 'Passed=%s Failed=%s (clusterip-webhook-lifecycle.sh)\n' "$passed" "$failed"
(( failed == 0 ))
