#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0
#
# install-k8s-packages.sh

set -euo pipefail

K8S_DEB_PACKAGES_PATH="${1:?Argument missing: K8sDebPackagesPath}"
PROXY="${2:-}"
IS_WSL="${3:-false}"
NO_PROXY="${4:-localhost,127.0.0.1,::1,172.20.0.0/16,172.21.0.0/16,.cluster.local,.svc}"
CONFIGURE_CONTAINER_TOOLING_PROXY="${5:-false}"

echo "[InstallK8s] Starting Kubernetes artifacts installation"
echo "[InstallK8s] Packages path: $K8S_DEB_PACKAGES_PATH"

if [ -n "$PROXY" ]; then
    printf 'Acquire::http::Proxy "%s";\nAcquire::https::Proxy "%s";\n' "$PROXY" "$PROXY" \
        | sudo tee /etc/apt/apt.conf.d/90k2s-install-proxy > /dev/null
    trap 'sudo rm -f /etc/apt/apt.conf.d/90k2s-install-proxy' EXIT
fi

# ---------------------------------------------------------------------------
# Validate packages directory
# ---------------------------------------------------------------------------
if ! ls "$K8S_DEB_PACKAGES_PATH" > /dev/null 2>&1; then
    echo "[InstallK8s] ERROR: The directory '$K8S_DEB_PACKAGES_PATH' does not exist. Cannot install Kubernetes artifacts." >&2
    exit 1
fi

# ---------------------------------------------------------------------------
# Wait for dpkg lock (unattended-upgrades may hold it)
# ---------------------------------------------------------------------------
wait_for_dpkg_lock() {
    local max_wait=300  # 5 minutes
    local waited=0
    while sudo fuser /var/lib/dpkg/lock-frontend >/dev/null 2>&1 || \
          sudo fuser /var/lib/dpkg/lock >/dev/null 2>&1 || \
          sudo fuser /var/lib/apt/lists/lock >/dev/null 2>&1; do
        if [ $waited -ge $max_wait ]; then
            echo "[InstallK8s] ERROR: Timeout waiting for dpkg lock after ${max_wait}s" >&2
            exit 1
        fi
        echo "[InstallK8s] Waiting for dpkg lock (held by another process)..."
        sleep 5
        waited=$((waited + 5))
    done
    if [ $waited -gt 0 ]; then
        echo "[InstallK8s] dpkg lock released after ${waited}s"
    fi
}

wait_for_dpkg_lock

# ---------------------------------------------------------------------------
# Install .deb packages
# ---------------------------------------------------------------------------
is_installed() {
    dpkg-query -W -f='${Status}' "$1" 2>/dev/null | grep -q '^install ok installed'
}

