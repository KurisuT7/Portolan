package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	applyconfig "github.com/KurisuT7/Portolan/internal/apply"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/traffic"
)

type staticAddress string

func (address staticAddress) Network() string { return "ip" }
func (address staticAddress) String() string  { return string(address) }

func TestNetworkReportSeparatesPublicIngressFromEgressStack(t *testing.T) {
	t.Parallel()
	report := networkReportFromAddresses([]net.Addr{
		staticAddress("127.0.0.1/8"),
		staticAddress("100.88.13.252/20"),
		staticAddress("fe80::1/64"),
		staticAddress("2001:db8:100:dfd::/64"),
	})

	if !reflect.DeepEqual(report.PublicAddresses, []string{"2001:db8:100:dfd::"}) {
		t.Fatalf("public ingress addresses = %#v", report.PublicAddresses)
	}
	if !reflect.DeepEqual(report.EgressFamilies, []string{"ipv4", "ipv6"}) {
		t.Fatalf("egress families = %#v", report.EgressFamilies)
	}
}

func TestHeaderListReportsKnownEmptyValue(t *testing.T) {
	t.Parallel()
	if got := headerList(nil); got != "none" {
		t.Fatalf("headerList(nil) = %q", got)
	}
}

func TestContinuousLoopsKeepProbingWhileJobPollWaitsAndReuseForwardList(t *testing.T) {
	t.Parallel()
	var forwardLists atomic.Int32
	var probeReports atomic.Int32
	jobStarted := make(chan struct{})
	twoReports := make(chan struct{})
	var jobStartedOnce sync.Once
	var twoReportsOnce sync.Once
	assigned := model.Forward{
		ID: "fwd_udp", Networks: []string{"udp"}, TargetHost: "127.0.0.1", TargetPort: 53, Enabled: true,
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/jobs/next":
			jobStartedOnce.Do(func() { close(jobStarted) })
			<-r.Context().Done()
		case "/api/v1/agent/forwards":
			forwardLists.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []model.Forward{assigned}})
		case "/api/v1/agent/forward-probes":
			if probeReports.Add(1) >= 2 {
				twoReportsOnce.Do(func() { close(twoReports) })
			}
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/discovered-nodes":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: t.TempDir(), PollInterval: 20 * time.Millisecond, AllowInsecureHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx, false) }()

	select {
	case <-jobStarted:
	case <-ctx.Done():
		t.Fatal("job long poll did not start")
	}
	select {
	case <-twoReports:
	case <-ctx.Done():
		t.Fatal("periodic probes did not continue during the job long poll")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v after cancellation", err)
	}
	if got := forwardLists.Load(); got != 1 {
		t.Fatalf("forward list requests = %d, want 1 while the cache is fresh", got)
	}
}

func TestStatusReportCarriesRuntimeObservation(t *testing.T) {
	t.Parallel()
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/status" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("a", 32) {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32), RuntimeRoot: t.TempDir(),
		SingBoxBinary: "missing-sing-box", RealmBinary: "missing-realm", AllowInsecureHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.reportStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"applied_revision": float64(0), "agent_version": "dev", "sing_box_version": "", "realm_version": "", "units": []any{}}
	if !reflect.DeepEqual(received, want) {
		t.Fatalf("status body = %#v", received)
	}
}

func TestCompleteJobReportsWhenContextCanceled(t *testing.T) {
	t.Parallel()
	var received struct {
		Success bool   `json:"success"`
		Result  string `json:"result"`
	}
	var called atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/agent/jobs/job_shutdown/complete" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		called.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: t.TempDir(), AllowInsecureHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := client.completeJob(ctx, "job_shutdown", false, "rolled back"); err != nil {
		t.Fatalf("completeJob failed with canceled parent context: %v", err)
	}
	if !called.Load() || received.Success || received.Result != "rolled back" {
		t.Fatalf("panel completion report = called:%v body:%+v", called.Load(), received)
	}
}

