import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

test("reinstall restarts an already running Agent", async () => {
  const installer = await readFile(new URL("../scripts/install-agent.sh", import.meta.url), "utf8");

  assert.match(installer, /systemctl enable portolan-agent\.service/);
  assert.match(installer, /systemctl restart portolan-agent\.service/);
  assert.doesNotMatch(installer, /systemctl enable --now portolan-agent\.service/);
});

test("installer takes panel-selected cores and canonical systemd units safely", async () => {
  const [installer, bootstrap] = await Promise.all([
    readFile(new URL("../scripts/install-agent.sh", import.meta.url), "utf8"),
    readFile(new URL("../internal/api/downloads.go", import.meta.url), "utf8"),
  ]);

  assert.doesNotMatch(installer, /VERSION=|channel|mirror|github\.com/);
  assert.doesNotMatch(installer, /cat >\/etc\/systemd\/system\/portolan-[^\n]*\.service/);
  for (const flag of [
    "--sing-box-url",
    "--sing-box-sha256",
    "--realm-url",
    "--realm-sha256",
    "--agent-unit-url",
    "--agent-unit-sha256",
    "--sing-box-unit-url",
    "--sing-box-unit-sha256",
    "--realm-unit-url",
    "--realm-unit-sha256",
  ]) {
    assert.ok(installer.includes(`${flag})`), `installer must accept ${flag}`);
    assert.ok(bootstrap.includes(flag), `bootstrap must pass ${flag}`);
  }
  assert.ok(installer.includes("--units-dir)"), "installer must accept --units-dir");
  assert.match(installer, /\.\.\/ops\/systemd/);

  assert.match(installer, /verify "\$sing_archive"/);
  assert.match(installer, /verify "\$realm_archive"/);
  assert.match(installer, /verify "\$agent_unit"/);
  assert.match(installer, /verify "\$sing_box_unit"/);
  assert.match(installer, /verify "\$realm_unit"/);

  const firstInstall = installer.indexOf('install -o root -g root -m 0755 "$agent_binary"');
  assert.ok(firstInstall > 0, "installer must install the Agent binary");
  for (const verifyCall of ['verify "$agent_unit"', 'verify "$sing_box_unit"', 'verify "$realm_unit"']) {
    const index = installer.indexOf(verifyCall);
    assert.ok(index > 0 && index < firstInstall, `${verifyCall} must run before modifying the host`);
  }
  for (const unitInstall of [
    'install -o root -g root -m 0644 "$agent_unit" /etc/systemd/system/portolan-agent.service',
    'install -o root -g root -m 0644 "$sing_box_unit" /etc/systemd/system/portolan-sing-box.service',
    'install -o root -g root -m 0644 "$realm_unit" /etc/systemd/system/portolan-realm@.service',
  ]) {
    assert.ok(installer.includes(unitInstall), `installer must install ${unitInstall}`);
  }

  const check = installer.indexOf('"$sing_binary" check -c "$active/00-base.json"');
  assert.ok(check > 0, "the new core must check the active release");
  assert.ok(check < firstInstall, "the check must precede binary replacement");
  for (const run of ['"$sing_binary" version >/dev/null', '"$realm_binary" -v >/dev/null']) {
    const index = installer.indexOf(run);
    assert.ok(index > 0 && index < firstInstall, `${run} must run before anything is replaced`);
  }
  const coreRestart = installer.indexOf("systemctl restart portolan-sing-box.service");
  assert.ok(coreRestart > installer.indexOf("portolan-agent enroll"), "running cores restart only after enrollment revoked the previous Agent");
  assert.ok(coreRestart < installer.indexOf("systemctl restart portolan-agent.service"), "cores restart before the new Agent starts");
  assert.match(installer, /if \[ "\$sing_changed" = true \] && systemctl is-active --quiet portolan-sing-box\.service; then/);
  assert.match(installer, /'portolan-realm@\*' \|\n\s+while read -r unit _; do systemctl restart "\$unit"; done/);
});

