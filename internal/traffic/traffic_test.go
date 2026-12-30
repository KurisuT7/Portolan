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
	present := output != ""
	return &Accounting{Binary: binary, Run: func(_ context.Context, stdin, _ string, args ...string) (string, error) {
		*calls = append(*calls, strings.Join(args, " ")+"|"+stdin)
		switch args[0] {
		case "-a":
			if !present {
				return "Error: No such file or directory", errors.New("exit status 1")
			}
			return output, nil
		case "-f":
			present = true
			return "", nil
		case "delete":
			if !present {
				return "Error: No such file or directory", errors.New("exit status 1")
			}
			present = false
			return "", nil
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
	if len(calls) != 3 ||
		calls[0] != "-a list table inet portolan|" ||
		calls[1] != "-f /dev/stdin|"+Script([]uint16{443, 9000}) ||
		calls[2] != "-a list table inet portolan|" {
		t.Fatalf("nft calls = %q", calls)
	}
}

func TestCountersDeleteStaleCountersAndEmptyTable(t *testing.T) {
	t.Parallel()
	var calls []string
	// Table starts absent on a fresh host without Portolan ports.
	accounting := fakeNFT(t, "", &calls)
	if _, counters, err := accounting.Counters(context.Background(), "boot-1", nil); err != nil || counters != nil {
		t.Fatalf("counters=%v err=%v calls=%q", counters, err, calls)
	}
	if len(calls) != 1 || calls[0] != "-a list table inet portolan|" {
		t.Fatalf("expected single read-only probe when table is absent, got %q", calls)
	}
	// Subsequent zero-port poll skips nft completely once table is known absent.
	calls = nil
	if _, counters, err := accounting.Counters(context.Background(), "boot-1", nil); err != nil || counters != nil || len(calls) != 0 {
		t.Fatalf("expected zero nft calls after table known absent: counters=%v err=%v calls=%q", counters, err, calls)
	}

	// Simulate an existing table with rx_443, tx_443, and stale rx_9000 when polling only port 443.
	calls = nil
	accounting = fakeNFT(t, listing, &calls)
	if _, counters, err := accounting.Counters(context.Background(), "boot-1", []uint16{443}); err != nil || len(counters) != 1 {
		t.Fatalf("counters=%v err=%v", counters, err)
	}
	if len(calls) != 3 || !strings.Contains(calls[1], "delete counter inet portolan rx_9000\n") || strings.Contains(calls[1], "delete counter inet portolan rx_443") {
		t.Fatalf("stale counter was not deleted atomically: %q", calls)
	}

	// Removing the last port deletes table inet portolan instead of leaving empty chains behind.
	calls = nil
	if _, counters, err := accounting.Counters(context.Background(), "boot-1", nil); err != nil || counters != nil {
		t.Fatalf("counters=%v err=%v", counters, err)
	}
	if len(calls) != 1 || calls[0] != "delete table inet portolan|" {
		t.Fatalf("nft calls on zero ports = %q, want delete table", calls)
	}
	calls = nil
	if _, counters, err := accounting.Counters(context.Background(), "boot-1", nil); err != nil || counters != nil || len(calls) != 0 {
		t.Fatalf("expected no nft calls after table deletion, got %q", calls)
	}
}

func TestCountersRestartWithZeroPortsDeletesPreExistingTable(t *testing.T) {
	t.Parallel()
	var calls []string
	// Fresh Accounting instance (tableUnknown) when table already exists in kernel.
	restarted := fakeNFT(t, listing, &calls)
	if _, counters, err := restarted.Counters(context.Background(), "boot-1", nil); err != nil || counters != nil {
		t.Fatalf("counters=%v err=%v", counters, err)
	}
	if len(calls) != 2 || calls[0] != "-a list table inet portolan|" || calls[1] != "delete table inet portolan|" {
		t.Fatalf("restart zero-port cleanup calls = %q", calls)
	}

	// Zero ports with missing nft binary returns nil without error.
	noNFT := &Accounting{Binary: filepath.Join(t.TempDir(), "missing-nft")}
	if epoch, counters, err := noNFT.Counters(context.Background(), "boot-1", nil); err != nil || epoch != "" || counters != nil {
		t.Fatalf("missing nft on zero ports = (%q, %v, %v)", epoch, counters, err)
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

func TestReportWithPortErrorPreservesInterfacesWithoutTouchingNFT(t *testing.T) {
	t.Parallel()
	root := procFixture(t, map[string]string{
		"sys/kernel/random/boot_id": "boot-42\n",
		"net/dev":                   netDev,
		"net/route":                 ipv4Routes,
		"net/ipv6_route":            ipv6Routes,
	})
	var calls []string
	accounting := fakeNFT(t, listing, &calls)
	if _, _, err := accounting.Counters(context.Background(), "boot-42", []uint16{443}); err != nil {
		t.Fatal(err)
	}
	calls = nil

	collector := Collector{ProcRoot: root, Accounting: accounting}
	report := collector.ReportWithPortError(model.TrafficPortsFailed)
	if len(calls) != 0 {
		t.Fatalf("ReportWithPortError unexpectedly invoked nft: %q", calls)
	}
	if report.BootID != "boot-42" || report.PortError != model.TrafficPortsFailed || report.PortEpoch != "" || report.Ports == nil || len(report.Ports) != 0 {
		t.Fatalf("unexpected report: %#v", report)
	}
	wantInterfaces := []model.InterfaceTraffic{{Name: "eth0", RX: 9876543210, TX: 1234567890}, {Name: "wg0", RX: 4000, TX: 3000}}
	if !reflect.DeepEqual(report.Interfaces, wantInterfaces) {
		t.Fatalf("interfaces = %#v, want %#v", report.Interfaces, wantInterfaces)
	}
	if err := report.Validate(); err != nil {
		t.Fatalf("report is not acceptable to the panel: %v", err)
	}
}
