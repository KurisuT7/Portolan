package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/vault"
)

type trafficFixture struct {
	store    *Store
	server   string
	node     string
	forward  string
	baseTime time.Time
}

func newTrafficFixture(t *testing.T) trafficFixture {
	t.Helper()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "traffic.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Edge", Address: "203.0.113.20"})
	if err != nil {
		t.Fatal(err)
	}
	node, err := database.CreateNode(ctx, model.Node{
		ServerID: server.ID, Name: "SS", Protocol: model.ProtocolShadowsocks, ListenPort: 24443, Enabled: true,
		SS: &model.SSSpec{Method: "2022-blake3-aes-128-gcm", Password: "MDEyMzQ1Njc4OWFiY2RlZg=="},
	}, "2022-blake3-aes-128-gcm")
	if err != nil {
		t.Fatal(err)
	}
	forward, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "Entrance", ListenPort: 30443, Networks: []string{"tcp"},
		TargetHost: "198.51.100.30", TargetPort: 443, Engine: model.ForwardRealm, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return trafficFixture{store: database, server: server.ID, node: node.ID, forward: forward.ID,
		baseTime: time.Date(2026, 10, 6, 9, 59, 40, 0, time.UTC)}
}

func report(boot string, interfaceRX, interfaceTX uint64, ports ...model.PortTraffic) model.TrafficReport {
	if ports == nil {
		ports = []model.PortTraffic{}
	}
	return model.TrafficReport{
		BootID: boot, Interfaces: []model.InterfaceTraffic{{Name: "eth0", RX: interfaceRX, TX: interfaceTX}},
		PortEpoch: boot + ":7", Ports: ports,
	}
}

