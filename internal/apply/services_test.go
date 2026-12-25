package apply

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/model"
)

func TestMain(m *testing.M) {
	settleDelay = 0
	listenTimeout, listenPoll = 0, 0
	os.Exit(m.Run())
}

const runningUnit = "ActiveState=active\nSubState=running\nMainPID=42"

func recordedOptions(t *testing.T) (Options, *[]string) {
	t.Helper()
	var calls []string
	o := Options{RuntimeRoot: t.TempDir(), RunCommand: func(_ context.Context, _ string, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "show" {
			return runningUnit, nil
		}
		return "", nil
	}}
	if err := defaultsAndValidate(&o); err != nil {
		t.Fatal(err)
	}
	return o, &calls
}

func releaseFixture(t *testing.T, o Options, name string, forwards ...model.Forward) string {
	t.Helper()
	path := filepath.Join(o.RuntimeRoot, name)
	if err := writeRelease(path, agentproto.SyncPayload{Revision: 1, Forwards: forwards}, o); err != nil {
		t.Fatal(err)
	}
	return path
}

func realmForward(id string, port uint16) model.Forward {
	return model.Forward{ID: id, Name: id, ListenPort: port, TargetHost: "example.com", TargetPort: 443,
		Networks: []string{"tcp", "udp"}, Enabled: true, Engine: model.ForwardRealm}
}

