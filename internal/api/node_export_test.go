package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/qrcode"
)

func TestNodeExportAndSaveReturnQRWithNoStoreAndPreserveListBoundaries(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	ctx := context.Background()
	entry, _, err := server.store.CreateServer(ctx, model.Server{Name: "Entry", Address: "203.0.113.50"})
	if err != nil {
		t.Fatal(err)
	}
	cookie, csrf := adminSession(t, server)
	call := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var data []byte
		if body != nil {
			data, _ = json.Marshal(body)
		}
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, authenticatedRequest(method, path, data, cookie, csrf))
		return recorder
	}

	// Single create returns client.qr with Cache-Control: no-store.
	createRec := call(http.MethodPost, "/api/v1/nodes", map[string]any{
		"server_id":   entry.ID,
		"name":        "Tokyo Reality",
		"protocol":    model.ProtocolReality,
		"listen_port": 24500,
		"reality":     map[string]any{"handshake_server": "www.example.com", "flow": "xtls-rprx-vision"},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create returned %d: %s", createRec.Code, createRec.Body.String())
	}
	if got := createRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("create Cache-Control = %q, want no-store", got)
	}
	var created struct {
		ID     string `json:"id"`
		Client struct {
			URI string         `json:"uri"`
			QR  *qrcode.Matrix `json:"qr"`
		} `json:"client"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.Client.URI, "vless://") || created.Client.QR == nil || created.Client.QR.Size <= 0 {
		t.Fatalf("expected vless URI and QR in create response: %s", createRec.Body.String())
	}

	// Update returns client.qr with Cache-Control: no-store.
	updateRec := call(http.MethodPut, "/api/v1/nodes/"+created.ID, map[string]any{
		"name":        "Tokyo Reality Updated",
		"listen_port": 24501,
		"reality":     map[string]any{"handshake_server": "www.example.com", "flow": "xtls-rprx-vision"},
	})
	if updateRec.Code != http.StatusOK {
		t.Fatalf("update returned %d: %s", updateRec.Code, updateRec.Body.String())
	}
	if got := updateRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("update Cache-Control = %q, want no-store", got)
	}
	var updated struct {
		Client struct {
			URI string         `json:"uri"`
			QR  *qrcode.Matrix `json:"qr"`
		} `json:"client"`
	}
	if err := json.Unmarshal(updateRec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(updated.Client.URI, ":24501") || updated.Client.QR == nil {
		t.Fatalf("expected updated URI and QR: %s", updateRec.Body.String())
	}

	// Batch create returns QR for Reality/SS and omits QR for Snell, with Cache-Control: no-store.
	batchRec := call(http.MethodPost, "/api/v1/nodes/batch", map[string]any{
		"server_id": entry.ID,
		"nodes": []map[string]any{
			{"protocol": model.ProtocolShadowsocks, "name": "Edge SS", "listen_port": 24502, "shadowsocks": map[string]any{"method": "aes-256-gcm"}},
			{"protocol": model.ProtocolSnell, "name": "Edge Snell", "listen_port": 24503, "snell": map[string]any{"version": 6}},
		},
	})
	if batchRec.Code != http.StatusCreated {
		t.Fatalf("batch create returned %d: %s", batchRec.Code, batchRec.Body.String())
	}
	if got := batchRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("batch create Cache-Control = %q, want no-store", got)
	}
	var batch struct {
		Items []struct {
			ID     string `json:"id"`
			Client struct {
				URI       string         `json:"uri"`
				SurgeLine string         `json:"surge_line"`
				QR        *qrcode.Matrix `json:"qr"`
			} `json:"client"`
		} `json:"items"`
	}
	if err := json.Unmarshal(batchRec.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Items) != 2 || batch.Items[0].Client.QR == nil || batch.Items[1].Client.QR != nil {
		t.Fatalf("unexpected batch QR payload: %s", batchRec.Body.String())
	}
	snellID := batch.Items[1].ID

	// Export endpoint: direct + via-forward override + Snell omission + Cache-Control: no-store.
	directRec := call(http.MethodGet, "/api/v1/nodes/"+created.ID+"/export", nil)
	if directRec.Code != http.StatusOK || directRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("direct export failed: %d cache=%q body=%s", directRec.Code, directRec.Header().Get("Cache-Control"), directRec.Body.String())
	}
	var directExport struct {
		URI string         `json:"uri"`
		QR  *qrcode.Matrix `json:"qr"`
	}
	if err := json.Unmarshal(directRec.Body.Bytes(), &directExport); err != nil {
		t.Fatal(err)
	}
	wantDirectQR, err := qrcode.Encode(directExport.URI)
	if err != nil {
		t.Fatal(err)
	}
	if directExport.QR == nil || directExport.QR.Size != wantDirectQR.Size || strings.Join(directExport.QR.Rows, "\n") != strings.Join(wantDirectQR.Rows, "\n") {
		t.Fatal("direct export QR does not match exported URI")
	}

	fwdRec := call(http.MethodGet, "/api/v1/nodes/"+created.ID+"/export?address=198.51.100.10&port=30001&name=Relay", nil)
	if fwdRec.Code != http.StatusOK || fwdRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("forward export failed: %d cache=%q body=%s", fwdRec.Code, fwdRec.Header().Get("Cache-Control"), fwdRec.Body.String())
	}
	var fwdExport struct {
		URI string         `json:"uri"`
		QR  *qrcode.Matrix `json:"qr"`
	}
	if err := json.Unmarshal(fwdRec.Body.Bytes(), &fwdExport); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fwdExport.URI, "@198.51.100.10:30001") {
		t.Fatalf("forward export did not rewrite endpoint: %s", fwdExport.URI)
	}
	wantFwdQR, err := qrcode.Encode(fwdExport.URI)
	if err != nil {
		t.Fatal(err)
	}
	if fwdExport.QR == nil || strings.Join(fwdExport.QR.Rows, "\n") != strings.Join(wantFwdQR.Rows, "\n") {
		t.Fatal("forward export QR does not match rewritten URI")
	}

	snellRec := call(http.MethodGet, "/api/v1/nodes/"+snellID+"/export", nil)
	if snellRec.Code != http.StatusOK || snellRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("snell export failed: %d cache=%q", snellRec.Code, snellRec.Header().Get("Cache-Control"))
	}
	if strings.Contains(snellRec.Body.String(), `"qr"`) {
		t.Fatalf("snell export must omit qr: %s", snellRec.Body.String())
	}

	// Externally discovered (managed=false) Shadowsocks node exports QR while staying read-only.
	if _, _, err := server.store.UpsertDiscoveredNodes(ctx, entry.ID, []model.Node{{
		Name:       "External SS",
		ListenPort: 24520,
		Protocol:   model.ProtocolShadowsocks,
		Source:     "/etc/sing-box/config.json",
		Enabled:    true,
		SS:         &model.SSSpec{Method: "aes-256-gcm", Password: "discovered-secret"},
	}}); err != nil {
		t.Fatal(err)
	}
	nodes, err := server.store.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var discoveredID string
	for _, node := range nodes {
		if !node.Managed {
			discoveredID = node.ID
			break
		}
	}
	if discoveredID == "" {
		t.Fatal("discovered node not found")
	}
	extRec := call(http.MethodGet, "/api/v1/nodes/"+discoveredID+"/export", nil)
	if extRec.Code != http.StatusOK || extRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("discovered export failed: %d cache=%q body=%s", extRec.Code, extRec.Header().Get("Cache-Control"), extRec.Body.String())
	}
	var extExport struct {
		URI string         `json:"uri"`
		QR  *qrcode.Matrix `json:"qr"`
	}
	if err := json.Unmarshal(extRec.Body.Bytes(), &extExport); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(extExport.URI, "ss://") || extExport.QR == nil || extExport.QR.Size <= 0 {
		t.Fatalf("expected QR for discovered Shadowsocks node: %s", extRec.Body.String())
	}

	// GET /api/v1/nodes must never return credentials or QR matrices.
	listRec := call(http.MethodGet, "/api/v1/nodes", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list nodes returned %d: %s", listRec.Code, listRec.Body.String())
	}
	body := listRec.Body.String()
	for _, forbidden := range []string{`"qr"`, `"uri"`, "discovered-secret", "vless://", "ss://"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("GET /api/v1/nodes leaked %q: %s", forbidden, body)
		}
	}
}
