import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";

const execFileAsync = promisify(execFile);

function extractEmbeddedUnit(installer, unitName) {
  const escaped = unitName.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const match = installer.match(
    new RegExp(`cat >"\\$tmp_dir/units/${escaped}" <<'EOF'\\n([\\s\\S]*?)\\nEOF`),
  );
  assert.ok(match, `installer must embed ${unitName} into $tmp_dir/units/`);
  return match[1];
}

function normalizeUnit(content) {
  return content
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line !== "" && !line.startsWith("Documentation="))
    .join("\n");
}

test("reinstall restarts an already running Agent", async () => {
  const installer = await readFile(new URL("../scripts/install-agent.sh", import.meta.url), "utf8");

  assert.match(installer, /systemctl enable portolan-agent\.service/);
  assert.match(installer, /systemctl restart portolan-agent\.service/);
  assert.doesNotMatch(installer, /systemctl enable --now portolan-agent\.service/);
});

test("installer takes panel-selected cores and upgrades running cores safely with rollback", async () => {
  const [installer, bootstrap, unit] = await Promise.all([
    readFile(new URL("../scripts/install-agent.sh", import.meta.url), "utf8"),
    readFile(new URL("../internal/api/downloads.go", import.meta.url), "utf8"),
    readFile(new URL("../ops/systemd/portolan-agent.service", import.meta.url), "utf8"),
  ]);

  assert.doesNotMatch(installer, /VERSION=|channel|mirror|github\.com/);
  assert.doesNotMatch(installer, /portolan-agent["']?\s+check\b/);
  for (const flag of ["--sing-box-url", "--sing-box-sha256", "--realm-url", "--realm-sha256"]) {
    assert.ok(installer.includes(`${flag})`), `installer must accept ${flag}`);
    assert.ok(bootstrap.includes(flag), `bootstrap must pass ${flag}`);
  }
  assert.match(installer, /verify "\$sing_archive"/);
  assert.match(installer, /verify "\$realm_archive"/);
  // The Agent replaces core binaries in place when the panel requests an update.
  assert.match(installer, /^ReadWritePaths=\/etc\/portolan \/usr\/local\/lib\/portolan$/m);
  assert.match(unit, /^ReadWritePaths=\/etc\/portolan \/usr\/local\/lib\/portolan$/m);

  const firstInstall = installer.indexOf('install -o root -g root -m 0755 "$agent_binary"');
  const agentStop = installer.indexOf("systemctl stop portolan-agent.service");
  const check = installer.indexOf('"$sing_binary" check -c "$active/00-base.json"');
  const coreHash = installer.indexOf("if same_file \"$sing_binary\" /usr/local/lib/portolan/sing-box");
  const coreSnapshot = installer.indexOf("systemctl is-active --quiet portolan-sing-box.service");
  const backupCopy = installer.indexOf('cp -p "/usr/local/lib/portolan/$bin" "$backup_dir/bin/$bin"');
  assert.ok(agentStop > 0, "existing Agent must be stopped before snapshotting state");
  assert.ok(check > agentStop, "the active config check must run after stopping the Agent");
  assert.ok(coreHash > agentStop, "core binary hashing must run after stopping the Agent");
  assert.ok(coreSnapshot > agentStop, "core unit snapshotting must run after stopping the Agent");
  assert.ok(backupCopy > agentStop, "file backups must run after stopping the Agent");
  assert.ok(check < firstInstall, "the check must precede binary replacement");
  for (const run of ['"$agent_binary" version >/dev/null', '"$sing_binary" version >/dev/null', '"$realm_binary" -v >/dev/null']) {
    const index = installer.indexOf(run);
    assert.ok(index > 0 && index < agentStop, `${run} must run before any systemctl call`);
  }

  // Main upgrade flow: daemon-reload -> restart/verify changed active cores -> enroll -> restart/verify agent -> disarm rollback.
  const mainBody = installer.slice(installer.indexOf("rollback_armed=true"));
  const daemonReload = mainBody.indexOf("systemctl daemon-reload");
  const coreRestart = mainBody.indexOf("systemctl restart portolan-sing-box.service");
  const coreVerify = mainBody.indexOf('systemctl is-active --quiet "$unit"');
  const enroll = mainBody.indexOf("/usr/local/lib/portolan/portolan-agent enroll");
  const agentRestart = mainBody.indexOf("systemctl restart portolan-agent.service");
  const agentVerify = mainBody.indexOf("systemctl is-active --quiet portolan-agent.service", agentRestart);
  const disarmRollback = mainBody.indexOf("rollback_armed=false", agentRestart);

  assert.ok(daemonReload > 0, "daemon-reload must run after installing units");
  assert.ok(coreRestart > daemonReload, "core restart must follow daemon-reload");
  assert.ok(coreVerify > coreRestart, "restarted cores must be verified active");
  assert.ok(enroll > coreVerify, "enrollment must run only after upgraded cores stay active");
  assert.ok(agentRestart > enroll, "Agent service restarts after enrollment");
  assert.ok(agentVerify > agentRestart, "Agent service must be verified active after restart");
  assert.ok(disarmRollback > agentVerify, "rollback must stay armed until Agent liveness succeeds");

  assert.match(installer, /install -o root -g root -m 0644 "\$tmp_dir\/units\/\$unit_name" "\/etc\/systemd\/system\/\$unit_name"/);
  assert.match(installer, /if \[ "\$sing_changed" = true \] && \[ "\$sing_was_active" = true \]; then/);
  assert.match(installer, /while IFS= read -r unit; do[\s\S]*?done <"\$active_realm_units"/);
  assert.match(installer, /if \[ "\$rollback_armed" = true \]; then\n\s+rollback_armed=false\n\s+rollback_install \|\| true/);
  assert.match(installer, /if \[ "\$enrolled" = true \]; then/);
});

test("Agent service permits public interface address discovery", async () => {
  const [installer, unit] = await Promise.all([
    readFile(new URL("../scripts/install-agent.sh", import.meta.url), "utf8"),
    readFile(new URL("../ops/systemd/portolan-agent.service", import.meta.url), "utf8"),
  ]);
  const generatedUnit = extractEmbeddedUnit(installer, "portolan-agent.service");

  assert.match(generatedUnit, /^RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK$/m);
  assert.match(unit, /^RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK$/m);
});

test("sing-box service permits route update subscriptions", async () => {
  const [installer, unit] = await Promise.all([
    readFile(new URL("../scripts/install-agent.sh", import.meta.url), "utf8"),
    readFile(new URL("../ops/systemd/portolan-sing-box.service", import.meta.url), "utf8"),
  ]);
  const generatedUnit = extractEmbeddedUnit(installer, "portolan-sing-box.service");

  assert.match(generatedUnit, /^RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK$/m);
  assert.match(unit, /^RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK$/m);
});

test("installer adds the nft command for port traffic without enabling the nftables service", async () => {
  const installer = await readFile(new URL("../scripts/install-agent.sh", import.meta.url), "utf8");
  const block = installer.match(/\nif ! has_nft; then\n([\s\S]*?)\nfi\n/);

  assert.ok(block, "installer should install nftables when nft is missing");
  for (const manager of ["apt-get", "dnf", "yum", "apk", "zypper", "pacman"]) {
    assert.match(block[1], new RegExp(`${manager} [^\\n]*nftables`), `${manager} should install nftables`);
  }
  // A failed package installation leaves whole-server traffic working.
  assert.doesNotMatch(block[1], /\bdie\b/);
  assert.doesNotMatch(installer, /systemctl [^\n]*nftables/);
  const mainStart = installer.indexOf("rollback_armed=true");
  const agentRestart = installer.indexOf("systemctl restart portolan-agent.service", mainStart);
  assert.ok(agentRestart > mainStart && block.index < agentRestart, "nft must be in place before the Agent starts");
});

test("installer creates /etc/portolan and runtime directories without group-write access", async () => {
  const installer = await readFile(new URL("../scripts/install-agent.sh", import.meta.url), "utf8");

  assert.match(installer, /^install -d -o root -g portolan -m 0750 \/etc\/portolan$/m);
  assert.match(installer, /^install -d -o root -g portolan -m 2750 \/etc\/portolan\/runtime$/m);
  assert.doesNotMatch(installer, /install -d[^\n]*-m [0-7]?[0-7][2367][0-7]\b[^\n]*\/etc\/portolan/);
});

test("systemd units and installer keep all service directives in sync", async () => {
  const [installer, agentUnit, singBoxUnit, realmUnit] = await Promise.all([
    readFile(new URL("../scripts/install-agent.sh", import.meta.url), "utf8"),
    readFile(new URL("../ops/systemd/portolan-agent.service", import.meta.url), "utf8"),
    readFile(new URL("../ops/systemd/portolan-sing-box.service", import.meta.url), "utf8"),
    readFile(new URL("../ops/systemd/portolan-realm@.service", import.meta.url), "utf8"),
  ]);

  const embeddedAgent = extractEmbeddedUnit(installer, "portolan-agent.service");
  const embeddedSingBox = extractEmbeddedUnit(installer, "portolan-sing-box.service");
  const embeddedRealm = extractEmbeddedUnit(installer, "portolan-realm@.service");

  assert.equal(normalizeUnit(embeddedAgent), normalizeUnit(agentUnit), "portolan-agent.service drifted from ops/systemd/");
  assert.equal(normalizeUnit(embeddedSingBox), normalizeUnit(singBoxUnit), "portolan-sing-box.service drifted from ops/systemd/");
  assert.equal(normalizeUnit(embeddedRealm), normalizeUnit(realmUnit), "portolan-realm@.service drifted from ops/systemd/");

  assert.match(agentUnit, /^TimeoutStopSec=6min$/m);
  assert.match(embeddedAgent, /^TimeoutStopSec=6min$/m);
  for (const [label, content] of [
    ["ops sing-box", singBoxUnit],
    ["embedded sing-box", embeddedSingBox],
    ["ops realm", realmUnit],
    ["embedded realm", embeddedRealm],
  ]) {
    assert.match(content, /^StartLimitIntervalSec=120$/m, `${label} must set StartLimitIntervalSec=120`);
    assert.match(content, /^StartLimitBurst=10$/m, `${label} must set StartLimitBurst=10`);
  }
});

test("agent installer rolls back failed upgrades in an isolated namespace", async (t) => {
  if (process.platform !== "linux") {
    t.skip("requires Linux user and mount namespaces");
    return;
  }
  const scriptPath = fileURLToPath(new URL("./install-agent-rollback.sh", import.meta.url));
  try {
    const { stdout } = await execFileAsync("sh", [scriptPath]);
    assert.match(stdout, /PASS:/);
  } catch (err) {
    if (err && typeof err === "object" && "code" in err && err.code === 77) {
      t.skip("unshare is unavailable in this environment");
      return;
    }
    throw err;
  }
});