# Installs packages with APT from the .deb files of a directory, which is the only package source:
# nothing is downloaded and packages that are already installed are kept. An installed package is
# replaced only when it is listed in $2 (the bundled version is required) or when a package being
# installed cannot work with the installed version; that case is logged as a warning. Only if the
# directory does not hold everything this host needs, the configured APT repositories are used for
# the rest. Keep in sync with install-buildah-packages.sh: both scripts are copied to nodes on
# their own, so they cannot share a file.
#   $1    directory with .deb files
#   $2    packages installed in exactly the bundled version
#   $3    packages installed only when they are missing
#   $4... additional apt-get options
install_bundled_debs() {
    local source_dir="$1" exact_packages="$2" missing_only_packages="$3"
    shift 3
    local repo deb package version link old new plan='' index=0 exit_code=0
    local -A bundled_version=() bundled_link=() requested_package=()
    local -a requested=() local_debs=() repo_opts install_opts

    repo="$(mktemp -d)"
    mkdir -p "$repo/lists/partial" "$repo/cache/archives/partial" "$repo/sourceparts"
    for deb in "$source_dir"/*.deb; do
        [ -e "$deb" ] || continue
        package="$(dpkg-deb -f "$deb" Package)"
        version="$(dpkg-deb -f "$deb" Version)"
        index=$((index + 1))
        # Linked under a plain name: the '%3a' in file names of epoch versions is not safe in an APT file: URI
        link="$repo/$index-$package.deb"
        ln -s "$(realpath "$deb")" "$link"
        {
            dpkg-deb -f "$deb" | awk 'NF'
            printf 'Filename: ./%s\nSize: %s\nSHA256: %s\n\n' "${link##*/}" "$(stat -Lc %s "$link")" "$(sha256sum "$link" | cut -d' ' -f1)"
        } >> "$repo/Packages"
        if [ -z "${bundled_version[$package]:-}" ] || dpkg --compare-versions "$version" gt "${bundled_version[$package]}"; then
            bundled_version[$package]="$version"
            bundled_link[$package]="$link"
        fi
    done

    for package in $exact_packages; do
        [ -n "${bundled_version[$package]:-}" ] || continue
        requested+=("$package=${bundled_version[$package]}")
        requested_package[$package]=1
    done
    for package in $missing_only_packages; do
        [ -n "${bundled_version[$package]:-}" ] || continue
        if ! is_installed "$package"; then
            requested+=("$package")
            requested_package[$package]=1
        fi
    done
    if [ ${#requested[@]} -eq 0 ]; then
        echo "[InstallK8s] No packages to install from $source_dir"
        rm -rf "$repo"
        return 0
    fi

    gzip -c "$repo/Packages" > "$repo/Packages.gz"
    # The directory is a local source without a signed Release file, so APT has to be told to accept it
    printf 'deb [trusted=yes allow-insecure=yes] file:%s ./\n' "$repo" > "$repo/sources.list"
    repo_opts=(-o "Dir::Etc::sourcelist=$repo/sources.list" -o "Dir::Etc::sourceparts=$repo/sourceparts"
        -o "Dir::State::lists=$repo/lists" -o "Dir::Cache=$repo/cache" -o "Dir::Cache::archives=$repo/cache/archives"
        -o APT::Sandbox::User=root)
    install_opts=(--no-remove --no-install-recommends --allow-downgrades --allow-change-held-packages "$@")

    echo "[InstallK8s] Installing from $source_dir: ${requested[*]}"
    if sudo apt-get "${repo_opts[@]}" update -qq \
        && plan="$(sudo apt-get "${repo_opts[@]}" install --simulate "${install_opts[@]}" "${requested[@]}" 2>&1)"; then
        while read -r package old new; do
            if [ -n "${requested_package[$package]:-}" ]; then
                echo "[InstallK8s] Replacing installed $package $old with $new"
            else
                echo "[InstallK8s] WARNING: Upgrading installed package $package from $old to $new, because a package being installed requires it"
            fi
        done < <(printf '%s\n' "$plan" | awk '$1 == "Inst" && $3 ~ /^\[/ { gsub(/\[|\]/, "", $3); sub(/^\(/, "", $4); print $2, $3, $4 }')
        sudo DEBIAN_FRONTEND=noninteractive apt-get "${repo_opts[@]}" install -y "${install_opts[@]}" "${requested[@]}" || exit_code=$?
    else
        echo "[InstallK8s] WARNING: APT cannot install the packages from $source_dir alone; using the configured APT repositories for the rest:"
        printf '%s\n' "$plan"
        for package in "${!bundled_link[@]}"; do
            if [ -n "${requested_package[$package]:-}" ] || ! is_installed "$package"; then
                local_debs+=("${bundled_link[$package]}")
            fi
        done
        # Short timeouts and no retries, so that a host without internet access fails quickly
        sudo DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=0 -o Acquire::http::Timeout=20 -o Acquire::https::Timeout=20 \
            install -y "${install_opts[@]}" "${local_debs[@]}" || exit_code=$?
    fi
    sudo rm -rf "$repo"
    return "$exit_code"
}

echo "[InstallK8s] Installing deb packages from $K8S_DEB_PACKAGES_PATH"
# Keep the package lists in sync with download-k8s-packages.sh
install_bundled_debs "$K8S_DEB_PACKAGES_PATH" 'kubelet kubeadm kubectl cri-o cri-tools' 'gpg ca-certificates' || {
    echo "[InstallK8s] ERROR: Installing the Kubernetes packages from '$K8S_DEB_PACKAGES_PATH' failed." >&2
    exit 1
}

if ! command -v crictl >/dev/null 2>&1; then
    echo "[InstallK8s] ERROR: crictl is not available after package installation. Ensure cri-tools is included in the Kubernetes artifact set." >&2
    exit 1
fi

# ---------------------------------------------------------------------------
# Configure bridged traffic (kernel modules + sysctl)
# ---------------------------------------------------------------------------
echo "[InstallK8s] Configuring bridged traffic"
echo overlay   | sudo tee /etc/modules-load.d/k8s.conf
echo br_netfilter | sudo tee /etc/modules-load.d/k8s.conf
sudo modprobe overlay
sudo modprobe br_netfilter

echo 'net.bridge.bridge-nf-call-ip6tables = 1' | sudo tee -a /etc/sysctl.d/k8s.conf
echo 'net.bridge.bridge-nf-call-iptables = 1'  | sudo tee -a /etc/sysctl.d/k8s.conf
echo 'net.ipv4.ip_forward = 1'                  | sudo tee -a /etc/sysctl.d/k8s.conf
sudo sysctl --system

# ---------------------------------------------------------------------------
# Ensure shared mount on reboot
# ---------------------------------------------------------------------------
echo '@reboot root mount --make-rshared /' | sudo tee /etc/cron.d/sharedmount

# ---------------------------------------------------------------------------
# Hold cri-o to prevent unintended upgrades
# ---------------------------------------------------------------------------
sudo apt-mark hold cri-o

# ---------------------------------------------------------------------------
# Configure crictl timeout
# ---------------------------------------------------------------------------
sudo touch /etc/crictl.yaml
if grep -q 'timeout' /etc/crictl.yaml; then
    sudo sed -i 's/timeout.*/timeout: 30/g' /etc/crictl.yaml
else
    echo 'timeout: 30' | sudo tee -a /etc/crictl.yaml
fi

# ---------------------------------------------------------------------------
# Proxy configuration for CRI-O (optional)
# ---------------------------------------------------------------------------
if [ -n "$PROXY" ]; then
    echo "[InstallK8s] Configuring CRI-O proxy: $PROXY"
    sudo mkdir -p /etc/systemd/system/crio.service.d
    sudo touch /etc/systemd/system/crio.service.d/http-proxy.conf
    {
        echo '[Service]'
        echo "Environment='HTTP_PROXY=$PROXY'"
        echo "Environment='HTTPS_PROXY=$PROXY'"
        echo "Environment='http_proxy=$PROXY'"
        echo "Environment='https_proxy=$PROXY'"
        echo "Environment='NO_PROXY=$NO_PROXY'"
        echo "Environment='no_proxy=$NO_PROXY'"
    } | sudo tee /etc/systemd/system/crio.service.d/http-proxy.conf > /dev/null

fi

if [ "$CONFIGURE_CONTAINER_TOOLING_PROXY" = "true" ] && [ -n "$PROXY" ]; then
    # Native Linux K2s uses Buildah and Podman directly on the host. Keep
    # its proxy configuration separate from CRI-O and user configuration.
    echo "[InstallK8s] Configuring containers tooling proxy: $PROXY"
    sudo mkdir -p /etc/containers/containers.conf.d
    {
        echo '# Managed by K2s native Linux installation'
        echo '[engine]'
        echo 'env = ['
        echo "  \"HTTP_PROXY=$PROXY\","
        echo "  \"HTTPS_PROXY=$PROXY\","
        echo "  \"http_proxy=$PROXY\","
        echo "  \"https_proxy=$PROXY\","
        echo "  \"NO_PROXY=$NO_PROXY\","
        echo "  \"no_proxy=$NO_PROXY\""
        echo ']'
    } | sudo tee /etc/containers/containers.conf.d/20-k2s-proxy.conf > /dev/null
else
    # Windows-host Kubemaster provisioning owns Buildah proxy behavior via its
    # established transparent proxy setup. Remove stale native-only state.
    sudo rm -f /etc/containers/containers.conf.d/20-k2s-proxy.conf
fi

# ---------------------------------------------------------------------------
# Configure CRI-O: lower priority of default CNI bridge
# ---------------------------------------------------------------------------
echo "[InstallK8s] Configure CRI-O"
# cri-o default cni bridge should have least priority
CRIO_CNI_FILE='/etc/cni/net.d/10-crio-bridge.conf'
if [ -f "$CRIO_CNI_FILE" ]; then
    sudo mv "$CRIO_CNI_FILE" /etc/cni/net.d/100-crio-bridge.conf
else
    echo "[InstallK8s] File does not exist, no renaming of cni file $CRIO_CNI_FILE.."
fi

# Add unqualified-search-registries only if not already present (prevents duplicate entries on retry)
sudo mkdir -p /etc/containers
if ! grep -q '^[[:space:]]*unqualified-search-registries[[:space:]]*=' /etc/containers/registries.conf 2>/dev/null; then
    echo 'unqualified-search-registries = ["docker.io", "quay.io"]' | sudo tee -a /etc/containers/registries.conf
else
    echo "[InstallK8s] unqualified-search-registries already configured in /etc/containers/registries.conf, skipping"
fi

# ---------------------------------------------------------------------------
# CRI-O offline image retention (issue #3284)
# ---------------------------------------------------------------------------
# Same files as Get-CrioOfflineImageRetentionCommands (common-setup.module.psm1); keep both in sync.
echo "[InstallK8s] Configuring CRI-O offline image retention"
sudo mkdir -p /etc/crio/crio.conf.d /etc/systemd/system/crio.service.d
sudo tee /usr/local/sbin/k2s-crio-precheck > /dev/null <<'EOF'
#!/bin/sh
# K2s: repair CRI-O storage after an unclean shutdown without wiping images
if [ ! -e /var/lib/crio/clean.shutdown ] && [ -e /var/lib/crio/clean.shutdown.supported ]; then
    crio check --quick --repair --force || echo "k2s-crio-precheck: crio check exited with $?, continuing without wipe"
fi
exit 0
EOF
sudo chmod 755 /usr/local/sbin/k2s-crio-precheck
printf '[crio]\ninternal_repair = false\n' | sudo tee /etc/crio/crio.conf.d/99-k2s-image-retention.conf > /dev/null
printf '[Service]\nExecStartPre=/usr/local/sbin/k2s-crio-precheck\n' | sudo tee /etc/systemd/system/crio.service.d/99-k2s-image-retention.conf > /dev/null

KUBEADM_VERSION="$(kubeadm version -o short)"
KUBEADM_PAUSE_IMAGE="$(kubeadm config images list --kubernetes-version "$KUBEADM_VERSION" | grep '/pause:' | tail -n 1 || true)"
if [ -n "$KUBEADM_PAUSE_IMAGE" ]; then
    echo "[InstallK8s] Configuring CRI-O pause image from kubeadm $KUBEADM_VERSION: $KUBEADM_PAUSE_IMAGE"
    sudo mkdir -p /etc/crio/crio.conf.d
    {
        echo '[crio.image]'
        echo "pause_image = \"$KUBEADM_PAUSE_IMAGE\""
    } | sudo tee /etc/crio/crio.conf.d/20-k2s-kubeadm-pause.conf > /dev/null
    # Reload first: the cri-o package upgrade may have replaced crio.service on disk
    sudo systemctl daemon-reload
    sudo systemctl restart crio || true
else
    echo "[InstallK8s] WARNING: Could not resolve pause image from kubeadm; keeping CRI-O package default"
fi

# ---------------------------------------------------------------------------
# Hold kubelet, kubeadm, kubectl
# ---------------------------------------------------------------------------
sudo apt-mark hold kubelet kubeadm kubectl cri-tools

# ---------------------------------------------------------------------------
# Start CRI-O
# ---------------------------------------------------------------------------
echo "[InstallK8s] Starting CRI-O"
sudo systemctl daemon-reload
sudo systemctl enable crio || true
sudo systemctl start crio

# ---------------------------------------------------------------------------
# WSL-specific CRI-O fix (optional)
# ---------------------------------------------------------------------------
if [ "$IS_WSL" = "true" ]; then
    echo "[InstallK8s] Applying CRI-O WSL fix"
    CONFIG_WSL='/etc/crio/crio.conf.d/20-wsl.conf'
    {
        echo '[crio.runtime]'
        echo 'add_inheritable_capabilities=true'
        echo 'default_sysctls=["net.ipv4.ip_unprivileged_port_start=0"]'
    } | sudo tee -a "$CONFIG_WSL" > /dev/null
    sudo systemctl restart crio
fi

echo "[InstallK8s] Kubernetes artifacts installation completed successfully"
