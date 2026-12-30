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
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/cores/corestest"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/store"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func adminSession(t *testing.T, server *Server) (*http.Cookie, string) {
	t.Helper()
	login := httptest.NewRequest(http.MethodPost, "/api/v1/session", bytes.NewReader([]byte(`{"token":"this-is-a-long-random-admin-token"}`)))
	login.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, login)
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &session); err != nil || session.CSRF == "" {
		t.Fatalf("login failed: %d %s", recorder.Code, recorder.Body.String())
	}
	return recorder.Result().Cookies()[0], session.CSRF
}

func TestAgentStatusReportIsValidatedAndExposedWithServer(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	created, enrollmentToken, err := server.store.CreateServer(context.Background(), model.Server{Name: "Runtime"})
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := server.store.Enroll(context.Background(), enrollmentToken, "198.51.100.70")
	if err != nil {
		t.Fatal(err)
	}
	report := func(units []model.UnitStatus) int {
		body, _ := json.Marshal(model.RuntimeStatus{AppliedRevision: 7, SingBoxVersion: "1.14.2", RealmVersion: "2.9.4", Units: units})
		request := httptest.NewRequest(http.MethodPost, "/api/v1/agent/status", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+agentToken)
		request.Header.Set("X-Portolan-Server-ID", created.ID)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		return recorder.Code
	}
	if code := report([]model.UnitStatus{{Name: "sshd.service", ActiveState: "active", SubState: "running"}}); code != http.StatusBadRequest {
		t.Fatalf("unmanaged unit accepted: %d", code)
	}
	if code := report(nil); code != http.StatusBadRequest {
		t.Fatalf("missing unit list accepted: %d", code)
	}
	if code := report([]model.UnitStatus{{Name: "portolan-realm@fwd_1.service", ActiveState: "failed", SubState: "failed"}}); code != http.StatusNoContent {
		t.Fatalf("runtime report returned %d", code)
	}

	cookie, _ := adminSession(t, server)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodGet, "/api/v1/servers", nil, cookie, ""))
	var listed struct {
		Items      []model.Server `json:"items"`
		ServerTime time.Time      `json:"server_time"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listed); err != nil || len(listed.Items) != 1 {
		t.Fatalf("server list: %s", recorder.Body.String())
	}
	// The console measures heartbeat age against this clock, so it never precedes a stored heartbeat.
	if listed.ServerTime.Before(listed.Items[0].LastSeenAt) {
		t.Fatalf("server_time %s precedes last_seen_at %s", listed.ServerTime, listed.Items[0].LastSeenAt)
	}
	runtime := listed.Items[0].Runtime
	if runtime == nil || runtime.RealmVersion != "2.9.4" || len(runtime.Units) != 1 || runtime.Units[0].ActiveState != "failed" {
		t.Fatalf("runtime = %#v", runtime)
	}
	if bytes.Contains(recorder.Body.Bytes(), []byte("core_channel")) {
		t.Fatalf("removed channel field is still exposed: %s", recorder.Body.String())
	}
}

func TestRealityCreationOffersOnlyClientCompatibleTransports(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	created, _, err := server.store.CreateServer(context.Background(), model.Server{Name: "Reality", Address: "203.0.113.20"})
	if err != nil {
		t.Fatal(err)
	}
	cookie, csrf := adminSession(t, server)
	create := func(port int, flow, transport string, settings map[string]string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"server_id": created.ID, "name": "Reality " + transport, "protocol": "vless-reality", "listen_port": port,
			"reality": map[string]any{"flow": flow, "handshake_server": "aws.amazon.com", "transport": transport, "transport_settings": settings}})
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/api/v1/nodes", body, cookie, csrf))
		return recorder
	}
	if recorder := create(25001, "", "ws", map[string]string{"path": "/edge"}); recorder.Code != http.StatusBadRequest {
		t.Fatalf("WebSocket Reality accepted: %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder := create(25002, "xtls-rprx-vision", "grpc", nil); recorder.Code != http.StatusBadRequest {
		t.Fatalf("Vision over gRPC accepted: %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder := create(25003, "", "grpc", map[string]string{"service_name": "edge"}); recorder.Code != http.StatusCreated ||
		!bytes.Contains(recorder.Body.Bytes(), []byte("serviceName=edge")) {
		t.Fatalf("gRPC Reality: %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder := create(25004, "xtls-rprx-vision", "tcp", nil); recorder.Code != http.StatusCreated {
		t.Fatalf("Vision over TCP: %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestAuthenticatedAgentReportsRefreshOnlineStatus(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "heartbeat.db")
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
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
		Cores:         corestest.Client(t, github),
	})
	if err != nil {
		t.Fatal(err)
	}
	created, enrollmentToken, err := server.store.CreateServer(context.Background(), model.Server{Name: "Heartbeat"})
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := server.store.Enroll(context.Background(), enrollmentToken, "198.51.100.75")
	if err != nil {
		t.Fatal(err)
	}
	cookie, _ := adminSession(t, server)
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()

	expireHeartbeat := func() time.Time {
		stale := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
		if _, err := rawDB.Exec(`UPDATE servers SET last_seen_at=? WHERE id=?`, stale.Format(time.RFC3339Nano), created.ID); err != nil {
			t.Fatal(err)
		}
		return stale
	}
	currentServer := func() model.Server {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodGet, "/api/v1/servers", nil, cookie, ""))
		var listed struct {
			Items []model.Server `json:"items"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &listed); err != nil || len(listed.Items) != 1 {
			t.Fatalf("servers response: %d %s", recorder.Code, recorder.Body.String())
		}
		return listed.Items[0]
	}

	stale := expireHeartbeat()
	if got := currentServer(); got.AgentStatus != "offline" {
		t.Fatalf("stale server status = %s, want offline", got.AgentStatus)
	}

	// Unauthenticated requests must not refresh liveness.
	unauth := httptest.NewRequest(http.MethodGet, "/api/v1/agent/forwards", nil)
	unauth.Header.Set("Authorization", "Bearer wrong-token")
	unauth.Header.Set("X-Portolan-Server-ID", created.ID)
	unauthRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthRecorder, unauth)
	if unauthRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated forwards returned %d", unauthRecorder.Code)
	}
	if got := currentServer(); got.AgentStatus != "offline" || !got.LastSeenAt.Equal(stale) {
		t.Fatalf("unauthenticated request changed liveness: status=%s last_seen=%s", got.AgentStatus, got.LastSeenAt)
	}

	// Authenticated status report refreshes liveness without polling jobs/next.
	statusBody, _ := json.Marshal(model.RuntimeStatus{AppliedRevision: 1, SingBoxVersion: "1.14.3", RealmVersion: "2.9.6", Units: []model.UnitStatus{}})
	statusReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent/status", bytes.NewReader(statusBody))
	statusReq.Header.Set("Content-Type", "application/json")
	statusReq.Header.Set("Authorization", "Bearer "+agentToken)
	statusReq.Header.Set("X-Portolan-Server-ID", created.ID)
	statusRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusNoContent {
		t.Fatalf("status report returned %d: %s", statusRec.Code, statusRec.Body.String())
	}
	if got := currentServer(); got.AgentStatus != "online" || !got.LastSeenAt.After(stale) {
		t.Fatalf("status report did not refresh liveness: status=%s last_seen=%s", got.AgentStatus, got.LastSeenAt)
	}

	// Other authenticated agent endpoints refresh liveness as well.
	stale = expireHeartbeat()
	if got := currentServer(); got.AgentStatus != "offline" {
		t.Fatalf("re-expired server status = %s, want offline", got.AgentStatus)
	}
	forwardsReq := httptest.NewRequest(http.MethodGet, "/api/v1/agent/forwards", nil)
	forwardsReq.Header.Set("Authorization", "Bearer "+agentToken)
	forwardsReq.Header.Set("X-Portolan-Server-ID", created.ID)
	forwardsRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(forwardsRec, forwardsReq)
	if forwardsRec.Code != http.StatusOK {
		t.Fatalf("forwards returned %d: %s", forwardsRec.Code, forwardsRec.Body.String())
	}
	if got := currentServer(); got.AgentStatus != "online" || !got.LastSeenAt.After(stale) {
		t.Fatalf("forwards request did not refresh liveness: status=%s last_seen=%s", got.AgentStatus, got.LastSeenAt)
	}
}

