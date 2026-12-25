#!/bin/sh
set -eu

# Portolan panel installer. It installs into Portolan-owned paths, creates the
# portolan-panel system account and a systemd service, and never changes a web
# server or another service. Running it again upgrades the panel and keeps its
# configuration and data.

repository="KurisuT7/Portolan"
# Release builds set this to their own version.
release_version=""
prefix=/usr/local/lib/portolan-panel
config_dir=/etc/portolan-panel
env_file=$config_dir/panel.env
state_dir=/var/lib/portolan-panel
unit=/etc/systemd/system/portolan-panel.service
update_units="portolan-panel-update.service portolan-panel-update.path"
# The panel writes update requests into its own state directory; the updater
# keeps its status in a root-owned directory the panel can only read.
request_file=$state_dir/update-request
status_dir=/var/lib/portolan-panel-update
backup_dir=$status_dir/backups

public_url=""
version=""
archive=""
apply_request=false

usage() {
  cat <<'EOF'
Install or upgrade the Portolan panel on a Linux host with systemd.

  sh install-panel.sh --public-url https://panel.example.com

Options:
  --public-url URL   HTTPS address of the panel, used in Agent install commands.
                     Required for the first installation.
  --version VERSION  Release to download, for example v0.1.0. Defaults to the
                     release this script came from, or the latest release.
  --archive FILE     Install from a downloaded release archive instead.
  --apply-request    Install the release requested from the console. The
                     portolan-panel-update service runs this; it is not
                     needed by hand.

Run as root. Without --archive the script downloads the archive for this
host's architecture from GitHub and checks it against the release's
SHA256SUMS. When it runs from an extracted archive, it installs that archive.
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
    --public-url) need_value "$@"; public_url=$2; shift 2 ;;
    --version) need_value "$@"; version=$2; shift 2 ;;
    --archive) need_value "$@"; archive=$2; shift 2 ;;
    --apply-request) apply_request=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown argument: $1" ;;
  esac
done

[ "$(id -u)" -eq 0 ] || die "run as root"
[ -d /run/systemd/system ] || die "systemd is required"
for tool in curl tar sha256sum base64 head; do
  command -v "$tool" >/dev/null 2>&1 || die "$tool is required"
done
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) die "unsupported architecture: $(uname -m)" ;;
esac

write_status() {
  finished=""
  [ -z "$5" ] || finished=",\"finished_at\":\"$5\""
  status_tmp=$(mktemp "$status_dir/.status.XXXXXX")
  printf '{"state":"%s","from":"%s","target":"%s","started_at":"%s"%s}\n' "$1" "$2" "$3" "$4" "$finished" >"$status_tmp"
  chmod 0644 "$status_tmp"
  mv -f "$status_tmp" "$status_dir/status.json"
}

is_release_tag() {
  printf '%s\n' "$1" | grep -Eq '^v[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}$'
}

# Mirrors panelupdate.Newer: only plain vX.Y.Z release tags are comparable, so
# dev or unknown builds are never auto-upgraded.
version_newer() {
  is_release_tag "$1" || return 1
  is_release_tag "$2" || return 1
  old_ifs=$IFS
  IFS=.
  set -- ${1#v} ${2#v}
  IFS=$old_ifs
  if [ "$1" -ne "$4" ]; then
    [ "$1" -gt "$4" ]
    return $?
  fi
  if [ "$2" -ne "$5" ]; then
    [ "$2" -gt "$5" ]
    return $?
  fi
  [ "$3" -gt "$6" ]
}

remove_request_file() {
  if [ -d "$state_dir" ] && [ ! -L "$state_dir" ] && [ -f "$request_file" ] && [ ! -L "$request_file" ]; then
    rm -f -- "$request_file" || true
  fi
}

strip_quotes() {
  val=$(printf '%s' "$1" | tr -d '\r' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')
  case "$val" in
    \"*\") val=${val#\"}; val=${val%\"} ;;
    \'*\') val=${val#\'}; val=${val%\'} ;;
  esac
  printf '%s' "$val"
}

normalize_health_listen() {
  val=$(strip_quotes "$1")
  val=${val:-127.0.0.1:8088}
  case "$val" in
    :*) printf '127.0.0.1%s' "$val" ;;
    0.0.0.0:*) printf '127.0.0.1:%s' "${val#0.0.0.0:}" ;;
    \[::\]:*) printf '[::1]:%s' "${val#\[::\]:}" ;;
    \[0:0:0:0:0:0:0:0\]:*) printf '[::1]:%s' "${val#\[0:0:0:0:0:0:0:0\]:}" ;;
    *) printf '%s' "$val" ;;
  esac
}

