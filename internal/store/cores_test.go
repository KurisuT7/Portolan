package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/model"
)

func TestCoreUpdatesUseTheTargetAndReplacePendingRequests(t *testing.T) {
	ctx := context.Background()
	s, server, _ := forwardTestStore(t)
	if _, err := s.EnqueueCoreUpdate(ctx, server.ID, model.CoreSingBox); !errors.Is(err, ErrConflict) {
		t.Fatalf("update without a target: %v", err)
	}
	digests := map[string]string{"amd64": "a", "arm64": "b"}
	for _, version := range []string{"1.14.2", "1.14.3"} {
		if err := s.SetCoreTarget(ctx, model.CoreTarget{Core: model.CoreSingBox, Version: version, SHA256: digests}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.EnqueueCoreUpdate(ctx, server.ID, model.CoreSingBox); err != nil {
			t.Fatal(err)
		}
	}
	targets, err := s.CoreTargets(ctx)
	if err != nil || targets[model.CoreSingBox].Version != "1.14.3" || !reflect.DeepEqual(targets[model.CoreSingBox].SHA256, digests) {
		t.Fatalf("targets = %#v err=%v", targets, err)
	}
	job, err := s.NextJob(ctx, server.ID)
	if err != nil || job == nil || job.Type != "update-sing-box" {
		t.Fatalf("job = %#v err=%v", job, err)
	}
	var payload agentproto.CoreUpdatePayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil || payload.Version != "1.14.3" || payload.SHA256["arm64"] != "b" {
		t.Fatalf("payload = %#v err=%v", payload, err)
	}
	if next, err := s.NextJob(ctx, server.ID); err != nil || next != nil {
		t.Fatalf("superseded update still queued: %#v err=%v", next, err)
	}
	if err := s.CompleteJob(ctx, server.ID, job.ID, false, `{"message":"x"}`); err != nil {
		t.Fatal(err)
	}
	latest, err := s.LatestUpdates(ctx)
	if err != nil || len(latest) != 1 || latest[0].ID != job.ID || latest[0].State != "failed" {
		t.Fatalf("latest = %#v err=%v", latest, err)
	}
	if _, err := s.EnqueueCoreUpdate(ctx, "srv_missing", model.CoreSingBox); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing server: %v", err)
	}
}

func TestAgentUpdatesReplacePendingRequestsAndAppearWithCoreUpdates(t *testing.T) {
	ctx := context.Background()
	s, server, _ := forwardTestStore(t)
	for _, version := range []string{"v0.2.0", "v0.2.1"} {
		payload := agentproto.AgentUpdatePayload{Version: version, SHA256: map[string]string{"amd64": "a", "arm64": "b"}}
		if _, err := s.EnqueueAgentUpdate(ctx, server.ID, payload); err != nil {
			t.Fatal(err)
		}
	}
	job, err := s.NextJob(ctx, server.ID)
	if err != nil || job == nil || job.Type != agentproto.AgentUpdateJob {
		t.Fatalf("job = %#v err=%v", job, err)
	}
	var payload agentproto.AgentUpdatePayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil || payload.Version != "v0.2.1" || payload.SHA256["amd64"] != "a" {
		t.Fatalf("payload = %#v err=%v", payload, err)
	}
	if next, err := s.NextJob(ctx, server.ID); err != nil || next != nil {
		t.Fatalf("superseded update still queued: %#v err=%v", next, err)
	}
	latest, err := s.LatestUpdates(ctx)
	if err != nil || len(latest) != 1 || latest[0].ID != job.ID || latest[0].State != "running" {
		t.Fatalf("latest = %#v err=%v", latest, err)
	}
	if _, err := s.EnqueueAgentUpdate(ctx, "srv_missing", payload); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing server: %v", err)
	}
}

func TestNextJobWithholdsPendingJobsDuringActiveAgentUpdateAndWakesOnCompletion(t *testing.T) {
	ctx := context.Background()
	s, server, _ := forwardTestStore(t)

	payload := agentproto.AgentUpdatePayload{Version: "v0.4.8", SHA256: map[string]string{"amd64": "a", "arm64": "b"}}
	if _, err := s.EnqueueAgentUpdate(ctx, server.ID, payload); err != nil {
		t.Fatal(err)
	}
	updateJob, err := s.NextJob(ctx, server.ID)
	if err != nil || updateJob == nil || updateJob.Type != agentproto.AgentUpdateJob {
		t.Fatalf("expected agent update job, got %#v err=%v", updateJob, err)
	}
	if err := s.EnqueueSync(ctx, server.ID); err != nil {
		t.Fatal(err)
	}

	// While update-agent is running within its active window, NextJob must withhold pending sync jobs.
	if blocked, err := s.NextJob(ctx, server.ID); err != nil || blocked != nil {
		t.Fatalf("NextJob leased job during active agent update: %#v err=%v", blocked, err)
	}

	changed, unwatch := s.WatchJobs(server.ID)
	defer unwatch()
	if err := s.CompleteJob(ctx, server.ID, updateJob.ID, true, `{"version":"v0.4.8"}`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("CompleteJob did not wake WatchJobs after agent update completion")
	}

	syncJob, err := s.NextJob(ctx, server.ID)
	if err != nil || syncJob == nil || syncJob.Type != "sync" {
		t.Fatalf("expected queued sync job after agent update completion, got %#v err=%v", syncJob, err)
	}

	// A stale running agent update older than agentUpdateLeaseBlock must not deadlock the queue.
	if _, err := s.EnqueueAgentUpdate(ctx, server.ID, payload); err != nil {
		t.Fatal(err)
	}
	staleUpdate, err := s.NextJob(ctx, server.ID)
	if err != nil || staleUpdate == nil || staleUpdate.Type != agentproto.AgentUpdateJob {
		t.Fatalf("expected second agent update job, got %#v err=%v", staleUpdate, err)
	}
	staleStart := time.Now().UTC().Add(-agentUpdateLeaseBlock - time.Minute).Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `UPDATE jobs SET started_at=? WHERE id=?`, staleStart, staleUpdate.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueSync(ctx, server.ID); err != nil {
		t.Fatal(err)
	}
	unblocked, err := s.NextJob(ctx, server.ID)
	if err != nil || unblocked == nil || unblocked.Type != "sync" {
		t.Fatalf("stale running agent update wedged NextJob: %#v err=%v", unblocked, err)
	}
}
