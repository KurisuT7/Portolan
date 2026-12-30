#!/bin/sh
set -eu

# Portolan node installer. It intentionally installs into Portolan-owned paths
# and never replaces an existing sing-box, Snell, Realm, GOST or Caddy
# service that belongs to another project.

panel_url=""
enrollment_token=""
agent_url=""
agent_file=""
agent_sha256=""
sing_box_url=""
sing_box_sha256=""
realm_url=""
realm_sha256=""

usage() {
  cat <<'EOF'
Usage:
  install-agent.sh --panel https://panel.example.com --token ONE_TIME_TOKEN \
    (--agent-url HTTPS_URL | --agent-file LOCAL_PATH) --agent-sha256 SHA256 \
    --sing-box-url HTTPS_URL --sing-box-sha256 SHA256 \
    --realm-url HTTPS_URL --realm-sha256 SHA256

The panel's install command fills in every value, including the sing-box and
Realm archives of the versions selected in the panel. The enrollment token is
one-use and expires after 20 minutes. The installer supports Linux x86_64 and
aarch64 with systemd. Running it again upgrades an installed Agent and its
cores. Existing non-Portolan services are never modified.
EOF
}

die() {
  printf 'portolan install: %s\n' "$*" >&2
  exit 1
}

need_value() {
  [ "$#" -ge 2 ] || die "$1 requires a value"
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --panel) need_value "$@"; panel_url=$2; shift 2 ;;
    --token) need_value "$@"; enrollment_token=$2; shift 2 ;;
    --agent-url) need_value "$@"; agent_url=$2; shift 2 ;;
    --agent-file) need_value "$@"; agent_file=$2; shift 2 ;;
    --agent-sha256) need_value "$@"; agent_sha256=$2; shift 2 ;;
    --sing-box-url) need_value "$@"; sing_box_url=$2; shift 2 ;;
    --sing-box-sha256) need_value "$@"; sing_box_sha256=$2; shift 2 ;;
    --realm-url) need_value "$@"; realm_url=$2; shift 2 ;;
    --realm-sha256) need_value "$@"; realm_sha256=$2; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown argument: $1" ;;
  esac
done

[ "$(id -u)" -eq 0 ] || die "run as root"
[ -d /run/systemd/system ] || die "systemd is required"
command -v curl >/dev/null 2>&1 || die "curl is required"
command -v tar >/dev/null 2>&1 || die "tar is required"
command -v sha256sum >/dev/null 2>&1 || die "sha256sum is required"
[ -n "$panel_url" ] || die "--panel is required"
[ -n "$enrollment_token" ] || die "--token is required"
case "$panel_url" in https://*) ;; *) die "--panel must use HTTPS" ;; esac
for checksum in "$agent_sha256" "$sing_box_sha256" "$realm_sha256"; do
  printf '%s' "$checksum" | grep -Eq '^[0-9a-fA-F]{64}$' || die "every --*-sha256 value must be a SHA-256 digest"
done
if [ -n "$agent_url" ] && [ -n "$agent_file" ]; then
  die "use only one of --agent-url or --agent-file"
fi
if [ -z "$agent_url" ] && [ -z "$agent_file" ]; then
  die "one of --agent-url or --agent-file is required"
fi
for url in "$sing_box_url" "$realm_url" ${agent_url:+"$agent_url"}; do
  case "$url" in https://*) ;; *) die "Agent, sing-box and Realm URLs must use HTTPS" ;; esac
done
case "$(uname -m)" in
  x86_64|amd64|aarch64|arm64) ;;
  *) die "unsupported architecture: $(uname -m)" ;;
esac

tmp_dir=$(mktemp -d /tmp/portolan-install.XXXXXX)
backup_dir="$tmp_dir/backup"
active_realm_units="$tmp_dir/active-realm-units"
cores_to_verify="$tmp_dir/cores-to-verify"
rollback_armed=false
restart_agent_on_exit=false
enrolled=false
agent_was_active=false
sing_was_active=false
sing_restarted=false
realm_restarted=false