// procFixture creates a /proc layout in which pid 42 holds the given socket
// inodes and the network tables contain the given lines.
func procFixture(tb testing.TB, inodes []string, tables map[string][]string) string {
	tb.Helper()
	root := tb.TempDir()
	fd := filepath.Join(root, "42", "fd")
	if err := os.MkdirAll(fd, 0o700); err != nil {
		tb.Fatal(err)
	}
	for index, inode := range inodes {
		if err := os.Symlink("socket:["+inode+"]", filepath.Join(fd, strconv.Itoa(3+index))); err != nil {
			tb.Skipf("symlink unavailable: %v", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "net"), 0o700); err != nil {
		tb.Fatal(err)
	}
	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	for name, lines := range tables {
		if err := os.WriteFile(filepath.Join(root, "net", name), []byte(strings.Join(append([]string{header}, lines...), "\n")+"\n"), 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	return root
}

func procNetLine(slot int, ipv6 bool, port uint16, state, inode string) string {
	addr := "00000000"
	if ipv6 {
		addr = "00000000000000000000000000000000"
	}
	return fmt.Sprintf("%4d: %s:%04X %s:0000 %s 00000000:00000000 00:00000000 00000000 998 0 %s 1 0000000000000000",
		slot, addr, port, addr, state, inode)
}

func TestPlanOnlyChangesAffectedServices(t *testing.T) {
	o, calls := recordedOptions(t)
	a, b := realmForward("a", 20001), realmForward("b", 20002)
	sing := realmForward("sing", 20003)
	sing.Engine = model.ForwardSingBox
	before := releaseFixture(t, o, "before", a, b, sing)
	a.TargetPort = 8443
	after := releaseFixture(t, o, "after", a, b, sing)
	plan, recovers, err := planServices(context.Background(), o, before, after)
	if err != nil {
		t.Fatal(err)
	}
	if want := []serviceChange{{unit: "portolan-realm@a.service", before: true, after: true}}; !reflect.DeepEqual(plan, want) || len(recovers) != 0 {
		t.Fatalf("plan = %#v, recovers = %#v, want %#v", plan, recovers, want)
	}
	if err := activateServices(context.Background(), o, plan, nil); err != nil {
		t.Fatal(err)
	}
	for _, call := range *calls {
		if strings.HasPrefix(call, "show ") {
			continue
		}
		if strings.Contains(call, "@b.") || strings.Contains(call, "sing-box") {
			t.Fatalf("unrelated service touched: %s", call)
		}
	}
	plan, recovers, err = planServices(context.Background(), o, after, after)
	if err != nil || len(plan) != 0 || len(recovers) != 0 {
		t.Fatalf("identical snapshot: changes=%#v recovers=%#v err=%v", plan, recovers, err)
	}
}

func TestPlanRecoversStoppedFailedAndFlappingUnchangedUnits(t *testing.T) {
	o, _ := recordedOptions(t)
	healthy := realmForward("healthy", 20001)
	stopped := realmForward("stopped", 20002)
	failed := realmForward("failed", 20003)
	flapping := realmForward("flapping", 20004)
	release := releaseFixture(t, o, "release", healthy, stopped, failed, flapping)

	var calls []string
	states := map[string]string{
		"portolan-realm@healthy.service":  runningUnit,
		"portolan-realm@stopped.service":  "ActiveState=inactive\nSubState=dead\nMainPID=0",
		"portolan-realm@failed.service":   "ActiveState=failed\nSubState=failed\nMainPID=0",
		"portolan-realm@flapping.service": "ActiveState=activating\nSubState=auto-restart\nMainPID=0",
	}
	o.RunCommand = func(_ context.Context, _ string, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		unit := args[len(args)-1]
		switch args[0] {
		case "show":
			return states[unit], nil
		case "stop":
			states[unit] = "ActiveState=inactive\nSubState=dead\nMainPID=0"
			return "", nil
		case "reset-failed":
			// Non-failed units may fail reset-failed; recovery must ignore it.
			if unit == "portolan-realm@stopped.service" {
				return "Unit not failed", errors.New("exit status 1")
			}
			return "", nil
		case "enable":
			states[unit] = runningUnit
			return "", nil
		default:
			return "", nil
		}
	}

	changes, recovers, err := planServices(context.Background(), o, release, release)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("unexpected changes: %#v", changes)
	}
	want := []serviceRecovery{
		{unit: "portolan-realm@failed.service", state: unitStatus{active: "failed", sub: "failed"}},
		{unit: "portolan-realm@flapping.service", state: unitStatus{active: "activating", sub: "auto-restart"}},
		{unit: "portolan-realm@stopped.service", state: unitStatus{active: "inactive", sub: "dead"}},
	}
	if !reflect.DeepEqual(recovers, want) {
		t.Fatalf("recovers = %#v, want %#v", recovers, want)
	}
	if err := recoverServices(context.Background(), o, recovers, nil); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(calls, "\n")
	for _, expected := range []string{
		"stop portolan-realm@failed.service",
		"reset-failed portolan-realm@failed.service",
		"enable --now portolan-realm@failed.service",
		"stop portolan-realm@flapping.service",
		"reset-failed portolan-realm@flapping.service",
		"enable --now portolan-realm@flapping.service",
		"reset-failed portolan-realm@stopped.service",
		"enable --now portolan-realm@stopped.service",
	} {
		if !strings.Contains(joined, expected) {
			t.Errorf("missing %q in calls:\n%s", expected, joined)
		}
	}
	for _, call := range calls {
		if call == "stop portolan-realm@stopped.service" {
			t.Errorf("inactive/dead unit should not be stopped before start: %s", call)
		}
		if !strings.HasPrefix(call, "show ") && strings.Contains(call, "@healthy.") {
			t.Errorf("healthy unchanged unit was touched: %s", call)
		}
	}

	// SkipServiceActions must not query systemd or schedule recovery.
	calls = nil
	o.SkipServiceActions = true
	changes, recovers, err = planServices(context.Background(), o, release, release)
	if err != nil || len(changes) != 0 || len(recovers) != 0 || len(calls) != 0 {
		t.Fatalf("SkipServiceActions changes=%#v recovers=%#v calls=%v err=%v", changes, recovers, calls, err)
	}
}

func TestRecoverServicesStopsFailedUnitAndContinuesOtherRecoveries(t *testing.T) {
	o, _ := recordedOptions(t)
	var calls []string
	brokenShows := 0
	o.RunCommand = func(_ context.Context, _ string, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		unit := args[len(args)-1]
		if args[0] == "show" && unit == "portolan-realm@broken.service" {
			brokenShows++
			if brokenShows == 1 {
				return runningUnit, nil
			}
			return "ActiveState=activating\nSubState=auto-restart\nMainPID=0", nil
		}
		if args[0] == "show" {
			return runningUnit, nil
		}
		return "", nil
	}

	recovers := []serviceRecovery{
		{unit: "portolan-realm@broken.service", state: unitStatus{active: "activating", sub: "auto-restart"}},
		{unit: "portolan-realm@good.service", state: unitStatus{active: "inactive", sub: "dead"}},
	}
	err := recoverServices(context.Background(), o, recovers, nil)
	if err == nil || !strings.Contains(err.Error(), "portolan-realm@broken.service") {
		t.Fatalf("expected error for broken recovery, got %v", err)
	}
	var brokenStops int
	for _, call := range calls {
		if call == "stop portolan-realm@broken.service" {
			brokenStops++
		}
	}
	if brokenStops != 2 {
		t.Fatalf("broken unit stops = %d, want 2 (before start and after failure); calls=%v", brokenStops, calls)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "enable --now portolan-realm@good.service") {
		t.Fatalf("remaining recovery was skipped: %v", calls)
	}
}

func TestActivateServicesStopsAlreadyRunningAddedUnit(t *testing.T) {
	t.Run("stops active unit when before is false", func(t *testing.T) {
		o, calls := recordedOptions(t)
		if err := activateServices(context.Background(), o, []serviceChange{{unit: "portolan-sing-box.service", before: false, after: true}}, nil); err != nil {
			t.Fatal(err)
		}
		wantPrefix := []string{
			"show --property=ActiveState,SubState,MainPID portolan-sing-box.service",
			"stop portolan-sing-box.service",
			"reset-failed portolan-sing-box.service",
			"enable --now portolan-sing-box.service",
		}
		if len(*calls) < len(wantPrefix) || !reflect.DeepEqual((*calls)[:len(wantPrefix)], wantPrefix) {
			t.Fatalf("calls = %v, want prefix %v", *calls, wantPrefix)
		}
	})

	t.Run("skips stop for inactive dead unit when before is false", func(t *testing.T) {
		o, _ := recordedOptions(t)
		var calls []string
		enabled := false
		o.RunCommand = func(_ context.Context, _ string, args ...string) (string, error) {
			calls = append(calls, strings.Join(args, " "))
			switch args[0] {
			case "enable":
				enabled = true
			case "show":
				if !enabled {
					return "ActiveState=inactive\nSubState=dead\nMainPID=0", nil
				}
				return runningUnit, nil
			}
			return "", nil
		}
		if err := activateServices(context.Background(), o, []serviceChange{{unit: "portolan-sing-box.service", before: false, after: true}}, nil); err != nil {
			t.Fatal(err)
		}
		for _, call := range calls {
			if strings.HasPrefix(call, "stop ") {
				t.Fatalf("inactive/dead added unit was stopped: %v", calls)
			}
		}
	})
}

func TestRestartUnitsResetsFailedStateBeforeRestarting(t *testing.T) {
	o, _ := recordedOptions(t)
	var calls []string
	o.RunCommand = func(_ context.Context, _ string, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		switch args[0] {
		case "reset-failed":
			return "not failed", errors.New("exit status 1")
		case "show":
			return runningUnit, nil
		default:
			return "", nil
		}
	}
	if err := restartUnits(context.Background(), o, []string{"portolan-sing-box.service"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(calls) < 2 || calls[0] != "reset-failed portolan-sing-box.service" || calls[1] != "restart portolan-sing-box.service" {
		t.Fatalf("unexpected restart sequence: %v", calls)
	}
}

func TestPortSwapStopsAllChangedListenersBeforeStarting(t *testing.T) {
	o, calls := recordedOptions(t)
	plan := []serviceChange{
		{unit: "a", before: true, after: true},
		{unit: "b", before: true, after: true},
		{unit: "removed", before: true, after: false},
		{unit: "added", before: false, after: true},
	}
	if err := activateServices(context.Background(), o, plan, nil); err != nil {
		t.Fatal(err)
	}
	wantPrefix := []string{"stop a", "stop b", "stop removed"}
	if !reflect.DeepEqual((*calls)[:3], wantPrefix) {
		t.Fatalf("unsafe activation order: %v", *calls)
	}
	if !strings.Contains(strings.Join(*calls, "\n"), "show --property=ActiveState,SubState,MainPID added") {
		t.Fatal("missing Realm status check")
	}
}

func TestActivationRejectsServiceThatDoesNotStayRunning(t *testing.T) {
	for name, settled := range map[string]string{
		"exited":     "ActiveState=inactive\nSubState=dead\nMainPID=0",
		"restarted":  "ActiveState=active\nSubState=running\nMainPID=43",
		"restarting": "ActiveState=activating\nSubState=auto-restart\nMainPID=0",
	} {
		t.Run(name, func(t *testing.T) {
			o, _ := recordedOptions(t)
			enabled := false
			shows := 0
			o.RunCommand = func(_ context.Context, _ string, args ...string) (string, error) {
				if args[0] == "enable" {
					enabled = true
					return "", nil
				}
				if args[0] != "show" {
					return "", nil
				}
				if !enabled {
					return "ActiveState=inactive\nSubState=dead\nMainPID=0", nil
				}
				shows++
				if shows == 1 {
					return runningUnit, nil
				}
				return settled, nil
			}
			err := activateServices(context.Background(), o, []serviceChange{{unit: "portolan-sing-box.service", before: false, after: true}}, nil)
			if err == nil || !strings.Contains(err.Error(), "did not stay running") {
				t.Fatalf("unstable service accepted: %v", err)
			}
		})
	}
}

func TestActivationRequiresOwnedListeners(t *testing.T) {
	tcp := "   0: 00000000000000000000000000000000:4E21 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000   998        0 1001 1 0000000000000000 100 0 0 10 0"
	udp := " 1: 00000000000000000000000000000000:4E21 00000000000000000000000000000000:0000 07 00000000:00000000 00:00000000 00000000   998        0 1002 2 0000000000000000 0"
	foreign := " 1: 00000000000000000000000000000000:4E21 00000000000000000000000000000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 2002 2 0000000000000000 0"
	unit := "portolan-realm@a.service"
	listeners := map[string][]listener{unit: {{"tcp", 20001}, {"udp", 20001}}}
	plan := []serviceChange{{unit: unit, before: false, after: true}}

	o, _ := recordedOptions(t)
	o.ProcRoot = procFixture(t, []string{"1001", "1002"}, map[string][]string{"tcp6": {tcp}, "udp6": {udp}})
	if err := activateServices(context.Background(), o, plan, listeners); err != nil {
		t.Fatalf("owned listeners rejected: %v", err)
	}

	// Realm keeps running when only one of its bind tasks fails, and the port
	// may be held by an unrelated process.
	o.ProcRoot = procFixture(t, []string{"1001"}, map[string][]string{"tcp6": {tcp}, "udp6": {foreign}})
	err := activateServices(context.Background(), o, plan, listeners)
	if err == nil || !strings.Contains(err.Error(), "is not listening on udp port 20001") {
		t.Fatalf("missing UDP socket accepted: %v", err)
	}
}

func TestMissingListenerMatchesMultipleNetworksAndAddressFamilies(t *testing.T) {
	inodes := []string{"1001", "1002", "1003", "1004", "1005"}
	root := procFixture(t, inodes, map[string][]string{
		"tcp": {
			"malformed short line",
			"   0: 00000000:ZZZZ 00000000:0000 0A 00000000:00000000 00:00000000 00000000 998 0 1001 1 0000000000000000",
			procNetLine(1, false, 20001, "0A", "1001"),
			procNetLine(2, false, 20005, "01", "1005"), // established, not listening
		},
		"tcp6": {
			procNetLine(0, true, 20002, "0A", "1002"),
			procNetLine(1, true, 20006, "0A", "9999"), // owned by another process
		},
		"udp": {
			procNetLine(0, false, 20003, "07", "1003"),
		},
		"udp6": {
			procNetLine(0, true, 20004, "01", "1004"),
		},
	})

	all := []listener{
		{"tcp", 20001},
		{"tcp", 20002},
		{"udp", 20003},
		{"udp", 20004},
	}
	missing, err := missingListener(root, 42, all)
	if err != nil || missing != nil {
		t.Fatalf("all owned listeners = (%#v, %v), want (nil, nil)", missing, err)
	}

	// Empty expected returns early without inspecting procfs.
	missing, err = missingListener(filepath.Join(root, "does-not-exist"), 42, nil)
	if err != nil || missing != nil {
		t.Fatalf("empty expected = (%#v, %v), want (nil, nil)", missing, err)
	}

	// Returns the first missing listener (non-listening TCP state 01 is ignored).
	withMissing := []listener{
		{"tcp", 20001},
		{"tcp", 20005},
		{"tcp", 20006},
	}
	missing, err = missingListener(root, 42, withMissing)
	if err != nil || missing == nil || *missing != (listener{"tcp", 20005}) {
		t.Fatalf("non-listening TCP = (%#v, %v), want tcp:20005", missing, err)
	}

	// Foreign-owned socket is reported missing.
	missing, err = missingListener(root, 42, []listener{{"tcp", 20006}, {"udp", 20003}})
	if err != nil || missing == nil || *missing != (listener{"tcp", 20006}) {
		t.Fatalf("foreign TCP = (%#v, %v), want tcp:20006", missing, err)
	}
}

func TestMissingListenerHandlesMissingAddressFamiliesAndReadErrors(t *testing.T) {
	t.Run("ipv4-only host", func(t *testing.T) {
		root := procFixture(t, []string{"1001", "1002"}, map[string][]string{
			"tcp": {procNetLine(0, false, 20001, "0A", "1001")},
			"udp": {procNetLine(0, false, 20002, "07", "1002")},
		})
		missing, err := missingListener(root, 42, []listener{{"tcp", 20001}, {"udp", 20002}})
		if err != nil || missing != nil {
			t.Fatalf("ipv4-only = (%#v, %v), want (nil, nil)", missing, err)
		}
	})

	t.Run("ipv6-only host", func(t *testing.T) {
		root := procFixture(t, []string{"1001", "1002"}, map[string][]string{
			"tcp6": {procNetLine(0, true, 20001, "0A", "1001")},
			"udp6": {procNetLine(0, true, 20002, "07", "1002")},
		})
		missing, err := missingListener(root, 42, []listener{{"tcp", 20001}, {"udp", 20002}})
		if err != nil || missing != nil {
			t.Fatalf("ipv6-only = (%#v, %v), want (nil, nil)", missing, err)
		}
	})

	t.Run("no net tables present", func(t *testing.T) {
		root := procFixture(t, []string{"1001"}, nil)
		missing, err := missingListener(root, 42, []listener{{"tcp", 20001}})
		if err != nil || missing == nil || *missing != (listener{"tcp", 20001}) {
			t.Fatalf("no tables = (%#v, %v), want tcp:20001", missing, err)
		}
	})

	t.Run("non-ENOENT read error is propagated", func(t *testing.T) {
		root := procFixture(t, []string{"1001"}, nil)
		if err := os.Mkdir(filepath.Join(root, "net", "tcp"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := missingListener(root, 42, []listener{{"tcp", 20001}}); err == nil {
			t.Fatal("expected read error for directory at proc/net/tcp")
		}
	})
}

func BenchmarkMissingListener(b *testing.B) {
	const (
		listenerCount = 50
		hostSockets   = 2000
	)
	var (
		inodes   []string
		expected []listener
		tcp      []string
		tcp6     []string
		udp      []string
		udp6     []string
	)
	for i := range hostSockets {
		inode := strconv.Itoa(50000 + i)
		port := uint16(30000 + (i % 10000))
		tcp = append(tcp, procNetLine(i, false, port, "01", inode))
		tcp6 = append(tcp6, procNetLine(i, true, port, "01", inode))
		udp = append(udp, procNetLine(i, false, port, "07", inode))
		udp6 = append(udp6, procNetLine(i, true, port, "07", inode))
	}
	for i := range listenerCount {
		port := uint16(20000 + i)
		tcpInode := strconv.Itoa(1000 + i*2)
		udpInode := strconv.Itoa(1001 + i*2)
		inodes = append(inodes, tcpInode, udpInode)
		expected = append(expected, listener{"tcp", port}, listener{"udp", port})
		if i%2 == 0 {
			tcp = append(tcp, procNetLine(hostSockets+i, false, port, "0A", tcpInode))
			udp = append(udp, procNetLine(hostSockets+i, false, port, "07", udpInode))
		} else {
			tcp6 = append(tcp6, procNetLine(hostSockets+i, true, port, "0A", tcpInode))
			udp6 = append(udp6, procNetLine(hostSockets+i, true, port, "07", udpInode))
		}
	}
	root := procFixture(b, inodes, map[string][]string{
		"tcp":  tcp,
		"tcp6": tcp6,
		"udp":  udp,
		"udp6": udp6,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		missing, err := missingListener(root, 42, expected)
		if err != nil || missing != nil {
			b.Fatalf("missingListener = (%#v, %v), want (nil, nil)", missing, err)
		}
	}
}

func TestActivationWaitsForSlowListeners(t *testing.T) {
	tcp := "   0: 00000000000000000000000000000000:4E21 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000   998        0 1001 1 0000000000000000 100 0 0 10 0"
	unit := "portolan-sing-box.service"
	listeners := map[string][]listener{unit: {{"tcp", 20001}}}
	listenTimeout = time.Minute
	t.Cleanup(func() { listenTimeout = 0 })

	o, _ := recordedOptions(t)
	o.ProcRoot = procFixture(t, []string{"1001"}, map[string][]string{"tcp6": {}})
	enabled := false
	shows := 0
	o.RunCommand = func(_ context.Context, _ string, args ...string) (string, error) {
		if args[0] == "enable" {
			enabled = true
			return "", nil
		}
		if args[0] != "show" {
			return "", nil
		}
		if !enabled {
			return "ActiveState=inactive\nSubState=dead\nMainPID=0", nil
		}
		// The core binds its port only after a few status checks.
		if shows++; shows == 3 {
			table := filepath.Join(o.ProcRoot, "net", "tcp6")
			data, _ := os.ReadFile(table)
			if err := os.WriteFile(table, append(data, []byte(tcp+"\n")...), 0o600); err != nil {
				return "", err
			}
		}
		return runningUnit, nil
	}
	if err := activateServices(context.Background(), o, []serviceChange{{unit: unit, before: false, after: true}}, listeners); err != nil {
		t.Fatalf("slow listener rejected: %v", err)
	}
	if shows < 3 {
		t.Fatalf("listener checked %d times", shows)
	}
}

func TestExpectedListenersFollowEnginesAndNetworks(t *testing.T) {
	o, _ := recordedOptions(t)
	sing := realmForward("sing", 30001)
	sing.Engine = model.ForwardSingBox
	sing.Networks = []string{"udp"}
	disabled := realmForward("off", 30002)
	disabled.Enabled = false
	stls := &model.ShadowTLSSpec{Password: "stls-password", HandshakeServer: "aws.amazon.com", HandshakePort: 443}
	payload := agentproto.SyncPayload{
		Nodes: []model.Node{
			{ID: "reality", Protocol: model.ProtocolReality, ListenPort: 443, Enabled: true},
			{ID: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 8388, Enabled: true},
			{ID: "ss-stls", Protocol: model.ProtocolShadowsocks, ListenPort: 8443, Enabled: true, ShadowTLS: stls},
			{ID: "snell", Protocol: model.ProtocolSnell, ListenPort: 6160, Enabled: true},
			{ID: "snell-stls", Protocol: model.ProtocolSnell, ListenPort: 6443, Enabled: true, ShadowTLS: stls},
			{ID: "ss-off", Protocol: model.ProtocolShadowsocks, ListenPort: 8999, Enabled: false},
		},
		Forwards: []model.Forward{realmForward("r", 30000), sing, disabled},
	}
	want := map[string][]listener{
		"portolan-sing-box.service": {
			{"tcp", 443},
			{"tcp", 8388}, {"udp", 8388},
			{"tcp", 8443}, {"udp", 8443},
			{"tcp", 6160},
			{"tcp", 6443},
			{"udp", 30001},
		},
		"portolan-realm@r.service": {{"tcp", 30000}, {"udp", 30000}},
	}
	if got := expectedListeners(o, payload); !reflect.DeepEqual(got, want) {
		t.Fatalf("listeners = %#v, want %#v", got, want)
	}
}

func TestRollbackRestoresBothEnginesAndDisablesNewInstances(t *testing.T) {
	o, calls := recordedOptions(t)
	previous := releaseFixture(t, o, "previous")
	current := releaseFixture(t, o, "candidate")
	if err := switchCurrent(o.RuntimeRoot, current); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	plan := []serviceChange{
		{unit: "sing-box", before: true, after: true},
		{unit: "realm-old", before: true, after: false},
		{unit: "realm-new", before: false, after: true},
	}
	if err := rollback(context.Background(), o, previous, plan); err != nil {
		t.Fatal(err)
	}
	target, err := filepath.EvalSymlinks(filepath.Join(o.RuntimeRoot, "current"))
	if err != nil || target != previous {
		t.Fatalf("current = %s, %v", target, err)
	}
	for _, expected := range []string{"stop realm-new", "enable --now realm-old", "enable --now sing-box", "disable realm-new"} {
		if !strings.Contains(strings.Join(*calls, "\n"), expected) {
			t.Errorf("missing %q: %v", expected, *calls)
		}
	}
}

func TestRollbackContinuesAfterIndividualFailure(t *testing.T) {
	o, _ := recordedOptions(t)
	previous := releaseFixture(t, o, "previous")
	if err := switchCurrent(o.RuntimeRoot, previous); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	var calls []string
	o.RunCommand = func(_ context.Context, _ string, args ...string) (string, error) {
		call := strings.Join(args, " ")
		calls = append(calls, call)
		if call == "enable --now broken" {
			return "", errors.New("failed")
		}
		if args[0] == "show" {
			return runningUnit, nil
		}
		return "", nil
	}
	err := rollback(context.Background(), o, previous, []serviceChange{
		{unit: "broken", before: true, after: true},
		{unit: "healthy", before: true, after: true},
	})
	if err == nil {
		t.Fatal("recovery failure was hidden")
	}
	if !strings.Contains(strings.Join(calls, "\n"), "enable --now healthy") {
		t.Fatal("other service was not restored")
	}
}

func TestFirstApplyFailureLeavesNoActiveCandidate(t *testing.T) {
	o, calls := recordedOptions(t)
	current := releaseFixture(t, o, "candidate")
	if err := switchCurrent(o.RuntimeRoot, current); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := rollback(context.Background(), o, "", []serviceChange{{unit: "new", before: false, after: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(o.RuntimeRoot, "current")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate retained: %v", err)
	}
	if want := []string{"stop new", "disable new"}; !reflect.DeepEqual(*calls, want) {
		t.Fatalf("calls: %v", *calls)
	}
}

func TestStopAndStartFailuresAreNotIgnored(t *testing.T) {
	for _, fail := range []string{"stop changed", "enable --now changed", "disable removed"} {
		t.Run(fail, func(t *testing.T) {
			o, _ := recordedOptions(t)
			o.RunCommand = func(_ context.Context, _ string, args ...string) (string, error) {
				if strings.Join(args, " ") == fail {
					return "", errors.New("failure")
				}
				if args[0] == "show" {
					return runningUnit, nil
				}
				return "", nil
			}
			if err := activateServices(context.Background(), o, []serviceChange{
				{unit: "changed", before: true, after: true},
				{unit: "removed", before: true, after: false},
			}, nil); err == nil {
				t.Fatal("failure hidden")
			}
		})
	}
}
