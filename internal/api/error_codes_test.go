package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/store"
)

type apiErrorBody struct {
	Code    string `json:"code"`
	Error   string `json:"error"`
	Details string `json:"details"`
}

func decodeAPIError(t *testing.T, recorder *httptest.ResponseRecorder) apiErrorBody {
	t.Helper()
	var body apiErrorBody
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", recorder.Body.String(), err)
	}
	if body.Code == "" {
		t.Errorf("expected non-empty error code in %q", recorder.Body.String())
	}
	if body.Error == "" {
		t.Errorf("expected non-empty error message in %q", recorder.Body.String())
	}
	hasChinese := false
	for _, r := range body.Error {
		if unicode.Is(unicode.Han, r) {
			hasChinese = true
			break
		}
	}
	if !hasChinese {
		t.Errorf("expected Chinese error message, got %q (code=%q)", body.Error, body.Code)
	}
	return body
}

func TestWriteErrorHelpersEmitStructuredChineseErrors(t *testing.T) {
	server := newTestServer(t)

	t.Run("internalError hides raw error and filesystem paths", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.internalError(recorder, errors.New("open /var/lib/portolan-panel/portolan.db: permission denied"))
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", recorder.Code)
		}
		body := decodeAPIError(t, recorder)
		if body.Code != "internal_error" {
			t.Errorf("code = %q, want internal_error", body.Code)
		}
		if body.Details != "" {
			t.Errorf("internalError must not expose details, got %q", body.Details)
		}
		if strings.Contains(recorder.Body.String(), "/var/lib") {
			t.Errorf("internalError leaked filesystem path: %s", recorder.Body.String())
		}
	})

	t.Run("writeStoreError maps store sentinels to stable codes", func(t *testing.T) {
		cases := []struct {
			name        string
			err         error
			wantStatus  int
			wantCode    string
			wantDetails string
		}{
			{"not found", store.ErrNotFound, http.StatusNotFound, "not_found", ""},
			{"english invalid input", fmt.Errorf("%w: listen port must be between 1 and 65535", store.ErrInvalidInput), http.StatusBadRequest, "invalid_input", "listen port must be between 1 and 65535"},
			{"batch english invalid input", fmt.Errorf("%w: 第 2 个节点：listen port must be between 1 and 65535", store.ErrInvalidInput), http.StatusBadRequest, "invalid_input", "listen port must be between 1 and 65535"},
			{"chinese invalid input", fmt.Errorf("%w: 已停用的规则不执行探测", store.ErrInvalidInput), http.StatusBadRequest, "invalid_input", ""},
			{"conflict", fmt.Errorf("%w: 列表已变化，请刷新后重新排序", store.ErrConflict), http.StatusConflict, "conflict", ""},
			{"read only", store.ErrReadOnly, http.StatusConflict, "read_only_node", ""},
			{"agent offline", store.ErrAgentOffline, http.StatusServiceUnavailable, "agent_offline", ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				server.writeStoreError(recorder, tc.err)
				if recorder.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d", recorder.Code, tc.wantStatus)
				}
				body := decodeAPIError(t, recorder)
				if body.Code != tc.wantCode {
					t.Errorf("code = %q, want %q", body.Code, tc.wantCode)
				}
				if body.Details != tc.wantDetails {
					t.Errorf("details = %q, want %q", body.Details, tc.wantDetails)
				}
			})
		}
	})
}

