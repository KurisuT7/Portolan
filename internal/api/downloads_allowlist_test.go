package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KurisuT7/Portolan/internal/cores"
	"github.com/KurisuT7/Portolan/internal/model"
)

// Not parallel: the test changes the process working directory.
func TestAgentDownloadRejectsWorkingDirectoryWhenUnconfigured(t *testing.T) {
	server := newTestServer(t)
	server.downloadsDir = ""
	_, token, err := server.store.CreateServer(context.Background(), model.Server{Name: "Unconfigured downloads"})
	if err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	for name, content := range map[string]string{
		"canary-cwd-file.txt":        "PORTOLAN_CWD_CANARY_MARKER",
		"portolan.db":                "SQLITE_CANARY",
		"install-agent.sh":           "#!/bin/sh\necho cwd-installer\n",
		"portolan-agent-linux-amd64": "cwd-agent-binary",
	} {
		if err := os.WriteFile(filepath.Join(workDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(workDir)

	handler := server.Handler()
	for _, name := range []string{
		"canary-cwd-file.txt",
		"portolan.db",
		"install-agent.sh",
		"portolan-agent-linux-amd64",
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/agent/downloads/"+token+"/"+name, nil))
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s with empty downloadsDir returned %d: %s", name, recorder.Code, recorder.Body.String())
		}
		if strings.Contains(recorder.Body.String(), "CANARY") || strings.Contains(recorder.Body.String(), "cwd-") {
			t.Fatalf("%s leaked working-directory content: %s", name, recorder.Body.String())
		}
	}

	unauth := httptest.NewRecorder()
	handler.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/api/v1/agent/downloads/invalid-token/install-agent.sh", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("invalid token returned %d: %s", unauth.Code, unauth.Body.String())
	}
}

func TestAgentDownloadEnforcesFilenameAllowlist(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	downloads := t.TempDir()
	server.downloadsDir = downloads

	expected := map[string]string{
		"install-agent.sh": "#!/bin/sh\necho install\n",
	}
	for _, arch := range cores.Arches {
		expected["portolan-agent-linux-"+arch] = "agent-binary-" + arch
	}
	for name, content := range expected {
		if err := os.WriteFile(filepath.Join(downloads, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"extra.txt":                 "SECRET_EXTRA_FILE",
		"portolan.db":               "SECRET_DB_FILE",
		"portolan-agent-linux-mips": "UNSUPPORTED_ARCH_BINARY",
	} {
		if err := os.WriteFile(filepath.Join(downloads, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	_, token, err := server.store.CreateServer(context.Background(), model.Server{Name: "Configured downloads"})
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()

	for name, want := range expected {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/agent/downloads/"+token+"/"+name, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("allowlisted %s returned %d: %s", name, recorder.Code, recorder.Body.String())
		}
		if recorder.Body.String() != want {
			t.Fatalf("allowlisted %s body = %q, want %q", name, recorder.Body.String(), want)
		}
		if got := recorder.Header().Get("Content-Disposition"); got != `attachment; filename="`+name+`"` {
			t.Fatalf("allowlisted %s Content-Disposition = %q", name, got)
		}
	}

	for _, disallowed := range []string{
		"extra.txt",
		"portolan.db",
		"portolan-agent-linux-mips",
		"install-agent.sh.bak",
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/agent/downloads/"+token+"/"+disallowed, nil))
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("disallowed %s returned %d: %s", disallowed, recorder.Code, recorder.Body.String())
		}
		if strings.Contains(recorder.Body.String(), "SECRET") || strings.Contains(recorder.Body.String(), "UNSUPPORTED") {
			t.Fatalf("disallowed %s leaked file content: %s", disallowed, recorder.Body.String())
		}
	}

	if err := os.Remove(filepath.Join(downloads, "install-agent.sh")); err != nil {
		t.Fatal(err)
	}
	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, httptest.NewRequest(http.MethodGet, "/api/v1/agent/downloads/"+token+"/install-agent.sh", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing allowlisted file returned %d: %s", missing.Code, missing.Body.String())
	}
}
