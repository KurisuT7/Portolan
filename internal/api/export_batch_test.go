package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
)

func TestBatchExportRequiresAuthCSRFAndValidTargets(t *testing.T) {
	s := newTestServer(t)
	s.sessions.put("test-session", session{csrf: "test-csrf", expiresAt: time.Now().Add(time.Hour)})
	cookie := &http.Cookie{Name: "portolan_session", Value: "test-session"}

	body := []byte(`{"targets":[{"kind":"node","id":"node-1"}]}`)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/exports/batch", bytes.NewReader(body)))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated batch export status=%d", w.Code)
	}

	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodPost, "/api/v1/exports/batch", body, cookie, ""))
	if w.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF status=%d", w.Code)
	}

	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodPost, "/api/v1/exports/batch", []byte(`{"targets":[]}`), cookie, "test-csrf"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty targets status=%d", w.Code)
	}

	tooMany := make([]batchExportTarget, maxBatchExportItems+1)
	for i := range tooMany {
		tooMany[i] = batchExportTarget{Kind: "node", ID: "n"}
	}
	overBody, _ := json.Marshal(batchExportRequest{Targets: tooMany})
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodPost, "/api/v1/exports/batch", overBody, cookie, "test-csrf"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("over-limit targets status=%d", w.Code)
	}
}

func TestBatchExportNodesChainedForwardsAndNATWarnings(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	s.sessions.put("test-session", session{csrf: "test-csrf", expiresAt: time.Now().Add(time.Hour)})
	cookie := &http.Cookie{Name: "portolan_session", Value: "test-session"}

	entryA, _, err := s.store.CreateServer(ctx, model.Server{Name: "Entry A", Address: "203.0.113.10"})
	if err != nil {
		t.Fatal(err)
	}
	relayB, _, err := s.store.CreateServer(ctx, model.Server{Name: "Relay B", Address: "198.51.100.20"})
	if err != nil {
		t.Fatal(err)
	}
	exitC, _, err := s.store.CreateServer(ctx, model.Server{Name: "Exit C", Address: "192.0.2.30"})
	if err != nil {
		t.Fatal(err)
	}
	natServer, _, err := s.store.CreateServer(ctx, model.Server{
		Name:        "NAT D",
		Address:     "198.51.100.40",
		IPv4Address: "198.51.100.40",
		NATPorts:    []model.PortMapping{{Public: 31000, Host: 21000, Count: 5}},
	})
	if err != nil {
		t.Fatal(err)
	}

	nodeSS, err := s.store.CreateNode(ctx, model.Node{
		Name:       "Exit SS",
		ServerID:   exitC.ID,
		ListenPort: 24443,
		Protocol:   model.ProtocolShadowsocks,
		Enabled:    true,
		SS:         &model.SSSpec{Method: "aes-256-gcm", Password: "test-password"},
	}, "aes-256-gcm")
	if err != nil {
		t.Fatal(err)
	}
	// External discovered node on NAT server whose port is outside NAT mappings.
	if _, _, err := s.store.UpsertDiscoveredNodes(ctx, natServer.ID, []model.Node{{
		Name:       "Unmapped Snell",
		ListenPort: 29999,
		Protocol:   model.ProtocolSnell,
		Source:     "systemd:snell",
		Snell:      &model.SnellSpec{Version: 6, PSK: "correct-horse-battery"},
	}}); err != nil {
		t.Fatal(err)
	}
	allNodes, err := s.store.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var unmappedNodeID string
	for _, n := range allNodes {
		if n.Name == "Unmapped Snell" {
			unmappedNodeID = n.ID
		}
	}

	hopB, err := s.store.CreateForward(ctx, model.Forward{
		Name:            "Relay B -> Exit SS",
		IngressServerID: relayB.ID,
		ListenPort:      22001,
		TargetNodeID:    nodeSS.ID,
		Networks:        []string{"tcp", "udp"},
		Engine:          model.ForwardRealm,
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	hopA, err := s.store.CreateForward(ctx, model.Forward{
		Name:            "Entry A -> Relay B",
		IngressServerID: entryA.ID,
		ListenPort:      21001,
		TargetForwardID: hopB.ID,
		Networks:        []string{"tcp", "udp"},
		Engine:          model.ForwardRealm,
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyA, err := s.store.CreateForward(ctx, model.Forward{
		Name:             "Legacy A -> Relay B",
		IngressServerID:  entryA.ID,
		ListenPort:       21002,
		TargetServerID:   relayB.ID,
		TargetServerPort: hopB.ListenPort,
		Networks:         []string{"tcp"},
		Engine:           model.ForwardRealm,
		Enabled:          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	customFwd, err := s.store.CreateForward(ctx, model.Forward{
		Name:            "Custom host",
		IngressServerID: entryA.ID,
		ListenPort:      21003,
		TargetHost:      "example.com",
		TargetPort:      443,
		Networks:        []string{"tcp"},
		Engine:          model.ForwardRealm,
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}

	reqBody, _ := json.Marshal(batchExportRequest{
		Targets: []batchExportTarget{
			{Kind: "node", ID: nodeSS.ID},
			{Kind: "forward", ID: hopA.ID},
			{Kind: "forward", ID: legacyA.ID},
			{Kind: "node", ID: unmappedNodeID},
			{Kind: "forward", ID: customFwd.ID},
		},
	})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodPost, "/api/v1/exports/batch", reqBody, cookie, "test-csrf"))
	if w.Code != http.StatusOK {
		t.Fatalf("batch export status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []batchExportItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 5 {
		t.Fatalf("got %d items, want 5", len(resp.Items))
	}
	if resp.Items[0].Client == nil || !strings.Contains(resp.Items[0].Client.URI, "192.0.2.30:24443") {
		t.Fatalf("node export mismatch: %#v", resp.Items[0])
	}
	if resp.Items[1].Client == nil || !strings.Contains(resp.Items[1].Client.URI, "203.0.113.10:21001") || !strings.Contains(resp.Items[1].Client.SurgeLine, "203.0.113.10, 21001") {
		t.Fatalf("chained forward export mismatch: %#v", resp.Items[1])
	}
	if resp.Items[2].Client == nil || !strings.Contains(resp.Items[2].Client.URI, "203.0.113.10:21002") {
		t.Fatalf("legacy chained forward export mismatch: %#v", resp.Items[2])
	}
	if resp.Items[3].Client != nil || !strings.Contains(resp.Items[3].Warning, "NAT") {
		t.Fatalf("expected NAT warning for unmapped node: %#v", resp.Items[3])
	}
	if resp.Items[4].Client != nil || resp.Items[4].Warning == "" {
		t.Fatalf("expected warning for custom-host forward: %#v", resp.Items[4])
	}
}