rollback_install() {
  if [ "$enrolled" = true ]; then
    restored_agent=false
    if [ -f "$backup_dir/bin/portolan-agent" ]; then
      if install -o root -g root -m 0755 "$backup_dir/bin/portolan-agent" /usr/local/lib/portolan/portolan-agent; then
        restored_agent=true
      fi
    fi
    if [ -f "$backup_dir/units/portolan-agent.service" ]; then
      install -o root -g root -m 0644 "$backup_dir/units/portolan-agent.service" /etc/systemd/system/portolan-agent.service || true
    fi
    systemctl daemon-reload >/dev/null 2>&1 || true
    if [ "$restored_agent" = true ] && [ "$agent_was_active" = true ]; then
      systemctl restart portolan-agent.service >/dev/null 2>&1 || true
    fi
    if [ "$restored_agent" = true ]; then
      printf 'portolan install: enrollment succeeded and the new /etc/portolan/agent.json was kept (the previous token was revoked), but portolan-agent.service failed to stay active; restored the previous Agent binary and unit. Check: journalctl -u portolan-agent\n' >&2
    else
      printf 'portolan install: enrollment succeeded and the new /etc/portolan/agent.json was kept (the previous token was revoked), but starting portolan-agent.service failed. Check: journalctl -u portolan-agent\n' >&2
    fi
    return 0
  fi
  printf 'portolan install: upgrade failed before enrollment completed; rolling back changes...\n' >&2
  for bin in portolan-agent sing-box realm; do
    if [ -f "$backup_dir/bin/$bin" ]; then
      install -o root -g root -m 0755 "$backup_dir/bin/$bin" "/usr/local/lib/portolan/$bin" || true
    elif [ -f "$backup_dir/bin/$bin.absent" ]; then
      rm -f -- "/usr/local/lib/portolan/$bin" || true
    fi
  done
  for unit_name in portolan-agent.service portolan-sing-box.service portolan-realm@.service; do
    if [ -f "$backup_dir/units/$unit_name" ]; then
      install -o root -g root -m 0644 "$backup_dir/units/$unit_name" "/etc/systemd/system/$unit_name" || true
    elif [ -f "$backup_dir/units/$unit_name.absent" ]; then
      rm -f -- "/etc/systemd/system/$unit_name" || true
    fi
  done
  if [ -f "$backup_dir/etc/agent.json" ]; then
    install -o root -g root -m 0600 "$backup_dir/etc/agent.json" /etc/portolan/agent.json || true
  elif [ -f "$backup_dir/etc/agent.json.absent" ]; then
    rm -f -- /etc/portolan/agent.json || true
  fi
  systemctl daemon-reload >/dev/null 2>&1 || true
  if [ "$sing_restarted" = true ] && [ "$sing_was_active" = true ]; then
    systemctl restart portolan-sing-box.service >/dev/null 2>&1 || true
  fi
  if [ "$realm_restarted" = true ] && [ -s "$active_realm_units" ]; then
    while IFS= read -r unit; do
      [ -n "$unit" ] || continue
      systemctl restart "$unit" >/dev/null 2>&1 || true
    done <"$active_realm_units"
  fi
  if [ "$agent_was_active" = true ]; then
    systemctl restart portolan-agent.service >/dev/null 2>&1 || true
  fi
}

cleanup() {
  if [ "$rollback_armed" = true ]; then
    rollback_armed=false
    rollback_install || true
  elif [ "$restart_agent_on_exit" = true ]; then
    restart_agent_on_exit=false
    systemctl start portolan-agent.service >/dev/null 2>&1 || true
  fi
  rm -rf -- "$tmp_dir" || true
}
trap cleanup EXIT HUP INT TERM

download() {
  url=$1
  output=$2
  curl --fail --location --silent --show-error --retry 3 --retry-delay 2 \
    --proto '=https' --proto-redir '=https' --tlsv1.2 --output "$output" "$url"
}

verify() {
  file=$1
  expected=$2
  actual=$(sha256sum "$file" | awk '{print $1}')
  [ "$actual" = "$expected" ] || die "checksum mismatch for $(basename "$file")"
}

printf 'Downloading Agent, sing-box and Realm...\n'
sing_archive="$tmp_dir/sing-box.tar.gz"
download "$sing_box_url" "$sing_archive"
verify "$sing_archive" "$(printf '%s' "$sing_box_sha256" | tr 'A-F' 'a-f')"

realm_archive="$tmp_dir/realm.tar.gz"
download "$realm_url" "$realm_archive"
verify "$realm_archive" "$(printf '%s' "$realm_sha256" | tr 'A-F' 'a-f')"

agent_binary="$tmp_dir/portolan-agent"
if [ -n "$agent_file" ]; then
  [ -f "$agent_file" ] || die "agent file does not exist: $agent_file"
  cp -- "$agent_file" "$agent_binary"
else
  download "$agent_url" "$agent_binary"
fi
verify "$agent_binary" "$(printf '%s' "$agent_sha256" | tr 'A-F' 'a-f')"

mkdir -p "$tmp_dir/sing" "$tmp_dir/realm"
tar -xzf "$sing_archive" -C "$tmp_dir/sing"
tar -xzf "$realm_archive" -C "$tmp_dir/realm"
sing_binary=$(find "$tmp_dir/sing" -type f -name sing-box -print -quit)
realm_binary=$(find "$tmp_dir/realm" -type f -name realm -print -quit)
[ -n "$sing_binary" ] && [ -f "$sing_binary" ] || die "sing-box archive layout is unexpected"
[ -n "$realm_binary" ] && [ -f "$realm_binary" ] || die "Realm archive layout is unexpected"

