package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KurisuT7/Portolan/internal/configgen"
	"github.com/KurisuT7/Portolan/internal/model"
)

func TestBatchNodeExportFormatsDiscoveredAndNAT(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	ctx := context.Background()

	tokyo, _, err := server.store.CreateServer(ctx, model.Server{Name: "Tokyo", Address: "203.0.113.50"})
	if err != nil {
		t.Fatal(err)
	}
	natServer, _, err := server.store.CreateServer(ctx, model.Server{
		Name:     "NAT Edge",
		Address:  "203.0.113.51",
		NATPorts: []model.PortMapping{{Public: 31001, Host: 21001, Count: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cookie, csrf := adminSession(t, server)

	createBatch := func(serverID string, nodes []map[string]any) []string {
		t.Helper()
		data, _ := json.Marshal(map[string]any{"server_id": serverID, "nodes": nodes})
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/api/v1/nodes/batch", data, cookie, csrf))
		if recorder.Code != http.StatusCreated {
			t.Fatalf("batch create returned %d: %s", recorder.Code, recorder.Body.String())
		}
		var resp struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(resp.Items))
		for i, item := range resp.Items {
			ids[i] = item.ID
		}
		return ids
	}

	tokyoIDs := createBatch(tokyo.ID, []map[string]any{
		{
			"protocol":    model.ProtocolReality,
			"name":        "Tokyo Reality",
			"listen_port": 24501,
			"reality":     map[string]any{"handshake_server": "www.example.com", "flow": "xtls-rprx-vision"},
		},
		{
			"protocol":    model.ProtocolShadowsocks,
			"name":        "Tokyo SS ShadowTLS",
			"listen_port": 24502,
			"shadowsocks": map[string]any{"method": "2022-blake3-aes-256-gcm"},
			"shadow_tls":  map[string]any{"handshake_server": "www.example.com"},
		},
		{
			"protocol":    model.ProtocolSnell,
			"name":        "Tokyo Snell",
			"listen_port": 24503,
			"snell":       map[string]any{"version": 6, "mode": "default"},
		},
	})

	natIDs := createBatch(natServer.ID, []map[string]any{
		{
			"protocol":    model.ProtocolShadowsocks,
			"name":        "NAT SS",
			"listen_port": 21001,
			"shadowsocks": map[string]any{"method": "aes-256-gcm"},
		},
	})

	// Add an externally discovered read-only node (managed=false) on Tokyo and an unmapped discovered node on NAT Edge.
	if _, _, err := server.store.UpsertDiscoveredNodes(ctx, tokyo.ID, []model.Node{
		{
			Name:       "Discovered SS",
			Protocol:   model.ProtocolShadowsocks,
			ListenPort: 24599,
			Enabled:    true,
			Managed:    false,
			Source:     "/etc/sing-box/config.json",
			SS:         &model.SSSpec{Method: "aes-256-gcm", Password: "discovered-secret"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.store.UpsertDiscoveredNodes(ctx, natServer.ID, []model.Node{
		{
			Name:       "Unmapped NAT",
			Protocol:   model.ProtocolShadowsocks,
			ListenPort: 29999,
			Enabled:    true,
			Managed:    false,
			Source:     "/etc/sing-box/config.json",
			SS:         &model.SSSpec{Method: "aes-256-gcm", Password: "unmapped-secret"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Verify GET /api/v1/nodes still does not leak credentials or export strings, and collect discovered node IDs.
	listRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(listRecorder, authenticatedRequest(http.MethodGet, "/api/v1/nodes", nil, cookie, csrf))
	if listRecorder.Code != http.StatusOK {
		t.Fatalf("list nodes returned %d", listRecorder.Code)
	}
	listBody := listRecorder.Body.String()
	for _, forbidden := range []string{"discovered-secret", "unmapped-secret", "clash_yaml", "singbox_json", "vless://", "ss://"} {
		if strings.Contains(listBody, forbidden) {
			t.Fatalf("GET /api/v1/nodes leaked %q: %s", forbidden, listBody)
		}
	}
	var listed struct {
		Items []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	var discTokyoID, discUnmappedID string
	for _, item := range listed.Items {
		switch item.Name {
		case "Discovered SS":
			discTokyoID = item.ID
		case "Unmapped NAT":
			discUnmappedID = item.ID
		}
	}
	if discTokyoID == "" || discUnmappedID == "" {
		t.Fatalf("discovered nodes missing from list: %+v", listed.Items)
	}

	allIDs := append(append([]string{}, tokyoIDs...), natIDs[0], discTokyoID, discUnmappedID)

	callExport := func(format configgen.ExportFormat, ids []string) configgen.BatchExport {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"node_ids": ids, "format": format})
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/api/v1/nodes/export", payload, cookie, csrf))
		if recorder.Code != http.StatusOK {
			t.Fatalf("export %s returned %d: %s", format, recorder.Code, recorder.Body.String())
		}
		var result configgen.BatchExport
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}

	clash := callExport(configgen.ExportFormatClash, allIDs)
	if clash.Exported != 4 || len(clash.Skipped) != 2 {
		t.Fatalf("unexpected Clash export counts: exported=%d skipped=%+v", clash.Exported, clash.Skipped)
	}
	for _, needle := range []string{
		"proxies:\n",
		`name: "Tokyo Reality"`,
		`plugin: "shadow-tls"`,
		`name: "NAT SS"`,
		"port: 31001",
		`name: "Discovered SS"`,
	} {
		if !strings.Contains(clash.Content, needle) {
			t.Fatalf("Clash export missing %q:\n%s", needle, clash.Content)
		}
	}

	singbox := callExport(configgen.ExportFormatSingBox, allIDs)
	if singbox.Exported != 4 || len(singbox.Skipped) != 2 {
		t.Fatalf("unexpected sing-box export counts: exported=%d skipped=%+v", singbox.Exported, singbox.Skipped)
	}
	if !strings.Contains(singbox.Content, `"type": "shadowtls"`) || !strings.Contains(singbox.Content, `"server_port": 31001`) {
		t.Fatalf("unexpected sing-box export content:\n%s", singbox.Content)
	}

	surge := callExport(configgen.ExportFormatSurge, allIDs)
	if surge.Exported != 4 || len(surge.Skipped) != 2 {
		t.Fatalf("unexpected Surge export counts: exported=%d skipped=%+v", surge.Exported, surge.Skipped)
	}
	if !strings.Contains(surge.Content, "NAT SS = ss, 203.0.113.51, 31001,") || !strings.Contains(surge.Content, "Tokyo Snell = snell,") {
		t.Fatalf("unexpected Surge export content:\n%s", surge.Content)
	}

	uris := callExport(configgen.ExportFormatURI, allIDs)
	if uris.Exported != 4 || len(uris.Skipped) != 2 {
		t.Fatalf("unexpected URI export counts: exported=%d skipped=%+v", uris.Exported, uris.Skipped)
	}
	if !strings.Contains(uris.Content, "203.0.113.51:31001") {
		t.Fatalf("URI export did not use NAT public port:\n%s", uris.Content)
	}

	// Discovered nodes must remain read-only (no sync jobs triggered by export).
	jobsBefore, err := server.store.ListJobs(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	_ = callExport(configgen.ExportFormatClash, []string{discTokyoID})
	jobsAfter, err := server.store.ListJobs(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobsAfter) != len(jobsBefore) {
		t.Fatalf("batch export mutated desired state / queued jobs: before=%d after=%d", len(jobsBefore), len(jobsAfter))
	}
}

func TestBatchNodeExportAuthAndValidation(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	cookie, csrf := adminSession(t, server)
	payload := []byte(`{"node_ids":["missing"],"format":"clash"}`)

	// Unauthenticated -> 401
	unauth := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/export", strings.NewReader(string(payload)))
	server.Handler().ServeHTTP(unauth, req)
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request returned %d, want 401", unauth.Code)
	}

	// Missing CSRF -> 403
	noCSRF := httptest.NewRecorder()
	server.Handler().ServeHTTP(noCSRF, authenticatedRequest(http.MethodPost, "/api/v1/nodes/export", payload, cookie, ""))
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF returned %d, want 403", noCSRF.Code)
	}

	// Unknown node ID -> 404
	notFound := httptest.NewRecorder()
	server.Handler().ServeHTTP(notFound, authenticatedRequest(http.MethodPost, "/api/v1/nodes/export", payload, cookie, csrf))
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("unknown node ID returned %d, want 404", notFound.Code)
	}

	// Invalid format -> 400
	badFormat := httptest.NewRecorder()
	server.Handler().ServeHTTP(badFormat, authenticatedRequest(http.MethodPost, "/api/v1/nodes/export", []byte(`{"node_ids":["a"],"format":"yaml"}`), cookie, csrf))
	if badFormat.Code != http.StatusBadRequest {
		t.Fatalf("invalid format returned %d, want 400", badFormat.Code)
	}

	// Empty list -> 400
	empty := httptest.NewRecorder()
	server.Handler().ServeHTTP(empty, authenticatedRequest(http.MethodPost, "/api/v1/nodes/export", []byte(`{"node_ids":[],"format":"clash"}`), cookie, csrf))
	if empty.Code != http.StatusBadRequest {
		t.Fatalf("empty node_ids returned %d, want 400", empty.Code)
	}

	// Duplicate IDs -> 400
	dup := httptest.NewRecorder()
	server.Handler().ServeHTTP(dup, authenticatedRequest(http.MethodPost, "/api/v1/nodes/export", []byte(`{"node_ids":["a","a"],"format":"clash"}`), cookie, csrf))
	if dup.Code != http.StatusBadRequest {
		t.Fatalf("duplicate node_ids returned %d, want 400", dup.Code)
	}

	// Over 256 IDs -> 400
	many := make([]string, maxBatchExportNodes+1)
	for i := range many {
		many[i] = fmt.Sprintf("node-%d", i)
	}
	tooManyBody, _ := json.Marshal(map[string]any{"node_ids": many, "format": "clash"})
	tooMany := httptest.NewRecorder()
	server.Handler().ServeHTTP(tooMany, authenticatedRequest(http.MethodPost, "/api/v1/nodes/export", tooManyBody, cookie, csrf))
	if tooMany.Code != http.StatusBadRequest {
		t.Fatalf("over-limit node_ids returned %d, want 400", tooMany.Code)
	}
}
