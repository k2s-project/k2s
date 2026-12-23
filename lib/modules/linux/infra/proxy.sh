#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

if [[ -n ${K2S_PROXY_SH_LOADED:-} ]]; then
  return 0
fi
readonly K2S_PROXY_SH_LOADED=1

readonly K2S_APT_PROXY_CONFIG='/etc/apt/apt.conf.d/proxy.conf'
readonly K2S_APT_PROXY_BACKUP='apt-proxy.conf.pre-k2s'
readonly K2S_APT_PROXY_HEADER='# Managed by K2s native Linux installation'
readonly K2S_HTTPPROXY_FORWARD_FILE='httpproxy-forwardproxy.conf'
# Root of the system configuration files written by this module; overridable for tests.
K2S_ETC_DIR=${K2S_ETC_DIR:-/etc}
K2S_HTTPPROXY_LOG_DIR=${K2S_HTTPPROXY_LOG_DIR:-/var/log/httpproxy}

k2s_proxy_network_install() {
  local address cidr
  address=$(k2s_cfg '.smallsetup.kubeSwitch')
  cidr=$(k2s_cfg '.smallsetup.masterNetworkCIDR')
  if [[ ${K2S_LINUX_ONLY:-true} != true ]]; then
    k2s_windows_worker_network_create
    return $?
  fi
  if ip -o -4 addr show | grep -Fq "$address/" && ! ip -o -4 addr show dev k2s-proxy0 | grep -Fq "$address/"; then
    k2s_log ERROR "Configured KubeSwitch address is already used: $address"
    return 5
  fi

  cat > /etc/systemd/system/k2s-proxy-network.service <<EOF
[Unit]
Description=K2s Linux-only proxy compatibility network
After=network-online.target
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -ec '/usr/sbin/ip link show k2s-proxy0 >/dev/null 2>&1 || /usr/sbin/ip link add k2s-proxy0 type dummy; /usr/sbin/ip addr replace $address/${cidr#*/} dev k2s-proxy0; /usr/sbin/ip link set k2s-proxy0 up'
ExecStop=/usr/sbin/ip link delete k2s-proxy0
[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload || return 1
  systemctl enable --now k2s-proxy-network
  systemctl restart k2s-proxy-network || return 1
}

# Writes the k2s-httpproxy unit from K2S_PROXY and K2S_NO_PROXY.
k2s_proxy_service_write() {
  local pod service primary args network_dependencies container_bridge forward_proxy_file no_proxy
  pod=$(k2s_cfg '.smallsetup.podNetworkCIDR') || return 1
  service=$(k2s_cfg '.smallsetup.servicesCIDR') || return 1
  # 10.88.0.0/16 is the default CNI/Netavark bridge subnet for CRI-O and Buildah containers.
  # Traffic from this bridge is intentionally permitted so container image builds (such as
  # RUN steps during buildah bud) can access the HTTP proxy.
  container_bridge=$(k2s_cfg '.smallsetup.crioBridgeCIDR // empty' 2>/dev/null || true)
  if [[ -z "$container_bridge" ]]; then
    container_bridge='10.88.0.0/16'
  fi
  primary=$(ip -4 route get 1.1.1.1 | awk '/src/ {for(i=1;i<=NF;i++)if($i=="src"){print $(i+1);exit}}')
  [[ -x "$K2S_INSTALL_DIR/bin/httpproxy" && -n "$primary" ]] || return 1

  # systemd expands '%' specifiers in Environment; keep the entries intact.
  no_proxy=${K2S_NO_PROXY//%/%%}
  args="--addr :8181 --allowed-cidr 127.0.0.0/8 --allowed-cidr $pod --allowed-cidr $service --allowed-cidr $(k2s_cfg '.smallsetup.masterNetworkCIDR') --allowed-cidr $primary/32 --allowed-cidr $container_bridge"
  forward_proxy_file="$K2S_CONFIG_DIR/$K2S_HTTPPROXY_FORWARD_FILE"
  # The upstream proxy may contain credentials: hand it to httpproxy through a root-only file,
  # because the command line of a running process is readable by every local user.
  if [[ -n ${K2S_PROXY:-} ]]; then
    mkdir -p "$K2S_CONFIG_DIR" || return 1
    (umask 077 && printf '%s\n' "$K2S_PROXY" > "$forward_proxy_file") || return 1
    chmod 600 "$forward_proxy_file" || return 1
    args="$args --forwardproxy-file $forward_proxy_file"
  else
    rm -f "$forward_proxy_file" || return 1
  fi
  network_dependencies='After=network-online.target'
  [[ ${K2S_LINUX_ONLY:-true} == true ]] && network_dependencies='After=network-online.target k2s-proxy-network.service
Requires=k2s-proxy-network.service'
  mkdir -p "$K2S_HTTPPROXY_LOG_DIR"
  (umask 077 && cat > "$K2S_ETC_DIR/systemd/system/k2s-httpproxy.service" <<EOF
[Unit]
Description=K2s local HTTP proxy
$network_dependencies
[Service]
Type=simple
ExecStart=$K2S_INSTALL_DIR/bin/httpproxy $args
Environment="NO_PROXY=$no_proxy"
Restart=on-failure
[Install]
WantedBy=multi-user.target
EOF
  ) || return 1
}

k2s_proxy_install() {
  local gateway
  gateway=$(k2s_cfg '.smallsetup.kubeSwitch')
  mkdir -p /etc/apt/apt.conf.d "$K2S_CONFIG_DIR"
  if [[ -f "$K2S_APT_PROXY_CONFIG" ]] && ! grep -Fq "$K2S_APT_PROXY_HEADER" "$K2S_APT_PROXY_CONFIG"; then
    local backup="$K2S_CONFIG_DIR/$K2S_APT_PROXY_BACKUP"
    [[ ! -e "$backup" ]] || { k2s_log ERROR "Refusing to overwrite existing apt proxy backup: $backup"; return 5; }
    cp "$K2S_APT_PROXY_CONFIG" "$backup" || return 1
    chmod 600 "$backup"
  fi
  k2s_proxy_service_write || return 1
  printf '%s\nAcquire::http::Proxy "%s";\nAcquire::https::Proxy "%s";\n' "$K2S_APT_PROXY_HEADER" "http://$gateway:8181" "http://$gateway:8181" > "$K2S_APT_PROXY_CONFIG"
  systemctl daemon-reload || return 1
  systemctl enable --now k2s-httpproxy
  systemctl restart k2s-httpproxy || return 1
}

# Rewrites the container runtime and containers proxy drop-ins written during installation with the
# current K2S_NO_PROXY. Both point to the local k2s-httpproxy, so only NO_PROXY changes.
k2s_proxy_runtime_dropins_write() {
  local gateway local_proxy crio_no_proxy runtime_dropin
  local crio_dropin="$K2S_ETC_DIR/systemd/system/crio.service.d/http-proxy.conf"
  local containers_dropin="$K2S_ETC_DIR/containers/containers.conf.d/20-k2s-proxy.conf"
  gateway=$(k2s_cfg '.smallsetup.kubeSwitch') || return 1
  local_proxy="http://$gateway:8181"
  crio_no_proxy=${K2S_NO_PROXY//%/%%}
  if [[ -f $crio_dropin ]]; then
    printf '%s\n' '[Service]' \
      "Environment='HTTP_PROXY=$local_proxy'" \
      "Environment='HTTPS_PROXY=$local_proxy'" \
      "Environment='http_proxy=$local_proxy'" \
      "Environment='https_proxy=$local_proxy'" \
      "Environment='NO_PROXY=$crio_no_proxy'" \
      "Environment='no_proxy=$crio_no_proxy'" > "$crio_dropin" || return 1
  fi
  # containerd and BuildKit get the same drop-in as CRI-O on a cluster installed with containerd; the drop-ins of a
  # containerd that K2s did not install, e.g. of Docker, are left alone
  for runtime_dropin in "$K2S_ETC_DIR/systemd/system/containerd.service.d/http-proxy.conf" "$K2S_ETC_DIR/systemd/system/buildkit.service.d/http-proxy.conf"; do
    [[ -f $runtime_dropin ]] && k2s_runtime_containerd_is_managed || continue
    printf '%s\n' '[Service]' \
      "Environment='HTTP_PROXY=$local_proxy'" \
      "Environment='HTTPS_PROXY=$local_proxy'" \
      "Environment='http_proxy=$local_proxy'" \
      "Environment='https_proxy=$local_proxy'" \
      "Environment='NO_PROXY=$crio_no_proxy'" \
      "Environment='no_proxy=$crio_no_proxy'" > "$runtime_dropin" || return 1
  done
  if [[ -f $containers_dropin ]]; then
    printf '%s\n' "$K2S_APT_PROXY_HEADER" '[engine]' 'env = [' \
      "  \"HTTP_PROXY=$local_proxy\"," \
      "  \"HTTPS_PROXY=$local_proxy\"," \
      "  \"http_proxy=$local_proxy\"," \
      "  \"https_proxy=$local_proxy\"," \
      "  \"NO_PROXY=$K2S_NO_PROXY\"," \
      "  \"no_proxy=$K2S_NO_PROXY\"" ']' > "$containers_dropin" || return 1
  fi
}

# Files changed by k2s_proxy_apply; they are restored if applying the settings fails.
k2s_proxy_apply_files() {
  printf '%s\n' \
    "$K2S_CONFIG_DIR/proxy.conf" \
    "$K2S_CONFIG_DIR/$K2S_HTTPPROXY_FORWARD_FILE" \
    "$K2S_ETC_DIR/systemd/system/k2s-httpproxy.service" \
    "$K2S_ETC_DIR/systemd/system/crio.service.d/http-proxy.conf" \
    "$K2S_ETC_DIR/systemd/system/containerd.service.d/http-proxy.conf" \
    "$K2S_ETC_DIR/systemd/system/buildkit.service.d/http-proxy.conf" \
    "$K2S_ETC_DIR/containers/containers.conf.d/20-k2s-proxy.conf"
}

# Restarts the container runtime services that run, so that they use the rewritten drop-ins. A containerd that
# K2s did not install keeps running as it is.
k2s_proxy_runtime_restart() {
  local service
  systemctl try-restart crio || return 1
  k2s_runtime_containerd_is_managed || return 0
  for service in containerd buildkit; do
    [[ -f "$K2S_ETC_DIR/systemd/system/$service.service.d/http-proxy.conf" ]] || continue
    systemctl try-restart "$service" || return 1
  done
}

# Persists K2S_PROXY/K2S_NO_PROXY and applies them to the host services without a reinstall.
# Services are only restarted if running; a stopped cluster picks the change up at start.
# If any step fails, the previous configuration is restored so 'proxy get' keeps reporting
# the settings that are actually in effect.
k2s_proxy_apply() {
  local backup file index=0 files=()
  backup=$(mktemp -d) || return 1
  while IFS= read -r file; do files+=("$file"); done < <(k2s_proxy_apply_files)
  for file in "${files[@]}"; do
    [[ ! -f $file ]] || cp -p "$file" "$backup/$index" || { rm -rf "$backup"; return 1; }
    index=$((index + 1))
  done

  if k2s_proxy_apply_steps; then
    rm -rf "$backup"
    return 0
  fi

  k2s_log WARN '[Proxy] Applying the proxy settings failed; restoring the previous configuration.'
  index=0
  for file in "${files[@]}"; do
    if [[ -f $backup/$index ]]; then
      cp -p "$backup/$index" "$file" || true
    else
      rm -f "$file"
    fi
    index=$((index + 1))
  done
  rm -rf "$backup"
  systemctl daemon-reload || true
  systemctl try-restart k2s-httpproxy || true
  k2s_proxy_runtime_restart || true
  return 1
}

k2s_proxy_apply_steps() {
  # The service unit is generated first: it fails without a route to the network, before
  # anything else has been changed.
  k2s_proxy_service_write || return 1
  k2s_proxy_config_write || return 1
  k2s_proxy_runtime_dropins_write || return 1
  systemctl daemon-reload || return 1
  systemctl try-restart k2s-httpproxy || return 1
  k2s_proxy_runtime_restart
}

# Same file and format as on a Windows host (Get-ProxyConfig); it may contain credentials.
k2s_proxy_config_write() {
  local file="$K2S_CONFIG_DIR/proxy.conf"
  (umask 077 && printf 'http_proxy=%s\nhttps_proxy=%s\nno_proxy=%s\n' "$K2S_PROXY" "$K2S_PROXY" "$K2S_NO_PROXY" > "$file") || return 1
  chmod 600 "$file"
}

# Prints the http_proxy of the proxy configuration; nothing without a configuration or proxy.
k2s_proxy_config_http() {
  local file="${1:-$K2S_CONFIG_DIR}/proxy.conf"
  [[ -f $file ]] || return 0
  sed -n 's/^http_proxy=//p' "$file" | head -n 1 | tr -d "\"'\r"
}

# Prints the no_proxy of the proxy configuration; nothing without a configuration.
k2s_proxy_config_no_proxy() {
  local file="${1:-$K2S_CONFIG_DIR}/proxy.conf"
  [[ -f $file ]] || return 0
  sed -n 's/^no_proxy=//p' "$file" | head -n 1 | tr -d "\"'\r"
}

k2s_proxy_cleanup() {
  systemctl disable --now k2s-httpproxy 2>/dev/null || true
  rm -f "$K2S_ETC_DIR/systemd/system/k2s-httpproxy.service" "$K2S_CONFIG_DIR/$K2S_HTTPPROXY_FORWARD_FILE"
  rm -f "$K2S_ETC_DIR/systemd/system/crio.service.d/http-proxy.conf" "$K2S_ETC_DIR/containers/containers.conf.d/20-k2s-proxy.conf"
  if k2s_runtime_containerd_is_managed; then
    rm -f "$K2S_ETC_DIR/systemd/system/containerd.service.d/http-proxy.conf" "$K2S_ETC_DIR/systemd/system/buildkit.service.d/http-proxy.conf"
  fi

  if [[ -f "$K2S_APT_PROXY_CONFIG" ]] && grep -Fq "$K2S_APT_PROXY_HEADER" "$K2S_APT_PROXY_CONFIG"; then
    local backup="$K2S_CONFIG_DIR/$K2S_APT_PROXY_BACKUP"
    if [[ -f "$backup" ]]; then
      cp "$backup" "$K2S_APT_PROXY_CONFIG" || k2s_log WARN "Could not restore apt proxy configuration from $backup"
      rm -f "$backup"
    else
      rm -f "$K2S_APT_PROXY_CONFIG"
    fi
  fi

  if [[ ${K2S_LINUX_ONLY:-true} == true ]]; then
    systemctl disable --now k2s-proxy-network 2>/dev/null || true
    rm -f /etc/systemd/system/k2s-proxy-network.service
    ip link delete k2s-proxy0 2>/dev/null || true
  fi
  systemctl daemon-reload || true
}
