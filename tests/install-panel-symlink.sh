#!/bin/sh
set -eu

# Regression tests for symlink traversal during panel upgrades and rollbacks.
# Runs scripts/install-panel.sh --archive inside an isolated user+mount
# namespace (unshare -r -m) so host paths are never touched.

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
installer="$repo_root/scripts/install-panel.sh"

if ! command -v unshare >/dev/null 2>&1 || ! unshare -r -m true >/dev/null 2>&1; then
  printf 'skip: unshare -r -m is unavailable in this environment\n' >&2
  exit 77
fi

work_dir=$(mktemp -d /tmp/portolan-install-symlink-test.XXXXXX)
cleanup() { rm -rf -- "$work_dir"; }
trap cleanup EXIT HUP INT TERM

# Build a minimal valid release archive containing the current install-panel.sh.
build_archive() {
  out_archive=$1
  stage="$work_dir/stage/portolan_0.0.0-test_linux_amd64"
  rm -rf -- "$work_dir/stage"
  mkdir -p "$stage/downloads"
  cp "$installer" "$stage/install-panel.sh"
  cat >"$stage/portolan-panel" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "version" ]; then
  printf 'v0.0.0-test\n'
  exit 0
fi
exit 0
EOF
  cat >"$stage/portolan-runtime-import" <<'EOF'
#!/bin/sh
exit 0
EOF
  cp "$repo_root/ops/systemd/portolan-panel.service" "$stage/portolan-panel.service"
  cp "$repo_root/ops/systemd/portolan-panel-update.service" "$stage/portolan-panel-update.service"
  cp "$repo_root/ops/systemd/portolan-panel-update.path" "$stage/portolan-panel-update.path"
  cp "$repo_root/scripts/install-agent.sh" "$stage/downloads/install-agent.sh"
  printf '#!/bin/sh\nexit 0\n' >"$stage/downloads/portolan-agent-linux-amd64"
  printf '#!/bin/sh\nexit 0\n' >"$stage/downloads/portolan-agent-linux-arm64"
  chmod 0755 "$stage/install-panel.sh" "$stage/portolan-panel" "$stage/portolan-runtime-import" \
    "$stage/downloads/install-agent.sh" "$stage/downloads/portolan-agent-linux-amd64" \
    "$stage/downloads/portolan-agent-linux-arm64"
  tar --owner=0 --group=0 --numeric-owner -czf "$out_archive" -C "$work_dir/stage" portolan_0.0.0-test_linux_amd64
}

# Prepare an isolated filesystem layout representing an already-installed panel.
setup_case() {
  run_dir=$1
  health_mode=${2:-ok}
  on_restart=${3:-}
  initial_state=${4:-active}

  mkdir -p \
    "$run_dir/bin" \
    "$run_dir/etc/portolan-panel" \
    "$run_dir/etc/systemd/system" \
    "$run_dir/var_lib/portolan-panel" \
    "$run_dir/usr_local_lib/portolan-panel/downloads" \
    "$run_dir/run/systemd/system"

  cp /etc/ld.so.cache "$run_dir/etc/ld.so.cache" 2>/dev/null || true
  cp /etc/nsswitch.conf "$run_dir/etc/nsswitch.conf" 2>/dev/null || true
  printf 'root:x:0:0:root:/root:/bin/sh\nportolan-panel:x:0:0:portolan:/nonexistent:/usr/sbin/nologin\n' >"$run_dir/etc/passwd"
  printf 'root:x:0:\nportolan-panel:x:0:\n' >"$run_dir/etc/group"

  cat >"$run_dir/etc/portolan-panel/panel.env" <<'EOF'
PORTOLAN_MASTER_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
PORTOLAN_ADMIN_TOKEN=BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=
PORTOLAN_PUBLIC_URL=https://panel.example.com
PORTOLAN_LISTEN=127.0.0.1:8088
EOF
  chmod 0600 "$run_dir/etc/portolan-panel/panel.env"

  cat >"$run_dir/usr_local_lib/portolan-panel/portolan-panel" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "version" ]; then
  printf 'v0.0.0-old\n'
  exit 0
fi
exit 0
EOF
  chmod 0755 "$run_dir/usr_local_lib/portolan-panel/portolan-panel"
  cp "$repo_root/ops/systemd/portolan-panel.service" "$run_dir/etc/systemd/system/portolan-panel.service"

  printf '%s\n' "$initial_state" >"$run_dir/.panel-state"
  printf '0\n' >"$run_dir/.restart-count"

  cat >"$run_dir/bin/curl" <<EOF
#!/bin/sh
mode="$health_mode"
count=\$(cat "$run_dir/.restart-count" 2>/dev/null || printf '0')
case "\$mode" in
  ok) exit 0 ;;
  fail-first)
    [ "\$count" -ge 2 ]
    exit \$?
    ;;
  always-fail) exit 1 ;;
  *) exit 1 ;;
esac
EOF
  cat >"$run_dir/bin/sleep" <<'EOF'
#!/bin/sh
exit 0
EOF
  cat >"$run_dir/bin/systemctl" <<EOF
