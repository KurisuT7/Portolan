package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/cores/corestest"
	"github.com/KurisuT7/Portolan/internal/model"
)

func TestCoreUpdateJobInstallsVerifiedArchive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	script := func(label string) []byte { return []byte("#!/bin/sh\n# " + label + "\nexit 0\n") }
	archive := corestest.Archive(model.CoreSingBox, "9.9.9", script("new"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/cores/sing-box/9.9.9/"+runtime.GOARCH || r.Header.Get("Authorization") == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	bin := t.TempDir()
	singBox := filepath.Join(bin, "sing-box")
	if err := os.WriteFile(singBox, script("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32), RuntimeRoot: t.TempDir(),
		SingBoxBinary: singBox, RealmBinary: filepath.Join(bin, "realm"), AllowInsecureHTTP: true, SkipServiceActions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// An active release makes the update run the new sing-box against it.
	sync, _ := json.Marshal(agentproto.SyncPayload{Revision: 3, Nodes: []model.Node{{
		ID: "node", Name: "node", Protocol: model.ProtocolShadowsocks, ListenPort: 20443, Enabled: true,
		SS: &model.SSSpec{Method: "aes-256-gcm", Password: "example-password"}}}})
	if _, err := client.executeJob(context.Background(), agentproto.Job{Type: "sync", Payload: sync}); err != nil {
		t.Fatal(err)
	}

	update := func(digest string) (map[string]string, error) {
		payload, _ := json.Marshal(agentproto.CoreUpdatePayload{Version: "9.9.9", SHA256: map[string]string{runtime.GOARCH: digest}})
		result, err := client.executeJob(context.Background(), agentproto.Job{Type: "update-sing-box", Payload: payload})
		var decoded map[string]string
		if jsonErr := json.Unmarshal([]byte(result), &decoded); jsonErr != nil {
			t.Fatalf("result %q: %v", result, jsonErr)
		}
		return decoded, err
	}
	failed, err := update(strings.Repeat("0", 64))
	if err == nil || failed["message"] != "核心文件下载或校验失败，未替换。" {
		t.Fatalf("mismatched archive: %#v err=%v", failed, err)
	}
	if data, _ := os.ReadFile(singBox); !strings.Contains(string(data), "old") {
		t.Fatal("binary replaced by an unverified archive")
	}
	succeeded, err := update(corestest.SHA256(archive))
	if err != nil || succeeded["version"] != "9.9.9" || succeeded["message"] != "" {
		t.Fatalf("update: %#v err=%v", succeeded, err)
	}
	if data, _ := os.ReadFile(singBox); !strings.Contains(string(data), "new") {
		t.Fatalf("binary not replaced: %q", data)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(client.config.RuntimeRoot, ".core-*")); len(leftovers) != 0 {
		t.Fatalf("downloads left behind: %v", leftovers)
	}
}

func TestCoreDownloadDoesNotBlockStatusReportsAndUsesSeparateConnection(t *testing.T) {
	t.Parallel()
	downloadStarted := make(chan struct{})
	releaseDownload := make(chan struct{})
	var mu sync.Mutex
	var downloadAddr, statusAddr string
	var completed bool

	archive := corestest.Archive(model.CoreSingBox, "9.9.9", []byte("sing-box"))
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/cores/sing-box/9.9.9/" + runtime.GOARCH:
			mu.Lock()
			downloadAddr = r.RemoteAddr
			mu.Unlock()
			w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			close(downloadStarted)
			select {
			case <-releaseDownload:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write(archive)
		case "/api/v1/agent/status":
			mu.Lock()
			statusAddr = r.RemoteAddr
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/jobs/job_core/complete":
			mu.Lock()
			completed = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: t.TempDir(), SingBoxBinary: filepath.Join(t.TempDir(), "missing-sing-box"),
		RealmBinary: filepath.Join(t.TempDir(), "missing-realm"), SkipServiceActions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = server.Client().Transport.(*http.Transport).Clone()

	// Warm the API HTTP/2 connection before starting the download.
	if err := client.reportStatus(context.Background()); err != nil {
		t.Fatalf("initial status report: %v", err)
	}

	payload, _ := json.Marshal(agentproto.CoreUpdatePayload{
		Version: "9.9.9",
		SHA256:  map[string]string{runtime.GOARCH: strings.Repeat("0", 64)},
	})
	jobDone := make(chan error, 1)
	go func() {
		jobDone <- client.handleJob(context.Background(), agentproto.Job{
			ID: "job_core", Type: model.CoreSingBox.JobType(), Payload: payload,
		})
	}()

	select {
	case <-downloadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}

	statusDone := make(chan error, 1)
	go func() {
		statusDone <- client.reportStatus(context.Background())
	}()
	select {
	case err := <-statusDone:
		if err != nil {
			t.Fatalf("status report failed during download: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseDownload)
		t.Fatal("status report was blocked while core download was in flight")
	}

	close(releaseDownload)
	select {
	case err := <-jobDone:
		if err == nil {
			t.Fatal("expected digest mismatch error after releasing download")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("core update job did not finish")
	}

	mu.Lock()
	defer mu.Unlock()
	if !completed {
		t.Fatal("core update job did not report completion")
	}
	if downloadAddr == "" || statusAddr == "" || downloadAddr == statusAddr {
		t.Fatalf("download and status shared a TCP connection: download=%q status=%q", downloadAddr, statusAddr)
	}
}

func TestDownloadAbortsWhenTransferStalls(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1048576")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial-data"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	root := t.TempDir()
	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: root, AllowInsecureHTTP: true, SkipServiceActions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.downloads = downloadPolicy{
		timeout:        5 * time.Second,
		headerTimeout:  time.Second,
		idleTimeout:    80 * time.Millisecond,
		speedGrace:     5 * time.Second,
		minBytesPerSec: 16 << 10,
		checkInterval:  10 * time.Millisecond,
	}

	started := time.Now()
	_, err = client.downloadCore(context.Background(), model.CoreSingBox, agentproto.CoreUpdatePayload{
		Version: "1.14.7",
		SHA256:  map[string]string{runtime.GOARCH: strings.Repeat("a", 64)},
	})
	if err == nil || !strings.Contains(err.Error(), "download stalled") {
		t.Fatalf("downloadCore err = %v, want stall error", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("stalled download took %s to abort", elapsed)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(root, ".core-*")); len(leftovers) != 0 {
		t.Fatalf("stalled download left files behind: %v", leftovers)
	}
}

func TestDownloadAbortsSlowUnfinishableTransferButAllowsFinishableSlowTransfer(t *testing.T) {
	t.Parallel()
	t.Run("unfinishable slow stream aborts after grace", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(10<<20))
			w.WriteHeader(http.StatusOK)
			chunk := make([]byte, 64)
			ticker := time.NewTicker(15 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
					if _, err := w.Write(chunk); err != nil {
						return
					}
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
				}
			}
		}))
		defer server.Close()

		root := t.TempDir()
		client, err := New(Config{
			PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
			RuntimeRoot: root, AllowInsecureHTTP: true, SkipServiceActions: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		client.downloads = downloadPolicy{
			timeout:        2 * time.Second,
			headerTimeout:  time.Second,
			idleTimeout:    time.Second,
			speedGrace:     80 * time.Millisecond,
			minBytesPerSec: 1 << 20,
			checkInterval:  10 * time.Millisecond,
		}

		started := time.Now()
		_, err = client.downloadCore(context.Background(), model.CoreSingBox, agentproto.CoreUpdatePayload{
			Version: "1.14.7",
			SHA256:  map[string]string{runtime.GOARCH: strings.Repeat("a", 64)},
		})
		if err == nil || !strings.Contains(err.Error(), "download too slow") {
			t.Fatalf("downloadCore err = %v, want slow transfer error", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("slow download took %s to abort", elapsed)
		}
		if leftovers, _ := filepath.Glob(filepath.Join(root, ".core-*")); len(leftovers) != 0 {
			t.Fatalf("aborted slow download left files behind: %v", leftovers)
		}
	})

	t.Run("small slow transfer that finishes before deadline succeeds", func(t *testing.T) {
		t.Parallel()
		body := bytesRepeat('x', 256)
		sum := sha256.Sum256(body)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			for offset := 0; offset < len(body); offset += 64 {
				_, _ = w.Write(body[offset : offset+64])
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				time.Sleep(25 * time.Millisecond)
			}
		}))
		defer server.Close()

		root := t.TempDir()
		client, err := New(Config{
			PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
			RuntimeRoot: root, AllowInsecureHTTP: true, SkipServiceActions: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		client.downloads = downloadPolicy{
			timeout:        5 * time.Second,
			headerTimeout:  time.Second,
			idleTimeout:    time.Second,
			speedGrace:     40 * time.Millisecond,
			minBytesPerSec: 1 << 20,
			checkInterval:  10 * time.Millisecond,
		}

		path, err := client.downloadCore(context.Background(), model.CoreRealm, agentproto.CoreUpdatePayload{
			Version: "2.9.6",
			SHA256:  map[string]string{runtime.GOARCH: hex.EncodeToString(sum[:])},
		})
		if err != nil {
			t.Fatalf("finishable slow download failed: %v", err)
		}
		_ = os.Remove(path)
	})
}

func TestDownloadAbortsWhenResponseHeadersTimeOut(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	root := t.TempDir()
	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: root, AllowInsecureHTTP: true, SkipServiceActions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.downloads = downloadPolicy{
		timeout:        5 * time.Second,
		headerTimeout:  80 * time.Millisecond,
		idleTimeout:    time.Second,
		speedGrace:     time.Second,
		minBytesPerSec: 16 << 10,
		checkInterval:  10 * time.Millisecond,
	}

	started := time.Now()
	_, err = client.downloadCore(context.Background(), model.CoreSingBox, agentproto.CoreUpdatePayload{
		Version: "1.14.7",
		SHA256:  map[string]string{runtime.GOARCH: strings.Repeat("a", 64)},
	})
	if err == nil {
		t.Fatal("expected response header timeout error")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("header timeout took %s", elapsed)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(root, ".core-*")); len(leftovers) != 0 {
		t.Fatalf("timed-out header download left files behind: %v", leftovers)
	}
}

func bytesRepeat(b byte, count int) []byte {
	out := make([]byte, count)
	for i := range out {
		out[i] = b
	}
	return out
}
