package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func TestSnapshotProducesConsistentEncryptedSingleFileDatabase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(dir, "portolan.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Edge Backup", Address: "203.0.113.20"})
	if err != nil {
		t.Fatal(err)
	}
	const plainPassword = "super-secret-ss-password-never-plaintext"
	_, err = database.CreateNode(ctx, model.Node{
		ServerID: server.ID, Name: "SS Backup", Protocol: model.ProtocolShadowsocks, ListenPort: 24443, Enabled: true,
		SS: &model.SSSpec{Method: "2022-blake3-aes-128-gcm", Password: plainPassword},
	}, "2022-blake3-aes-128-gcm")
	if err != nil {
		t.Fatal(err)
	}

	snapshotPath, cleanup, err := database.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot() failed: %v", err)
	}

	// Verify 0600 file permissions inside a 0700 private temporary directory.
	fileInfo, err := os.Stat(snapshotPath)
	if err != nil {
		cleanup()
		t.Fatalf("stat snapshot: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		cleanup()
		t.Fatalf("snapshot permissions = %04o, want 0600", perm)
	}
	snapshotDir := filepath.Dir(snapshotPath)
	dirInfo, err := os.Stat(snapshotDir)
	if err != nil {
		cleanup()
		t.Fatalf("stat snapshot dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		cleanup()
		t.Fatalf("snapshot dir permissions = %04o, want 0700", perm)
	}

	// Verify no companion -wal or -shm files exist for the snapshot.
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(snapshotPath + suffix); !os.IsNotExist(err) {
			cleanup()
			t.Fatalf("unexpected companion file %s exists", snapshotPath+suffix)
		}
	}

	// Verify plaintext node secret does not appear anywhere in the raw snapshot bytes.
	raw, err := os.ReadFile(snapshotPath)
	if err != nil {
		cleanup()
		t.Fatalf("read snapshot: %v", err)
	}
	if bytes.Contains(raw, []byte(plainPassword)) {
		cleanup()
		t.Fatal("snapshot contains plaintext node secret")
	}

	// Copy snapshot out before calling cleanup so we can verify cleanup removes the temp dir.
	copied := filepath.Join(t.TempDir(), "verified.db")
	if err := os.WriteFile(copied, raw, 0o600); err != nil {
		cleanup()
		t.Fatal(err)
	}

	cleanup()
	// Cleanup must be idempotent and leave zero temp directories behind.
	cleanup()
	if _, err := os.Stat(snapshotDir); !os.IsNotExist(err) {
		t.Fatalf("snapshot temp directory %s was not removed", snapshotDir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".portolan-backup-") {
			t.Fatalf("leftover backup temp entry: %s", entry.Name())
		}
	}

	// Open the standalone snapshot file and verify PRAGMA integrity_check and WAL data.
	verifyDB, err := sql.Open("sqlite", copied+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer verifyDB.Close()

	var integrity string
	if err := verifyDB.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		t.Fatalf("PRAGMA integrity_check: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q, want ok", integrity)
	}

	var serverName, sealedSpec string
	if err := verifyDB.QueryRow("SELECT name FROM servers WHERE id = ?", server.ID).Scan(&serverName); err != nil {
		t.Fatalf("query servers in snapshot: %v", err)
	}
	if serverName != "Edge Backup" {
		t.Fatalf("snapshot server name = %q, want Edge Backup", serverName)
	}
	if err := verifyDB.QueryRow("SELECT sealed_spec FROM nodes WHERE server_id = ?", server.ID).Scan(&sealedSpec); err != nil {
		t.Fatalf("query nodes in snapshot: %v", err)
	}
	if sealedSpec == "" || strings.Contains(sealedSpec, plainPassword) {
		t.Fatalf("unexpected sealed_spec in snapshot: %q", sealedSpec)
	}
}

func TestSnapshotCleansUpOnCanceledContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(dir, "portolan.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, cleanup, err := database.Snapshot(ctx); err == nil {
		cleanup()
		t.Fatal("expected Snapshot with canceled context to fail")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".portolan-backup-") {
			t.Fatalf("leftover backup temp entry after canceled snapshot: %s", entry.Name())
		}
	}
}
