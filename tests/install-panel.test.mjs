import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";

const execFileAsync = promisify(execFile);

test("panel installer keeps upgrade backups in root-owned directory and rejects symlinks", async () => {
  const installer = await readFile(new URL("../scripts/install-panel.sh", import.meta.url), "utf8");

  assert.match(installer, /^backup_dir=\$status_dir\/backups$/m);
  assert.doesNotMatch(installer, /\$state_dir\/backups/);
  assert.match(installer, /install -d -o root -g root -m 0700 "\$backup_dir"/);
  assert.match(installer, /cp -P -p -- "\$src" "\$dst"/);
  assert.match(installer, /rm -f -- "\$state_dir\/portolan\.db" "\$state_dir\/portolan\.db-wal" "\$state_dir\/portolan\.db-shm"/);
});

test("panel updater path unit uses PathChanged and installer guards rollback, version checks, and health check", async () => {
  const [installer, pathUnit] = await Promise.all([
    readFile(new URL("../scripts/install-panel.sh", import.meta.url), "utf8"),
    readFile(new URL("../ops/systemd/portolan-panel-update.path", import.meta.url), "utf8"),
  ]);

  assert.match(pathUnit, /^PathChanged=\/var\/lib\/portolan-panel\/update-request$/m);
  assert.doesNotMatch(pathUnit, /^PathExists=/m);

  // --apply-request cleans up regular request files on exit and matches panelupdate.Newer.
  assert.match(installer, /trap remove_request_file EXIT HUP INT TERM/);
  assert.doesNotMatch(installer, /sort -V/);
  assert.match(installer, /if ! version_newer "\$target" "\$current"; then/);

  // Upgrade backs up and restores updater units and enters rollback on install/restart failure.
  assert.match(installer, /cp -p "\/etc\/systemd\/system\/\$file" "\$previous\/\$file\.installed"/);
  assert.match(installer, /mv "\$prefix\/\$file\.installed" "\/etc\/systemd\/system\/\$file"/);
  assert.match(installer, /if ! install_and_start; then\n\s+rollback_upgrade /);

  // Health check normalizes PORTOLAN_LISTEN, bypasses host proxy variables, and
  // runs after both forward upgrades and rollback restarts.
  assert.match(installer, /health_listen=\$\(normalize_health_listen "\$raw_listen"\)/);
  assert.match(installer, /wait_for_panel_health\(\) \{/);
  assert.match(installer, /curl --noproxy '\*' --fail --silent --max-time 2 "http:\/\/\$health_listen\/healthz"/);
  assert.match(installer, /if ! wait_for_panel_health; then\n\s+rollback_upgrade /);
  assert.match(installer, /if wait_for_panel_health; then/);
  assert.match(installer, /restarted portolan-panel\.service, but it did not become healthy/);

  // Backup failures clean up partial backup artifacts and restart a previously active panel.
  assert.match(installer, /if systemctl is-active --quiet portolan-panel\.service; then\n\s+panel_was_active=true/);
  assert.match(installer, /backup_in_progress=true/);
  assert.match(installer, /backup_in_progress=false/);
  assert.match(installer, /if \[ "\$backup_in_progress" = true \]; then\n\s+backup_in_progress=false/);
  assert.match(installer, /systemctl start portolan-panel\.service >\/dev\/null 2>&1 \|\| true/);
});

test("panel installer rejects symlinks during upgrade and rollback in an isolated namespace", async (t) => {
  if (process.platform !== "linux") {
    t.skip("requires Linux user and mount namespaces");
    return;
  }
  const scriptPath = fileURLToPath(new URL("./install-panel-symlink.sh", import.meta.url));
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