func (f trafficFixture) summary(t *testing.T, now time.Time) map[string]TrafficItem {
	t.Helper()
	summary, err := f.store.trafficSummaryAt(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	items := map[string]TrafficItem{}
	for _, item := range summary.Items {
		items[item.Kind+":"+item.ID] = item
	}
	return items
}

func TestTrafficCountsDeltasPerServerNodeAndForward(t *testing.T) {
	t.Parallel()
	f := newTrafficFixture(t)
	ctx := context.Background()
	first := f.baseTime
	if err := f.store.saveTrafficAt(ctx, f.server, report("boot-a", 1_000_000, 2_000_000,
		model.PortTraffic{Port: 24443, RX: 10_000, TX: 50_000},
		model.PortTraffic{Port: 30443, RX: 0, TX: 0},
		model.PortTraffic{Port: 9999, RX: 7, TX: 7}), first); err != nil {
		t.Fatal(err)
	}
	// The first report is only a baseline: earlier traffic cannot be placed in time.
	if items := f.summary(t, first); items["server:"+f.server].RX != 0 || items["node:"+f.node].RX != 0 {
		t.Fatalf("baseline counted traffic: %#v", items)
	}
	second := first.Add(30 * time.Second)
	if err := f.store.saveTrafficAt(ctx, f.server, report("boot-a", 1_300_000, 2_600_000,
		model.PortTraffic{Port: 24443, RX: 40_000, TX: 110_000},
		model.PortTraffic{Port: 30443, RX: 3_000, TX: 9_000},
		model.PortTraffic{Port: 9999, RX: 70, TX: 70}), second); err != nil {
		t.Fatal(err)
	}
	items := f.summary(t, second)
	server := items["server:"+f.server]
	if server.RX != 300_000 || server.TX != 600_000 || server.RXRate != 10_000 || server.TXRate != 20_000 || !server.ReportedAt.Equal(second) ||
		!server.Since.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("server item = %#v", server)
	}
	if node := items["node:"+f.node]; node.RX != 30_000 || node.TX != 60_000 || node.RXRate != 1_000 || node.ServerID != f.server {
		t.Fatalf("node item = %#v", node)
	}
	if forward := items["forward:"+f.forward]; forward.RX != 3_000 || forward.TX != 9_000 {
		t.Fatalf("forward item = %#v", forward)
	}
	if len(items) != 3 {
		t.Fatalf("a port without a node or forward must not be reported: %#v", items)
	}
	// The report crossed 10:00 UTC; the traffic is split by time.
	points, err := f.store.trafficSeries(ctx, TrafficServer, f.server, []time.Time{first.Truncate(time.Hour), first.Truncate(time.Hour).Add(time.Hour), first.Truncate(time.Hour).Add(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if points[0].RX+points[1].RX != 300_000 || points[0].RX != 300_000*20/30 {
		t.Fatalf("hourly split = %#v", points)
	}
	// Rates are only current shortly after a report.
	if stale := f.summary(t, second.Add(3*time.Minute))["server:"+f.server]; stale.RXRate != 0 || stale.RX != 300_000 {
		t.Fatalf("stale rate = %#v", stale)
	}
}

func TestTrafficCounterRestartsAndGaps(t *testing.T) {
	t.Parallel()
	f := newTrafficFixture(t)
	ctx := context.Background()
	at := f.baseTime
	save := func(value model.TrafficReport, when time.Time) {
		t.Helper()
		if err := f.store.saveTrafficAt(ctx, f.server, value, when); err != nil {
			t.Fatal(err)
		}
	}
	total := func(until time.Time) int64 {
		return f.summary(t, until)["server:"+f.server].RX
	}
	save(report("boot-a", 5_000, 0), at)
	// The host rebooted: the counter restarted and its whole value is new.
	save(report("boot-b", 800, 0), at.Add(time.Minute))
	if got := total(at.Add(time.Minute)); got != 800 {
		t.Fatalf("after reboot = %d", got)
	}
	// A counter that goes backwards within an epoch restarted as well.
	save(report("boot-b", 100, 0), at.Add(2*time.Minute))
	if got := total(at.Add(2 * time.Minute)); got != 900 {
		t.Fatalf("after counter reset = %d", got)
	}
	// Six hours without reports are spread over those hours.
	later := at.Add(2*time.Minute + 6*time.Hour)
	save(report("boot-b", 600_100, 0), later)
	edges := []time.Time{}
	for hour := at.Truncate(time.Hour); !hour.After(later.Truncate(time.Hour).Add(time.Hour)); hour = hour.Add(time.Hour) {
		edges = append(edges, hour)
	}
	points, err := f.store.trafficSeries(ctx, TrafficServer, f.server, edges)
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	busy := 0
	for _, point := range points {
		sum += point.RX
		if point.RX >= 90_000 {
			busy++
		}
	}
	if sum != 600_900 || busy < 5 {
		t.Fatalf("spread points = %#v", points)
	}
	// After more than a month without reports the counter only sets a new baseline.
	resumed := later.Add(32 * 24 * time.Hour)
	save(report("boot-b", 9_000_000, 0), resumed)
	points, err = f.store.trafficSeries(ctx, TrafficServer, f.server, []time.Time{at.Add(-48 * time.Hour), resumed.Add(time.Hour)})
	if err != nil || points[0].RX != 600_900 {
		t.Fatalf("after a long gap = %#v err=%v", points, err)
	}
}

func TestTrafficHistoryValidationAndCleanup(t *testing.T) {
	t.Parallel()
	f := newTrafficFixture(t)
	ctx := context.Background()
	at := f.baseTime
	if err := f.store.saveTrafficAt(ctx, f.server, report("boot-a", 0, 0, model.PortTraffic{Port: 24443}), at); err != nil {
		t.Fatal(err)
	}
	if err := f.store.saveTrafficAt(ctx, f.server, report("boot-a", 0, 0, model.PortTraffic{Port: 24443, RX: 500, TX: 900}), at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	edges := []time.Time{at.Add(-24 * time.Hour), at.Add(24 * time.Hour)}
	points, err := f.store.trafficSeries(ctx, TrafficNode, f.node, edges)
	if err != nil || !reflect.DeepEqual(points, []TrafficPoint{{Start: edges[0], End: edges[1], RX: 500, TX: 900}}) {
		t.Fatalf("node series = %#v err=%v", points, err)
	}
	for _, span := range []string{"", "7d"} {
		if _, err := f.store.trafficHistoryAt(ctx, TrafficNode, f.node, span, at); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("range %q accepted: %v", span, err)
		}
	}
	if _, err := f.store.trafficHistoryAt(ctx, "user", f.node, TrafficDay, at); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown kind accepted: %v", err)
	}
	if _, err := f.store.trafficHistoryAt(ctx, TrafficForward, "fwd_missing", TrafficDay, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing forward = %v", err)
	}
	if err := f.store.saveTrafficAt(ctx, f.server, model.TrafficReport{BootID: "boot-a", Interfaces: []model.InterfaceTraffic{}, Ports: []model.PortTraffic{{Port: 1, RX: 1}}}, at); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("port counters without an epoch accepted: %v", err)
	}
	if err := f.store.DeleteNode(ctx, f.node); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := f.store.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM traffic_refs WHERE kind='node')+(SELECT COUNT(*) FROM traffic_hourly h
		JOIN traffic_refs r ON r.id=h.ref WHERE r.kind='node')`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("node traffic left after deletion: %d err=%v", rows, err)
	}
	if err := f.store.DeleteServer(ctx, f.server); err != nil {
		t.Fatal(err)
	}
	if err := f.store.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM traffic_refs)+(SELECT COUNT(*) FROM traffic_hourly)
		+(SELECT COUNT(*) FROM traffic_counters)+(SELECT COUNT(*) FROM traffic_reports)`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("traffic left after server deletion: %d err=%v", rows, err)
	}
}

