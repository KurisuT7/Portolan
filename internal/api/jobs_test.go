package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/store"
)

func TestListJobsSanitizesResultsAcrossJobTypes(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	ctx := context.Background()

	created, enrollmentToken, err := server.store.CreateServer(ctx, model.Server{Name: "Tokyo"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.store.Enroll(ctx, enrollmentToken, "198.51.100.81"); err != nil {
		t.Fatal(err)
	}
	if err := server.store.SaveRuntimeStatus(ctx, created.ID, model.RuntimeStatus{
		AgentVersion:   "v0.2.0",
		SingBoxVersion: "1.14.2",
		RealmVersion:   "2.9.4",
		Units:          []model.UnitStatus{},
	}); err != nil {
		t.Fatal(err)
	}

	// Complete the enrollment sync job with an unwhitelisted secret-bearing message.
	syncJob, err := server.store.NextJob(ctx, created.ID)
	if err != nil || syncJob == nil || syncJob.Type != "sync" {
		t.Fatalf("enrollment sync job = %#v err=%v", syncJob, err)
	}
	if err := server.store.CompleteJob(ctx, created.ID, syncJob.ID, false, `{"message":"raw secret=super-secret-key"}`); err != nil {
		t.Fatal(err)
	}

	// Enqueue and complete a whitelisted sync failure.
	if err := server.store.EnqueueSync(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	whitelistedSync, err := server.store.NextJob(ctx, created.ID)
	if err != nil || whitelistedSync == nil {
		t.Fatalf("whitelisted sync job = %#v err=%v", whitelistedSync, err)
	}
	if err := server.store.CompleteJob(ctx, created.ID, whitelistedSync.ID, false, `{"message":"核心配置校验失败，未切换到新配置。"}`); err != nil {
		t.Fatal(err)
	}

	// Enqueue and complete a succeeded sync job that should strip any raw result text.
	if err := server.store.EnqueueSync(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	succeededSync, err := server.store.NextJob(ctx, created.ID)
	if err != nil || succeededSync == nil {
		t.Fatalf("succeeded sync job = %#v err=%v", succeededSync, err)
	}
	if err := server.store.CompleteJob(ctx, created.ID, succeededSync.ID, true, `raw-stdout-with-secret-token`); err != nil {
		t.Fatal(err)
	}

	// Enqueue and complete core update jobs (whitelisted + unwhitelisted).
	if err := server.store.SetCoreTarget(ctx, model.CoreTarget{
		Core:    model.CoreSingBox,
		Version: "1.14.3",
		SHA256:  map[string]string{"amd64": strings.Repeat("a", 64), "arm64": strings.Repeat("b", 64)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.store.EnqueueCoreUpdate(ctx, created.ID, model.CoreSingBox); err != nil {
		t.Fatal(err)
	}
	coreJob, err := server.store.NextJob(ctx, created.ID)
	if err != nil || coreJob == nil {
		t.Fatalf("core job = %#v err=%v", coreJob, err)
	}
	if err := server.store.CompleteJob(ctx, created.ID, coreJob.ID, false, `{"message":"stderr: private_key=leak"}`); err != nil {
		t.Fatal(err)
	}

	// Enqueue and complete an Agent update job with a whitelisted message.
	if _, err := server.store.EnqueueAgentUpdate(ctx, created.ID, agentproto.AgentUpdatePayload{
		Version: "v0.2.1",
		SHA256: map[string]string{
			"amd64": strings.Repeat("c", 64),
			"arm64": strings.Repeat("d", 64),
		},
	}); err != nil {
		t.Fatal(err)
	}
	agentJob, err := server.store.NextJob(ctx, created.ID)
	if err != nil || agentJob == nil {
		t.Fatalf("agent job = %#v err=%v", agentJob, err)
	}
	if err := server.store.CompleteJob(ctx, created.ID, agentJob.ID, false, `{"message":"新版本 Agent 无法连接面板，未替换。"}`); err != nil {
		t.Fatal(err)
	}

	// Enqueue and complete probe jobs (succeeded with raw last_error + failed with raw error).
	forward, err := server.store.CreateForward(ctx, model.Forward{
		IngressServerID: created.ID,
		Name:            "Relay",
		ListenPort:      25001,
		Networks:        []string{"tcp"},
		TargetHost:      "example.com",
		TargetPort:      443,
		Engine:          "realm",
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Drain sync queued by CreateForward.
	if drain, err := server.store.NextJob(ctx, created.ID); err != nil || drain == nil {
		t.Fatalf("drain sync = %#v err=%v", drain, err)
	} else if err := server.store.CompleteJob(ctx, created.ID, drain.ID, true, ""); err != nil {
		t.Fatal(err)
	}

	if _, err := server.store.EnqueueForwardProbe(ctx, forward.ID); err != nil {
		t.Fatal(err)
	}
	probeOK, err := server.store.NextJob(ctx, created.ID)
	if err != nil || probeOK == nil {
		t.Fatalf("probe ok job = %#v err=%v", probeOK, err)
	}
	probePayload, _ := json.Marshal(model.ForwardProbe{
		ForwardID: forward.ID,
		ServerID:  created.ID,
		CheckedAt: time.Now().UTC(),
		Attempts:  3,
		Successes: 0,
		LatencyMS: 0,
		JitterMS:  0,
		LossPct:   100,
		Status:    "down",
		LastError: "dial tcp 203.0.113.99:443: secret-host-error",
	})
	if err := server.store.CompleteJob(ctx, created.ID, probeOK.ID, true, string(probePayload)); err != nil {
		t.Fatal(err)
	}

	if _, err := server.store.EnqueueForwardProbe(ctx, forward.ID); err != nil {
		t.Fatal(err)
	}
	probeFail, err := server.store.NextJob(ctx, created.ID)
	if err != nil || probeFail == nil {
		t.Fatalf("probe fail job = %#v err=%v", probeFail, err)
	}
	if err := server.store.CompleteJob(ctx, created.ID, probeFail.ID, false, "internal dial error with secret-token-123"); err != nil {
		t.Fatal(err)
	}

	cookie, csrf := adminSession(t, server)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodGet, "/api/v1/jobs", nil, cookie, csrf))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs: %d %s", recorder.Code, recorder.Body.String())
	}

	body := recorder.Body.String()
	for _, secret := range []string{"super-secret-key", "raw-stdout-with-secret-token", "private_key=leak", "secret-host-error", "secret-token-123"} {
		if strings.Contains(body, secret) {
			t.Fatalf("GET /api/v1/jobs leaked %q in response: %s", secret, body)
		}
	}

	var response struct {
		Items []store.JobSummary `json:"items"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	byID := map[string]store.JobSummary{}
	for _, item := range response.Items {
		byID[item.ID] = item
	}

	checkMessage := func(id, want string) {
		t.Helper()
		item, ok := byID[id]
		if !ok {
			t.Fatalf("missing job %s", id)
		}
		if want == "" {
			if item.Result != "" {
				t.Fatalf("job %s result = %q, want empty", id, item.Result)
			}
			return
		}
		var parsed struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(item.Result), &parsed); err != nil {
			t.Fatalf("job %s result %q is not JSON: %v", id, item.Result, err)
		}
		if parsed.Message != want {
			t.Fatalf("job %s message = %q, want %q", id, parsed.Message, want)
		}
	}

	checkMessage(syncJob.ID, "配置未能应用，请检查该服务器的 Agent 日志。")
	checkMessage(whitelistedSync.ID, "核心配置校验失败，未切换到新配置。")
	checkMessage(succeededSync.ID, "")
	checkMessage(coreJob.ID, "核心更新失败，请检查该服务器的 Agent 日志。")
	checkMessage(agentJob.ID, "新版本 Agent 无法连接面板，未替换。")
	checkMessage(probeOK.ID, "目标不可达（0/3 成功）")
	checkMessage(probeFail.ID, "即时探测失败，请检查该服务器的 Agent 日志。")
}

func TestPublicJobResultCoversProbeVariantsAndUnknownTypes(t *testing.T) {
	t.Parallel()
	stable, _ := json.Marshal(model.ForwardProbe{
		ForwardID: "fwd_1",
		Attempts:  3,
		Successes: 3,
		LatencyMS: 24.5,
		LossPct:   0,
		Status:    "stable",
	})
	degraded, _ := json.Marshal(model.ForwardProbe{
		ForwardID: "fwd_1",
		Attempts:  3,
		Successes: 2,
		LatencyMS: 185.2,
		LossPct:   33.3,
		Status:    "degraded",
	})
	unsupported, _ := json.Marshal(model.ForwardProbe{
		ForwardID: "fwd_1",
		Attempts:  1,
		Successes: 0,
		Status:    "unsupported",
	})

	cases := []struct {
		name    string
		jobType string
		state   string
		result  string
		want    string
	}{
		{"probe stable", "probe", "succeeded", string(stable), `{"message":"链路正常 · 24.5 ms（3/3 成功）"}`},
		{"probe degraded", "probe", "succeeded", string(degraded), `{"message":"链路波动 · 185.2 ms，丢包 33.3%（2/3 成功）"}`},
		{"probe unsupported", "probe", "succeeded", string(unsupported), `{"message":"仅 UDP 规则不支持 TCP 探测。"}`},
		{"probe malformed", "probe", "succeeded", "raw-non-json", `{"message":"已完成即时探测。"}`},
		{"probe running", "probe", "running", "raw-progress", ""},
		{"agent update succeeded", agentproto.AgentUpdateJob, "succeeded", `{"version":"v0.2.1","raw":"secret"}`, ""},
		{"unknown failed", "custom-job", "failed", "raw panic stacktrace", `{"message":"任务执行失败，请检查该服务器的 Agent 日志。"}`},
		{"unknown succeeded", "custom-job", "succeeded", "raw output", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := publicJobResult(tc.jobType, tc.state, tc.result); got != tc.want {
				t.Fatalf("publicJobResult(%q, %q, %q) = %q, want %q", tc.jobType, tc.state, tc.result, got, tc.want)
			}
		})
	}
}
