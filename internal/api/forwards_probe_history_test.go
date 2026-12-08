package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/store"
)

func loginAdminCookie(t *testing.T, server *Server) *http.Cookie {
	t.Helper()
	login := httptest.NewRequest(http.MethodPost, "/api/v1/session", bytes.NewReader([]byte(`{"token":"this-is-a-long-random-admin-token"}`)))
	login.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, login)
	if rec.Code != http.StatusOK {
		t.Fatalf("login returned %d: %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("login did not return session cookie")
	}
	return cookies[0]
}

func TestForwardProbeHistoriesEndpoint(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	cookie := loginAdminCookie(t, server)
	ctx := context.Background()

	// Empty forward set returns 200 with empty items map.
	emptyReq := authenticatedRequest(http.MethodGet, "/api/v1/forwards/probe-history", nil, cookie, "")
	emptyRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty batch probe history returned %d: %s", emptyRec.Code, emptyRec.Body.String())
	}
	var emptyPayload struct {
		Items map[string]store.ForwardProbeHistory `json:"items"`
	}
	if err := json.Unmarshal(emptyRec.Body.Bytes(), &emptyPayload); err != nil {
		t.Fatal(err)
	}
	if len(emptyPayload.Items) != 0 {
		t.Fatalf("expected 0 items for empty forward set, got %d", len(emptyPayload.Items))
	}

	entry, _, err := server.store.CreateServer(ctx, model.Server{Name: "Entry", Address: "203.0.113.10"})
	if err != nil {
		t.Fatal(err)
	}
	fwd1, err := server.store.CreateForward(ctx, model.Forward{
		IngressServerID: entry.ID, Name: "Route 1", ListenPort: 28001,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 443, Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fwd2, err := server.store.CreateForward(ctx, model.Forward{
		IngressServerID: entry.ID, Name: "Route 2", ListenPort: 28002,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 444, Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	disabledFwd, err := server.store.CreateForward(ctx, model.Forward{
		IngressServerID: entry.ID, Name: "Disabled", ListenPort: 28003,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 445, Engine: model.ForwardSingBox, Enabled: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	deletedFwd, err := server.store.CreateForward(ctx, model.Forward{
		IngressServerID: entry.ID, Name: "Deleted", ListenPort: 28004,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 446, Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	if err := server.store.SaveForwardProbes(ctx, entry.ID, []model.ForwardProbe{
		{ForwardID: fwd1.ID, CheckedAt: now.Add(-10 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 25, JitterMS: 1.5, Status: "stable"},
		{ForwardID: fwd2.ID, CheckedAt: now.Add(-10 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 45, JitterMS: 2.5, Status: "stable"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.store.DeleteForward(ctx, deletedFwd.ID); err != nil {
		t.Fatal(err)
	}

	// Valid ranges: default, 1h, 6h, 24h, 7d.
	for _, rangeQuery := range []string{"", "1h", "6h", "24h", "7d"} {
		target := "/api/v1/forwards/probe-history"
		if rangeQuery != "" {
			target += "?range=" + rangeQuery
		}
		req := authenticatedRequest(http.MethodGet, target, nil, cookie, "")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("range=%q returned %d: %s", rangeQuery, rec.Code, rec.Body.String())
		}
		var payload struct {
			Items map[string]store.ForwardProbeHistory `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("range=%q invalid JSON: %v", rangeQuery, err)
		}
		if len(payload.Items) != 2 {
			t.Fatalf("range=%q expected 2 enabled forwards, got %d", rangeQuery, len(payload.Items))
		}
		if payload.Items[fwd1.ID].Summary.SampleCount != 1 || payload.Items[fwd2.ID].Summary.SampleCount != 1 {
			t.Fatalf("range=%q unexpected sample counts: %#v", rangeQuery, payload.Items)
		}
		if _, ok := payload.Items[disabledFwd.ID]; ok {
			t.Fatalf("range=%q should exclude disabled forward", rangeQuery)
		}
		if _, ok := payload.Items[deletedFwd.ID]; ok {
			t.Fatalf("range=%q should exclude deleted forward", rangeQuery)
		}
	}

	// Explicit ids parameter filters results and ignores deleted IDs.
	idsReq := authenticatedRequest(http.MethodGet, "/api/v1/forwards/probe-history?range=24h&ids="+fwd1.ID+","+deletedFwd.ID, nil, cookie, "")
	idsRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(idsRec, idsReq)
	if idsRec.Code != http.StatusOK {
		t.Fatalf("ids query returned %d: %s", idsRec.Code, idsRec.Body.String())
	}
	var idsPayload struct {
		Items map[string]store.ForwardProbeHistory `json:"items"`
	}
	if err := json.Unmarshal(idsRec.Body.Bytes(), &idsPayload); err != nil {
		t.Fatal(err)
	}
	if len(idsPayload.Items) != 1 {
		t.Fatalf("expected 1 existing forward from ids filter, got %d", len(idsPayload.Items))
	}
	if _, ok := idsPayload.Items[fwd1.ID]; !ok {
		t.Fatal("missing requested forward in ids filter response")
	}

	// Invalid range returns 400.
	badRangeReq := authenticatedRequest(http.MethodGet, "/api/v1/forwards/probe-history?range=30d", nil, cookie, "")
	badRangeRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(badRangeRec, badRangeReq)
	if badRangeRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid range returned %d, want 400", badRangeRec.Code)
	}

	// Oversized ids query parameter length returns 400.
	longIDsReq := authenticatedRequest(http.MethodGet, "/api/v1/forwards/probe-history?range=24h&ids="+strings.Repeat("a", maxBatchProbeHistoryIDsParamLen+1), nil, cookie, "")
	longIDsRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(longIDsRec, longIDsReq)
	if longIDsRec.Code != http.StatusBadRequest {
		t.Fatalf("oversized ids param returned %d, want 400", longIDsRec.Code)
	}

	// Too many ids returns 400.
	manyIDs := make([]string, store.MaxBatchProbeHistoryIDs+1)
	for i := range manyIDs {
		manyIDs[i] = fmt.Sprintf("f%d", i)
	}
	manyIDsReq := authenticatedRequest(http.MethodGet, "/api/v1/forwards/probe-history?range=24h&ids="+strings.Join(manyIDs, ","), nil, cookie, "")
	manyIDsRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(manyIDsRec, manyIDsReq)
	if manyIDsRec.Code != http.StatusBadRequest {
		t.Fatalf("too many ids returned %d, want 400", manyIDsRec.Code)
	}

	// Single-forward endpoint remains intact.
	singleReq := authenticatedRequest(http.MethodGet, "/api/v1/forwards/"+fwd1.ID+"/probe-history?range=24h", nil, cookie, "")
	singleRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(singleRec, singleReq)
	if singleRec.Code != http.StatusOK {
		t.Fatalf("single forward probe history returned %d: %s", singleRec.Code, singleRec.Body.String())
	}
}