func TestHandlersReturnStructuredErrorCodes(t *testing.T) {
	server := newTestServer(t)
	cookie, csrf := adminSession(t, server)
	admin := func(method, target, body string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, authenticatedRequest(method, target, []byte(body), cookie, csrf))
		return recorder
	}

	// servers.go: invalid JSON
	if rec := admin(http.MethodPost, "/api/v1/servers", `{"unknown":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("createServer invalid JSON status = %d, want 400", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "invalid_json" || body.Details == "" {
		t.Errorf("createServer invalid JSON = %+v", body)
	}

	// Create a server without address to test node export errors
	createdServer, enrollToken, err := server.store.CreateServer(context.Background(), model.Server{Name: "Edge"})
	if err != nil {
		t.Fatal(err)
	}
	node, err := server.store.CreateNode(context.Background(), model.Node{
		ServerID:   createdServer.ID,
		Name:       "Node1",
		Protocol:   model.ProtocolShadowsocks,
		ListenPort: 8388,
		Enabled:    true,
		SS:         &model.SSSpec{Method: "aes-256-gcm", Password: "secret"},
	}, "aes-256-gcm")
	if err != nil {
		t.Fatal(err)
	}

	// nodes.go: empty batch
	if rec := admin(http.MethodPost, "/api/v1/nodes/batch", fmt.Sprintf(`{"server_id":%q,"nodes":[]}`, createdServer.ID)); rec.Code != http.StatusBadRequest {
		t.Fatalf("createNodes empty status = %d, want 400", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "empty_node_batch" {
		t.Errorf("createNodes empty code = %q, want empty_node_batch", body.Code)
	}

	// nodes.go: unsupported protocol
	if rec := admin(http.MethodPost, "/api/v1/nodes", fmt.Sprintf(`{"server_id":%q,"name":"Bad","protocol":"wireguard","listen_port":8443}`, createdServer.ID)); rec.Code != http.StatusBadRequest {
		t.Fatalf("createNode unsupported protocol status = %d, want 400", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "invalid_input" || !strings.Contains(body.Error, "不支持的节点协议") {
		t.Errorf("createNode unsupported protocol = %+v", body)
	}

	// nodes.go: export while server address is pending
	if rec := admin(http.MethodGet, "/api/v1/nodes/"+node.ID+"/export", ""); rec.Code != http.StatusConflict {
		t.Fatalf("exportNode pending address status = %d, want 409", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "server_address_pending" {
		t.Errorf("exportNode pending address code = %q, want server_address_pending", body.Code)
	}

	// nodes.go: export with invalid published port
	if rec := admin(http.MethodGet, "/api/v1/nodes/"+node.ID+"/export?address=203.0.113.1&port=0", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("exportNode invalid port status = %d, want 400", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "invalid_published_port" {
		t.Errorf("exportNode invalid port code = %q, want invalid_published_port", body.Code)
	}

	// forwards.go: invalid JSON & invalid probe range
	if rec := admin(http.MethodPost, "/api/v1/forwards", `{bad`); rec.Code != http.StatusBadRequest {
		t.Fatalf("createForward invalid JSON status = %d, want 400", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "invalid_json" {
		t.Errorf("createForward invalid JSON code = %q, want invalid_json", body.Code)
	}
	if rec := admin(http.MethodGet, "/api/v1/forwards/fwd_missing/probe-history?range=30d", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("forwardProbeHistory invalid range status = %d, want 400", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "invalid_probe_range" {
		t.Errorf("forwardProbeHistory invalid range code = %q, want invalid_probe_range", body.Code)
	}

	// cores.go: unknown core, invalid version, missing target, legacy agent
	if rec := admin(http.MethodPut, "/api/v1/cores/unknown", `{"version":"1.14.3"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown core status = %d, want 404", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "unknown_core" {
		t.Errorf("unknown core code = %q, want unknown_core", body.Code)
	}
	if rec := admin(http.MethodPut, "/api/v1/cores/sing-box", `{"version":"1.10.0"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid core version status = %d, want 400", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "invalid_core_version" {
		t.Errorf("invalid core version code = %q, want invalid_core_version", body.Code)
	}
	if rec := admin(http.MethodPost, "/api/v1/cores/sing-box/rollout", ""); rec.Code != http.StatusConflict {
		t.Fatalf("rollout without target status = %d, want 409", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "core_target_not_set" {
		t.Errorf("rollout without target code = %q, want core_target_not_set", body.Code)
	}
	if rec := admin(http.MethodPost, "/api/v1/servers/"+createdServer.ID+"/cores/sing-box", ""); rec.Code != http.StatusConflict {
		t.Fatalf("updateServerCore legacy agent status = %d, want 409", rec.Code)
	} else if body := decodeAPIError(t, rec); body.Code != "agent_too_old" {
		t.Errorf("updateServerCore legacy agent code = %q, want agent_too_old", body.Code)
	}

	// forwards.go: failed probe moves raw agent result into details
	forward, err := server.store.CreateForward(context.Background(), model.Forward{
		IngressServerID: createdServer.ID,
		Name:            "F1",
		ListenPort:      9000,
		Networks:        []string{"tcp"},
		TargetHost:      "203.0.113.2",
		TargetPort:      443,
		Engine:          model.ForwardRealm,
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Enroll server so it is online and EnqueueForwardProbe succeeds
	if _, _, err := server.store.Enroll(context.Background(), enrollToken, "203.0.113.1"); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- admin(http.MethodPost, "/api/v1/forwards/"+forward.ID+"/probe", "")
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if job, nextErr := server.store.NextJob(context.Background(), createdServer.ID); nextErr == nil && job != nil {
			if job.Type == "probe" {
				_ = server.store.CompleteJob(context.Background(), createdServer.ID, job.ID, false, "dial tcp 203.0.113.2:443: i/o timeout")
			} else {
				_ = server.store.CompleteJob(context.Background(), createdServer.ID, job.ID, true, "{}")
			}
		}
		select {
		case rec := <-done:
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("failed probe status = %d, want 502", rec.Code)
			}
			body := decodeAPIError(t, rec)
			if body.Code != "probe_failed" {
				t.Errorf("failed probe code = %q, want probe_failed", body.Code)
			}
			if strings.Contains(body.Error, "dial tcp") {
				t.Errorf("failed probe leaked raw socket error in primary message: %q", body.Error)
			}
			if !strings.Contains(body.Details, "dial tcp 203.0.113.2:443: i/o timeout") {
				t.Errorf("failed probe missing raw details: %q", body.Details)
			}
			return
		default:
			time.Sleep(25 * time.Millisecond)
		}
	}
	t.Fatal("timed out waiting for probe failure response")
}