# The unprivileged panel writes the request, so only a plain release tag newer
# than the installed panel is accepted, and the release is downloaded and
# verified exactly as in a manual upgrade. The whole run happens inside this
# function, which the shell has read completely before the upgrade replaces
# this file.
apply_update_request() {
  [ -d "$state_dir" ] && [ ! -L "$state_dir" ] || exit 0
  [ -f "$request_file" ] && [ ! -L "$request_file" ] || exit 0
  trap remove_request_file EXIT HUP INT TERM
  [ -x "$prefix/portolan-panel" ] || die "the panel is not installed"
  target=$(head -c 32 "$request_file" | head -n 1)
  current=$("$prefix/portolan-panel" version 2>/dev/null || true)
  case "$current" in ""|*[!A-Za-z0-9._-]*) current=unknown ;; esac
  if ! is_release_tag "$target"; then
    remove_request_file
    die "ignoring an update request that is not a release tag"
  fi
  if ! version_newer "$target" "$current"; then
    remove_request_file
    printf 'Ignoring the request for %s: %s is installed.\n' "$target" "$current"
    exit 0
  fi
  install -d -o root -g root -m 0755 "$status_dir"
  started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  write_status running "$current" "$target" "$started" ""
  remove_request_file
  result=failed
  if sh "$prefix/install-panel.sh" --version "$target" &&
    [ "$("$prefix/portolan-panel" version 2>/dev/null || true)" = "$target" ]; then
    result=succeeded
  fi
  write_status "$result" "$current" "$target" "$started" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  if [ "$result" != succeeded ]; then
    installed_now=$("$prefix/portolan-panel" version 2>/dev/null || true)
    if [ "$installed_now" = "$current" ] && systemctl is-active --quiet portolan-panel.service; then
      die "the update to $target failed; $current is still running"
    fi
    if [ "$installed_now" = "$current" ]; then
      die "the update to $target failed; $current was restored on disk but portolan-panel.service is not active"
    fi
    die "the update to $target failed; expected $current after rollback, found ${installed_now:-unknown}"
  fi
  printf 'Updated the panel from %s to %s.\n' "$current" "$target"
  exit 0
}

if [ "$apply_request" = true ]; then
  apply_update_request
fi

if [ -n "$public_url" ]; then
  case "$public_url" in https://?*) ;; *) die "--public-url must start with https://" ;; esac
fi
if [ ! -f "$env_file" ] && [ -z "$public_url" ]; then
  die "--public-url is required for the first installation"
fi

tmp_dir=$(mktemp -d /tmp/portolan-install.XXXXXX)
previous=""
backup=""
panel_was_active=false
backup_in_progress=false
cleanup() {
  if [ "$backup_in_progress" = true ]; then
    backup_in_progress=false
    [ -z "$previous" ] || rm -rf -- "$previous" || true
    [ -z "$backup" ] || rm -f -- "$backup" "$backup-wal" || true
    if [ "$panel_was_active" = true ]; then
      systemctl start portolan-panel.service >/dev/null 2>&1 || true
    fi
  fi
  rm -rf -- "$tmp_dir" || true
}
trap cleanup EXIT HUP INT TERM

download() {
  curl --fail --location --silent --show-error --retry 3 --retry-delay 2 \
    --proto '=https' --proto-redir '=https' --tlsv1.2 --output "$2" "$1"
}