func TestReportTrafficSkipsNFTWhenActivePortsFail(t *testing.T) {
	t.Parallel()
	var received model.TrafficReport
	var gotReport atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/agent/traffic" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotReport.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	runtimeRoot := t.TempDir()
	current := filepath.Join(runtimeRoot, "current")
	if err := os.MkdirAll(current, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(current, "manifest.json"), []byte("{broken"), 0o640); err != nil {
		t.Fatal(err)
	}

	procRoot := t.TempDir()
	for name, content := range map[string]string{
		"sys/kernel/random/boot_id": "boot-99\n",
		"net/dev": "Inter-|   Receive |  Transmit\n" +
			" face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed\n" +
			"  eth0: 1234 10 0 0 0 0 0 0 5678 20 0 0 0 0 0 0\n",
		"net/route": "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
			"eth0\t00000000\t010200C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n",
	} {
		path := filepath.Join(procRoot, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	fakeNFT := filepath.Join(t.TempDir(), "nft")
	if err := os.WriteFile(fakeNFT, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	var nftCalled atomic.Bool

	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: runtimeRoot, AllowInsecureHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.discoveredPorts = []uint16{24443}
	client.traffic = &traffic.Collector{
		ProcRoot: procRoot,
		Accounting: &traffic.Accounting{
			Binary: fakeNFT,
			Run: func(context.Context, string, string, ...string) (string, error) {
				nftCalled.Store(true)
				return "", nil
			},
		},
	}

	if err := client.reportTraffic(context.Background()); err != nil {
		t.Fatal(err)
	}
	if nftCalled.Load() {
		t.Fatal("reportTraffic invoked nft despite ActivePorts failure")
	}
	if !gotReport.Load() {
		t.Fatal("panel did not receive traffic report")
	}
	if received.BootID != "boot-99" || received.PortError != model.TrafficPortsFailed || len(received.Ports) != 0 {
		t.Fatalf("unexpected traffic report: %#v", received)
	}
	wantInterfaces := []model.InterfaceTraffic{{Name: "eth0", RX: 1234, TX: 5678}}
	if !reflect.DeepEqual(received.Interfaces, wantInterfaces) {
		t.Fatalf("interfaces = %#v, want %#v", received.Interfaces, wantInterfaces)
	}
}

func TestSlowStatusReportDoesNotBlockTrafficOrSyncJob(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("fake sing-box binary is a shell script")
	}
	statusStarted := make(chan struct{})
	releaseStatus := make(chan struct{})
	var statusStartedOnce sync.Once
	var trafficCount atomic.Int32
	var completed atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/api/v1/agent/status":
			statusStartedOnce.Do(func() { close(statusStarted) })
			select {
			case <-releaseStatus:
			case <-r.Context().Done():
			}
		case "/api/v1/agent/traffic":
			trafficCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/jobs/job_sync/complete":
			completed.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer close(releaseStatus)

	singBox := filepath.Join(t.TempDir(), "sing-box")
	if err := os.WriteFile(singBox, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: t.TempDir(), SingBoxBinary: singBox, AllowInsecureHTTP: true, SkipServiceActions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.traffic = &traffic.Collector{ProcRoot: t.TempDir(), Accounting: &traffic.Accounting{}}

	statusDone := make(chan error, 1)
	go func() { statusDone <- client.reportStatus(context.Background()) }()

	select {
	case <-statusStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("status request did not start")
	}

	// Traffic reporting must not block on the stalled status HTTP request.
	trafficDone := make(chan error, 1)
	go func() { trafficDone <- client.reportTraffic(context.Background()) }()
	select {
	case err := <-trafficDone:
		if err != nil {
			t.Fatalf("reportTraffic failed during stalled status: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reportTraffic blocked on stalled status HTTP request")
	}
	if trafficCount.Load() != 1 {
		t.Fatalf("traffic reports = %d, want 1", trafficCount.Load())
	}

	// A sync job cancels the stalled pre-job status request and runs immediately.
	payload, _ := json.Marshal(agentproto.SyncPayload{Revision: 2})
	jobDone := make(chan error, 1)
	go func() {
		jobDone <- client.handleJob(context.Background(), agentproto.Job{ID: "job_sync", Type: "sync", Payload: payload})
	}()
	select {
	case err := <-jobDone:
		if err != nil {
			t.Fatalf("handleJob failed during stalled status: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handleJob blocked on stalled status HTTP request")
	}
	if !completed.Load() {
		t.Fatal("sync job did not report completion")
	}
	select {
	case err := <-statusDone:
		if !errors.Is(err, errStatusSuperseded) {
			t.Fatalf("stalled status returned %v, want errStatusSuperseded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stalled status request was not cancelled when sync job started")
	}
}

func TestSlowCompleteJobDoesNotBlockTrafficAndSuppressesConcurrentStatus(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("fake sing-box binary is a shell script")
	}
	completeStarted := make(chan struct{})
	releaseComplete := make(chan struct{})
	var completeStartedOnce sync.Once
	var statusPosts atomic.Int32
	var trafficPosts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/api/v1/agent/jobs/job_sync/complete":
			completeStartedOnce.Do(func() { close(completeStarted) })
			select {
			case <-releaseComplete:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/traffic":
			trafficPosts.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/status":
			statusPosts.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	singBox := filepath.Join(t.TempDir(), "sing-box")
	if err := os.WriteFile(singBox, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: t.TempDir(), SingBoxBinary: singBox, AllowInsecureHTTP: true, SkipServiceActions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.traffic = &traffic.Collector{ProcRoot: t.TempDir(), Accounting: &traffic.Accounting{}}

	payload, _ := json.Marshal(agentproto.SyncPayload{Revision: 3})
	jobDone := make(chan error, 1)
	go func() {
		jobDone <- client.handleJob(context.Background(), agentproto.Job{ID: "job_sync", Type: "sync", Payload: payload})
	}()

	select {
	case <-completeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("completeJob request did not start")
	}

	// Traffic reporting reads ActivePorts without waiting on completeJob HTTP I/O.
	trafficDone := make(chan error, 1)
	go func() { trafficDone <- client.reportTraffic(context.Background()) }()
	select {
	case err := <-trafficDone:
		if err != nil {
			t.Fatalf("reportTraffic failed during stalled completeJob: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseComplete)
		t.Fatal("reportTraffic blocked on stalled completeJob HTTP request")
	}

	// Concurrent periodic status ticks must yield until completeJob finishes so
	// they cannot overtake completion reporting on the panel.
	if err := client.reportStatus(context.Background()); !errors.Is(err, errStatusSuperseded) {
		close(releaseComplete)
		t.Fatalf("reportStatus during in-flight completeJob returned %v, want errStatusSuperseded", err)
	}
	if statusPosts.Load() != 0 {
		close(releaseComplete)
		t.Fatalf("status POSTs during in-flight completeJob = %d, want 0", statusPosts.Load())
	}

	close(releaseComplete)
	select {
	case err := <-jobDone:
		if err != nil {
			t.Fatalf("handleJob failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handleJob did not finish after releasing completeJob")
	}
	if trafficPosts.Load() != 1 {
		t.Fatalf("traffic reports = %d, want 1", trafficPosts.Load())
	}
}

func TestShortRPCUsesBoundedTimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)

	client, err := New(Config{
		PanelURL: server.URL, ServerID: "srv_test", AgentToken: strings.Repeat("a", 32),
		RuntimeRoot: t.TempDir(), SingBoxBinary: "missing-sing-box", RealmBinary: "missing-realm",
		AllowInsecureHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.rpcTimeout = 80 * time.Millisecond

	started := time.Now()
	err = client.reportStatus(context.Background())
	if err == nil {
		t.Fatal("expected timeout error from stalled status endpoint")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("short RPC took %s to time out", elapsed)
	}
}

func TestSyncFailureMessageDistinguishesRecoveryFromRollback(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		err          error
		want         string
		forbidSubstr string
	}{
		{
			name:         "recovery port conflict",
			err:          errors.New("recover unchanged services: portolan-realm@fwd_1.service is not listening on tcp port 20001"),
			want:         "新配置已生效，但有未变动服务的端口未监听成功，可能已被其他程序占用，请检查服务器日志。",
			forbidSubstr: "恢复上一版",
		},
		{
			name:         "recovery process exit",
			err:          errors.New("recover unchanged services: portolan-realm@fwd_1.service did not stay running: activating/auto-restart"),
			want:         "新配置已生效，但有未变动服务启动后没有保持运行，请检查服务器日志。",
			forbidSubstr: "恢复上一版",
		},
		{
			name:         "recovery generic error",
			err:          errors.New("recover unchanged services: systemctl [enable --now portolan-realm@fwd_1.service]: exit status 1"),
			want:         "新配置已生效，但有未变动服务未能恢复运行，请检查服务器日志。",
			forbidSubstr: "恢复上一版",
		},
		{
			name: "stage one port conflict still reports rollback",
			err:  errors.New("activate generated configuration: portolan-sing-box.service is not listening on tcp port 443"),
			want: "新配置的端口没有监听成功，可能已被其他程序占用；Agent 已尝试恢复上一版配置。",
		},
		{
			name: "stage one crash still reports rollback",
			err:  errors.New("activate generated configuration: portolan-sing-box.service did not stay running: failed/failed"),
			want: "服务启动后没有保持运行；Agent 已尝试恢复上一版配置，请检查服务器日志。",
		},
		{
			name: "rollback failure takes precedence over port conflict text",
			err: errors.Join(
				errors.New("activate generated configuration: portolan-sing-box.service is not listening on tcp port 443"),
				applyconfig.ErrRollbackFailed,
				errors.New("systemctl [enable --now portolan-sing-box.service]: exit status 1"),
			),
			want: "新配置激活失败，恢复上一版配置时也出错，请立即检查服务器。",
		},
		{
			name: "rollback failure takes precedence over crash text",
			err: errors.Join(
				errors.New("activate generated configuration: portolan-sing-box.service did not stay running: failed/failed"),
				applyconfig.ErrRollbackFailed,
			),
			want: "新配置激活失败，恢复上一版配置时也出错，请立即检查服务器。",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := syncFailureMessage(tc.err)
			if got != tc.want {
				t.Fatalf("syncFailureMessage(%q) = %q, want %q", tc.err, got, tc.want)
			}
			if tc.forbidSubstr != "" && strings.Contains(got, tc.forbidSubstr) {
				t.Fatalf("recovery message %q unexpectedly claimed rollback", got)
			}
		})
	}
}
