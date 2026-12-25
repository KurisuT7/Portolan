#!/bin/sh
set -eu

# Regression tests for transactional agent upgrades and automatic rollback.
# Runs scripts/install-agent.sh inside an isolated user+mount namespace
# (unshare -r -m) so host paths are never touched.

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
installer="$repo_root/scripts/install-agent.sh"

if ! command -v unshare >/dev/null 2>&1 || ! unshare -r -m true >/dev/null 2>&1; then
  printf 'skip: unshare -r -m is unavailable in this environment\n' >&2
  exit 77
fi

work_dir=$(mktemp -d /tmp/portolan-install-agent-test.XXXXXX)
cleanup() { rm -rf -- "$work_dir"; }
trap cleanup EXIT HUP INT TERM

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

sha256_of() {
  sha256sum "$1" | awk '{print $1}'
}

build_core_archive() {
  name=$1
  body=$2
  out_archive=$3
  stage="$work_dir/stage-$name"
  rm -rf -- "$stage"
  mkdir -p "$stage/pkg"
  printf '%s\n' "$body" >"$stage/pkg/$name"
  chmod 0755 "$stage/pkg/$name"
  tar --owner=0 --group=0 --numeric-owner -czf "$out_archive" -C "$stage" "pkg/$name"
}

# Prepare an isolated host layout representing an already-installed Agent with
# running sing-box, Realm, and an unrelated third-party service.
setup_case() {
  run_dir=$1
  fail_mode=${2:-none}

  mkdir -p \
    "$run_dir/bin" \
    "$run_dir/state" \
    "$run_dir/etc/portolan/runtime/current/sing-box/conf.d" \
    "$run_dir/etc/systemd/system" \
    "$run_dir/usr_local_lib/portolan" \
    "$run_dir/run/systemd/system"

  cp /etc/ld.so.cache "$run_dir/etc/ld.so.cache" 2>/dev/null || true
  cp /etc/nsswitch.conf "$run_dir/etc/nsswitch.conf" 2>/dev/null || true
  if [ -d /etc/alternatives ]; then
    cp -a /etc/alternatives "$run_dir/etc/alternatives" 2>/dev/null || true
  fi
  printf 'root:x:0:0:root:/root:/bin/sh\nportolan:x:0:0:portolan:/nonexistent:/usr/sbin/nologin\n' >"$run_dir/etc/passwd"
  printf 'root:x:0:\nportolan:x:0:\n' >"$run_dir/etc/group"

  printf '{}\n' >"$run_dir/etc/portolan/runtime/current/sing-box/00-base.json"
  printf '{"panel_url":"https://panel.example.com","server_id":"srv_1","agent_token":"OLD_AGENT_TOKEN_00000000000000000000"}\n' >"$run_dir/etc/portolan/agent.json"
  chmod 0600 "$run_dir/etc/portolan/agent.json"

  cat >"$run_dir/usr_local_lib/portolan/portolan-agent" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "version" ]; then
  printf 'v0.0.0-old\n'
  exit 0
fi
exit 0
EOF
  cat >"$run_dir/usr_local_lib/portolan/sing-box" <<'EOF'
#!/bin/sh
case "${1:-}" in
  version) printf 'sing-box version 1.0.0-old\n'; exit 0 ;;
  check) exit 0 ;;
esac
exit 0
EOF
  cat >"$run_dir/usr_local_lib/portolan/realm" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "-v" ]; then
  printf 'Realm 2.0.0-old\n'
  exit 0
fi
exit 0
EOF
  chmod 0755 \
    "$run_dir/usr_local_lib/portolan/portolan-agent" \
    "$run_dir/usr_local_lib/portolan/sing-box" \
    "$run_dir/usr_local_lib/portolan/realm"

  printf '# old agent unit\n' >"$run_dir/etc/systemd/system/portolan-agent.service"
  printf '# old sing-box unit\n' >"$run_dir/etc/systemd/system/portolan-sing-box.service"
  printf '# old realm unit\n' >"$run_dir/etc/systemd/system/portolan-realm@.service"
  printf '# independent service\n' >"$run_dir/etc/systemd/system/custom-sing-box.service"

  printf 'active\n' >"$run_dir/state/portolan-agent.service"
  printf 'active\n' >"$run_dir/state/portolan-sing-box.service"
  printf 'active\n' >"$run_dir/state/portolan-realm@fwd1.service"
  printf 'active\n' >"$run_dir/state/custom-sing-box.service"
  : >"$run_dir/systemctl.log"

  cat >"$run_dir/bin/sleep" <<'EOF'
