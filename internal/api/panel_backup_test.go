package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestPanelBackupAuthHeadersIntegrityAndAuditLog(t *testing.T) {
	t.Parallel()
	var logBuf bytes.Buffer
	server := newTestServer(t)
	server.logger = slog.New(slog.NewTextHandler(&logBuf, nil))
	cookie, csrf := adminSession(t, server)

	// 1. Unauthenticated request returns 401 Unauthorized.
	unauth := httptest.NewRequest(http.MethodPost, "/api/v1/panel/backup", nil)
	unauthRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthRec, unauth)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("backup without session returned %d, want 401", unauthRec.Code)
	}

	// 2. Authenticated request without CSRF token returns 403 Forbidden.
	noCSRF := authenticatedRequest(http.MethodPost, "/api/v1/panel/backup", nil, cookie, "")
	noCSRFRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(noCSRFRec, noCSRF)
	if noCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("backup without CSRF returned %d, want 403", noCSRFRec.Code)
	}

	// Create a server and node so we verify WAL data and encrypted secrets in the backup.
	createSrv := authenticatedRequest(http.MethodPost, "/api/v1/servers", []byte(`{"name":"Backup Edge","address":"203.0.113.55"}`), cookie, csrf)
	createSrvRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(createSrvRec, createSrv)
	if createSrvRec.Code != http.StatusCreated {
		t.Fatalf("create server returned %d: %s", createSrvRec.Code, createSrvRec.Body.String())
	}
	var createdSrv struct {
		Server struct {
			ID string `json:"id"`
		} `json:"server"`
	}
	if err := json.Unmarshal(createSrvRec.Body.Bytes(), &createdSrv); err != nil {
		t.Fatal(err)
	}

	nodeBody, _ := json.Marshal(map[string]any{
		"server_id": createdSrv.Server.ID, "name": "Backup SS", "protocol": "shadowsocks", "listen_port": 24500,
		"shadowsocks": map[string]any{"method": "2022-blake3-aes-256-gcm", "allow_insecure": false},
	})
	createNode := authenticatedRequest(http.MethodPost, "/api/v1/nodes", nodeBody, cookie, csrf)
	createNodeRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(createNodeRec, createNode)
	if createNodeRec.Code != http.StatusCreated {
		t.Fatalf("create node returned %d: %s", createNodeRec.Code, createNodeRec.Body.String())
	}

	// 3. Valid backup export request succeeds with expected headers and SQLite payload.
	backupReq := authenticatedRequest(http.MethodPost, "/api/v1/panel/backup", nil, cookie, csrf)
	backupReq.RemoteAddr = "198.51.100.42:54321"
	backupRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(backupRec, backupReq)
	if backupRec.Code != http.StatusOK {
		t.Fatalf("backup returned %d: %s", backupRec.Code, backupRec.Body.String())
	}

	if got := backupRec.Header().Get("Content-Type"); got != "application/vnd.sqlite3" {
		t.Fatalf("Content-Type = %q, want application/vnd.sqlite3", got)
	}
	if got := backupRec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", got)
	}
	disposition := backupRec.Header().Get("Content-Disposition")
	if !regexp.MustCompile(`^attachment; filename="portolan-backup-\d{8}-\d{6}Z\.db"$`).MatchString(disposition) {
		t.Fatalf("Content-Disposition = %q, did not match expected attachment format", disposition)
	}

	// Verify downloaded bytes form a valid SQLite database passing PRAGMA integrity_check.
	downloadedPath := filepath.Join(t.TempDir(), "downloaded.db")
	if err := os.WriteFile(downloadedPath, backupRec.Body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", downloadedPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var integrity string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q, err=%v", integrity, err)
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM nodes WHERE server_id = ?", createdSrv.Server.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("snapshot node count = %d, err=%v", count, err)
	}

	// Verify audit log entry includes the client IP.
	logs := logBuf.String()
	if !strings.Contains(logs, "panel backup exported") || !strings.Contains(logs, "198.51.100.42") {
		t.Fatalf("audit log missing backup event or client IP: %s", logs)
	}
}

func TestPanelBackupRejectsConcurrentExportWithConflict(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	cookie, csrf := adminSession(t, server)

	// Simulate an in-flight backup by holding backupMu.
	server.backupMu.Lock()
	defer server.backupMu.Unlock()

	req := authenticatedRequest(http.MethodPost, "/api/v1/panel/backup", nil, cookie, csrf)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("concurrent backup returned %d, want 409: %s", rec.Code, rec.Body.String())
	}
}
