package traffic

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/KurisuT7/Portolan/internal/model"
)

const netDev = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:  912345    1200    0    0    0     0          0         0   912345    1200    0    0    0     0       0          0
  eth0:9876543210 7654321    0    0    0     0          0         0 1234567890 3456789    0    0    0     0       0          0
  eth1: 5000      50    0    0    0     0          0         0     6000      60    0    0    0     0       0          0
docker0:  700       7    0    0    0     0          0         0      800       8    0    0    0     0       0          0
  wg0: 4000      40    0    0    0     0          0         0     3000      30    0    0    0     0       0          0
`

// eth0 holds the IPv4 default route (via 192.0.2.1); wg0 holds an IPv6 default
// route; eth1 only reaches 198.51.100.0/24; the loopback unreachable default
// is ignored.
const ipv4Routes = `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eth0	00000000	010200C0	0003	0	0	100	00000000	0	0	0
eth1	006433C6	00000000	0001	0	0	0	00FFFFFF	0	0	0
`

const ipv6Routes = `20010db8000000000000000000000000 40 00000000000000000000000000000000 00 00000000000000000000000000000000 00000100 00000001 00000000 00000001 eth0
00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 00000400 00000001 00000000 00000001 wg0
00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo
`

func procFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestInterfacesFollowDefaultRoutes(t *testing.T) {
	t.Parallel()
	root := procFixture(t, map[string]string{"net/dev": netDev, "net/route": ipv4Routes, "net/ipv6_route": ipv6Routes})
	got, err := ReadInterfaces(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.InterfaceTraffic{{Name: "eth0", RX: 9876543210, TX: 1234567890}, {Name: "wg0", RX: 4000, TX: 3000}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("interfaces = %#v", got)
	}
}

func TestInterfacesWithoutDefaultRouteSkipVirtualDevices(t *testing.T) {
	t.Parallel()
	root := procFixture(t, map[string]string{"net/dev": netDev, "net/route": strings.SplitN(ipv4Routes, "\n", 2)[0] + "\n"})
	got, err := ReadInterfaces(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.InterfaceTraffic{{Name: "eth0", RX: 9876543210, TX: 1234567890}, {Name: "eth1", RX: 5000, TX: 6000}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("interfaces = %#v", got)
	}
}

func TestBootIDIsTrimmed(t *testing.T) {
	t.Parallel()
	root := procFixture(t, map[string]string{"sys/kernel/random/boot_id": "0d5c8a9e-6b1f-4f3e-9a51-2c7e8d4b1f60\n"})
	if got := BootID(root); got != "0d5c8a9e-6b1f-4f3e-9a51-2c7e8d4b1f60" {
		t.Fatalf("boot ID = %q", got)
	}
	if got := BootID(t.TempDir()); got != "" {
		t.Fatalf("missing boot ID = %q", got)
	}
}

func TestScriptKeepsNamedCountersAndReplacesRules(t *testing.T) {
	t.Parallel()
	got := Script([]uint16{443, 20001})
	want := `add table inet portolan