# The new Agent and cores must run on this host before any service or host file
# is touched.
chmod 0755 "$agent_binary"
"$agent_binary" version >/dev/null || die "the new Agent does not run on this host; nothing was changed"
"$sing_binary" version >/dev/null || die "the new sing-box does not run on this host; nothing was changed"
"$realm_binary" -v >/dev/null || die "the new Realm does not run on this host; nothing was changed"

mkdir -p "$tmp_dir/units"
cat >"$tmp_dir/units/portolan-agent.service" <<'EOF'
[Unit]
Description=Portolan desired-state agent
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
User=root
Group=root
UMask=0027
ExecStart=/usr/local/lib/portolan/portolan-agent run --config /etc/portolan/agent.json
Restart=always
RestartSec=5s
TimeoutStopSec=6min
NoNewPrivileges=yes
PrivateTmp=yes
ProtectHome=yes
ProtectSystem=strict
ReadWritePaths=/etc/portolan /usr/local/lib/portolan
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
LockPersonality=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
[Install]
WantedBy=multi-user.target
EOF

cat >"$tmp_dir/units/portolan-sing-box.service" <<'EOF'
[Unit]
Description=Portolan managed sing-box core
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=120
StartLimitBurst=10
[Service]
Type=simple
User=portolan
Group=portolan
UMask=0027
ExecStartPre=/usr/local/lib/portolan/sing-box check -c /etc/portolan/runtime/current/sing-box/00-base.json -C /etc/portolan/runtime/current/sing-box/conf.d
ExecStart=/usr/local/lib/portolan/sing-box run -c /etc/portolan/runtime/current/sing-box/00-base.json -C /etc/portolan/runtime/current/sing-box/conf.d
Restart=on-failure
RestartSec=3s
LimitNOFILE=1048576
NoNewPrivileges=yes
PrivateTmp=yes
ProtectHome=yes
ProtectSystem=strict
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
LockPersonality=yes
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
AmbientCapabilities=CAP_NET_BIND_SERVICE
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
[Install]
WantedBy=multi-user.target
EOF

cat >"$tmp_dir/units/portolan-realm@.service" <<'EOF'
[Unit]
Description=Portolan Realm forwarding instance %i
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=120
StartLimitBurst=10
[Service]
Type=simple
User=portolan
Group=portolan
UMask=0027
ExecStart=/usr/local/lib/portolan/realm -c /etc/portolan/runtime/current/realm/%i.toml
Restart=on-failure
RestartSec=2s
LimitNOFILE=1048576
NoNewPrivileges=yes
PrivateTmp=yes
ProtectHome=yes
ProtectSystem=strict
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
LockPersonality=yes
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
AmbientCapabilities=CAP_NET_BIND_SERVICE
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
[Install]
WantedBy=multi-user.target
EOF

# Stop the running Agent before checking active config, hashing binaries,
# snapshotting running core units, or backing up files so in-flight jobs drain
# first and cannot invalidate the snapshot.
if systemctl is-active --quiet portolan-agent.service; then
  agent_was_active=true
  restart_agent_on_exit=true
  systemctl stop portolan-agent.service || die "failed to stop portolan-agent.service; nothing was changed"
fi

active=/etc/portolan/runtime/current/sing-box
if [ -f "$active/00-base.json" ]; then
  "$sing_binary" check -c "$active/00-base.json" -C "$active/conf.d" ||
    die "the new sing-box rejects the active configuration; nothing was changed"
fi
same_file() { [ -f "$2" ] && [ "$(sha256sum <"$1")" = "$(sha256sum <"$2")" ]; }
sing_changed=true
realm_changed=true
if same_file "$sing_binary" /usr/local/lib/portolan/sing-box; then sing_changed=false; fi
if same_file "$realm_binary" /usr/local/lib/portolan/realm; then realm_changed=false; fi

# Record only Portolan-owned service state and back up existing files before
# changing anything on the host.
: >"$active_realm_units"
if systemctl is-active --quiet portolan-sing-box.service; then
  sing_was_active=true
fi
systemctl list-units --type=service --state=active --plain --no-legend 'portolan-realm@*' 2>/dev/null |
  awk '$1 ~ /^portolan-realm@[^[:space:]]+\.service$/ { print $1 }' >"$active_realm_units" || true

mkdir -p "$backup_dir/bin" "$backup_dir/units" "$backup_dir/etc"
for bin in portolan-agent sing-box realm; do
  if [ -f "/usr/local/lib/portolan/$bin" ]; then
    cp -p "/usr/local/lib/portolan/$bin" "$backup_dir/bin/$bin"
  else
    : >"$backup_dir/bin/$bin.absent"
  fi