# Pick the files to install: an extracted archive next to this script, an
# archive given with --archive, or a verified download.
script_dir=$(cd "$(dirname "$0")" 2>/dev/null && pwd || true)
if [ -z "$archive" ] && [ -z "$version" ] && [ -n "$script_dir" ] && [ "$script_dir" != "$prefix" ] &&
  [ -x "$script_dir/portolan-panel" ] && [ -d "$script_dir/downloads" ]; then
  source_dir=$script_dir
else
  if [ -z "$archive" ]; then
    version=${version:-$release_version}
    if [ -z "$version" ]; then
      latest=$(curl --fail --silent --show-error --location --proto '=https' --output /dev/null \
        --write-out '%{url_effective}' "https://github.com/$repository/releases/latest") || die "cannot find the latest release"
      version=${latest##*/}
    fi
    case "$version" in v[0-9]*) ;; *) die "invalid version: $version" ;; esac
    name="portolan_${version#v}_linux_$arch.tar.gz"
    base="https://github.com/$repository/releases/download/$version"
    printf 'Downloading Portolan %s for %s...\n' "$version" "$arch"
    download "$base/$name" "$tmp_dir/$name"
    download "$base/SHA256SUMS" "$tmp_dir/SHA256SUMS"
    expected=$(awk -v file="$name" '{ listed = $2; sub(/^\*/, "", listed) } listed == file { print $1 }' "$tmp_dir/SHA256SUMS")
    [ -n "$expected" ] || die "SHA256SUMS has no entry for $name"
    actual=$(sha256sum "$tmp_dir/$name" | awk '{print $1}')
    [ "$actual" = "$expected" ] || die "checksum mismatch for $name"
    archive="$tmp_dir/$name"
  fi
  [ -f "$archive" ] || die "archive does not exist: $archive"
  mkdir "$tmp_dir/archive"
  tar -xzf "$archive" -C "$tmp_dir/archive"
  source_dir=$(find "$tmp_dir/archive" -mindepth 1 -maxdepth 1 -type d -name 'portolan_*' -print -quit)
  [ -n "$source_dir" ] && [ -x "$source_dir/portolan-panel" ] || die "the archive layout is unexpected"
  # The release's own installer knows the files and services it ships.
  if [ -f "$source_dir/install-panel.sh" ]; then
    if [ -n "$public_url" ]; then
      sh "$source_dir/install-panel.sh" --public-url "$public_url"
    else
      sh "$source_dir/install-panel.sh"
    fi
    exit 0
  fi
fi
for file in portolan-panel portolan-runtime-import install-panel.sh portolan-panel.service \
  portolan-panel-update.service portolan-panel-update.path downloads/install-agent.sh \
  downloads/portolan-agent-linux-amd64 downloads/portolan-agent-linux-arm64; do
  [ -f "$source_dir/$file" ] || die "the release is missing $file"
done
"$source_dir/portolan-panel" version >/dev/null 2>&1 || die "the panel binary does not run on this host"
new_version=$("$source_dir/portolan-panel" version)

if ! getent group portolan-panel >/dev/null 2>&1; then
  groupadd --system portolan-panel
fi
if ! id portolan-panel >/dev/null 2>&1; then
  useradd --system --gid portolan-panel --home-dir /nonexistent --shell /usr/sbin/nologin portolan-panel
fi

first_install=false
admin_token=""
if [ ! -f "$env_file" ]; then
  first_install=true
  install -d -o root -g root -m 0700 "$config_dir"
  master_key=$(head -c 32 /dev/urandom | base64)
  admin_token=$(head -c 32 /dev/urandom | base64)
  umask 077
  cat >"$env_file" <<EOF
# Portolan panel settings. systemd reads this file as root; keep it 0600.
# Losing PORTOLAN_MASTER_KEY makes the stored node secrets unrecoverable: back it up.
PORTOLAN_MASTER_KEY=$master_key
PORTOLAN_ADMIN_TOKEN=$admin_token
PORTOLAN_PUBLIC_URL=$public_url
PORTOLAN_LISTEN=127.0.0.1:8088
# Optional: a GeoLite2/GeoIP2 City or DB-IP City Lite MMDB file for server regions.
#PORTOLAN_GEOIP_DB=/var/lib/GeoIP/dbip-city-lite.mmdb
# Reverse proxies whose X-Forwarded-For is trusted, besides this host (e.g. cloudflare).
#PORTOLAN_TRUSTED_PROXIES=
EOF
  umask 022
  chmod 0600 "$env_file"