add chain inet portolan input { type filter hook input priority 10 ; policy accept ; }
add chain inet portolan output { type filter hook output priority 10 ; policy accept ; }
add counter inet portolan rx_443
add counter inet portolan tx_443
add counter inet portolan rx_20001
add counter inet portolan tx_20001
flush chain inet portolan input
flush chain inet portolan output
add rule inet portolan input counter name tcp dport map { 443 : "rx_443", 20001 : "rx_20001" }
add rule inet portolan output counter name tcp sport map { 443 : "tx_443", 20001 : "tx_20001" }
add rule inet portolan input counter name udp dport map { 443 : "rx_443", 20001 : "rx_20001" }
add rule inet portolan output counter name udp sport map { 443 : "tx_443", 20001 : "tx_20001" }
`
	if got != want {
		t.Fatalf("script:\n%s", got)
	}
}

const listing = `table inet portolan { # handle 12
	counter rx_443 { # handle 3
		packets 120 bytes 98765
	}
	counter tx_443 { # handle 4
		packets 240 bytes 1234567
	}
	counter rx_9000 { # handle 5
		packets 1 bytes 60
	}

	chain input { # handle 1
		type filter hook input priority 10; policy accept;
		counter name tcp dport map { 443 : "rx_443" } # handle 7
	}
}
`

func fakeNFT(t *testing.T, output string, calls *[]string) *Accounting {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "nft")
	if err := os.WriteFile(binary, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return &Accounting{Binary: binary, Run: func(_ context.Context, stdin, _ string, args ...string) (string, error) {
		*calls = append(*calls, strings.Join(args, " ")+"|"+stdin)
		if args[0] == "-a" {
			return output, nil
		}
		return "", nil
	}}
}

func TestCountersReportBothDirectionsWithTableEpoch(t *testing.T) {
	t.Parallel()
	var calls []string
	accounting := fakeNFT(t, listing, &calls)
	epoch, counters, err := accounting.Counters(context.Background(), "boot-1", []uint16{443, 443, 9000, 0})
	if err != nil {
		t.Fatal(err)
	}
	if epoch != "boot-1:12" {
		t.Fatalf("epoch = %q", epoch)
	}
	// Port 9000 has no sent counter yet, so it is not reported.
	if want := []model.PortTraffic{{Port: 443, RX: 98765, TX: 1234567}}; !reflect.DeepEqual(counters, want) {
		t.Fatalf("counters = %#v", counters)
	}
	if len(calls) != 2 || !strings.HasPrefix(calls[0], "-f /dev/stdin|"+Script([]uint16{443, 9000})) || calls[1] != "-a list table inet portolan|" {
		t.Fatalf("nft calls = %q", calls)
	}
}

func TestCountersLeaveHostsWithoutPortsUntouched(t *testing.T) {
	t.Parallel()
	var calls []string
	accounting := fakeNFT(t, listing, &calls)
	if _, counters, err := accounting.Counters(context.Background(), "boot-1", nil); err != nil || counters != nil || len(calls) != 0 {
		t.Fatalf("counters=%v err=%v calls=%q", counters, err, calls)
	}
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
		t.Fatal(err)
	}
	// Once rules exist, losing the last port empties them instead of leaving stale rules.
	calls = nil
	if _, counters, err := accounting.Counters(context.Background(), "boot-1", nil); err != nil || counters != nil {
		t.Fatalf("counters=%v err=%v", counters, err)
	}
	if len(calls) != 1 || !strings.Contains(calls[0], "flush chain inet portolan input") || strings.Contains(calls[0], "add rule") {
		t.Fatalf("nft calls = %q", calls)
	}
}

func TestReportExplainsMissingNFT(t *testing.T) {
	t.Parallel()
	collector := Collector{ProcRoot: t.TempDir(), Accounting: &Accounting{Binary: filepath.Join(t.TempDir(), "missing-nft")}}
	report := collector.Report(context.Background(), []uint16{443})
	if report.PortError != model.TrafficPortsUnavailable || len(report.Ports) != 0 || report.Interfaces == nil {
		t.Fatalf("report = %#v", report)
	}
	if err := report.Validate(); err != nil {
		t.Fatalf("report is not acceptable to the panel: %v", err)
	}
}

const fullListing = `table inet portolan { # handle 12
	counter rx_443 { # handle 3
		packets 120 bytes 98765
	}
	counter tx_443 { # handle 4
		packets 240 bytes 1234567
	}
	counter rx_20001 { # handle 5
		packets 10 bytes 2000
	}
	counter tx_20001 { # handle 6
		packets 20 bytes 4000
	}

	chain input { # handle 1
		type filter hook input priority filter + 10; policy accept;
		counter name tcp dport map { 443 : "rx_443", 20001 : "rx_20001" } # handle 7
		counter name udp dport map { 443 : "rx_443", 20001 : "rx_20001" } # handle 8
	}

	chain output { # handle 2
		type filter hook output priority filter + 10; policy accept;
		counter name tcp sport map { 443 : "tx_443", 20001 : "tx_20001" } # handle 9
		counter name udp sport map { 443 : "tx_443", 20001 : "tx_20001" } # handle 10
	}
}
`

func TestCountersSteadyStateSkipsRewrite(t *testing.T) {
	t.Parallel()
	var calls []string
	accounting := fakeNFT(t, fullListing, &calls)
	want := []model.PortTraffic{
		{Port: 443, RX: 98765, TX: 1234567},
		{Port: 20001, RX: 2000, TX: 4000},
	}

	epoch, counters, err := accounting.Counters(context.Background(), "boot-1", []uint16{20001, 443})
	if err != nil {
		t.Fatal(err)
	}
	if epoch != "boot-1:12" || !reflect.DeepEqual(counters, want) {
		t.Fatalf("first call = (%q, %#v)", epoch, counters)
	}
	if len(calls) != 2 {
		t.Fatalf("first call nft invocations = %d (%q)", len(calls), calls)
	}

	// Unchanged normalized port set (different order, duplicate, and zero) skips Script and flush.
	calls = nil
	epoch, counters, err = accounting.Counters(context.Background(), "boot-1", []uint16{443, 20001, 443, 0})
	if err != nil {
		t.Fatal(err)
	}
	if epoch != "boot-1:12" || !reflect.DeepEqual(counters, want) {
		t.Fatalf("steady-state call = (%q, %#v)", epoch, counters)
	}
	if len(calls) != 1 || calls[0] != "-a list table inet portolan|" {
		t.Fatalf("steady-state nft calls = %q", calls)
	}
}

func TestCountersRewriteWhenPortsChange(t *testing.T) {
	t.Parallel()
	var calls []string
	accounting := fakeNFT(t, fullListing, &calls)

	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatalf("initial calls = %d", len(calls))
	}

	// Steady state: 1 call.
	calls = nil
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("steady-state calls = %q", calls)
	}

	// Port added: triggers rewrite (2 calls).
	calls = nil
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443, 20001}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || !strings.HasPrefix(calls[0], "-f /dev/stdin|"+Script([]uint16{443, 20001})) {
		t.Fatalf("add port calls = %q", calls)
	}

	// Port removed: triggers rewrite (2 calls).
	calls = nil
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{20001}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || !strings.HasPrefix(calls[0], "-f /dev/stdin|"+Script([]uint16{20001})) {
		t.Fatalf("remove port calls = %q", calls)
	}

	// Back to steady state for the new port set: 1 call.
	calls = nil
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{20001}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != "-a list table inet portolan|" {
		t.Fatalf("post-change steady-state calls = %q", calls)
	}
}

func TestCountersSelfHealOnExternalTableDeletion(t *testing.T) {
	t.Parallel()
	binary := filepath.Join(t.TempDir(), "nft")
	if err := os.WriteFile(binary, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	var calls []string
	deleted := false
	currentListing := fullListing
	accounting := &Accounting{
		Binary: binary,
		Run: func(_ context.Context, stdin, _ string, args ...string) (string, error) {
			calls = append(calls, strings.Join(args, " "))
			if args[0] == "-f" {
				deleted = false
				currentListing = strings.Replace(fullListing, "# handle 12", "# handle 19", 1)
				return "", nil
			}
			if deleted {
				return "Error: No such file or directory", errors.New("exit status 1")
			}
			return currentListing, nil
		},
	}

	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
		t.Fatal(err)
	}

	// Simulate an external tool deleting the table.
	deleted = true
	calls = nil
	epoch, counters, err := accounting.Counters(context.Background(), "boot-1", []uint16{443})
	if err != nil {
		t.Fatal(err)
	}
	if epoch != "boot-1:19" || len(counters) != 1 || counters[0].Port != 443 {
		t.Fatalf("healed result = (%q, %#v)", epoch, counters)
	}
	wantCalls := []string{"-a list table inet portolan", "-f /dev/stdin", "-a list table inet portolan"}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("self-heal calls = %q, want %q", calls, wantCalls)
	}

	// Next unchanged tick returns to read-only fast path.
	calls = nil
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []string{"-a list table inet portolan"}) {
		t.Fatalf("post-heal calls = %q", calls)
	}
}

func TestCountersSelfHealOnExternalChainFlushAndMissingData(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		degraded string
	}{
		{
			name: "flushed input chain",
			degraded: `table inet portolan { # handle 12
	counter rx_443 { # handle 3
		packets 120 bytes 98765
	}
	counter tx_443 { # handle 4
		packets 240 bytes 1234567
	}
	chain input { # handle 1
		type filter hook input priority filter + 10; policy accept;
	}
	chain output { # handle 2
		type filter hook output priority filter + 10; policy accept;
		counter name tcp sport map { 443 : "tx_443" } # handle 9
		counter name udp sport map { 443 : "tx_443" } # handle 10
	}
}
`,
		},
		{
			name: "flushed output chain",
			degraded: `table inet portolan { # handle 12
	counter rx_443 { # handle 3
		packets 120 bytes 98765
	}
	counter tx_443 { # handle 4
		packets 240 bytes 1234567
	}
	chain input { # handle 1
		type filter hook input priority filter + 10; policy accept;
		counter name tcp dport map { 443 : "rx_443" } # handle 7
		counter name udp dport map { 443 : "rx_443" } # handle 8
	}
	chain output { # handle 2
		type filter hook output priority filter + 10; policy accept;
	}
}
`,
		},
		{
			name: "missing udp rule in input",
			degraded: `table inet portolan { # handle 12
	counter rx_443 { # handle 3
		packets 120 bytes 98765
	}
	counter tx_443 { # handle 4
		packets 240 bytes 1234567
	}
	chain input { # handle 1
		type filter hook input priority filter + 10; policy accept;
		counter name tcp dport map { 443 : "rx_443" } # handle 7
	}
	chain output { # handle 2
		type filter hook output priority filter + 10; policy accept;
		counter name tcp sport map { 443 : "tx_443" } # handle 9
		counter name udp sport map { 443 : "tx_443" } # handle 10
	}
}
`,
		},
		{
			name: "missing tracked counter",
			degraded: `table inet portolan { # handle 12
	counter rx_443 { # handle 3
		packets 120 bytes 98765
	}
	chain input { # handle 1
		type filter hook input priority filter + 10; policy accept;
		counter name tcp dport map { 443 : "rx_443" } # handle 7
		counter name udp dport map { 443 : "rx_443" } # handle 8
	}
	chain output { # handle 2
		type filter hook output priority filter + 10; policy accept;
		counter name tcp sport map { 443 : "tx_443" } # handle 9
		counter name udp sport map { 443 : "tx_443" } # handle 10
	}
}
`,
		},
		{
			name:     "missing table handle",
			degraded: strings.Replace(fullListing, "# handle 12", "", 1),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			binary := filepath.Join(t.TempDir(), "nft")
			if err := os.WriteFile(binary, nil, 0o755); err != nil {
				t.Fatal(err)
			}
			var calls []string
			degradeNextList := false
			accounting := &Accounting{
				Binary: binary,
				Run: func(_ context.Context, _ string, _ string, args ...string) (string, error) {
					calls = append(calls, strings.Join(args, " "))
					if args[0] == "-f" {
						degradeNextList = false
						return "", nil
					}
					if degradeNextList {
						return tc.degraded, nil
					}
					return fullListing, nil
				},
			}
			if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
				t.Fatal(err)
			}

			degradeNextList = true
			calls = nil
			epoch, counters, err := accounting.Counters(context.Background(), "boot-1", []uint16{443})
			if err != nil {
				t.Fatal(err)
			}
			if epoch != "boot-1:12" || len(counters) != 1 || counters[0].Port != 443 {
				t.Fatalf("healed result = (%q, %#v)", epoch, counters)
			}
			wantCalls := []string{"-a list table inet portolan", "-f /dev/stdin", "-a list table inet portolan"}
			if !reflect.DeepEqual(calls, wantCalls) {
				t.Fatalf("self-heal calls = %q, want %q", calls, wantCalls)
			}
		})
	}
}

func TestAccountingBinaryPathCaching(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	binaryA := filepath.Join(dir, "nft-a")
	binaryB := filepath.Join(dir, "nft-b")
	if err := os.WriteFile(binaryA, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binaryB, nil, 0o755); err != nil {
		t.Fatal(err)
	}

	var ranNames []string
	failNotExist := false
	accounting := &Accounting{
		Binary: binaryA,
		Run: func(_ context.Context, _ string, name string, args ...string) (string, error) {
			ranNames = append(ranNames, name)
			if failNotExist {
				return "", os.ErrNotExist
			}
			if args[0] == "-a" {
				return fullListing, nil
			}
			return "", nil
		},
	}

	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
		t.Fatal(err)
	}
	// Remove binaryA from disk: the cached path should still be reused without re-statting.
	if err := os.Remove(binaryA); err != nil {
		t.Fatal(err)
	}
	ranNames = nil
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
		t.Fatalf("expected cached binary path to be reused: %v", err)
	}
	if !reflect.DeepEqual(ranNames, []string{binaryA}) {
		t.Fatalf("ran binaries = %q", ranNames)
	}

	// Execution failing with os.ErrNotExist clears the cache; re-resolution detects missing binary.
	failNotExist = true
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); !errors.Is(err, ErrNFTMissing) {
		t.Fatalf("expected ErrNFTMissing after os.ErrNotExist invalidation, got %v", err)
	}

	// ErrNFTMissing is not cached: reinstalling the binary allows the next call to succeed.
	failNotExist = false
	if err := os.WriteFile(binaryA, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
		t.Fatalf("expected reinstalled binary to be detected: %v", err)
	}

	// Changing Accounting.Binary invalidates the cached path and resolves the new binary.
	accounting.Binary = binaryB
	ranNames = nil
	if _, _, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ranNames, []string{binaryB}) {
		t.Fatalf("expected new binary %q, got %q", binaryB, ranNames)
	}
}

func BenchmarkAccountingCountersSteadyState(b *testing.B) {
	binary := filepath.Join(b.TempDir(), "nft")
	if err := os.WriteFile(binary, nil, 0o755); err != nil {
		b.Fatal(err)
	}
	accounting := &Accounting{
		Binary: binary,
		Run: func(_ context.Context, _ string, _ string, args ...string) (string, error) {
			if args[0] == "-a" {
				return fullListing, nil
			}
			return "", nil
		},
	}
	ports := []uint16{443, 20001}
	ctx := context.Background()
	if _, _, err := accounting.Counters(ctx, "boot-1", ports); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := accounting.Counters(ctx, "boot-1", ports); err != nil {
			b.Fatal(err)
		}
	}
}
