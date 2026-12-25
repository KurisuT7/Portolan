package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