done
for unit_name in portolan-agent.service portolan-sing-box.service portolan-realm@.service; do
  if [ -f "/etc/systemd/system/$unit_name" ]; then
    cp -p "/etc/systemd/system/$unit_name" "$backup_dir/units/$unit_name"
  else
    : >"$backup_dir/units/$unit_name.absent"
  fi
done
if [ -f /etc/portolan/agent.json ]; then
  cp -p /etc/portolan/agent.json "$backup_dir/etc/agent.json"
else
  : >"$backup_dir/etc/agent.json.absent"
fi

rollback_armed=true
restart_agent_on_exit=false

if ! getent group portolan >/dev/null 2>&1; then
  groupadd --system portolan
fi
if ! id portolan >/dev/null 2>&1; then
  useradd --system --gid portolan --home-dir /nonexistent --shell /usr/sbin/nologin portolan
fi

install -d -o root -g root -m 0755 /usr/local/lib/portolan
install -d -o root -g portolan -m 0750 /etc/portolan
install -d -o root -g portolan -m 2750 /etc/portolan/runtime
install -o root -g root -m 0755 "$agent_binary" /usr/local/lib/portolan/portolan-agent
install -o root -g root -m 0755 "$sing_binary" /usr/local/lib/portolan/sing-box
install -o root -g root -m 0755 "$realm_binary" /usr/local/lib/portolan/realm
for unit_name in portolan-agent.service portolan-sing-box.service portolan-realm@.service; do
  install -o root -g root -m 0644 "$tmp_dir/units/$unit_name" "/etc/systemd/system/$unit_name"
done

# Node and forward traffic is counted by the nft command. Install the
# distribution's nftables package when it is missing. The package's own
# service is not enabled, so the host firewall does not change.
has_nft() { command -v nft >/dev/null 2>&1 || [ -x /usr/sbin/nft ] || [ -x /sbin/nft ]; }
if ! has_nft; then
  printf 'Installing nftables for node and forward traffic...\n'
  if command -v apt-get >/dev/null 2>&1; then
    apt_install() { DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 install -y -qq --no-install-recommends nftables >/dev/null; }
    apt_install || { apt-get -o DPkg::Lock::Timeout=120 update -qq >/dev/null || true; apt_install; } || true
  elif command -v dnf >/dev/null 2>&1; then
    dnf install -y -q nftables >/dev/null || true
  elif command -v yum >/dev/null 2>&1; then
    yum install -y -q nftables >/dev/null || true
  elif command -v apk >/dev/null 2>&1; then
    apk add --quiet nftables >/dev/null || true
  elif command -v zypper >/dev/null 2>&1; then
    zypper --non-interactive --quiet install nftables >/dev/null || true
  elif command -v pacman >/dev/null 2>&1; then
    pacman -S --noconfirm --needed nftables >/dev/null || true
  fi
  has_nft || printf 'warning: nftables could not be installed; only whole-server traffic is counted until the nft command is available.\n' >&2
fi

systemctl daemon-reload
# Restart changed active cores and verify they stay active before enrolling,
# so a failed core upgrade can roll back while the previous Agent token is
# still valid.
: >"$cores_to_verify"
if [ "$sing_changed" = true ] && [ "$sing_was_active" = true ]; then
  sing_restarted=true
  systemctl restart portolan-sing-box.service
  printf '%s\n' "portolan-sing-box.service" >>"$cores_to_verify"
fi
if [ "$realm_changed" = true ] && [ -s "$active_realm_units" ]; then
  realm_restarted=true
  while IFS= read -r unit; do
    [ -n "$unit" ] || continue
    systemctl restart "$unit"
    printf '%s\n' "$unit" >>"$cores_to_verify"
  done <"$active_realm_units"
fi
if [ -s "$cores_to_verify" ]; then
  sleep 2
  while IFS= read -r unit; do
    [ -n "$unit" ] || continue
    systemctl is-active --quiet "$unit" || die "$unit did not stay active after upgrade"
  done <"$cores_to_verify"
fi

printf 'Enrolling Portolan Agent...\n'
/usr/local/lib/portolan/portolan-agent enroll --panel "$panel_url" --token "$enrollment_token" --config /etc/portolan/agent.json
enrolled=true
chown root:root /etc/portolan/agent.json
chmod 0600 /etc/portolan/agent.json

systemctl enable portolan-agent.service
# `enable --now` does not restart an already running Agent after a reinstall.
# Always restart so the process loads the newly enrolled server ID and token.
systemctl restart portolan-agent.service
sleep 2
systemctl is-active --quiet portolan-agent.service || die "portolan-agent.service did not stay active after upgrade"
rollback_armed=false
printf '\nPortolan Agent is installed. Existing proxy services were not modified.\n'
/usr/local/lib/portolan/sing-box version | head -n 1
/usr/local/lib/portolan/realm -v
printf 'Check status: systemctl status portolan-agent --no-pager\n'