func TestTrafficReportsMissingPortCounters(t *testing.T) {
	t.Parallel()
	f := newTrafficFixture(t)
	value := report("boot-a", 1, 1)
	value.PortEpoch = ""
	value.PortError = model.TrafficPortsUnavailable
	if err := f.store.saveTrafficAt(context.Background(), f.server, value, f.baseTime); err != nil {
		t.Fatal(err)
	}
	if item := f.summary(t, f.baseTime)["server:"+f.server]; item.PortError != model.TrafficPortsUnavailable {
		t.Fatalf("server item = %#v", item)
	}
}

func TestTrafficCycleStartsAndPeriods(t *testing.T) {
	t.Parallel()
	zone := time.FixedZone("UTC+8", 8*60*60)
	day := func(year int, month time.Month, day int) time.Time {
		return time.Date(year, month, day, 0, 0, 0, 0, zone)
	}
	for _, test := range []struct {
		now      time.Time
		resetDay int
		want     time.Time
	}{
		{time.Date(2026, 10, 7, 9, 30, 0, 0, zone), 1, day(2026, 10, 1)},
		{time.Date(2026, 10, 7, 9, 30, 0, 0, zone), 15, day(2026, 9, 15)},
		{day(2026, 10, 15), 15, day(2026, 10, 15)},
		{time.Date(2026, 1, 10, 23, 0, 0, 0, zone), 20, day(2025, 12, 20)},
		// A month without the reset day starts its cycle on its last day.
		{time.Date(2026, 3, 30, 12, 0, 0, 0, zone), 31, day(2026, 2, 28)},
		{day(2026, 3, 31), 31, day(2026, 3, 31)},
	} {
		if got := CycleStart(test.now, test.resetDay); !got.Equal(test.want) {
			t.Errorf("CycleStart(%v, %d) = %v, want %v", test.now, test.resetDay, got, test.want)
		}
	}

	now := time.Date(2026, 10, 7, 9, 30, 0, 0, zone)
	hours, err := trafficPeriods(TrafficDay, now, 1)
	if err != nil || len(hours) != 25 || !hours[0].Equal(time.Date(2026, 10, 6, 10, 0, 0, 0, zone)) || !hours[24].Equal(time.Date(2026, 10, 7, 10, 0, 0, 0, zone)) {
		t.Fatalf("hours = %v err=%v", hours, err)
	}
	days, err := trafficPeriods(TrafficMonth, now, 1)
	if err != nil || len(days) != 31 || !days[0].Equal(day(2026, 9, 8)) || !days[30].Equal(day(2026, 10, 8)) {
		t.Fatalf("days = %v err=%v", days, err)
	}
	cycles, err := trafficPeriods(TrafficCycles, now, 31)
	want := map[int]time.Time{0: day(2025, 10, 31), 4: day(2026, 2, 28), 5: day(2026, 3, 31), 11: day(2026, 9, 30), 12: day(2026, 10, 31)}
	if err != nil || len(cycles) != 13 {
		t.Fatalf("cycles = %v err=%v", cycles, err)
	}
	for index, edge := range want {
		if !cycles[index].Equal(edge) {
			t.Fatalf("cycle edge %d = %v, want %v", index, cycles[index], edge)
		}
	}
}

