package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/buildinfo"
)

type completion struct {
	job     string
	success bool
	message string
}

type updateFixture struct {
	client      *Client
	binary      string
	completions func() []completion
}

// newUpdateFixture runs a panel that serves newBinary and an Agent whose own
// binary holds "old-agent". checkErr is what the new binary's check returns.
func newUpdateFixture(t *testing.T, newBinary string, checkErr error) updateFixture {
	t.Helper()
	var mu sync.Mutex
	var completed []completion
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/agent/binary/"+runtime.GOARCH:
			_, _ = w.Write([]byte(newBinary))
		case strings.HasPrefix(r.URL.Path, "/api/v1/agent/jobs/") && strings.HasSuffix(r.URL.Path, "/complete"):
			var body struct {
				Success bool   `json:"success"`
				Result  string `json:"result"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var result struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal([]byte(body.Result), &result)
			mu.Lock()
			completed = append(completed, completion{strings.Split(r.URL.Path, "/")[5], body.Success, result.Message})
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(panel.Close)
	root := t.TempDir()
	binary := filepath.Join(root, "lib", "portolan-agent")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("old-agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{
		PanelURL: panel.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32), RuntimeRoot: filepath.Join(root, "runtime"),
		AllowInsecureHTTP: true, SkipServiceActions: true, Path: filepath.Join(root, "etc", "agent.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	client.executable = binary
	client.run = func(_ context.Context, name string, arguments ...string) (string, error) {
		data, err := os.ReadFile(name)
		if err != nil {
			return "", err
		}
		switch {
		case len(arguments) == 1 && arguments[0] == "version":
			return strings.TrimPrefix(string(data), "agent "), nil
		case len(arguments) > 0 && arguments[0] == "check":
			return "", checkErr
		}
		return "", errors.New("unexpected command")
	}
	return updateFixture{client: client, binary: binary, completions: func() []completion {
		mu.Lock()
		defer mu.Unlock()
		return append([]completion(nil), completed...)
	}}
}

func agentUpdateJob(t *testing.T, version, binary string) agentproto.Job {
	t.Helper()
	digest := sha256.Sum256([]byte(binary))
	payload, err := json.Marshal(agentproto.AgentUpdatePayload{Version: version, SHA256: map[string]string{runtime.GOARCH: hex.EncodeToString(digest[:])}})
	if err != nil {
		t.Fatal(err)
	}
	return agentproto.Job{ID: "job_update", Type: agentproto.AgentUpdateJob, Payload: payload}
}

func fileContent(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func messageOf(t *testing.T, result string) string {
	t.Helper()
	var decoded struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(result), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.Message
}

// Not parallel: the test stands in for the new process by changing the
// stamped version.
func TestAgentUpdateReplacesBinaryAndNewProcessCompletesJob(t *testing.T) {
	fixture := newUpdateFixture(t, "agent v0.2.1", nil)
	job := agentUpdateJob(t, "v0.2.1", "agent v0.2.1")
	if _, err := fixture.client.executeJob(context.Background(), job); !errors.Is(err, ErrReplaced) {
		t.Fatalf("update returned %v", err)
	}
	if got := fileContent(t, fixture.binary); got != "agent v0.2.1" {
		t.Fatalf("binary = %q", got)
	}
	if got := fileContent(t, fixture.binary+".previous"); got != "old-agent" {
		t.Fatalf("previous binary = %q", got)
	}
	fixture.client.finishUpdate(context.Background())
	if len(fixture.completions()) != 0 {
		t.Fatal("the replaced process completed the job itself")
	}

	// The new process starts without the replacing flag.
	fixture.client.replacing.Store(false)
	previous := buildinfo.Version
	buildinfo.Version = "v0.2.1"
	defer func() { buildinfo.Version = previous }()
	if !fixture.client.finishUpdate(context.Background()) {
		t.Fatal("update was not settled")
	}
	if got := fixture.completions(); len(got) != 1 || got[0] != (completion{"job_update", true, ""}) {
		t.Fatalf("completions = %#v", got)
	}
	for _, leftover := range []string{fixture.binary + ".previous", fixture.client.updateMarkerPath()} {
		if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s was kept: %v", leftover, err)
		}
	}
}

func TestAgentUpdateKeepsBinaryWhenTheNewOneIsUnusable(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		// signed is the binary whose digest the job carries.
		name, served, signed, version string
		checkErr                      error
		message                       string
	}{
		{"digest mismatch", "tampered", "agent v0.2.1", "v0.2.1", nil, updateDownload},
		{"wrong version", "agent v0.2.0", "agent v0.2.0", "v0.2.1", nil, updateCannotRun},
		{"panel unreachable", "agent v0.2.1", "agent v0.2.1", "v0.2.1", errors.New("connection refused"), updateCannotReach},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fixture := newUpdateFixture(t, test.served, test.checkErr)
			job := agentUpdateJob(t, test.version, test.signed)
			result, err := fixture.client.executeJob(context.Background(), job)
			if err == nil || errors.Is(err, ErrReplaced) || messageOf(t, result) != test.message {
				t.Fatalf("result = %s err=%v", result, err)
			}
			if got := fileContent(t, fixture.binary); got != "old-agent" {
				t.Fatalf("binary = %q", got)
			}
			if _, err := os.Stat(fixture.client.updateMarkerPath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("update record was written: %v", err)
			}
		})
	}
}

func TestRollbackRestoresPreviousBinaryAndOldProcessReportsFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script in place of systemctl")
	}
	fixture := newUpdateFixture(t, "agent v0.2.1", nil)
	if _, err := fixture.client.executeJob(context.Background(), agentUpdateJob(t, "v0.2.1", "agent v0.2.1")); !errors.Is(err, ErrReplaced) {
		t.Fatalf("update returned %v", err)
	}
	root := filepath.Dir(fixture.client.config.Path)
	restarted := filepath.Join(root, "restarted")
	systemctl := filepath.Join(root, "systemctl")
	if err := os.WriteFile(systemctl, []byte("#!/bin/sh\necho \"$@\" >"+restarted+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := fixture.client.config
	config.SystemctlBinary = systemctl
	if err := SaveConfig(config.Path, config); err != nil {
		t.Fatal(err)
	}
	if err := Rollback(context.Background(), config.Path); err != nil {
		t.Fatal(err)
	}
	if got := fileContent(t, fixture.binary); got != "old-agent" {
		t.Fatalf("binary after rollback = %q", got)
	}
	if got := strings.TrimSpace(fileContent(t, restarted)); got != "restart "+agentService {
		t.Fatalf("systemctl arguments = %q", got)
	}
	// A second run finds nothing pending.
	if err := Rollback(context.Background(), config.Path); err != nil {
		t.Fatal(err)
	}
	// The restarted old process starts without the replacing flag.
	fixture.client.replacing.Store(false)
	if !fixture.client.finishUpdate(context.Background()) {
		t.Fatal("rollback was not settled")
	}
	if got := fixture.completions(); len(got) != 1 || got[0] != (completion{"job_update", false, updateReverted}) {
		t.Fatalf("completions = %#v", got)
	}
}

func TestAgentUpdateDownloadDoesNotBlockStatusReports(t *testing.T) {
	t.Parallel()
	downloadStarted := make(chan struct{})
	releaseDownload := make(chan struct{})
	var statusCalled sync.WaitGroup
	statusCalled.Add(1)
	var statusOnce sync.Once

	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/binary/" + runtime.GOARCH:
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
			_, _ = w.Write([]byte("tampered"))
		case "/api/v1/agent/status":
			statusOnce.Do(statusCalled.Done)
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/jobs/job_update/complete":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer panel.Close()

	root := t.TempDir()
	binary := filepath.Join(root, "lib", "portolan-agent")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("old-agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{
		PanelURL: panel.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: filepath.Join(root, "runtime"), SingBoxBinary: filepath.Join(root, "missing-sing-box"),
		RealmBinary: filepath.Join(root, "missing-realm"), AllowInsecureHTTP: true, SkipServiceActions: true,
		Path: filepath.Join(root, "etc", "agent.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	client.executable = binary

	job := agentUpdateJob(t, "v0.9.0", "agent v0.9.0")
	jobDone := make(chan error, 1)
	go func() {
		jobDone <- client.handleJob(context.Background(), job)
	}()

	select {
	case <-downloadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("agent binary download did not start")
	}

	statusDone := make(chan error, 1)
	go func() {
		statusDone <- client.reportStatus(context.Background())
	}()
	select {
	case err := <-statusDone:
		if err != nil {
			t.Fatalf("status report failed during agent download: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseDownload)
		t.Fatal("status report was blocked while agent download was in flight")
	}
	statusCalled.Wait()

	close(releaseDownload)
	select {
	case err := <-jobDone:
		if err == nil {
			t.Fatal("expected digest mismatch error after releasing agent download")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("agent update job did not finish")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(binary), ".portolan-agent.new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged agent binary was left behind: %v", err)
	}
}

func TestClientRunSettlesPendingUpdateBeforeJobsEvenWithBrokenRuntime(t *testing.T) {
	previous := buildinfo.Version
	buildinfo.Version = "v0.4.8"
	defer func() { buildinfo.Version = previous }()

	root := t.TempDir()
	runtimeRoot := filepath.Join(root, "runtime")
	if err := os.MkdirAll(filepath.Join(runtimeRoot, "current"), 0o750); err != nil {
		t.Fatal(err)
	}
	// Corrupt manifest so applyconfig.Inspect fails on every reportStatus call.
	if err := os.WriteFile(filepath.Join(runtimeRoot, "current", "manifest.json"), []byte("{corrupt"), 0o640); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, "lib", "portolan-agent")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("new-agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary+".previous", []byte("old-agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "etc", "agent.json")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var events []string
	nextJobSeen := make(chan struct{})
	var nextJobOnce sync.Once

	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/jobs/job_upd/complete":
			var body struct {
				Success bool `json:"success"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if body.Success {
				events = append(events, "complete:ok")
			} else {
				events = append(events, "complete:fail")
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/jobs/next":
			mu.Lock()
			events = append(events, "nextJob")
			mu.Unlock()
			nextJobOnce.Do(func() { close(nextJobSeen) })
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/discovered-nodes":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/agent/forwards":
			_, _ = w.Write([]byte(`{"items":[]}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer panel.Close()

	client, err := New(Config{
		PanelURL: panel.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: runtimeRoot, AllowInsecureHTTP: true, Path: configPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.executable = binary
	client.updateRetryBase = 10 * time.Millisecond
	client.run = func(_ context.Context, _ string, args ...string) (string, error) {
		mu.Lock()
		events = append(events, "cmd:"+strings.Join(args, " "))
		mu.Unlock()
		return "", nil
	}
	if err := writeUpdateMarker(client.updateMarkerPath(), agentUpdate{
		JobID: "job_upd", Version: "v0.4.8", Binary: binary, State: updatePending,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx, false) }()

	select {
	case <-nextJobSeen:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("Client.Run did not settle update and reach nextJob")
	}
	<-runDone

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	completeIdx, disarmIdx, nextIdx := -1, -1, -1
	for i, ev := range gotEvents {
		switch {
		case ev == "complete:ok" && completeIdx < 0:
			completeIdx = i
		case strings.HasPrefix(ev, "cmd:stop "+rollbackUnit+".timer") && disarmIdx < 0:
			disarmIdx = i
		case ev == "nextJob" && nextIdx < 0:
			nextIdx = i
		}
	}
	if completeIdx < 0 || disarmIdx < 0 || nextIdx < 0 || !(completeIdx < disarmIdx && disarmIdx < nextIdx) {
		t.Fatalf("unexpected startup event order: %v", gotEvents)
	}
	for _, leftover := range []string{binary + ".previous", client.updateMarkerPath()} {
		if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s was not removed after update confirmation: %v", leftover, err)
		}
	}
}

func TestClientRunKeepsRollbackArmedWhenPanelCannotConfirmUpdate(t *testing.T) {
	previous := buildinfo.Version
	buildinfo.Version = "v0.4.8"
	defer func() { buildinfo.Version = previous }()

	for _, status := range []int{http.StatusInternalServerError, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "lib", "portolan-agent")
			if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(binary, []byte("new-agent"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(binary+".previous", []byte("old-agent"), 0o755); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(root, "etc", "agent.json")
			if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
				t.Fatal(err)
			}

			var attempts atomic.Int32
			var nextJobCalled atomic.Bool
			retried := make(chan struct{})
			var retriedOnce sync.Once
			panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/agent/jobs/job_upd/complete":
					if attempts.Add(1) >= 2 {
						retriedOnce.Do(func() { close(retried) })
					}
					w.WriteHeader(status)
				case "/api/v1/agent/jobs/next":
					nextJobCalled.Store(true)
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer panel.Close()

			client, err := New(Config{
				PanelURL: panel.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
				RuntimeRoot: filepath.Join(root, "runtime"), AllowInsecureHTTP: true, Path: configPath,
			})
			if err != nil {
				t.Fatal(err)
			}
			client.executable = binary
			client.updateRetryBase = 10 * time.Millisecond
			var disarmed atomic.Bool
			client.run = func(_ context.Context, _ string, args ...string) (string, error) {
				if len(args) > 0 && args[0] == "stop" {
					disarmed.Store(true)
				}
				return "", nil
			}
			if err := writeUpdateMarker(client.updateMarkerPath(), agentUpdate{
				JobID: "job_upd", Version: "v0.4.8", Binary: binary, State: updatePending,
			}); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runDone := make(chan error, 1)
			go func() { runDone <- client.Run(ctx, false) }()

			select {
			case <-retried:
				cancel()
			case <-time.After(3 * time.Second):
				cancel()
				t.Fatalf("did not retry update confirmation on HTTP %d (attempts=%d)", status, attempts.Load())
			}
			if err := <-runDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("Run returned %v, want context.Canceled", err)
			}
			if attempts.Load() < 2 {
				t.Fatalf("expected retries on HTTP %d, got %d attempt(s)", status, attempts.Load())
			}
			if disarmed.Load() {
				t.Fatalf("rollback timer was disarmed despite HTTP %d", status)
			}
			if nextJobCalled.Load() {
				t.Fatalf("job loop started before update confirmation succeeded")
			}
			if _, err := os.Stat(binary + ".previous"); err != nil {
				t.Fatalf("previous binary was removed despite HTTP %d: %v", status, err)
			}
			if _, err := os.Stat(client.updateMarkerPath()); err != nil {
				t.Fatalf("update marker was removed despite HTTP %d: %v", status, err)
			}
		})
	}
}

func TestClientRunReportsRolledBackMarkerBeforeLeasingJobs(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "lib", "portolan-agent")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "etc", "agent.json")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var gotCompletion completion
	var completeBeforeNext bool
	var completed bool
	nextJobSeen := make(chan struct{})
	var nextJobOnce sync.Once

	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/jobs/job_rev/complete":
			var body struct {
				Success bool   `json:"success"`
				Result  string `json:"result"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var res struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal([]byte(body.Result), &res)
			mu.Lock()
			gotCompletion = completion{"job_rev", body.Success, res.Message}
			completed = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/jobs/next":
			mu.Lock()
			completeBeforeNext = completed
			mu.Unlock()
			nextJobOnce.Do(func() { close(nextJobSeen) })
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/discovered-nodes":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/agent/forwards":
			_, _ = w.Write([]byte(`{"items":[]}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer panel.Close()

	client, err := New(Config{
		PanelURL: panel.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: filepath.Join(root, "runtime"), AllowInsecureHTTP: true, SkipServiceActions: true, Path: configPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeUpdateMarker(client.updateMarkerPath(), agentUpdate{
		JobID: "job_rev", Version: "v0.4.8", Binary: binary, State: updateRolledBack,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx, false) }()

	select {
	case <-nextJobSeen:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("Client.Run did not reach nextJob after reporting rolled-back marker")
	}
	<-done

	mu.Lock()
	defer mu.Unlock()
	if !completeBeforeNext || gotCompletion != (completion{"job_rev", false, updateReverted}) {
		t.Fatalf("completeBeforeNext=%v completion=%+v", completeBeforeNext, gotCompletion)
	}
	if _, err := os.Stat(client.updateMarkerPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rolled-back marker was kept: %v", err)
	}
}

func TestRunOnceSettlesPendingUpdateBeforeJobs(t *testing.T) {
	previous := buildinfo.Version
	buildinfo.Version = "v0.4.8"
	defer func() { buildinfo.Version = previous }()

	root := t.TempDir()
	binary := filepath.Join(root, "lib", "portolan-agent")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary+".previous", []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "etc", "agent.json")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}

	var order []string
	var mu sync.Mutex
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		order = append(order, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/agent/discovered-nodes":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/agent/forwards":
			_, _ = w.Write([]byte(`{"items":[]}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer panel.Close()

	client, err := New(Config{
		PanelURL: panel.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: filepath.Join(root, "runtime"), SingBoxBinary: filepath.Join(root, "missing-sb"),
		RealmBinary: filepath.Join(root, "missing-realm"), AllowInsecureHTTP: true, SkipServiceActions: true, Path: configPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeUpdateMarker(client.updateMarkerPath(), agentUpdate{
		JobID: "job_once", Version: "v0.4.8", Binary: binary, State: updatePending,
	}); err != nil {
		t.Fatal(err)
	}
	if err := client.Run(context.Background(), true); err != nil {
		t.Fatalf("runOnce failed: %v", err)
	}
	if len(order) == 0 || order[0] != "/api/v1/agent/jobs/job_once/complete" {
		t.Fatalf("runOnce request order = %v, want complete first", order)
	}
}