elif [ -n "$public_url" ] && ! grep -q "^PORTOLAN_PUBLIC_URL=$public_url\$" "$env_file"; then
  printf 'Keeping the existing %s; edit PORTOLAN_PUBLIC_URL there to change the address.\n' "$env_file"
fi
raw_listen=$(sed -n 's/^PORTOLAN_LISTEN=//p' "$env_file" | tail -n 1)
listen=$(strip_quotes "$raw_listen")
listen=${listen:-127.0.0.1:8088}
health_listen=$(normalize_health_listen "$raw_listen")

backup_state_file() {
  src=$1
  dst=$2
  if [ -L "$src" ]; then
    die "refusing to back up symlink: $src"
  fi
  [ -f "$src" ] || die "refusing to back up non-regular file: $src"
  cp -P -p -- "$src" "$dst"
  if [ -L "$dst" ] || [ ! -f "$dst" ]; then
    rm -f -- "$dst"
    die "refusing to keep non-regular backup copied from $src"
  fi
  chown root:root -- "$dst"
  chmod 0600 -- "$dst"
}

# An upgrade keeps the previous binaries and a copy of the stopped database so
# a failed start can be undone.
if [ -x "$prefix/portolan-panel" ]; then
  previous="$prefix.previous"
  panel_was_active=false
  if systemctl is-active --quiet portolan-panel.service; then
    panel_was_active=true
  fi
  backup_in_progress=true
  systemctl stop portolan-panel.service 2>/dev/null || true
  rm -rf -- "$previous"
  cp -a "$prefix" "$previous"
  [ ! -f "$unit" ] || cp -p "$unit" "$previous/portolan-panel.service.installed"
  for file in $update_units; do
    if [ -f "/etc/systemd/system/$file" ]; then
      cp -p "/etc/systemd/system/$file" "$previous/$file.installed"
    else
      : >"$previous/$file.absent"
    fi
  done
  if [ -L "$state_dir" ]; then
    die "refusing to use symlinked state directory: $state_dir"
  fi
  if [ -d "$state_dir" ]; then
    if [ -L "$state_dir/portolan.db" ] || [ -e "$state_dir/portolan.db" ]; then
      [ ! -L "$status_dir" ] || die "refusing to use symlinked status directory: $status_dir"
      [ ! -L "$backup_dir" ] || die "refusing to use symlinked backup directory: $backup_dir"
      install -d -o root -g root -m 0755 "$status_dir"
      install -d -o root -g root -m 0700 "$backup_dir"
      backup="$backup_dir/portolan-$(date -u +%Y%m%dT%H%M%SZ).db"
      backup_state_file "$state_dir/portolan.db" "$backup"
      if [ -L "$state_dir/portolan.db-wal" ] || [ -e "$state_dir/portolan.db-wal" ]; then
        backup_state_file "$state_dir/portolan.db-wal" "$backup-wal"
      fi
    elif [ -L "$state_dir/portolan.db-wal" ]; then
      die "refusing to back up symlink: $state_dir/portolan.db-wal"
    fi
  fi
  backup_in_progress=false
fi

wait_for_panel_health() {
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    if curl --noproxy '*' --fail --silent --max-time 2 "http://$health_listen/healthz" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  return 1
}