#!/bin/sh
exit 0
EOF
  cat >"$run_dir/bin/nft" <<'EOF'
#!/bin/sh
exit 0
EOF
  cat >"$run_dir/bin/curl" <<EOF
#!/bin/sh
output=""
url=""
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    --output|-o) output=\$2; shift 2 ;;
    *) url=\$1; shift ;;
  esac
done
case "\$url" in
  *sing-box*) cp "$SING_ARCHIVE" "\$output" ;;
  *realm*) cp "$REALM_ARCHIVE" "\$output" ;;
  *) exit 1 ;;
esac
EOF
  cat >"$run_dir/bin/systemctl" <<EOF
#!/bin/sh
log_file="$run_dir/systemctl.log"
state_dir="$run_dir/state"
fail_mode="$fail_mode"
printf '%s\n' "\$*" >>"\$log_file"
cmd=\${1:-}
case "\$cmd" in
  is-active)
    unit=\${3:-\${2:-}}
    [ "\$(cat "\$state_dir/\$unit" 2>/dev/null || printf inactive)" = "active" ]
    exit \$?
    ;;
  list-units)
    for f in "\$state_dir"/portolan-realm@*.service; do
      [ -f "\$f" ] || continue
      if [ "\$(cat "\$f")" = "active" ]; then
        printf '%s loaded active running Portolan Realm\n' "\$(basename "\$f")"
      fi
    done
    exit 0
    ;;
  stop)
    unit=\${2:-}
    printf 'inactive\n' >"\$state_dir/\$unit"
    exit 0
    ;;
  start)
    unit=\${2:-}
    printf 'active\n' >"\$state_dir/\$unit"
    exit 0
    ;;
  restart)
    unit=\${2:-}
    if [ "\$fail_mode" = "sing-unhealthy" ] && [ "\$unit" = "portolan-sing-box.service" ]; then
      if /usr/local/lib/portolan/sing-box version | grep -q 'new'; then
        printf 'failed\n' >"\$state_dir/\$unit"
        exit 0
      fi
    fi
    if [ "\$fail_mode" = "agent-restart-fail" ] && [ "\$unit" = "portolan-agent.service" ]; then
      printf 'failed\n' >"\$state_dir/\$unit"
      exit 1
    fi
    printf 'active\n' >"\$state_dir/\$unit"
    exit 0
    ;;
  enable|daemon-reload)
    exit 0
    ;;
esac
exit 0
EOF
  chmod 0755 "$run_dir/bin/sleep" "$run_dir/bin/nft" "$run_dir/bin/curl" "$run_dir/bin/systemctl"
}

run_installer_in_ns() {
  run_dir=$1
  agent_path=$2
  agent_sha=$3
  unshare -r -m sh -eu -c '
    run_dir=$1
    installer=$2
    agent_path=$3
    agent_sha=$4
    sing_sha=$5
    realm_sha=$6
    mount --bind "$run_dir/etc" /etc
    mount --bind "$run_dir/usr_local_lib" /usr/local/lib
    mount --bind "$run_dir/run" /run
    export PATH="$run_dir/bin:$PATH"
    sh "$installer" \
      --panel https://panel.example.com \
      --token enroll-token-test \
      --agent-file "$agent_path" \
      --agent-sha256 "$agent_sha" \
      --sing-box-url https://panel.example.com/sing-box.tar.gz \
      --sing-box-sha256 "$sing_sha" \
      --realm-url https://panel.example.com/realm.tar.gz \
      --realm-sha256 "$realm_sha"
  ' sh "$run_dir" "$installer" "$agent_path" "$agent_sha" "$SING_SHA" "$REALM_SHA"
}

SING_ARCHIVE="$work_dir/sing-box-new.tar.gz"
REALM_ARCHIVE="$work_dir/realm-new.tar.gz"
build_core_archive sing-box '#!/bin/sh
case "${1:-}" in
  version) printf "sing-box version 1.1.0-new\n"; exit 0 ;;
  check) exit 0 ;;
esac
exit 0' "$SING_ARCHIVE"
build_core_archive realm '#!/bin/sh
if [ "${1:-}" = "-v" ]; then
  printf "Realm 2.1.0-new\n"
  exit 0