func TestTrafficFollowsEachServersCycle(t *testing.T) {
	t.Parallel()
	f := newTrafficFixture(t)
	ctx := context.Background()
	zone := time.FixedZone("UTC+8", 8*60*60)
	// 1000 bytes on 14 September, 2000 on 16 September and 4000 on 2 October,
	// with idle gaps in between.
	var total uint64
	for _, step := range []struct {
		at    time.Time
		bytes uint64
	}{
		{time.Date(2026, 9, 14, 12, 0, 0, 0, zone), 0},
		{time.Date(2026, 9, 14, 12, 1, 0, 0, zone), 1_000},
		{time.Date(2026, 9, 16, 12, 0, 0, 0, zone), 0},
		{time.Date(2026, 9, 16, 12, 1, 0, 0, zone), 2_000},
		{time.Date(2026, 10, 2, 12, 0, 0, 0, zone), 0},
		{time.Date(2026, 10, 2, 12, 1, 0, 0, zone), 4_000},
	} {
		total += step.bytes
		if err := f.store.saveTrafficAt(ctx, f.server, report("boot-a", total, 0, model.PortTraffic{Port: 24443, RX: total}), step.at.UTC()); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 10, 7, 9, 0, 0, 0, zone)
	items := f.summary(t, now)
	if server, node := items["server:"+f.server], items["node:"+f.node]; server.RX != 4_000 || node.RX != 4_000 || !node.Since.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, zone)) {
		t.Fatalf("calendar month summary = %#v", items)
	}
	if _, err := f.store.UpdateServer(ctx, f.server, "Edge", "203.0.113.20", "", 15, nil); err != nil {
		t.Fatal(err)
	}
	items = f.summary(t, now)
	if server, node := items["server:"+f.server], items["node:"+f.node]; server.RX != 6_000 || node.RX != 6_000 || !server.Since.Equal(time.Date(2026, 9, 15, 0, 0, 0, 0, zone)) {
		t.Fatalf("summary from the 15th = %#v", items)
	}
	points, err := f.store.trafficHistoryAt(ctx, TrafficNode, f.node, TrafficCycles, now)
	if err != nil || len(points) != 12 {
		t.Fatalf("cycles = %#v err=%v", points, err)
	}
	last, previous := points[11], points[10]
	if last.RX != 6_000 || !last.Start.Equal(time.Date(2026, 9, 15, 0, 0, 0, 0, zone)) || !last.End.Equal(time.Date(2026, 10, 15, 0, 0, 0, 0, zone)) || previous.RX != 1_000 {
		t.Fatalf("cycles = %#v", points)
	}
	if _, err := f.store.UpdateServer(ctx, f.server, "Edge", "203.0.113.20", "", 32, nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("reset day 32 accepted: %v", err)
	}
}

