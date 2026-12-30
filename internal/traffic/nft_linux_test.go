//go:build linux

package traffic

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
)

// TestNFTAccountingCountsLoopbackTraffic runs against the real nft command. It
// changes the ruleset, so it only runs with PORTOLAN_NFT_TEST=1, as root in a
// network namespace of its own:
//
//	go test -c -o traffic.test ./internal/traffic
//	sudo unshare --net sh -c 'ip link set lo up && PORTOLAN_NFT_TEST=1 ./traffic.test -test.run NFT -test.v'
func TestNFTAccountingCountsLoopbackTraffic(t *testing.T) {
	if os.Getenv("PORTOLAN_NFT_TEST") != "1" {
		t.Skip("set PORTOLAN_NFT_TEST=1 to run against the real nft in a disposable network namespace")
	}
	ctx := context.Background()
	accounting := &Accounting{}
	binary, err := accounting.binary()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command(binary, "delete", "table", "inet", Table).Run() })

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	udp, err := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()

	epoch, counters, err := accounting.Counters(ctx, "boot", []uint16{port})
	if err != nil {
		t.Fatal(err)
	}
	if len(counters) != 1 || counters[0].RX != 0 || counters[0].TX != 0 || !strings.HasPrefix(epoch, "boot:") || epoch == "boot:" {
		t.Fatalf("fresh counters = %#v epoch=%q", counters, epoch)
	}

	// The client sends 200 KB and receives 50 KB back over TCP, then sends one
	// UDP datagram.
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		_, _ = io.CopyN(io.Discard, connection, 200_000)
		_, _ = connection.Write(make([]byte, 50_000))
	}()
	connection, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Write(make([]byte, 200_000)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(io.Discard, connection, 50_000); err != nil {
		t.Fatal(err)
	}
	connection.Close()
	sender, err := net.Dial("udp", udp.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Write(make([]byte, 1_000)); err != nil {
		t.Fatal(err)
	}
	sender.Close()
	time.Sleep(200 * time.Millisecond)

	again, counters, err := accounting.Counters(ctx, "boot", []uint16{port, 9})
	if err != nil {
		t.Fatal(err)
	}
	var counted model.PortTraffic
	for _, item := range counters {
		if item.Port == port {
			counted = item
		}
	}
	// Packet sizes include IP and transport headers.
	if again != epoch || counted.RX < 201_000 || counted.RX > 260_000 || counted.TX < 50_000 || counted.TX > 80_000 {
		t.Fatalf("counted %#v of %#v with epoch %q (was %q)", counted, counters, again, epoch)
	}

	// Removing port 9 deletes rx_9 and tx_9 atomically while keeping port's counters and table epoch.
	keptEpoch, kept, err := accounting.Counters(ctx, "boot", []uint16{port})
	if err != nil || keptEpoch != epoch || len(kept) != 1 || kept[0].RX < counted.RX || kept[0].TX < counted.TX {
		t.Fatalf("after removing port 9 = %#v epoch=%q (want %q) err=%v", kept, keptEpoch, epoch, err)
	}
	tableDump, err := exec.Command(binary, "-a", "list", "table", "inet", Table).CombinedOutput()
	if err != nil || strings.Contains(string(tableDump), "rx_9") || strings.Contains(string(tableDump), "tx_9") {
		t.Fatalf("stale counters for removed port 9 remained: err=%v\n%s", err, tableDump)
	}

	// External chain flush self-heals on the next poll without losing counter values.
	for _, chain := range []string{"input", "output"} {
		if output, err := exec.Command(binary, "flush", "chain", "inet", Table, chain).CombinedOutput(); err != nil {
			t.Fatalf("flush chain %s: %v: %s", chain, err, output)
		}
	}
	healedEpoch, healed, err := accounting.Counters(ctx, "boot", []uint16{port})
	if err != nil || healedEpoch != epoch || len(healed) != 1 || healed[0].RX < counted.RX {
		t.Fatalf("after external flush self-heal = %#v epoch=%q err=%v", healed, healedEpoch, err)
	}
	healedDump, err := exec.Command(binary, "-a", "list", "table", "inet", Table).CombinedOutput()
	if err != nil || !strings.Contains(string(healedDump), "tcp dport") || !strings.Contains(string(healedDump), "udp dport") {
		t.Fatalf("rules were not restored after external flush: err=%v\n%s", err, healedDump)
	}

	// A recreated table restarts the counters under a new epoch.
	if output, err := exec.Command(binary, "delete", "table", "inet", Table).CombinedOutput(); err != nil {
		t.Fatalf("delete table: %v: %s", err, output)
	}
	recreated, counters, err := accounting.Counters(ctx, "boot", []uint16{port})
	if err != nil || recreated == epoch || len(counters) != 1 || counters[0].RX != 0 {
		t.Fatalf("after recreation = %#v epoch=%q err=%v", counters, recreated, err)
	}

	// Without ports, table inet portolan is deleted completely (including empty hook chains).
	if _, counters, err := accounting.Counters(ctx, "boot", nil); err != nil || counters != nil {
		t.Fatalf("without ports = %#v err=%v", counters, err)
	}
	if output, err := exec.Command(binary, "list", "table", "inet", Table).CombinedOutput(); err == nil {
		t.Fatalf("table inet portolan still exists after removing all ports:\n%s", output)
	}

	// Simulating an Agent restart: a fresh Accounting instance with zero ports detects
	// and deletes a pre-existing table inet portolan left by a prior process.
	if _, _, err := accounting.Counters(ctx, "boot", []uint16{port}); err != nil {
		t.Fatalf("re-seed table before restart check: %v", err)
	}
	freshAfterRestart := &Accounting{}
	if _, counters, err := freshAfterRestart.Counters(ctx, "boot", nil); err != nil || counters != nil {
		t.Fatalf("fresh Accounting zero-port cleanup = %#v err=%v", counters, err)
	}
	if output, err := exec.Command(binary, "list", "table", "inet", Table).CombinedOutput(); err == nil {
		t.Fatalf("fresh Accounting did not delete stale table after restart:\n%s", output)
	}
}