fi
exit 0' "$REALM_ARCHIVE"
SING_SHA=$(sha256_of "$SING_ARCHIVE")
REALM_SHA=$(sha256_of "$REALM_ARCHIVE")

# Case 1: Broken agent binary fails pre-flight with zero host modifications.
case1="$work_dir/case1"
setup_case "$case1" none
bad_agent="$work_dir/bad-agent"
cat >"$bad_agent" <<'EOF'
#!/bin/sh
exit 1
EOF
chmod 0644 "$bad_agent"
bad_agent_sha=$(sha256_of "$bad_agent")

if run_installer_in_ns "$case1" "$bad_agent" "$bad_agent_sha" >"$case1/out.log" 2>&1; then
  cat "$case1/out.log" >&2
  fail "case 1: broken agent binary should fail pre-flight"
fi
grep -q 'nothing was changed' "$case1/out.log" || {
  cat "$case1/out.log" >&2
  fail "case 1: expected pre-flight message"
}
[ "$("$case1/usr_local_lib/portolan/portolan-agent" version)" = "v0.0.0-old" ] || fail "case 1: agent binary was modified"
[ "$("$case1/usr_local_lib/portolan/sing-box" version)" = "sing-box version 1.0.0-old" ] || fail "case 1: sing-box binary was modified"
grep -qxF '# old agent unit' "$case1/etc/systemd/system/portolan-agent.service" || fail "case 1: agent unit was modified"
grep -q 'OLD_AGENT_TOKEN_00000000000000000000' "$case1/etc/portolan/agent.json" || fail "case 1: agent.json was modified"
[ ! -s "$case1/systemctl.log" ] || fail "case 1: systemctl was invoked during pre-flight failure: $(cat "$case1/systemctl.log")"

# Case 2: Upgraded sing-box does not stay active after restart -> automatic
# rollback restores old binaries/units/agent.json and never calls enroll.
case2="$work_dir/case2"
setup_case "$case2" sing-unhealthy
good_agent_case2="$work_dir/good-agent-case2"
cat >"$good_agent_case2" <<EOF
#!/bin/sh
case "\${1:-}" in
  version) printf 'v0.1.0-new\n'; exit 0 ;;
  enroll)
    : >"$case2/enroll-called"
    printf '{"panel_url":"https://panel.example.com","server_id":"srv_1","agent_token":"NEW_TOKEN_SHOULD_NOT_HAPPEN"}\n' >/etc/portolan/agent.json
    exit 0
    ;;
esac
exit 0
EOF
chmod 0644 "$good_agent_case2"
good_agent_case2_sha=$(sha256_of "$good_agent_case2")

if run_installer_in_ns "$case2" "$good_agent_case2" "$good_agent_case2_sha" >"$case2/out.log" 2>&1; then
  cat "$case2/out.log" >&2
  fail "case 2: unhealthy sing-box upgrade should fail and roll back"
fi
[ ! -e "$case2/enroll-called" ] || fail "case 2: enroll was called despite failed core liveness check"
[ "$("$case2/usr_local_lib/portolan/portolan-agent" version)" = "v0.0.0-old" ] || fail "case 2: old agent binary was not restored"
[ "$("$case2/usr_local_lib/portolan/sing-box" version)" = "sing-box version 1.0.0-old" ] || fail "case 2: old sing-box binary was not restored"
[ "$("$case2/usr_local_lib/portolan/realm" -v)" = "Realm 2.0.0-old" ] || fail "case 2: old realm binary was not restored"
grep -qxF '# old agent unit' "$case2/etc/systemd/system/portolan-agent.service" || fail "case 2: old agent unit was not restored"
grep -qxF '# old sing-box unit' "$case2/etc/systemd/system/portolan-sing-box.service" || fail "case 2: old sing-box unit was not restored"
grep -qxF '# independent service' "$case2/etc/systemd/system/custom-sing-box.service" || fail "case 2: independent service was modified"
grep -q 'OLD_AGENT_TOKEN_00000000000000000000' "$case2/etc/portolan/agent.json" || fail "case 2: old agent.json was not preserved"
[ "$(cat "$case2/state/portolan-sing-box.service")" = "active" ] || fail "case 2: sing-box was not restarted on rollback"
[ "$(cat "$case2/state/portolan-agent.service")" = "active" ] || fail "case 2: agent was not restarted on rollback"
if grep -q 'custom-sing-box\.service' "$case2/systemctl.log"; then
  fail "case 2: independent service was touched by systemctl"