func TestTrafficSummaryMultipleDistinctResetDays(t *testing.T) {
	t.Parallel()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "multi_cycle.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	ctx := context.Background()

	type serverSetup struct {
		id        string
		nodeID    string
		fwdID     string
		resetDay  int
		wantRX    int64
		wantSince time.Time
	}
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	setups := []serverSetup{
		{resetDay: 1, wantRX: 400, wantSince: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)},
		{resetDay: 10, wantRX: 300, wantSince: time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)},
		{resetDay: 15, wantRX: 100, wantSince: time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)},
		{resetDay: 25, wantRX: 600, wantSince: time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC)},
	}

	steps := []struct {
		at    time.Time
		bytes uint64
	}{
		{time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC), 200},
		{time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC), 100},
		{time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC), 200},
		{time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC), 100},
	}

	for i := range setups {
		srv, _, err := database.CreateServer(ctx, model.Server{
			Name:            fmt.Sprintf("Edge-%d", i+1),
			Address:         fmt.Sprintf("203.0.113.%d", i+10),
			TrafficResetDay: setups[i].resetDay,
		})
		if err != nil {
			t.Fatal(err)
		}
		node, err := database.CreateNode(ctx, model.Node{
			ServerID: srv.ID, Name: "SS", Protocol: model.ProtocolShadowsocks, ListenPort: 24443, Enabled: true,
			SS: &model.SSSpec{Method: "2022-blake3-aes-128-gcm", Password: "MDEyMzQ1Njc4OWFiY2RlZg=="},
		}, "2022-blake3-aes-128-gcm")
		if err != nil {
			t.Fatal(err)
		}
		fwd, err := database.CreateForward(ctx, model.Forward{
			IngressServerID: srv.ID, Name: "Fwd", ListenPort: 30443, Networks: []string{"tcp"},
			TargetHost: "198.51.100.30", TargetPort: 443, Engine: model.ForwardRealm, Enabled: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		setups[i].id, setups[i].nodeID, setups[i].fwdID = srv.ID, node.ID, fwd.ID

		var total uint64
		for _, step := range steps {
			if err := database.saveTrafficAt(ctx, srv.ID, report("boot-a", total, 0,
				model.PortTraffic{Port: 24443, RX: total},
				model.PortTraffic{Port: 30443, RX: total}), step.at); err != nil {
				t.Fatal(err)
			}
			total += step.bytes
			if err := database.saveTrafficAt(ctx, srv.ID, report("boot-a", total, 0,
				model.PortTraffic{Port: 24443, RX: total},
				model.PortTraffic{Port: 30443, RX: total}), step.at.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
	}

	summary, err := database.trafficSummaryAt(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	items := map[string]TrafficItem{}
	for _, item := range summary.Items {
		items[item.Kind+":"+item.ID] = item
	}
	for _, s := range setups {
		for _, key := range []string{"server:" + s.id, "node:" + s.nodeID, "forward:" + s.fwdID} {
			got, ok := items[key]
			if !ok {
				t.Fatalf("missing %s in summary", key)
			}
			if got.RX != s.wantRX || !got.Since.Equal(s.wantSince) || got.ServerID != s.id {
				t.Fatalf("%s (reset day %d) = %#v, want RX=%d Since=%v ServerID=%s",
					key, s.resetDay, got, s.wantRX, s.wantSince, s.id)
			}
		}
	}
}

func TestTrafficSummaryMovedForwardAndMigrationRepair(t *testing.T) {
	t.Parallel()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "moved_forward.db")
	database, err := Open(dbPath, secretVault)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	serverA, _, err := database.CreateServer(ctx, model.Server{
		Name: "Server A", Address: "203.0.113.1", TrafficResetDay: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	serverB, _, err := database.CreateServer(ctx, model.Server{
		Name: "Server B", Address: "203.0.113.2", TrafficResetDay: 15,
	})
	if err != nil {
		t.Fatal(err)
	}
	fwd, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: serverA.ID, Name: "Movable", ListenPort: 30443, Networks: []string{"tcp"},
		TargetHost: "198.51.100.30", TargetPort: 443, Engine: model.ForwardRealm, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Record 2000 bytes on Sep 20 and 4000 bytes on Oct 2 while on server A.
	var total uint64
	for _, step := range []struct {
		at    time.Time
		bytes uint64
	}{
		{time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC), 2_000},
		{time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC), 4_000},
	} {
		if err := database.saveTrafficAt(ctx, serverA.ID, report("boot-a", 0, 0, model.PortTraffic{Port: 30443, RX: total}), step.at); err != nil {
			t.Fatal(err)
		}
		total += step.bytes
		if err := database.saveTrafficAt(ctx, serverA.ID, report("boot-a", 0, 0, model.PortTraffic{Port: 30443, RX: total}), step.at.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	// Move the forward to server B without sending any new traffic reports on B.
	moved := fwd
	moved.IngressServerID = serverB.ID
	if _, err := database.UpdateForward(ctx, fwd.ID, moved); err != nil {
		t.Fatal(err)
	}

	var refServerID string
	if err := database.db.QueryRowContext(ctx, `SELECT server_id FROM traffic_refs WHERE kind=? AND ref_id=?`, TrafficForward, fwd.ID).Scan(&refServerID); err != nil {
		t.Fatal(err)
	}
	if refServerID != serverB.ID {
		t.Fatalf("traffic_refs.server_id after UpdateForward = %q, want %q", refServerID, serverB.ID)
	}

	summary, err := database.trafficSummaryAt(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	var gotForward TrafficItem
	var found bool
	for _, item := range summary.Items {
		if item.Kind == TrafficForward && item.ID == fwd.ID {
			gotForward, found = item, true
		}
	}
	wantSinceB := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	if !found || gotForward.ServerID != serverB.ID || gotForward.RX != 6_000 || !gotForward.Since.Equal(wantSinceB) {
		t.Fatalf("moved forward summary = %#v (found=%v), want ServerID=%s RX=6000 Since=%v", gotForward, found, serverB.ID, wantSinceB)
	}

	// Simulate a forward moved prior to this fix by resetting traffic_refs.server_id back to A,
	// then reopen the database so Store.migrate repairs it idempotently.
	if _, err := database.db.ExecContext(ctx, `UPDATE traffic_refs SET server_id=? WHERE kind=? AND ref_id=?`, serverA.ID, TrafficForward, fwd.ID); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(dbPath, secretVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	if err := reopened.db.QueryRowContext(ctx, `SELECT server_id FROM traffic_refs WHERE kind=? AND ref_id=?`, TrafficForward, fwd.ID).Scan(&refServerID); err != nil {
		t.Fatal(err)
	}
	if refServerID != serverB.ID {
		t.Fatalf("traffic_refs.server_id after migrate = %q, want %q", refServerID, serverB.ID)
	}
	summary, err = reopened.trafficSummaryAt(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, item := range summary.Items {
		if item.Kind == TrafficForward && item.ID == fwd.ID {
			gotForward, found = item, true
		}
	}
	if !found || gotForward.ServerID != serverB.ID || gotForward.RX != 6_000 || !gotForward.Since.Equal(wantSinceB) {
		t.Fatalf("repaired forward summary = %#v (found=%v), want ServerID=%s RX=6000 Since=%v", gotForward, found, serverB.ID, wantSinceB)
	}
}

func TestTrafficSummaryEmptyFleet(t *testing.T) {
	t.Parallel()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "empty.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	summary, err := database.trafficSummaryAt(context.Background(), time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if summary.Items == nil || len(summary.Items) != 0 {
		t.Fatalf("empty fleet summary = %#v, want non-nil empty slice", summary)
	}
}

func TestTrafficSummaryBatchesLargeFleet(t *testing.T) {
	t.Parallel()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "large.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	ctx := context.Background()
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	hour := now.Truncate(time.Hour).Unix()
	createdAt := now.Add(-24 * time.Hour).Format(time.RFC3339Nano)

	const totalServers = trafficSummaryBatchSize + 5
	tx, err := database.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= totalServers; i++ {
		serverID := fmt.Sprintf("srv_%04d", i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO servers(id,name,address,traffic_reset_day,created_at) VALUES(?,?,?,?,?)`,
			serverID, serverID, "203.0.113.1", (i%28)+1, createdAt); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		var refID int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO traffic_refs(kind,ref_id,server_id) VALUES(?,?,?) RETURNING id`,
			TrafficServer, serverID, serverID).Scan(&refID); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_hourly(ref,hour,rx,tx) VALUES(?,?,?,?)`,
			refID, hour, int64(i*10), int64(i*20)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	summary, err := database.trafficSummaryAt(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Items) != totalServers {
		t.Fatalf("large fleet items = %d, want %d", len(summary.Items), totalServers)
	}
	first, last := summary.Items[0], summary.Items[totalServers-1]
	if first.ID != "srv_0001" || first.RX != 10 || first.TX != 20 {
		t.Fatalf("first item = %#v", first)
	}
	wantLastID := fmt.Sprintf("srv_%04d", totalServers)
	if last.ID != wantLastID || last.RX != int64(totalServers*10) || last.TX != int64(totalServers*20) {
		t.Fatalf("last item = %#v", last)
	}
}

func TestTrafficSummaryQueryPlans(t *testing.T) {
	t.Parallel()
	f := newTrafficFixture(t)
	ctx := context.Background()

	explain := func(query string, args ...any) string {
		t.Helper()
		rows, err := f.store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}

	cyclePlan := explain(trafficSummaryCycleQuery(2), f.server, int64(0), "srv_other", int64(0))
	if !strings.Contains(cyclePlan, "idx_traffic_refs_server") {
		t.Fatalf("expected idx_traffic_refs_server in cycle query plan:\n%s", cyclePlan)
	}
	if !strings.Contains(cyclePlan, "SEARCH h USING PRIMARY KEY") {
		t.Fatalf("expected PRIMARY KEY search on traffic_hourly in cycle query plan:\n%s", cyclePlan)
	}

	counterPlan := explain(`SELECT server_id,counter,rx_rate,tx_rate FROM traffic_counters WHERE observed_at>=?`,
		f.baseTime.Format(time.RFC3339Nano))
	if !strings.Contains(counterPlan, "idx_traffic_counters_observed_at") {
		t.Fatalf("expected idx_traffic_counters_observed_at in counter query plan:\n%s", counterPlan)
	}
}

func seedTrafficSummaryBenchmarkDB(tb testing.TB) (*Store, time.Time) {
	tb.Helper()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		tb.Fatal(err)
	}
	database, err := Open(filepath.Join(tb.TempDir(), "bench.db"), secretVault)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = database.Close() })

	ctx := context.Background()
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	baseHour := now.Truncate(time.Hour)
	createdAt := now.Add(-60 * 24 * time.Hour).Format(time.RFC3339Nano)
	recentObserved := now.Add(-30 * time.Second).Format(time.RFC3339Nano)
	staleObserved := now.Add(-10 * time.Minute).Format(time.RFC3339Nano)

	tx, err := database.db.BeginTx(ctx, nil)
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()

	const (
		serverCount    = 20
		nodesPerServer = 5
		fwdsPerServer  = 4
		hoursPerRef    = 612 // 20 servers * (1 + 5 + 4) refs * 612 hours = 122,400 rows
	)

	insertHour, err := tx.PrepareContext(ctx, `INSERT INTO traffic_hourly(ref,hour,rx,tx) VALUES(?,?,?,?)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer insertHour.Close()

	for s := 1; s <= serverCount; s++ {
		serverID := fmt.Sprintf("srv_%02d", s)
		if _, err := tx.ExecContext(ctx, `INSERT INTO servers(id,name,address,traffic_reset_day,created_at) VALUES(?,?,?,?,?)`,
			serverID, fmt.Sprintf("Server %02d", s), fmt.Sprintf("203.0.113.%d", s), s, createdAt); err != nil {
			tb.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_reports(server_id,reported_at,port_error) VALUES(?,?,?)`,
			serverID, recentObserved, ""); err != nil {
			tb.Fatal(err)
		}

		refs := []trafficRef{{kind: TrafficServer, id: serverID}}
		for n := 1; n <= nodesPerServer; n++ {
			nodeID := fmt.Sprintf("node_%02d_%02d", s, n)
			port := 20000 + n
			if _, err := tx.ExecContext(ctx, `INSERT INTO nodes(id,server_id,name,protocol,listen_port,enabled,profile,sealed_spec,created_at)
				VALUES(?,?,?,?,?,1,'','',?)`, nodeID, serverID, fmt.Sprintf("Node %d", n), string(model.ProtocolShadowsocks), port, createdAt); err != nil {
				tb.Fatal(err)
			}
			refs = append(refs, trafficRef{kind: TrafficNode, id: nodeID})
		}
		for f := 1; f <= fwdsPerServer; f++ {
			fwdID := fmt.Sprintf("fwd_%02d_%02d", s, f)
			port := 30000 + f
			if _, err := tx.ExecContext(ctx, `INSERT INTO forwards(id,ingress_server_id,name,listen_port,engine,spec_json,created_at)
				VALUES(?,?,?,?,?,'{}',?)`, fwdID, serverID, fmt.Sprintf("Fwd %d", f), port, string(model.ForwardRealm), createdAt); err != nil {
				tb.Fatal(err)
			}
			refs = append(refs, trafficRef{kind: TrafficForward, id: fwdID})
		}

		if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_counters(server_id,counter,epoch,rx,tx,rx_rate,tx_rate,observed_at)
			VALUES(?,?,?,?,?,?,?,?)`, serverID, "if:eth0", "boot-1", 1_000_000, 2_000_000, 1000.0, 2000.0, recentObserved); err != nil {
			tb.Fatal(err)
		}
		for n := 1; n <= nodesPerServer; n++ {
			obs := recentObserved
			if s%2 == 0 {
				obs = staleObserved
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_counters(server_id,counter,epoch,rx,tx,rx_rate,tx_rate,observed_at)
				VALUES(?,?,?,?,?,?,?,?)`, serverID, fmt.Sprintf("port:%d", 20000+n), "boot-1:1", 50_000, 80_000, 100.0, 200.0, obs); err != nil {
				tb.Fatal(err)
			}
		}

		for _, ref := range refs {
			var refID int64
			if err := tx.QueryRowContext(ctx, `INSERT INTO traffic_refs(kind,ref_id,server_id) VALUES(?,?,?) RETURNING id`,
				ref.kind, ref.id, serverID).Scan(&refID); err != nil {
				tb.Fatal(err)
			}
			for h := 0; h < hoursPerRef; h++ {
				hour := baseHour.Add(-time.Duration(h) * time.Hour).Unix()
				if _, err := insertHour.ExecContext(ctx, refID, hour, 1024, 2048); err != nil {
					tb.Fatal(err)
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return database, now
}

func BenchmarkTrafficSummary(b *testing.B) {
	database, now := seedTrafficSummaryBenchmarkDB(b)
	ctx := context.Background()

	// Sanity check row count and result size before timing.
	var totalRows int
	if err := database.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM traffic_hourly`).Scan(&totalRows); err != nil {
		b.Fatal(err)
	}
	if totalRows != 122_400 {
		b.Fatalf("traffic_hourly rows = %d, want 122400", totalRows)
	}
	summary, err := database.trafficSummaryAt(ctx, now)
	if err != nil {
		b.Fatal(err)
	}
	if len(summary.Items) != 200 {
		b.Fatalf("summary items = %d, want 200", len(summary.Items))
	}

	b.ResetTimer()
	for b.Loop() {
		if _, err := database.trafficSummaryAt(ctx, now); err != nil {
			b.Fatal(err)
		}
	}
}