test("canonical node systemd units in ops/systemd enforce hardening directives", async () => {
  const [agentUnit, singBoxUnit, realmUnit] = await Promise.all([
    readFile(new URL("../ops/systemd/portolan-agent.service", import.meta.url), "utf8"),
    readFile(new URL("../ops/systemd/portolan-sing-box.service", import.meta.url), "utf8"),
    readFile(new URL("../ops/systemd/portolan-realm@.service", import.meta.url), "utf8"),
  ]);

  for (const [name, unit] of [
    ["portolan-agent.service", agentUnit],
    ["portolan-sing-box.service", singBoxUnit],
    ["portolan-realm@.service", realmUnit],
  ]) {
    for (const directive of [
      "UMask=0027",
      "NoNewPrivileges=yes",
      "PrivateTmp=yes",
      "ProtectHome=yes",
      "ProtectSystem=strict",
      "ProtectKernelTunables=yes",
      "ProtectKernelModules=yes",
      "ProtectControlGroups=yes",
      "LockPersonality=yes",
    ]) {
      assert.match(unit, new RegExp(`^${directive}$`, "m"), `${name} must set ${directive}`);
    }
  }

  // The Agent replaces core binaries in place and discovers public interface addresses.
  assert.match(agentUnit, /^User=root$/m);
  assert.match(agentUnit, /^Group=root$/m);
  assert.match(agentUnit, /^ReadWritePaths=\/etc\/portolan \/usr\/local\/lib\/portolan$/m);
  assert.match(agentUnit, /^RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK$/m);

  // sing-box runs unprivileged with bind capability and route update subscriptions.
  assert.match(singBoxUnit, /^User=portolan$/m);
  assert.match(singBoxUnit, /^Group=portolan$/m);
  assert.match(singBoxUnit, /^CapabilityBoundingSet=CAP_NET_BIND_SERVICE$/m);
  assert.match(singBoxUnit, /^AmbientCapabilities=CAP_NET_BIND_SERVICE$/m);
  assert.match(singBoxUnit, /^RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK$/m);

  // Realm instances run unprivileged with bind capability and no netlink access.
  assert.match(realmUnit, /^User=portolan$/m);
  assert.match(realmUnit, /^Group=portolan$/m);
  assert.match(realmUnit, /^CapabilityBoundingSet=CAP_NET_BIND_SERVICE$/m);
  assert.match(realmUnit, /^AmbientCapabilities=CAP_NET_BIND_SERVICE$/m);
  assert.match(realmUnit, /^RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6$/m);
});

test("release, panel installer, and container packaging include all three node systemd units", async () => {
  const [buildRelease, installPanel, dockerfile, dockerignore] = await Promise.all([
    readFile(new URL("../scripts/build-release.sh", import.meta.url), "utf8"),
    readFile(new URL("../scripts/install-panel.sh", import.meta.url), "utf8"),
    readFile(new URL("../Dockerfile", import.meta.url), "utf8"),
    readFile(new URL("../.dockerignore", import.meta.url), "utf8"),
  ]);

  for (const unitName of [
    "portolan-agent.service",
    "portolan-sing-box.service",
    "portolan-realm@.service",
  ]) {
    assert.ok(buildRelease.includes(`ops/systemd/${unitName}`), `build-release.sh must package ops/systemd/${unitName}`);
    assert.ok(installPanel.includes(`downloads/${unitName}`), `install-panel.sh must verify downloads/${unitName}`);
    assert.ok(installPanel.includes(unitName), `install-panel.sh must install ${unitName}`);
    assert.ok(dockerfile.includes(`ops/systemd/${unitName}`), `Dockerfile must copy ops/systemd/${unitName}`);
  }
  assert.match(dockerignore, /^!ops\/systemd\/portolan-\*\.service$/m);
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
  assert.ok(block.index < installer.indexOf("systemctl restart portolan-agent.service"), "nft must be in place before the Agent starts");
});