#!/bin/sh
state_file="$run_dir/.panel-state"
count_file="$run_dir/.restart-count"
case "\${1:-}" in
  is-active)
    [ "\$(cat "\$state_file" 2>/dev/null || printf inactive)" = "active" ]
    exit \$?
    ;;
  stop)
    if [ "\${2:-}" = "portolan-panel.service" ]; then
      printf 'inactive\n' >"\$state_file"
    fi
    ;;
  start)
    if [ "\${2:-}" = "portolan-panel.service" ]; then
      printf 'active\n' >"\$state_file"
    fi
    ;;
  restart)
    if [ "\${2:-}" = "portolan-panel.service" ]; then
      printf 'active\n' >"\$state_file"
      count=\$(cat "\$count_file" 2>/dev/null || printf '0')
      count=\$((count + 1))
      printf '%s\n' "\$count" >"\$count_file"
      if [ "\$count" -eq 1 ] && [ -n "$on_restart" ]; then
        sh -c "$on_restart"
      fi
    fi
    ;;
esac
exit 0
EOF
  chmod 0755 "$run_dir/bin/curl" "$run_dir/bin/sleep" "$run_dir/bin/systemctl"
}

run_in_ns() {
  run_dir=$1
  archive_path=$2
  unshare -r -m sh -eu -c '
    run_dir=$1
    installer=$2
    archive_path=$3
    mount --bind "$run_dir/etc" /etc
    mount --bind "$run_dir/var_lib" /var/lib
    mount --bind "$run_dir/usr_local_lib" /usr/local/lib
    mount --bind "$run_dir/run" /run
    export PATH="$run_dir/bin:$PATH"
    sh "$installer" --archive "$archive_path"
  ' sh "$run_dir" "$installer" "$archive_path"
}

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

ARCHIVE="$work_dir/portolan_0.0.0-test_linux_amd64.tar.gz"
build_archive "$ARCHIVE"

# Case 1: $state_dir/backups is symlinked to an external canary directory.
# The canary directory must remain untouched (mode 755, no backup files), and
# the backup must be created under /var/lib/portolan-panel-update/backups (0700).
case1="$work_dir/case1"
canary_dir="$work_dir/canary_dir"
mkdir -p "$canary_dir"
chmod 0755 "$canary_dir"
setup_case "$case1" ok
marker="CANARY_MARKER_PORTOLAN_DB_SYMLINK_TEST"
printf '%s\n' "$marker" >"$case1/var_lib/portolan-panel/portolan.db"
ln -s "$canary_dir" "$case1/var_lib/portolan-panel/backups"

run_in_ns "$case1" "$ARCHIVE" >"$case1/out.log" 2>&1 || {
  cat "$case1/out.log" >&2
  fail "case 1: upgrade failed unexpectedly"
}

[ "$(cat "$case1/.panel-state")" = "active" ] || fail "case 1: panel service is not active after upgrade"
canary_mode=$(stat -c '%a' "$canary_dir")
[ "$canary_mode" = "755" ] || fail "case 1: canary dir mode changed to $canary_mode"
canary_backup=$(find "$canary_dir" -maxdepth 1 -type f -name 'portolan-*.db' -print -quit)
[ -z "$canary_backup" ] || fail "case 1: backup was written into symlinked canary dir: $canary_backup"

backup_dir="$case1/var_lib/portolan-panel-update/backups"
[ -d "$backup_dir" ] || fail "case 1: root-owned backup dir was not created"
backup_dir_mode=$(stat -c '%a' "$backup_dir")
[ "$backup_dir_mode" = "700" ] || fail "case 1: expected backup dir mode 700, got $backup_dir_mode"
root_backup=$(find "$backup_dir" -maxdepth 1 -type f -name 'portolan-*.db' -print -quit)
[ -n "$root_backup" ] || fail "case 1: no backup file created in $backup_dir"
grep -qxF "$marker" "$root_backup" || fail "case 1: backup contents do not match database"
backup_mode=$(stat -c '%a' "$root_backup")
[ "$backup_mode" = "600" ] || fail "case 1: expected backup file mode 600, got $backup_mode"

# Case 2: $state_dir/portolan.db is symlinked to an external secret file.
# The upgrade must abort, clean up $prefix.previous, restart the previously active
# service, and must not copy the secret into any backup.
case2="$work_dir/case2"
canary_secret="$work_dir/canary_secret_db"
printf 'TOP_SECRET_ROOT_ONLY_FILE\n' >"$canary_secret"
chmod 0600 "$canary_secret"
setup_case "$case2" ok
ln -s "$canary_secret" "$case2/var_lib/portolan-panel/portolan.db"

if run_in_ns "$case2" "$ARCHIVE" >"$case2/out.log" 2>&1; then
  cat "$case2/out.log" >&2
  fail "case 2: upgrade succeeded despite symlinked portolan.db"
