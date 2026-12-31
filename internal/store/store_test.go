package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func TestEnrollmentDesiredStateAndJobLifecycle(t *testing.T) {
	t.Parallel()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "state.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	server, enrollmentToken, err := database.CreateServer(ctx, model.Server{Name: "Edge A", Address: "203.0.113.10"})
	if err != nil {
		t.Fatal(err)
	}
	serverID, agentToken, err := database.Enroll(ctx, enrollmentToken, "198.51.100.23")
	if err != nil {
		t.Fatal(err)
	}
	if serverID != server.ID {
		t.Fatalf("enrolled wrong server: got %s want %s", serverID, server.ID)
	}
	enrolled, err := database.GetServer(ctx, serverID)
	if err != nil || enrolled.Address != "203.0.113.10" {
		t.Fatalf("an explicit address must not be overwritten during enrollment: %#v err=%v", enrolled, err)
	}
	authState, authenticated, err := database.AuthenticateAgent(ctx, serverID, agentToken)
	if err != nil || !authenticated {
		t.Fatalf("agent authentication failed: ok=%v err=%v", authenticated, err)
	}
	if authState.AgentStatus != "online" || authState.LastSeenAt.IsZero() {
		t.Fatalf("unexpected auth state after enrollment: %#v", authState)
	}
	_, err = database.CreateNode(ctx, model.Node{
		ServerID: serverID, Name: "SS 2022", Protocol: model.ProtocolShadowsocks, ListenPort: 22443, Enabled: true,
		SS: &model.SSSpec{Method: "2022-blake3-aes-128-gcm", Password: "MDEyMzQ1Njc4OWFiY2RlZg=="},
	}, "2022-blake3-aes-128-gcm")
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.CreateForward(ctx, model.Forward{
		IngressServerID: serverID, Name: "HK entrance", ListenPort: 32443, Networks: []string{"tcp", "udp"},
		TargetHost: "203.0.113.10", TargetPort: 22443, Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := database.NextJob(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if job == nil || job.Type != "sync" {
		t.Fatalf("expected a sync job, got %#v", job)
	}
	var payload agentproto.SyncPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Nodes) != 1 || len(payload.Forwards) != 1 {
		t.Fatalf("unexpected desired state: %#v", payload)
	}
	if err := database.CompleteJob(ctx, serverID, job.ID, true, "validated"); err != nil {
		t.Fatal(err)
	}
}

func TestEnrollmentAutoAddressAndForwardProbeOwnership(t *testing.T) {
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{13}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "probe.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	server, token, err := database.CreateServer(ctx, model.Server{Name: "Auto address"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := database.Enroll(ctx, token, "198.51.100.44"); err != nil {
		t.Fatal(err)
	}
	enrolled, _ := database.GetServer(ctx, server.ID)
	if enrolled.Address != "198.51.100.44" {
		t.Fatalf("Agent address was not detected: %#v", enrolled)
	}
	forward, err := database.CreateForward(ctx, model.Forward{IngressServerID: server.ID, Name: "probe", ListenPort: 25000,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 443, Engine: model.ForwardSingBox, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	probe := model.ForwardProbe{ForwardID: forward.ID, Attempts: 3, Successes: 3, LatencyMS: 12.3, JitterMS: 0.8, Status: "stable"}
	if err := database.SaveForwardProbes(ctx, server.ID, []model.ForwardProbe{probe}); err != nil {
		t.Fatal(err)
	}
	items, err := database.LatestForwardProbes(ctx)
	if err != nil || len(items) != 1 || items[0].ForwardID != forward.ID {
		t.Fatalf("unexpected probe history: %#v err=%v", items, err)
	}
}

func TestForwardProbeHistoryAggregatesBucketsAndIgnoresUnsupportedAvailability(t *testing.T) {
	t.Parallel()
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{21}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "probe-history.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Probe history"})
	if err != nil {
		t.Fatal(err)
	}
	forward, err := database.CreateForward(ctx, model.Forward{IngressServerID: server.ID, Name: "TCP history", ListenPort: 26000,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 443, Engine: model.ForwardSingBox, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	unsupportedForward, err := database.CreateForward(ctx, model.Forward{IngressServerID: server.ID, Name: "UDP history", ListenPort: 26001,
		Networks: []string{"udp"}, TargetHost: "target.example", TargetPort: 53, Engine: model.ForwardSingBox, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	from := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
	to := from.Add(time.Hour)
	probes := []model.ForwardProbe{
		{ForwardID: forward.ID, CheckedAt: from.Add(5 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 10, JitterMS: 1, Status: "stable"},
		{ForwardID: forward.ID, CheckedAt: from.Add(10 * time.Minute), Attempts: 3, Successes: 2, LatencyMS: 30, JitterMS: 4, LossPct: 100.0 / 3, Status: "degraded"},
		{ForwardID: forward.ID, CheckedAt: from.Add(35 * time.Minute), Attempts: 3, Successes: 0, LossPct: 100, Status: "down"},
		{ForwardID: forward.ID, CheckedAt: from.Add(40 * time.Minute), Attempts: 3, Successes: 0, LossPct: 100, Status: "down"},
		{ForwardID: forward.ID, CheckedAt: from.Add(50 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 15, JitterMS: 2, Status: "stable"},
		{ForwardID: forward.ID, CheckedAt: from.Add(55 * time.Minute), Attempts: 3, Successes: 0, Status: "unsupported"},
		{ForwardID: unsupportedForward.ID, CheckedAt: from.Add(20 * time.Minute), Attempts: 3, Successes: 0, Status: "unsupported"},
	}
	if err := database.SaveForwardProbes(ctx, server.ID, probes); err != nil {
		t.Fatal(err)
	}

	history, err := database.GetForwardProbeHistory(ctx, forward.ID, from, to, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if history.Summary.SampleCount != 6 || history.Summary.Incidents != 1 {
		t.Fatalf("unexpected history counts: %#v", history.Summary)
	}
	assertClose(t, "availability", pointerValue(history.Summary.AvailabilityPercent), 100*8.0/15)
	assertClose(t, "loss", history.Summary.LossPercent, 100*7.0/15)
	assertClose(t, "average latency", history.Summary.AverageLatencyMS, 55.0/3)
	assertClose(t, "p95 latency", history.Summary.P95LatencyMS, 30)
	assertClose(t, "average jitter", history.Summary.AverageJitterMS, 7.0/3)
	if len(history.Points) != 2 {
		t.Fatalf("expected two populated buckets, got %#v", history.Points)
	}
	if !history.Points[0].CheckedAt.Equal(from) || history.Points[0].Status != "degraded" {
		t.Fatalf("unexpected first bucket: %#v", history.Points[0])
	}
	if history.Points[0].Attempts != 6 || history.Points[0].Successes != 5 ||
		len(history.Points[0].Reasons) != 1 || history.Points[0].Reasons[0] != "packet_loss" {
		t.Fatalf("first bucket should explain its packet loss: %#v", history.Points[0])
	}
	assertClose(t, "first bucket availability", pointerValue(history.Points[0].Availability), 100*5.0/6)
	assertClose(t, "first bucket latency", history.Points[0].LatencyMS, 20)
	if history.Points[1].Status != "degraded" {
		t.Fatalf("unexpected second bucket: %#v", history.Points[1])
	}
	if history.Points[1].Attempts != 9 || history.Points[1].Successes != 3 ||
		len(history.Points[1].Reasons) != 2 || history.Points[1].Reasons[0] != "unreachable" ||
		history.Points[1].Reasons[1] != "packet_loss" {
		t.Fatalf("second bucket should explain outage and packet loss: %#v", history.Points[1])
	}
	assertClose(t, "second bucket availability", pointerValue(history.Points[1].Availability), 100.0/3)

	unsupported, err := database.GetForwardProbeHistory(ctx, unsupportedForward.ID, from, to, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if unsupported.Summary.AvailabilityPercent != nil || unsupported.Summary.SampleCount != 1 ||
		len(unsupported.Points) != 2 || unsupported.Points[0].Availability != nil || unsupported.Points[0].Status != "unsupported" ||
		unsupported.Points[1].Availability != nil || unsupported.Points[1].Status != "unknown" {
		t.Fatalf("unsupported probes affected availability: %#v", unsupported)
	}
}

func assertClose(t *testing.T, name string, got, want float64) {
	t.Helper()
	const tolerance = 0.0001
	if got < want-tolerance || got > want+tolerance {
		t.Fatalf("%s = %v, want %v", name, got, want)
	}
}

func pointerValue(value *float64) float64 {
	if value == nil {
		return -1
	}
	return *value
}

func TestImmediateProbeJobRequiresOnlineEntryAgent(t *testing.T) {
	t.Parallel()
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{18}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "probe-job.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	server, enrollmentToken, err := database.CreateServer(ctx, model.Server{Name: "Entry"})
	if err != nil {
		t.Fatal(err)
	}
	forward, err := database.CreateForward(ctx, model.Forward{IngressServerID: server.ID, Name: "probe now", ListenPort: 25001,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 443, Engine: model.ForwardRealm, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.EnqueueForwardProbe(ctx, forward.ID); !errors.Is(err, ErrAgentOffline) {
		t.Fatalf("offline entry Agent should reject an immediate probe, got %v", err)
	}
	if _, _, err := database.Enroll(ctx, enrollmentToken, "198.51.100.55"); err != nil {
		t.Fatal(err)
	}
	probeJob, err := database.EnqueueForwardProbe(ctx, forward.ID)
	if err != nil {
		t.Fatal(err)
	}
	if probeJob.Type != "probe" || probeJob.ServerID != server.ID {
		t.Fatalf("unexpected probe job: %#v", probeJob)
	}
	// Forward creation queues a sync first; the immediate probe remains ordered behind it.
	syncJob, err := database.NextJob(ctx, server.ID)
	if err != nil || syncJob == nil || syncJob.Type != "sync" {
		t.Fatalf("expected sync job before probe: %#v err=%v", syncJob, err)
	}
	if err := database.CompleteJob(ctx, server.ID, syncJob.ID, true, "ok"); err != nil {
		t.Fatal(err)
	}
	job, err := database.NextJob(ctx, server.ID)
	if err != nil || job == nil || job.Type != "probe" {
		t.Fatalf("expected immediate probe job: %#v err=%v", job, err)
	}
	var payload agentproto.ProbeJobPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil || payload.ForwardID != forward.ID {
		t.Fatalf("unexpected probe payload: %#v err=%v", payload, err)
	}
	if err := database.CompleteJob(ctx, server.ID, job.ID, true, `{"forward_id":"`+forward.ID+`","status":"stable"}`); err != nil {
		t.Fatal(err)
	}
	finished, err := database.GetJobSummary(ctx, probeJob.ID)
	if err != nil || finished.State != "succeeded" {
		t.Fatalf("probe job was not completed: %#v err=%v", finished, err)
	}
}

func TestPortUniquenessIsScopedPerServer(t *testing.T) {
	t.Parallel()
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "state.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	serverA, _, _ := database.CreateServer(ctx, model.Server{Name: "A", Address: "a.example"})
	serverB, _, _ := database.CreateServer(ctx, model.Server{Name: "B", Address: "b.example"})
	newNode := func(serverID, name string) model.Node {
		return model.Node{ServerID: serverID, Name: name, Protocol: model.ProtocolShadowsocks, ListenPort: 443, Enabled: true,
			SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret"}}
	}
	if _, err := database.CreateNode(ctx, newNode(serverA.ID, "A1"), "aes-256-gcm"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateNode(ctx, newNode(serverB.ID, "B1"), "aes-256-gcm"); err != nil {
		t.Fatalf("same port on another server should be valid: %v", err)
	}
	if _, err := database.CreateNode(ctx, newNode(serverA.ID, "A2"), "aes-256-gcm"); !IsConstraintError(err) {
		t.Fatalf("duplicate port on same server should be rejected: %v", err)
	}
}

func TestAutomaticPortAndCrossEngineConflict(t *testing.T) {
	t.Parallel()
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "state.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Auto", Address: "auto.example"})
	if err != nil {
		t.Fatal(err)
	}
	node, err := database.CreateNode(ctx, model.Node{ServerID: server.ID, Name: "auto node", Protocol: model.ProtocolShadowsocks, Enabled: true,
		SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret"}}, "aes-256-gcm")
	if err != nil {
		t.Fatal(err)
	}
	if node.ListenPort < 20000 || node.ListenPort > 60000 {
		t.Fatalf("automatic port is outside the managed range: %d", node.ListenPort)
	}
	_, err = database.CreateForward(ctx, model.Forward{IngressServerID: server.ID, Name: "collision", ListenPort: node.ListenPort,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 443, Engine: model.ForwardSingBox, Enabled: true})
	if err == nil {
		t.Fatal("forward should not be allowed to share a node port")
	}
}

func TestDiscoveredNodesStayReadOnlyAndOutOfDesiredState(t *testing.T) {
	t.Parallel()
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{15}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "discovery.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Existing", Address: "existing.example"})
	if err != nil {
		t.Fatal(err)
	}
	discovered := model.Node{
		Name: "existing ss", Protocol: model.ProtocolShadowsocks, ListenPort: 24443, Enabled: true,
		Source: "sing-box:/etc/sing-box/conf/ss.json", SS: &model.SSSpec{Method: "aes-256-gcm", Password: "existing-secret"},
	}
	res, err := database.UpsertDiscoveredNodes(ctx, server.ID, []model.Node{discovered})
	if err != nil || res.Created != 1 || res.Updated != 0 || len(res.Rejected) != 0 {
		t.Fatalf("first discovery = %+v err %v", res, err)
	}
	items, err := database.ListNodes(ctx)
	if err != nil || len(items) != 1 || items[0].Managed || items[0].Source == "" {
		t.Fatalf("unexpected discovered summary: %#v err=%v", items, err)
	}
	payload, err := database.desiredStateFrom(ctx, database.db, server.ID)
	if err != nil || len(payload.Nodes) != 0 {
		t.Fatalf("external node leaked into desired state: %#v err=%v", payload.Nodes, err)
	}
	if err := database.DeleteNode(ctx, items[0].ID); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("discovered node deletion returned %v", err)
	}
	discovered.Name = "existing ss renamed"
	res, err = database.UpsertDiscoveredNodes(ctx, server.ID, []model.Node{discovered})
	if err != nil || res.Created != 0 || res.Updated != 1 || len(res.Rejected) != 0 {
		t.Fatalf("refresh discovery = %+v err %v", res, err)
	}

	// Mixed batch: invalid items are rejected individually without aborting valid entries.
	validNew := model.Node{
		Name: "second ss", Protocol: model.ProtocolShadowsocks, ListenPort: 24444, Enabled: true,
		Source: "sing-box:/etc/sing-box/conf/ss2.json", SS: &model.SSSpec{Method: "aes-256-gcm", Password: "second-secret"},
	}
	badSource := model.Node{
		Name: "missing source", Protocol: model.ProtocolShadowsocks, ListenPort: 24445, Enabled: true,
		Source: "   ", SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret"},
	}
	badSpec := model.Node{
		Name: "bad snell", Protocol: model.ProtocolSnell, ListenPort: 24446, Enabled: true,
		Source: "snell:/etc/snell/snell.conf", Snell: &model.SnellSpec{Version: 99, PSK: "short"},
	}
	res, err = database.UpsertDiscoveredNodes(ctx, server.ID, []model.Node{badSource, validNew, badSpec})
	if err != nil || res.Created != 1 || res.Updated != 0 || len(res.Rejected) != 2 {
		t.Fatalf("mixed discovery = %+v err %v", res, err)
	}
	if res.Rejected[0].ListenPort != 24445 || res.Rejected[1].ListenPort != 24446 || res.Rejected[1].Source != "snell:/etc/snell/snell.conf" {
		t.Fatalf("unexpected rejections: %+v", res.Rejected)
	}
	items, err = database.ListNodes(ctx)
	if err != nil || len(items) != 2 {
		t.Fatalf("valid node from mixed batch not persisted: %#v err=%v", items, err)
	}

	// External-only rules (Cloudflare SNI, IP handshake, empty short_id, Snell v4, short PSK)
	// are accepted for discovered nodes and block managed allocations on those ports, while
	// managed authoring continues enforcing strict Node.Validate().
	extReality := model.Node{
		Name: "已发现 · Reality", Protocol: model.ProtocolReality, ListenPort: 24450, Enabled: true,
		Source: "sing-box:/etc/sing-box/config.json",
		Reality: &model.RealitySpec{
			UUID:            "2f021724-15a1-4e7f-b98a-3e40b7016f26",
			HandshakeServer: "198.51.100.10", HandshakePort: 443, ServerName: "cdn.cloudflare.com",
			PrivateKey: "priv", PublicKey: "pub", Fingerprint: "chrome", Transport: "tcp",
		},
	}
	extSnell := model.Node{
		Name: "已发现 Snell v4 · 24451", Protocol: model.ProtocolSnell, ListenPort: 24451, Enabled: true,
		Source: "snell:/etc/snell/snell-server.conf",
		Snell:  &model.SnellSpec{Version: 4, PSK: "shortpsk10", ObfsMode: "http"},
	}
	res, err = database.UpsertDiscoveredNodes(ctx, server.ID, []model.Node{extReality, extSnell})
	if err != nil || res.Created != 2 || len(res.Rejected) != 0 {
		t.Fatalf("external nodes rejected unexpectedly: %+v err=%v", res, err)
	}
	// Managed node creation on the discovered port must be blocked as occupied.
	if _, _, err := database.CreateNodes(ctx, server.ID, []NodeCreate{{
		Node: model.Node{Name: "collide", Protocol: model.ProtocolShadowsocks, ListenPort: 24450,
			SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret-password"}},
		Profile: "aes-256-gcm",
	}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("managed node on external port returned %v, want ErrConflict", err)
	}
	// Managed node creation must still reject Snell v4 / short PSK.
	if _, _, err := database.CreateNodes(ctx, server.ID, []NodeCreate{{
		Node: model.Node{Name: "managed snell v4", Protocol: model.ProtocolSnell, ListenPort: 24452,
			Snell: &model.SnellSpec{Version: 4, PSK: "shortpsk10"}},
		Profile: "Snell v4",
	}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("managed Snell v4 node returned %v, want ErrInvalidInput", err)
	}

	tooMany := make([]model.Node, 101)
	if _, err := database.UpsertDiscoveredNodes(ctx, server.ID, tooMany); err == nil {
		t.Fatal("expected error for >100 discovered nodes")
	}
}

func TestStaleDiscoveredNodesPrunedAfterGraceWindowReclaimingPortsAndDetachingForwards(t *testing.T) {
	t.Parallel()
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{29}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "stale-discovery.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()

	// Target server has NAT mapping covering a single port so reclamation is also verified for firstMappedPort.
	target, _, err := database.CreateServer(ctx, model.Server{
		Name: "Target", Address: "203.0.113.50",
		NATPorts: []model.PortMapping{{Public: 30000, Host: 24443, Count: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ingress, _, err := database.CreateServer(ctx, model.Server{Name: "Ingress", Address: "198.51.100.50"})
	if err != nil {
		t.Fatal(err)
	}
	offline, _, err := database.CreateServer(ctx, model.Server{Name: "Offline", Address: "198.51.100.51"})
	if err != nil {
		t.Fatal(err)
	}

	// Managed node on port 24444 must never be touched by discovery pruning.
	if _, err := database.CreateNode(ctx, model.Node{
		ServerID: target.ID, Name: "Managed SS", Protocol: model.ProtocolShadowsocks, ListenPort: 24444, Enabled: true,
		SS: &model.SSSpec{Method: "aes-256-gcm", Password: "managed-secret"},
	}, "aes-256-gcm"); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	extNode := model.Node{
		Name: "External SS", Protocol: model.ProtocolShadowsocks, ListenPort: 24443, Enabled: true,
		Source: "sing-box:/etc/sing-box/config.json",
		SS:     &model.SSSpec{Method: "aes-256-gcm", Password: "external-secret"},
	}
	if res, err := database.upsertDiscoveredNodesAt(ctx, target.ID, []model.Node{extNode}, t0, discoveredStaleAfter); err != nil || res.Created != 1 {
		t.Fatalf("seed target discovered node = %+v err=%v", res, err)
	}
	if res, err := database.upsertDiscoveredNodesAt(ctx, offline.ID, []model.Node{extNode}, t0, discoveredStaleAfter); err != nil || res.Created != 1 {
		t.Fatalf("seed offline discovered node = %+v err=%v", res, err)
	}

	nodes, err := database.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var targetExtID string
	for _, item := range nodes {
		if item.ServerID == target.ID && !item.Managed {
			targetExtID = item.ID
		}
	}
	if targetExtID == "" {
		t.Fatal("missing discovered node ID on target server")
	}

	// Attach a forward targeting the discovered node and insert a traffic_ref for it.
	fwd, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: ingress.ID, TargetNodeID: targetExtID, Name: "To external",
		ListenPort: 25000, Networks: []string{"tcp"}, Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.db.ExecContext(ctx, `INSERT INTO traffic_refs(kind,ref_id,server_id) VALUES(?,?,?)`, TrafficNode, targetExtID, target.ID); err != nil {
		t.Fatal(err)
	}

	// Also seed a legacy discovered row with empty last_seen_at to confirm safe backfill on first scan.
	if _, err := database.db.ExecContext(ctx, `UPDATE nodes SET last_seen_at='' WHERE id=?`, targetExtID); err != nil {
		t.Fatal(err)
	}
	if res, err := database.upsertDiscoveredNodesAt(ctx, target.ID, nil, t0.Add(40*time.Minute), discoveredStaleAfter); err != nil || res.Deleted != 0 {
		t.Fatalf("legacy empty last_seen_at should be backfilled, not immediately pruned: %+v err=%v", res, err)
	}

	// Still absent 20 minutes after backfill (inside 30m grace window) -> preserved.
	if res, err := database.upsertDiscoveredNodesAt(ctx, target.ID, nil, t0.Add(60*time.Minute), discoveredStaleAfter); err != nil || res.Deleted != 0 {
		t.Fatalf("node inside grace window was pruned prematurely: %+v err=%v", res, err)
	}

	// Absent 30 minutes after backfill -> pruned cleanly.
	if res, err := database.upsertDiscoveredNodesAt(ctx, target.ID, nil, t0.Add(70*time.Minute), discoveredStaleAfter); err != nil || res.Deleted != 1 {
		t.Fatalf("expired discovered node was not pruned: %+v err=%v", res, err)
	}

	// Traffic ref for the pruned discovered node must be deleted.
	var refCount int
	if err := database.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM traffic_refs WHERE kind=? AND ref_id=?`, TrafficNode, targetExtID).Scan(&refCount); err != nil || refCount != 0 {
		t.Fatalf("traffic_refs remaining = %d err=%v, want 0", refCount, err)
	}

	// Dependent forward has target_node_id cleared while keeping server/host/ports, stays editable,
	// and still protects target server from DeleteServer.
	detached, err := database.GetForward(ctx, fwd.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detached.TargetNodeID != "" || detached.TargetServerID != target.ID || detached.TargetHost != "203.0.113.50" || detached.TargetPort != 30000 || detached.TargetServerPort != 24443 {
		t.Fatalf("unexpected detached forward: %+v", detached)
	}
	detached.Name = "To external renamed"
	if _, err := database.UpdateForward(ctx, detached.ID, detached); err != nil {
		t.Fatalf("UpdateForward after detaching pruned target_node_id failed: %v", err)
	}
	if err := database.DeleteServer(ctx, target.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("DeleteServer should still be blocked by detached forward, got %v", err)
	}

	// Port 24443 is now free for automatic NAT allocation (24444 is held by managed node).
	createdNodes, _, err := database.CreateNodes(ctx, target.ID, []NodeCreate{{
		Node: model.Node{
			Name: "Reclaimed NAT node", Protocol: model.ProtocolShadowsocks, ListenPort: 0,
			SS: &model.SSSpec{Method: "aes-256-gcm", Password: "new-managed-secret"},
		},
		Profile: "aes-256-gcm",
	}})
	if err != nil || len(createdNodes) != 1 || createdNodes[0].ListenPort != 24443 {
		t.Fatalf("reclaimed port was not allocated: nodes=%+v err=%v", createdNodes, err)
	}

	// Offline server that did not report keeps its discovered node intact.
	allNodes, err := database.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	offlineFound := false
	managedFound := false
	for _, item := range allNodes {
		if item.ServerID == offline.ID && !item.Managed && item.ListenPort == 24443 {
			offlineFound = true
		}
		if item.ServerID == target.ID && item.Managed && item.ListenPort == 24444 {
			managedFound = true
		}
	}
	if !offlineFound || !managedFound {
		t.Fatalf("offlineFound=%v managedFound=%v nodes=%+v", offlineFound, managedFound, allNodes)
	}
}

func TestRotateEnrollmentTokenKeepsServerAndInvalidatesPreviousHint(t *testing.T) {
	t.Parallel()
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{17}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "rotate.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	server, oldToken, err := database.CreateServer(ctx, model.Server{Name: "Recover command"})
	if err != nil {
		t.Fatal(err)
	}
	rotated, newToken, err := database.RotateEnrollmentToken(ctx, server.ID)
	if err != nil || rotated.ID != server.ID || newToken == "" || newToken == oldToken {
		t.Fatalf("unexpected rotation: server=%#v token=%q err=%v", rotated, newToken, err)
	}
	oldValid, _ := database.EnrollmentTokenValid(ctx, oldToken)
	newValid, _ := database.EnrollmentTokenValid(ctx, newToken)
	if oldValid || !newValid {
		t.Fatalf("token validity after rotation: old=%v new=%v", oldValid, newValid)
	}
}

func TestServerAddressUpdateRetargetsExistingForwards(t *testing.T) {
	t.Parallel()
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{20}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "retarget.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	ingress, _, err := database.CreateServer(ctx, model.Server{Name: "edge-jp", Address: "203.0.113.77"})
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := database.CreateServer(ctx, model.Server{Name: "origin-us", Address: "2001:db8:9:1001::88"})
	if err != nil {
		t.Fatal(err)
	}
	node, err := database.CreateNode(ctx, model.Node{ServerID: target.ID, Name: "origin-us Reality", Protocol: model.ProtocolReality,
		ListenPort: 52539, Enabled: true, Reality: &model.RealitySpec{UUID: "01890e7a-28f0-7c5c-9c29-62ce1d3c5500", HandshakeServer: "aws.amazon.com",
			HandshakePort: 443, ServerName: "aws.amazon.com", PrivateKey: "private", PublicKey: "public", ShortIDs: []string{"0123456789abcdef"}, Fingerprint: "chrome", Transport: "tcp"}}, "Reality")
	if err != nil {
		t.Fatal(err)
	}
	nodeForward, err := database.CreateForward(ctx, model.Forward{IngressServerID: ingress.ID, Name: "jp-to-us", ListenPort: 21345,
		Networks: []string{"tcp", "udp"}, TargetHost: target.Address, TargetPort: node.ListenPort, TargetNodeID: node.ID,
		Engine: model.ForwardRealm, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	portForward, err := database.CreateForward(ctx, model.Forward{IngressServerID: ingress.ID, Name: "jp-to-us port", ListenPort: 21346,
		Networks: []string{"tcp"}, TargetHost: target.Address, TargetPort: 443, TargetServerID: target.ID,
		Engine: model.ForwardSingBox, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpdateServer(ctx, target.ID, target.Name, "2001:0db8::168", target.Region, 0, nil); err != nil {
		t.Fatal(err)
	}
	forwards, err := database.ListForwards(ctx)
	if err != nil || len(forwards) != 2 {
		t.Fatalf("forward target was not updated: %#v err=%v", forwards, err)
	}
	byID := make(map[string]model.Forward, len(forwards))
	for _, forward := range forwards {
		byID[forward.ID] = forward
	}
	for _, id := range []string{nodeForward.ID, portForward.ID} {
		if byID[id].TargetHost != "2001:db8::168" || byID[id].TargetServerID != target.ID {
			t.Fatalf("forward %s did not follow the target server address: %#v", id, byID[id])
		}
	}
}

func TestMigrationAddsDiscoveryAndAddressColumnsToExistingDatabase(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`CREATE TABLE servers (
		id TEXT PRIMARY KEY, name TEXT NOT NULL, address TEXT NOT NULL, region TEXT NOT NULL DEFAULT '',
		core_channel TEXT NOT NULL DEFAULT 'stable', agent_status TEXT NOT NULL DEFAULT 'pending',
		enroll_token_hash TEXT, enroll_expires_at TEXT, agent_token_hash TEXT, last_seen_at TEXT, created_at TEXT NOT NULL
	);
	CREATE TABLE nodes (
		id TEXT PRIMARY KEY, server_id TEXT NOT NULL, name TEXT NOT NULL, protocol TEXT NOT NULL,
		listen_port INTEGER NOT NULL, enabled INTEGER NOT NULL, profile TEXT NOT NULL,
		sealed_spec TEXT NOT NULL, created_at TEXT NOT NULL, UNIQUE(server_id, listen_port)
	)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{19}, 32)))
	database, err := Open(path, secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	rows, err := database.db.Query(`PRAGMA table_info(nodes)`)
	if err != nil {
		t.Fatal(err)
	}
	columns := map[string]bool{}
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		columns[name] = true
	}
	for _, name := range []string{"managed", "source", "last_seen_at"} {
		if !columns[name] {
			t.Fatalf("migration did not add %s: %#v", name, columns)
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	serverRows, err := database.db.Query(`PRAGMA table_info(servers)`)
	if err != nil {
		t.Fatal(err)
	}
	serverColumns := map[string]bool{}
	for serverRows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := serverRows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		serverColumns[name] = true
	}
	if err := serverRows.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ipv4_address", "ipv6_address", "egress_ipv4", "egress_ipv6"} {
		if !serverColumns[name] {
			t.Fatalf("migration did not add %s: %#v", name, serverColumns)
		}
	}
}

func TestMigrationRepairsLegacyDiscoveredProfiles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "profile-migration.db")
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{23}, 32)))
	database, err := Open(path, secretVault)
	if err != nil {
		t.Fatal(err)
	}
	server, _, err := database.CreateServer(context.Background(), model.Server{Name: "Legacy profile", Address: "198.51.100.10"})
	if err != nil {
		database.Close()
		t.Fatal(err)
	}
	_, err = database.db.Exec(`INSERT INTO nodes(id,server_id,name,protocol,listen_port,enabled,managed,source,last_seen_at,profile,sealed_spec,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, "node-legacy", server.ID, "Legacy SS", string(model.ProtocolShadowsocks), 23456, true, false,
		"agent", time.Now().UTC().Format(time.RFC3339Nano), legacyExternalPrefix+"2022-blake3-aes-128-gcm", "sealed", time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	database, err = Open(path, secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var profile string
	if err := database.db.QueryRow(`SELECT profile FROM nodes WHERE id=?`, "node-legacy").Scan(&profile); err != nil {
		t.Fatal(err)
	}
	if profile != "外部 · 2022-blake3-aes-128-gcm" {
		t.Fatalf("legacy discovered profile was not repaired: %q", profile)
	}
}

func explainQueryPlanLines(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return details
}

func TestForwardProbesCheckedAtIndexQueryPlanAndMigration(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "probe-index-migration.db")
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{25}, 32)))
	if err != nil {
		t.Fatal(err)
	}

	// Create an existing database with historical probe rows, then drop the new index
	// to simulate an upgrade from a database created before idx_forward_probes_checked_at existed.
	database, err := Open(path, secretVault)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Upgrade", Address: "198.51.100.60"})
	if err != nil {
		database.Close()
		t.Fatal(err)
	}
	forward, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "upgrade-fwd", ListenPort: 27000,
		Networks: []string{"tcp"}, TargetHost: "target.example.com", TargetPort: 443,
		Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		database.Close()
		t.Fatal(err)
	}
	historicalAt := time.Now().UTC().Add(-2 * time.Hour)
	if err := database.SaveForwardProbes(ctx, server.ID, []model.ForwardProbe{{
		ForwardID: forward.ID, CheckedAt: historicalAt, Attempts: 3, Successes: 3,
		LatencyMS: 14.2, JitterMS: 0.9, Status: "stable",
	}}); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if _, err := database.db.Exec(`DROP INDEX idx_forward_probes_checked_at`); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening runs Store.migrate and must recreate idx_forward_probes_checked_at cleanly.
	database, err = Open(path, secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	latest, err := database.LatestForwardProbes(ctx)
	if err != nil || len(latest) != 1 || latest[0].ForwardID != forward.ID {
		t.Fatalf("historical probe row lost after migration: %#v err=%v", latest, err)
	}

	cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour).Format(time.RFC3339Nano)
	deletePlan := strings.Join(explainQueryPlanLines(t, database.db, `DELETE FROM forward_probes WHERE checked_at < ?`, cutoff), "\n")
	if !strings.Contains(deletePlan, "idx_forward_probes_checked_at") {
		t.Fatalf("expected retention DELETE to use idx_forward_probes_checked_at, got plan:\n%s", deletePlan)
	}
	if strings.Contains(deletePlan, "SCAN forward_probes") {
		t.Fatalf("retention DELETE must not full-scan forward_probes, got plan:\n%s", deletePlan)
	}

	latestPlan := strings.Join(explainQueryPlanLines(t, database.db, `SELECT p.forward_id,p.server_id,p.checked_at,p.attempts,p.successes,
	  p.latency_ms,p.jitter_ms,p.loss_percent,p.status,p.last_error
	  FROM forwards f JOIN forward_probes p ON p.id=(SELECT latest.id FROM forward_probes latest
	  WHERE latest.forward_id=f.id ORDER BY latest.checked_at DESC,latest.id DESC LIMIT 1)
	  ORDER BY p.checked_at DESC`), "\n")
	if !strings.Contains(latestPlan, "idx_forward_probes_latest") {
		t.Fatalf("expected LatestForwardProbes to keep using idx_forward_probes_latest, got plan:\n%s", latestPlan)
	}

	historyPlan := strings.Join(explainQueryPlanLines(t, database.db, `SELECT checked_at,attempts,successes,latency_ms,jitter_ms,status
	  FROM forward_probes WHERE forward_id=? AND checked_at>=? AND checked_at<? ORDER BY checked_at`,
		forward.ID, historicalAt.Add(-time.Hour).Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano)), "\n")
	if !strings.Contains(historyPlan, "idx_forward_probes_latest") {
		t.Fatalf("expected GetForwardProbeHistory to keep using idx_forward_probes_latest, got plan:\n%s", historyPlan)
	}
}

func TestSaveForwardProbesBatchValidationOwnershipAndRollback(t *testing.T) {
	t.Parallel()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{26}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "probe-ownership.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	ctx := context.Background()
	serverA, _, err := database.CreateServer(ctx, model.Server{Name: "Server A", Address: "198.51.100.61"})
	if err != nil {
		t.Fatal(err)
	}
	serverB, _, err := database.CreateServer(ctx, model.Server{Name: "Server B", Address: "198.51.100.62"})
	if err != nil {
		t.Fatal(err)
	}
	fwdA, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: serverA.ID, Name: "fwd-a", ListenPort: 27100,
		Networks: []string{"tcp"}, TargetHost: "target.example.com", TargetPort: 443,
		Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fwdB, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: serverB.ID, Name: "fwd-b", ListenPort: 27101,
		Networks: []string{"tcp"}, TargetHost: "target.example.com", TargetPort: 443,
		Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	countProbes := func() int {
		t.Helper()
		var count int
		if err := database.db.QueryRow(`SELECT COUNT(*) FROM forward_probes`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	validProbeA := model.ForwardProbe{
		ForwardID: fwdA.ID, CheckedAt: time.Now().UTC(), Attempts: 3, Successes: 3,
		LatencyMS: 10, JitterMS: 1, Status: "stable",
	}

	// Validation error must take precedence over missing/wrong-owner errors and roll back earlier inserts.
	err = database.SaveForwardProbes(ctx, serverA.ID, []model.ForwardProbe{
		validProbeA,
		{ForwardID: "fwd_missing", Attempts: 0, Status: "stable"},
	})
	if err == nil || !strings.Contains(err.Error(), "forward probe counts are invalid") {
		t.Fatalf("expected validation error before ErrNotFound, got %v", err)
	}
	if count := countProbes(); count != 0 {
		t.Fatalf("failed batch must roll back, found %d rows", count)
	}

	// Missing forward returns ErrNotFound and rolls back earlier valid probes.
	err = database.SaveForwardProbes(ctx, serverA.ID, []model.ForwardProbe{
		validProbeA,
		{ForwardID: "fwd_missing", Attempts: 3, Successes: 3, LatencyMS: 10, Status: "stable"},
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing forward, got %v", err)
	}
	if count := countProbes(); count != 0 {
		t.Fatalf("ErrNotFound batch must roll back, found %d rows", count)
	}

	// Forward owned by another server returns ownership error and rolls back earlier valid probes.
	err = database.SaveForwardProbes(ctx, serverA.ID, []model.ForwardProbe{
		validProbeA,
		{ForwardID: fwdB.ID, Attempts: 3, Successes: 3, LatencyMS: 10, Status: "stable"},
	})
	if err == nil || err.Error() != "forward does not belong to authenticated agent" {
		t.Fatalf("expected ownership error, got %v", err)
	}
	if count := countProbes(); count != 0 {
		t.Fatalf("wrong-owner batch must roll back, found %d rows", count)
	}

	// Duplicate forward IDs and future/zero timestamps succeed with future clamp applied.
	futureProbe := model.ForwardProbe{
		ForwardID: fwdA.ID, CheckedAt: time.Now().UTC().Add(10 * time.Minute),
		Attempts: 3, Successes: 3, LatencyMS: 11, JitterMS: 0.5, Status: "stable",
	}
	zeroTimeProbe := model.ForwardProbe{
		ForwardID: fwdA.ID, Attempts: 3, Successes: 3, LatencyMS: 12, JitterMS: 0.6, Status: "stable",
	}
	if err := database.SaveForwardProbes(ctx, serverA.ID, []model.ForwardProbe{futureProbe, zeroTimeProbe}); err != nil {
		t.Fatalf("duplicate forward batch failed: %v", err)
	}
	if count := countProbes(); count != 2 {
		t.Fatalf("expected 2 probes inserted, got %d", count)
	}
	latest, err := database.LatestForwardProbes(ctx)
	if err != nil || len(latest) != 1 {
		t.Fatalf("unexpected latest probes: %#v err=%v", latest, err)
	}
	if latest[0].CheckedAt.After(time.Now().UTC().Add(time.Minute)) {
		t.Fatalf("future checked_at was not clamped: %v", latest[0].CheckedAt)
	}
}

func TestSaveForwardProbesEmptyBatchAndRetention(t *testing.T) {
	t.Parallel()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{27}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "probe-retention.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Retention", Address: "198.51.100.63"})
	if err != nil {
		t.Fatal(err)
	}
	forward, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "retention-fwd", ListenPort: 27200,
		Networks: []string{"tcp"}, TargetHost: "target.example.com", TargetPort: 443,
		Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	insertRaw := func(checkedAt time.Time) {
		t.Helper()
		_, err := database.db.Exec(`INSERT INTO forward_probes
			(forward_id,server_id,checked_at,attempts,successes,latency_ms,jitter_ms,loss_percent,status,last_error)
			VALUES(?,?,?,?,?,?,?,?,?,?)`,
			forward.ID, server.ID, checkedAt.UTC().Format(time.RFC3339Nano), 3, 3, 10, 1, 0, "stable", "")
		if err != nil {
			t.Fatal(err)
		}
	}
	countProbes := func() int {
		t.Helper()
		var count int
		if err := database.db.QueryRow(`SELECT COUNT(*) FROM forward_probes`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	now := time.Now().UTC()
	insertRaw(now.Add(-8 * 24 * time.Hour))
	insertRaw(now.Add(-7*24*time.Hour - time.Minute))
	insertRaw(now.Add(-6 * 24 * time.Hour))

	// Empty batch must not fail with invalid IN () syntax and must still run retention delete.
	if err := database.SaveForwardProbes(ctx, server.ID, nil); err != nil {
		t.Fatalf("empty nil batch failed: %v", err)
	}
	if count := countProbes(); count != 1 {
		t.Fatalf("empty batch should prune probes older than 7 days and keep recent ones, got %d rows", count)
	}

	// Non-nil empty slice also succeeds cleanly.
	insertRaw(now.Add(-9 * 24 * time.Hour))
	if err := database.SaveForwardProbes(ctx, server.ID, []model.ForwardProbe{}); err != nil {
		t.Fatalf("empty slice batch failed: %v", err)
	}
	if count := countProbes(); count != 1 {
		t.Fatalf("empty slice batch should prune expired probe, got %d rows", count)
	}

	// Normal batch also prunes expired probes while saving new ones.
	insertRaw(now.Add(-10 * 24 * time.Hour))
	if err := database.SaveForwardProbes(ctx, server.ID, []model.ForwardProbe{{
		ForwardID: forward.ID, CheckedAt: now, Attempts: 3, Successes: 3, LatencyMS: 9, JitterMS: 0.4, Status: "stable",
	}}); err != nil {
		t.Fatalf("normal batch failed: %v", err)
	}
	if count := countProbes(); count != 2 {
		t.Fatalf("expected 2 recent probes after retention delete, got %d", count)
	}
}

func TestSaveForwardProbesChunksOwnershipLookupsOver500(t *testing.T) {
	t.Parallel()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{28}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "probe-chunking.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	ctx := context.Background()
	serverA, _, err := database.CreateServer(ctx, model.Server{Name: "Chunk A", Address: "198.51.100.64"})
	if err != nil {
		t.Fatal(err)
	}
	serverB, _, err := database.CreateServer(ctx, model.Server{Name: "Chunk B", Address: "198.51.100.65"})
	if err != nil {
		t.Fatal(err)
	}

	const totalForwards = forwardOwnerLookupChunkSize + 5
	tx, err := database.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO forwards (id,ingress_server_id,name,listen_port,engine,spec_json,sort_order,created_at) VALUES(?,?,?,?,?,?,?,?)`)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	now := time.Now().UTC()
	nowText := now.Format(time.RFC3339Nano)
	probes := make([]model.ForwardProbe, totalForwards)
	for i := 0; i < totalForwards; i++ {
		id := fmt.Sprintf("fwd_chunk_%04d", i)
		if _, err := stmt.ExecContext(ctx, id, serverA.ID, id, 20000+i, string(model.ForwardSingBox), `{"networks":["tcp"],"target_host":"target.example.com","target_port":443,"enabled":true}`, i, nowText); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatal(err)
		}
		probes[i] = model.ForwardProbe{
			ForwardID: id, CheckedAt: now, Attempts: 3, Successes: 3, LatencyMS: 8.5, JitterMS: 0.4, Status: "stable",
		}
	}
	if _, err := stmt.ExecContext(ctx, "fwd_other_owner", serverB.ID, "other", 25000, string(model.ForwardSingBox), `{"networks":["tcp"],"target_host":"target.example.com","target_port":443,"enabled":true}`, 0, nowText); err != nil {
		stmt.Close()
		tx.Rollback()
		t.Fatal(err)
	}
	if err := stmt.Close(); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Ownership error in the second chunk (>500) must reject and roll back all inserts.
	badBatch := append(append([]model.ForwardProbe(nil), probes...), model.ForwardProbe{
		ForwardID: "fwd_other_owner", CheckedAt: now, Attempts: 3, Successes: 3, LatencyMS: 8.5, Status: "stable",
	})
	if err := database.SaveForwardProbes(ctx, serverA.ID, badBatch); err == nil || err.Error() != "forward does not belong to authenticated agent" {
		t.Fatalf("expected ownership error in second chunk, got %v", err)
	}
	var count int
	if err := database.db.QueryRow(`SELECT COUNT(*) FROM forward_probes`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("failed multi-chunk batch must roll back, found %d rows", count)
	}

	// Valid multi-chunk batch (>500 distinct IDs) succeeds completely.
	if err := database.SaveForwardProbes(ctx, serverA.ID, probes); err != nil {
		t.Fatalf("multi-chunk SaveForwardProbes failed: %v", err)
	}
	latest, err := database.LatestForwardProbes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest) != totalForwards {
		t.Fatalf("expected %d latest probes, got %d", totalForwards, len(latest))
	}
}

func BenchmarkSaveForwardProbes50K(b *testing.B) {
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{29}, 32)))
	if err != nil {
		b.Fatal(err)
	}
	database, err := Open(filepath.Join(b.TempDir(), "probe-bench.db"), secretVault)
	if err != nil {
		b.Fatal(err)
	}
	defer database.Close()

	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Bench", Address: "198.51.100.70"})
	if err != nil {
		b.Fatal(err)
	}

	const forwardCount = 25
	const seedRows = 50000
	forwardIDs := make([]string, forwardCount)
	for i := 0; i < forwardCount; i++ {
		forward, err := database.CreateForward(ctx, model.Forward{
			IngressServerID: server.ID,
			Name:            fmt.Sprintf("bench-%d", i),
			ListenPort:      uint16(30000 + i),
			Networks:        []string{"tcp"},
			TargetHost:      "target.example.com",
			TargetPort:      443,
			Engine:          model.ForwardSingBox,
			Enabled:         true,
		})
		if err != nil {
			b.Fatal(err)
		}
		forwardIDs[i] = forward.ID
	}

	tx, err := database.db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO forward_probes
	  (forward_id,server_id,checked_at,attempts,successes,latency_ms,jitter_ms,loss_percent,status,last_error)
	  VALUES(?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		tx.Rollback()
		b.Fatal(err)
	}
	baseTime := time.Now().UTC().Add(-6 * 24 * time.Hour)
	for i := 0; i < seedRows; i++ {
		checkedAt := baseTime.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		if _, err := stmt.ExecContext(ctx, forwardIDs[i%forwardCount], server.ID, checkedAt, 3, 3, 12.5, 0.8, 0.0, "stable", ""); err != nil {
			stmt.Close()
			tx.Rollback()
			b.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		tx.Rollback()
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}

	batch := make([]model.ForwardProbe, forwardCount)
	now := time.Now().UTC()
	for i, id := range forwardIDs {
		batch[i] = model.ForwardProbe{
			ForwardID: id,
			CheckedAt: now,
			Attempts:  3,
			Successes: 3,
			LatencyMS: 11.4,
			JitterMS:  0.6,
			LossPct:   0,
			Status:    "stable",
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := database.SaveForwardProbes(ctx, server.ID, batch); err != nil {
			b.Fatal(err)
		}
	}
}

func TestAuthenticateAgentReturnsStateAndUsesPrimaryKey(t *testing.T) {
	t.Parallel()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{29}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "auth-state.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()

	created, enrollmentToken, err := database.CreateServer(ctx, model.Server{Name: "Auth Edge", Region: "JP"})
	if err != nil {
		t.Fatal(err)
	}
	serverID, agentToken, err := database.Enroll(ctx, enrollmentToken, "198.51.100.31")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpdateAgentNetwork(ctx, serverID, AgentNetworkUpdate{
		AddressesKnown: true,
		IPv4Address:    "198.51.100.31",
		IPv6Address:    "2001:db8::31",
		EgressKnown:    true,
		EgressIPv4:     true,
		EgressIPv6:     true,
	}); err != nil {
		t.Fatal(err)
	}

	state, ok, err := database.AuthenticateAgent(ctx, serverID, agentToken)
	if err != nil || !ok {
		t.Fatalf("AuthenticateAgent valid failed: ok=%v err=%v", ok, err)
	}
	if state.IPv4Address != "198.51.100.31" || state.IPv6Address != "2001:db8::31" ||
		!state.EgressIPv4 || !state.EgressIPv6 || state.Region != "JP" ||
		state.AgentStatus != "online" || state.LastSeenAt.IsZero() {
		t.Fatalf("unexpected auth state: %#v", state)
	}

	// Invalid credentials return ok=false with zero state.
	badState, ok, err := database.AuthenticateAgent(ctx, serverID, "wrong-token")
	if err != nil || ok || badState != (AgentAuthState{}) {
		t.Fatalf("AuthenticateAgent invalid = (%#v, %v, %v), want zero/false/nil", badState, ok, err)
	}

	// Empty or invalid last_seen_at parses as zero time without failing auth.
	if _, err := database.db.ExecContext(ctx, `UPDATE servers SET last_seen_at='not-a-timestamp' WHERE id=?`, created.ID); err != nil {
		t.Fatal(err)
	}
	state, ok, err = database.AuthenticateAgent(ctx, serverID, agentToken)
	if err != nil || !ok || !state.LastSeenAt.IsZero() {
		t.Fatalf("AuthenticateAgent invalid last_seen_at = (%#v, %v, %v)", state, ok, err)
	}

	// Verify the auth query uses the servers primary key index and does not join agent_runtime.
	details := explainQueryPlanLines(t, database.readDB,
		`SELECT ipv4_address,ipv6_address,egress_ipv4,egress_ipv6,region,agent_status,COALESCE(last_seen_at,'')
		 FROM servers WHERE id=? AND agent_token_hash=?`, serverID, tokenHash(agentToken))
	if len(details) != 1 || !contains(details[0], "SEARCH servers USING INDEX sqlite_autoindex_servers_1 (id=?)") {
		t.Fatalf("unexpected query plan: %#v", details)
	}
}