fi

# Case 3: enroll fails -> automatic rollback restores old binaries, units,
# agent.json, restarted cores, and portolan-agent.service.
case3="$work_dir/case3"
setup_case "$case3" none
failing_enroll_agent="$work_dir/failing-enroll-agent"
cat >"$failing_enroll_agent" <<'EOF'
#!/bin/sh
case "${1:-}" in
  version) printf 'v0.1.0-new\n'; exit 0 ;;
  enroll)
    printf 'PARTIAL_BROKEN_CONFIG\n' >/etc/portolan/agent.json
    printf 'simulated enroll failure\n' >&2
    exit 1
    ;;
esac
exit 0
EOF
chmod 0644 "$failing_enroll_agent"
failing_enroll_sha=$(sha256_of "$failing_enroll_agent")

if run_installer_in_ns "$case3" "$failing_enroll_agent" "$failing_enroll_sha" >"$case3/out.log" 2>&1; then
  cat "$case3/out.log" >&2
  fail "case 3: enroll failure should fail and roll back"
fi
[ "$("$case3/usr_local_lib/portolan/portolan-agent" version)" = "v0.0.0-old" ] || fail "case 3: old agent binary was not restored"
[ "$("$case3/usr_local_lib/portolan/sing-box" version)" = "sing-box version 1.0.0-old" ] || fail "case 3: old sing-box binary was not restored"
[ "$("$case3/usr_local_lib/portolan/realm" -v)" = "Realm 2.0.0-old" ] || fail "case 3: old realm binary was not restored"
grep -qxF '# old agent unit' "$case3/etc/systemd/system/portolan-agent.service" || fail "case 3: old agent unit was not restored"
grep -q 'OLD_AGENT_TOKEN_00000000000000000000' "$case3/etc/portolan/agent.json" || fail "case 3: old agent.json was not restored"
[ "$(stat -c '%a' "$case3/etc/portolan/agent.json")" = "600" ] || fail "case 3: restored agent.json mode is not 600"
[ "$(cat "$case3/state/portolan-sing-box.service")" = "active" ] || fail "case 3: sing-box is not active after rollback"
[ "$(cat "$case3/state/portolan-realm@fwd1.service")" = "active" ] || fail "case 3: realm instance is not active after rollback"
[ "$(cat "$case3/state/portolan-agent.service")" = "active" ] || fail "case 3: agent is not active after rollback"

# Case 4: enroll succeeds, then final restart of portolan-agent.service fails ->
# keep the newly enrolled agent.json instead of overwriting with the revoked token.
case4="$work_dir/case4"
setup_case "$case4" agent-restart-fail
good_enroll_agent="$work_dir/good-enroll-agent"
cat >"$good_enroll_agent" <<'EOF'
#!/bin/sh
case "${1:-}" in
  version) printf 'v0.1.0-new\n'; exit 0 ;;
  enroll)
    printf '{"panel_url":"https://panel.example.com","server_id":"srv_1","agent_token":"NEW_ENROLLED_TOKEN_11111111111111111"}\n' >/etc/portolan/agent.json
    exit 0
    ;;
esac
exit 0
EOF
chmod 0644 "$good_enroll_agent"
good_enroll_sha=$(sha256_of "$good_enroll_agent")

if run_installer_in_ns "$case4" "$good_enroll_agent" "$good_enroll_sha" >"$case4/out.log" 2>&1; then
  cat "$case4/out.log" >&2
  fail "case 4: failed agent restart should return non-zero"
fi
grep -q 'new /etc/portolan/agent.json was kept' "$case4/out.log" || {
  cat "$case4/out.log" >&2
  fail "case 4: missing diagnostic about preserved agent.json"
}
grep -q 'NEW_ENROLLED_TOKEN_11111111111111111' "$case4/etc/portolan/agent.json" || fail "case 4: newly enrolled agent.json was overwritten"
[ "$(stat -c '%a' "$case4/etc/portolan/agent.json")" = "600" ] || fail "case 4: agent.json mode is not 600"

printf 'PASS: all install-agent transaction and rollback checks succeeded\n'