fi
grep -qi 'symlink' "$case2/out.log" || fail "case 2: expected symlink rejection message"
[ "$(cat "$case2/.panel-state")" = "active" ] || fail "case 2: panel service was left stopped after backup failure"
[ ! -e "$case2/usr_local_lib/portolan-panel.previous" ] || fail "case 2: leftover portolan-panel.previous was not cleaned up"
if [ -d "$case2/var_lib/portolan-panel-update/backups" ]; then
  leaked=$(find "$case2/var_lib/portolan-panel-update/backups" -maxdepth 1 -type f -print -quit)
  [ -z "$leaked" ] || fail "case 2: leaked backup file created from symlinked portolan.db: $leaked"
fi

# Case 3: $state_dir/portolan.db-wal is symlinked to an external secret file.
# The upgrade must abort, clean up $prefix.previous and the partial DB backup,
# keep the service active, and must not copy the secret into a -wal backup.
case3="$work_dir/case3"
canary_wal_secret="$work_dir/canary_secret_wal"
printf 'TOP_SECRET_WAL_TARGET\n' >"$canary_wal_secret"
chmod 0600 "$canary_wal_secret"
setup_case "$case3" ok
printf 'REAL_DB_CONTENT\n' >"$case3/var_lib/portolan-panel/portolan.db"
ln -s "$canary_wal_secret" "$case3/var_lib/portolan-panel/portolan.db-wal"

if run_in_ns "$case3" "$ARCHIVE" >"$case3/out.log" 2>&1; then
  cat "$case3/out.log" >&2
  fail "case 3: upgrade succeeded despite symlinked portolan.db-wal"
fi
grep -qi 'symlink' "$case3/out.log" || fail "case 3: expected symlink rejection message"
[ "$(cat "$case3/.panel-state")" = "active" ] || fail "case 3: panel service was left stopped after WAL backup failure"
[ ! -e "$case3/usr_local_lib/portolan-panel.previous" ] || fail "case 3: leftover portolan-panel.previous was not cleaned up"
leftover_backup=$(find "$case3/var_lib/portolan-panel-update/backups" -maxdepth 1 -type f -print -quit 2>/dev/null || true)
[ -z "$leftover_backup" ] || fail "case 3: partial DB or WAL backup was left behind: $leftover_backup"

# Case 4: Rollback when the new panel fails /healthz and portolan.db was
# replaced with a symlink to a canary file before rollback runs, while the
# restored panel passes /healthz after rollback restart.
case4="$work_dir/case4"
canary_rollback="$work_dir/canary_rollback_target"
printf 'UNTOUCHED_ROOT_CANARY\n' >"$canary_rollback"
chmod 0600 "$canary_rollback"
setup_case "$case4" fail-first "rm -f /var/lib/portolan-panel/portolan.db && ln -s '$canary_rollback' /var/lib/portolan-panel/portolan.db"
printf 'ORIGINAL_DB_BEFORE_UPGRADE\n' >"$case4/var_lib/portolan-panel/portolan.db"

if run_in_ns "$case4" "$ARCHIVE" >"$case4/out.log" 2>&1; then
  cat "$case4/out.log" >&2
  fail "case 4: expected unhealthy upgrade to fail and roll back"
fi
grep -q 'previous version and database were restored' "$case4/out.log" || {
  cat "$case4/out.log" >&2
  fail "case 4: rollback did not complete"
}
[ "$(cat "$case4/.panel-state")" = "active" ] || fail "case 4: panel service is not active after rollback"
[ "$(cat "$case4/.restart-count")" = "2" ] || fail "case 4: expected 2 restarts (upgrade + rollback), got $(cat "$case4/.restart-count")"
grep -qxF 'UNTOUCHED_ROOT_CANARY' "$canary_rollback" || fail "case 4: rollback overwrote symlinked canary file"
[ ! -L "$case4/var_lib/portolan-panel/portolan.db" ] || fail "case 4: restored portolan.db is still a symlink"
grep -qxF 'ORIGINAL_DB_BEFORE_UPGRADE' "$case4/var_lib/portolan-panel/portolan.db" || fail "case 4: original DB was not restored"

# Case 5: Rollback restarts the previous panel, but /healthz still fails.
# The installer must report the unhealthy rollback explicitly instead of claiming
# the previous version was cleanly restored.
case5="$work_dir/case5"
setup_case "$case5" always-fail
printf 'ORIGINAL_DB_CASE5\n' >"$case5/var_lib/portolan-panel/portolan.db"

if run_in_ns "$case5" "$ARCHIVE" >"$case5/out.log" 2>&1; then
  cat "$case5/out.log" >&2
  fail "case 5: expected persistently unhealthy rollback to fail"
fi
grep -q 'restarted portolan-panel.service, but it did not become healthy' "$case5/out.log" || {
  cat "$case5/out.log" >&2
  fail "case 5: expected unhealthy rollback error message"
}
if grep -q 'previous version and database were restored' "$case5/out.log"; then
  cat "$case5/out.log" >&2
  fail "case 5: unhealthy rollback falsely reported clean restoration"
fi
[ "$("$case5/usr_local_lib/portolan-panel/portolan-panel" version)" = "v0.0.0-old" ] || fail "case 5: previous binary was not restored"
grep -qxF 'ORIGINAL_DB_CASE5' "$case5/var_lib/portolan-panel/portolan.db" || fail "case 5: original DB was not restored"

printf 'PASS: all install-panel symlink and rollback checks succeeded\n'