func TestDiscoveredNodesAndExportRejectNewlineInjection(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	ctx := context.Background()
	created, enrollmentToken, err := server.store.CreateServer(ctx, model.Server{Name: "Edge", Address: "203.0.113.30"})
	if err != nil {
		t.Fatal(err)
	}
	_, agentToken, err := server.store.Enroll(ctx, enrollmentToken, "203.0.113.30")
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte(`{"items":[
		{"name":"snell\nINERT_INJECTED","protocol":"snell","listen_port":6160,"source":"/etc/snell/snell-server.conf","snell":{"version":5,"psk":"123456789012\nINERT_PSK"}},
		{"name":"ss\nINERT_INJECTED","protocol":"shadowsocks","listen_port":8388,"source":"/etc/sing-box/config.json","shadowsocks":{"method":"aes-256-gcm","password":"secret\nINERT_PASS"}}
	]}`)
	discoverReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent/discovered-nodes", bytes.NewReader(payload))
	discoverReq.Header.Set("Content-Type", "application/json")
	discoverReq.Header.Set("Authorization", "Bearer "+agentToken)
	discoverReq.Header.Set("X-Portolan-Server-ID", created.ID)
	discoverRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(discoverRec, discoverReq)
	if discoverRec.Code != http.StatusOK {
		t.Fatalf("discovered-nodes returned %d: %s", discoverRec.Code, discoverRec.Body.String())
	}
	var discoverResp struct {
		Created  int `json:"created"`
		Updated  int `json:"updated"`
		Rejected int `json:"rejected"`
	}
	if err := json.Unmarshal(discoverRec.Body.Bytes(), &discoverResp); err != nil {
		t.Fatal(err)
	}
	if discoverResp.Created != 0 || discoverResp.Updated != 0 || discoverResp.Rejected != 2 {
		t.Fatalf("unexpected discovered-nodes result: %+v", discoverResp)
	}

	// Valid managed node: export query overrides must also reject newlines and invalid hosts.
	node, err := server.store.CreateNode(ctx, model.Node{
		ServerID: created.ID, Name: "Clean Snell", Protocol: model.ProtocolSnell, ListenPort: 6161, Enabled: true,
		Snell: &model.SnellSpec{Version: 5, PSK: "0123456789abcdef"},
	}, "Snell v5")
	if err != nil {
		t.Fatal(err)
	}
	cookie, _ := adminSession(t, server)
	for _, query := range []string{
		"?address=203.0.113.30%0AEvil%20=%20direct",
		"?address=203.0.113.30,tfo=true",
		"?name=Clean%0AEvil%20=%20direct",
		"?name=Clean%0DEvil%20=%20direct",
	} {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, authenticatedRequest(http.MethodGet, "/api/v1/nodes/"+node.ID+"/export"+query, nil, cookie, ""))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("export with %q returned %d: %s", query, rec.Code, rec.Body.String())
		}
	}

	// Printable Surge delimiters in name override omit surge_line rather than injecting directives.
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, authenticatedRequest(http.MethodGet, "/api/v1/nodes/"+node.ID+"/export?name=evil=http,198.51.100.1,80", nil, cookie, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("export with delimiter name returned %d: %s", rec.Code, rec.Body.String())
	}
	var exported struct {
		SurgeLine string `json:"surge_line"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exported); err != nil {
		t.Fatal(err)
	}
	if exported.SurgeLine != "" {
		t.Fatalf("expected empty surge_line for delimiter name, got %q", exported.SurgeLine)
	}
}
