package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/cores/corestest"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/store"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func newMiddlewareTestServer(t testing.TB, regionLookup func(string) (string, error)) (*Server, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "middleware.db")
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32))
	secretVault, err := vault.New(key)
	if err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(dbPath, secretVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	github := corestest.GitHub(t, corestest.Release{Core: model.CoreSingBox, Version: "1.14.3", Binary: []byte("sing-box 1.14.3")})
	server, err := New(Config{
		Store:         database,
		AdminToken:    "this-is-a-long-random-admin-token",
		SecureCookies: false,
		RegionLookup:  regionLookup,
		Cores:         corestest.Client(t, github),
	})
	if err != nil {
		t.Fatal(err)
	}
	return server, dbPath
}

func TestWithAgentSteadyStateSkipsWritesAndNetworkTx(t *testing.T) {
	t.Parallel()
	regionCalls := 0
	server, dbPath := newMiddlewareTestServer(t, func(string) (string, error) {
		regionCalls++
		return "US", nil
	})
	ctx := context.Background()
	created, enrollmentToken, err := server.store.CreateServer(ctx, model.Server{
		Name:   "Steady Edge",
		Region: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := server.store.Enroll(ctx, enrollmentToken, "198.51.100.50")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.store.UpdateAgentNetwork(ctx, created.ID, store.AgentNetworkUpdate{
		AddressesKnown: true,
		IPv4Address:    "198.51.100.50",
		IPv6Address:    "2001:db8::50",
		EgressKnown:    true,
		EgressIPv4:     true,
		EgressIPv6:     true,
	}); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()

	// Set a recent last_seen_at within the 30s throttle window and capture it.
	initialSeen := time.Now().UTC().Add(-5 * time.Second).Truncate(time.Millisecond)
	if _, err := rawDB.Exec(`UPDATE servers SET agent_status='online', last_seen_at=? WHERE id=?`,
		initialSeen.Format(time.RFC3339Nano), created.ID); err != nil {
		t.Fatal(err)
	}

	// Corrupt nat_ports to prove UpdateAgentNetwork (which reads and unmarshals nat_ports)
	// is never invoked on a no-op steady-state request, and install a BEFORE UPDATE trigger
	// so any SQLite write to servers immediately fails the request.
	if _, err := rawDB.Exec(`UPDATE servers SET nat_ports='not-json' WHERE id=?`, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TRIGGER forbid_servers_update BEFORE UPDATE ON servers
		BEGIN SELECT RAISE(ABORT, 'unexpected write to servers'); END`); err != nil {
		t.Fatal(err)
	}

	var gotServerID string
	handler := server.withAgent(func(w http.ResponseWriter, r *http.Request) {
		gotServerID, _ = r.Context().Value(agentContextKey{}).(string)
		w.WriteHeader(http.StatusNoContent)
	})

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/jobs/next?wait=0", nil)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		req.Header.Set("X-Portolan-Server-ID", created.ID)
		req.Header.Set(agentAddressesHeader, "198.51.100.50,2001:db8::50")
		req.Header.Set(agentEgressFamiliesHeader, "ipv4,ipv6")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("steady-state request %d returned %d: %s", i, rec.Code, rec.Body.String())
		}
		if gotServerID != created.ID {
			t.Fatalf("context server ID = %q, want %q", gotServerID, created.ID)
		}
	}

	var storedLastSeen string
	if err := rawDB.QueryRow(`SELECT last_seen_at FROM servers WHERE id=?`, created.ID).Scan(&storedLastSeen); err != nil {
		t.Fatal(err)
	}
	if storedLastSeen != initialSeen.Format(time.RFC3339Nano) {
		t.Fatalf("last_seen_at changed during steady-state window: got %q want %q", storedLastSeen, initialSeen.Format(time.RFC3339Nano))
	}
	if regionCalls != 0 {
		t.Fatalf("region lookup called %d times for populated region, want 0", regionCalls)
	}
}

func TestWithAgentUpdatesNetworkAndReroutesOnChange(t *testing.T) {
	t.Parallel()
	server, _ := newMiddlewareTestServer(t, nil)
	ctx := context.Background()
	ingress, _, err := server.store.CreateServer(ctx, model.Server{
		Name: "Ingress", Address: "198.51.100.1", EgressIPv4: true, EgressIPv6: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	target, enrollmentToken, err := server.store.CreateServer(ctx, model.Server{
		Name: "Target", Address: "100.88.13.252", EgressIPv4: true, Region: "SG",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := server.store.Enroll(ctx, enrollmentToken, "100.88.13.252")
	if err != nil {
		t.Fatal(err)
	}
	forward, err := server.store.CreateForward(ctx, model.Forward{
		IngressServerID: ingress.ID, TargetServerID: target.ID, Name: "edge-to-target",
		ListenPort: 41000, TargetHost: "100.88.13.252", TargetPort: 443,
		Networks: []string{"tcp"}, Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	send := func(addresses, egress string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/jobs/next?wait=0", nil)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		req.Header.Set("X-Portolan-Server-ID", target.ID)
		if addresses != "" {
			req.Header.Set(agentAddressesHeader, addresses)
		}
		if egress != "" {
			req.Header.Set(agentEgressFamiliesHeader, egress)
		}
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
			t.Fatalf("request returned %d: %s", rec.Code, rec.Body.String())
		}
	}

	// Change IPv4 address -> updates server and reroutes forward.
	send("198.51.100.11", "ipv4")
	got, err := server.store.GetServer(ctx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IPv4Address != "198.51.100.11" || got.IPv6Address != "" || !got.EgressIPv4 || got.EgressIPv6 {
		t.Fatalf("server after IPv4 change = %#v", got)
	}
	forwards, err := server.store.ListForwards(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(forwards) != 1 || forwards[0].ID != forward.ID || forwards[0].TargetHost != "198.51.100.11" {
		t.Fatalf("forward after IPv4 change = %#v", forwards)
	}

	// Change IPv6 and egress families -> updates both.
	send("198.51.100.11,2001:db8::11", "ipv4,ipv6")
	got, err = server.store.GetServer(ctx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IPv6Address != "2001:db8::11" || !got.EgressIPv6 {
		t.Fatalf("server after IPv6/egress change = %#v", got)
	}

	// Change only egress families (without sending address header).
	send("", "ipv6")
	got, err = server.store.GetServer(ctx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IPv4Address != "198.51.100.11" || got.EgressIPv4 || !got.EgressIPv6 {
		t.Fatalf("server after egress-only change = %#v", got)
	}
}

func TestWithAgentBlankRegionLookupWhenNetworkUnchanged(t *testing.T) {
	t.Parallel()
	lookupCalls := 0
	server, _ := newMiddlewareTestServer(t, func(address string) (string, error) {
		lookupCalls++
		if address == "198.51.100.60" {
			return "DE", nil
		}
		return "", nil
	})
	ctx := context.Background()
	created, enrollmentToken, err := server.store.CreateServer(ctx, model.Server{
		Name:        "Blank Region",
		IPv4Address: "198.51.100.60",
		EgressIPv4:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := server.store.Enroll(ctx, enrollmentToken, "198.51.100.60")
	if err != nil {
		t.Fatal(err)
	}

	handler := server.withAgent(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/jobs/next?wait=0", nil)
	req.Header.Set("Authorization", "Bearer "+agentToken)
	req.Header.Set("X-Portolan-Server-ID", created.ID)
	req.Header.Set(agentAddressesHeader, "198.51.100.60")
	req.Header.Set(agentEgressFamiliesHeader, "ipv4")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("first request returned %d: %s", rec.Code, rec.Body.String())
	}
	if lookupCalls != 1 {
		t.Fatalf("lookupCalls = %d, want 1", lookupCalls)
	}
	after, err := server.store.GetServer(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Region != "DE" {
		t.Fatalf("region = %q, want DE", after.Region)
	}

	// Second request with populated region must not invoke region lookup again.
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req.Clone(ctx))
	if rec2.Code != http.StatusNoContent {
		t.Fatalf("second request returned %d: %s", rec2.Code, rec2.Body.String())
	}
	if lookupCalls != 1 {
		t.Fatalf("lookupCalls after region populated = %d, want 1", lookupCalls)
	}
}

func TestWithAgentTouchAgentConditions(t *testing.T) {
	t.Parallel()
	server, dbPath := newMiddlewareTestServer(t, nil)
	ctx := context.Background()
	created, enrollmentToken, err := server.store.CreateServer(ctx, model.Server{Name: "Touch", Region: "US"})
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := server.store.Enroll(ctx, enrollmentToken, "198.51.100.70")
	if err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()

	handler := server.withAgent(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	call := func() {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/forwards", nil)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		req.Header.Set("X-Portolan-Server-ID", created.ID)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("request returned %d: %s", rec.Code, rec.Body.String())
		}
	}
	readLiveness := func() (string, string) {
		t.Helper()
		var status, lastSeen string
		if err := rawDB.QueryRow(`SELECT agent_status, COALESCE(last_seen_at,'') FROM servers WHERE id=?`, created.ID).Scan(&status, &lastSeen); err != nil {
			t.Fatal(err)
		}
		return status, lastSeen
	}

	now := time.Now().UTC()
	cases := []struct {
		name        string
		status      string
		lastSeen    any
		wantTouched bool
	}{
		{name: "fresh online skipped", status: "online", lastSeen: now.Add(-10 * time.Second).Format(time.RFC3339Nano), wantTouched: false},
		{name: "non-online status touched", status: "offline", lastSeen: now.Add(-5 * time.Second).Format(time.RFC3339Nano), wantTouched: true},
		{name: "null last_seen_at touched", status: "online", lastSeen: nil, wantTouched: true},
		{name: "empty last_seen_at touched", status: "online", lastSeen: "", wantTouched: true},
		{name: "invalid last_seen_at touched", status: "online", lastSeen: "invalid-time", wantTouched: true},
		{name: "future last_seen_at touched", status: "online", lastSeen: now.Add(2 * time.Minute).Format(time.RFC3339Nano), wantTouched: true},
		{name: "stale 30s+ last_seen_at touched", status: "online", lastSeen: now.Add(-31 * time.Second).Format(time.RFC3339Nano), wantTouched: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := rawDB.Exec(`UPDATE servers SET agent_status=?, last_seen_at=? WHERE id=?`, tc.status, tc.lastSeen, created.ID); err != nil {
				t.Fatal(err)
			}
			_, beforeSeen := readLiveness()
			call()
			afterStatus, afterSeen := readLiveness()
			if tc.wantTouched {
				if afterStatus != "online" {
					t.Fatalf("agent_status = %q, want online", afterStatus)
				}
				if afterSeen == beforeSeen || afterSeen == "" {
					t.Fatalf("expected last_seen_at to refresh, before=%q after=%q", beforeSeen, afterSeen)
				}
			} else {
				if afterStatus != "online" || afterSeen != beforeSeen {
					t.Fatalf("expected TouchAgent to be skipped, status=%q before=%q after=%q", afterStatus, beforeSeen, afterSeen)
				}
			}
		})
	}
}

func TestWithAgentPreservesValidationAndErrors(t *testing.T) {
	t.Parallel()
	server, _ := newMiddlewareTestServer(t, nil)
	ctx := context.Background()
	created, enrollmentToken, err := server.store.CreateServer(ctx, model.Server{Name: "Validation", Region: "US"})
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := server.store.Enroll(ctx, enrollmentToken, "198.51.100.80")
	if err != nil {
		t.Fatal(err)
	}
	handler := server.withAgent(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	checkError := func(req *http.Request, wantCode int, wantMessage string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("status = %d, want %d: %s", rec.Code, wantCode, rec.Body.String())
		}
		var payload struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON error: %s", rec.Body.String())
		}
		if payload.Error != wantMessage {
			t.Fatalf("error = %q, want %q", payload.Error, wantMessage)
		}
	}

	checkError(httptest.NewRequest(http.MethodGet, "/api/v1/agent/forwards", nil), http.StatusUnauthorized, "agent authentication required")

	badAuth := httptest.NewRequest(http.MethodGet, "/api/v1/agent/forwards", nil)
	badAuth.Header.Set("Authorization", "Bearer wrong-token")
	badAuth.Header.Set("X-Portolan-Server-ID", created.ID)
	checkError(badAuth, http.StatusUnauthorized, "invalid agent credentials")

	tooManyAddrs := httptest.NewRequest(http.MethodGet, "/api/v1/agent/forwards", nil)
	tooManyAddrs.Header.Set("Authorization", "Bearer "+agentToken)
	tooManyAddrs.Header.Set("X-Portolan-Server-ID", created.ID)
	addrs := make([]string, 33)
	for i := range addrs {
		addrs[i] = "198.51.100.80"
	}
	tooManyAddrs.Header.Set(agentAddressesHeader, strings.Join(addrs, ","))
	checkError(tooManyAddrs, http.StatusBadRequest, "too many Agent public addresses")

	tooManyEgress := httptest.NewRequest(http.MethodGet, "/api/v1/agent/forwards", nil)
	tooManyEgress.Header.Set("Authorization", "Bearer "+agentToken)
	tooManyEgress.Header.Set("X-Portolan-Server-ID", created.ID)
	tooManyEgress.Header.Set(agentEgressFamiliesHeader, "ipv4,ipv6,ipv4,ipv6,ipv4")
	checkError(tooManyEgress, http.StatusBadRequest, "too many Agent egress families")
}

func BenchmarkWithAgentSteadyState(b *testing.B) {
	server, _ := newMiddlewareTestServer(b, nil)
	ctx := context.Background()
	created, enrollmentToken, err := server.store.CreateServer(ctx, model.Server{
		Name:   "Bench",
		Region: "US",
	})
	if err != nil {
		b.Fatal(err)
	}
	_, agentToken, err := server.store.Enroll(ctx, enrollmentToken, "198.51.100.50")
	if err != nil {
		b.Fatal(err)
	}
	if _, err := server.store.UpdateAgentNetwork(ctx, created.ID, store.AgentNetworkUpdate{
		AddressesKnown: true,
		IPv4Address:    "198.51.100.50",
		IPv6Address:    "2001:db8::50",
		EgressKnown:    true,
		EgressIPv4:     true,
		EgressIPv6:     true,
	}); err != nil {
		b.Fatal(err)
	}
	if err := server.store.TouchAgent(ctx, created.ID); err != nil {
		b.Fatal(err)
	}

	handler := server.withAgent(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	newReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/jobs/next?wait=0", nil)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		req.Header.Set("X-Portolan-Server-ID", created.ID)
		req.Header.Set(agentAddressesHeader, "198.51.100.50,2001:db8::50")
		req.Header.Set(agentEgressFamiliesHeader, "ipv4,ipv6")
		return req
	}

	warm := httptest.NewRecorder()
	handler.ServeHTTP(warm, newReq())
	if warm.Code != http.StatusNoContent {
		b.Fatalf("warmup returned %d: %s", warm.Code, warm.Body.String())
	}

	b.ResetTimer()
	start := time.Now()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, newReq())
		if rec.Code != http.StatusNoContent {
			b.Fatalf("request returned %d: %s", rec.Code, rec.Body.String())
		}
	}
	elapsed := time.Since(start)
	b.ReportMetric(float64(elapsed.Microseconds())/float64(b.N)/1000.0, "ms/op")
}