rollback_upgrade() {
  reason=$1
  if [ -z "$previous" ]; then
    die "$reason. Check: journalctl -u portolan-panel"
  fi
  systemctl stop portolan-panel.service >/dev/null 2>&1 || true
  rm -rf -- "$prefix"
  mv "$previous" "$prefix"
  units_changed=false
  if [ -f "$prefix/portolan-panel.service.installed" ]; then
    mv "$prefix/portolan-panel.service.installed" "$unit"
    units_changed=true
  fi
  for file in $update_units; do
    if [ -f "$prefix/$file.installed" ]; then
      mv "$prefix/$file.installed" "/etc/systemd/system/$file"
      units_changed=true
    elif [ -f "$prefix/$file.absent" ]; then
      systemctl disable --now "$file" >/dev/null 2>&1 || true
      rm -f -- "/etc/systemd/system/$file" "$prefix/$file.absent"
      units_changed=true
    fi
  done
  if [ "$units_changed" = true ]; then
    systemctl daemon-reload >/dev/null 2>&1 || true
  fi
  if [ -f /etc/systemd/system/portolan-panel-update.path ]; then
    systemctl enable --now portolan-panel-update.path >/dev/null 2>&1 || true
  fi
  if [ -n "$backup" ]; then
    if [ ! -d "$state_dir" ] || [ -L "$state_dir" ]; then
      die "refusing to restore database into invalid state directory: $state_dir"
    fi
    rm -f -- "$state_dir/portolan.db" "$state_dir/portolan.db-wal" "$state_dir/portolan.db-shm"
    install -o portolan-panel -g portolan-panel -m 0600 "$backup" "$state_dir/portolan.db"
    [ ! -f "$backup-wal" ] || install -o portolan-panel -g portolan-panel -m 0600 "$backup-wal" "$state_dir/portolan.db-wal"
  fi
  if systemctl restart portolan-panel.service >/dev/null 2>&1; then
    if wait_for_panel_health; then
      if [ -n "$backup" ]; then
        die "$reason; the previous version and database were restored. Check: journalctl -u portolan-panel"
      fi
      die "$reason; the previous version was restored. Check: journalctl -u portolan-panel"
    fi
    die "$reason; rollback restored files and restarted portolan-panel.service, but it did not become healthy. Check: journalctl -u portolan-panel"
  fi
  die "$reason; rollback restored files but failed to restart portolan-panel.service. Check: journalctl -u portolan-panel"
}

install_and_start() {
  install -d -o root -g root -m 0755 "$prefix" "$prefix/downloads" || return 1
  install -o root -g root -m 0755 "$source_dir/portolan-panel" "$prefix/portolan-panel" || return 1
  install -o root -g root -m 0755 "$source_dir/portolan-runtime-import" "$prefix/portolan-runtime-import" || return 1
  install -o root -g root -m 0755 "$source_dir/install-panel.sh" "$prefix/install-panel.sh" || return 1
  for file in install-agent.sh portolan-agent-linux-amd64 portolan-agent-linux-arm64; do
    install -o root -g root -m 0755 "$source_dir/downloads/$file" "$prefix/downloads/$file" || return 1
  done
  install -o root -g root -m 0644 "$source_dir/portolan-panel.service" "$unit" || return 1
  for file in $update_units; do
    install -o root -g root -m 0644 "$source_dir/$file" "/etc/systemd/system/$file" || return 1
  done
  install -d -o root -g root -m 0755 "$status_dir" || return 1
  systemctl daemon-reload || return 1
  systemctl enable portolan-panel.service >/dev/null || return 1
  systemctl enable --now portolan-panel-update.path >/dev/null 2>&1 || return 1
  systemctl restart portolan-panel.service || return 1
}

if ! install_and_start; then
  rollback_upgrade "Portolan $new_version failed to install or start"
fi

if ! wait_for_panel_health; then
  rollback_upgrade "Portolan $new_version did not become healthy"
fi
rm -rf -- "${previous:-$prefix.previous}"

printf '\nPortolan panel %s is running on %s.\n' "$new_version" "$listen"
if [ "$first_install" = true ]; then
  printf '\nAdministrator token (also stored in %s):\n\n  %s\n\n' "$env_file" "$admin_token"
  printf 'Next: serve %s over HTTPS with a reverse proxy to %s,\n' "$public_url" "$listen"
  printf 'for example with the Caddyfile in docs/deployment.md, then log in.\n'
else
  [ -z "$backup" ] || printf 'The database before the upgrade is kept at %s.\n' "$backup"
fi
