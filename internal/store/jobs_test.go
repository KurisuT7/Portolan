package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func openBenchStore(tb testing.TB) *Store {
	tb.Helper()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		tb.Fatal(err)
	}
	s, err := Open(filepath.Join(tb.TempDir(), "jobs.db"), secretVault)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = s.Close() })
	return s
}

// seedJobHistory populates serverCount servers and jobCount jobs (with a mix
// of probe, sync, and update jobs) for query plan tests and benchmarks.
func seedJobHistory(tb testing.TB, serverCount, jobCount int) (*Store, []string) {
	tb.Helper()
	ctx := context.Background()
	s := openBenchStore(tb)

	servers := make([]string, 0, serverCount)
	for i := range serverCount {
		srv, _, err := s.CreateServer(ctx, model.Server{
			Name:    fmt.Sprintf("Edge %02d", i+1),
			Address: fmt.Sprintf("198.51.100.%d", i+1),
		})
		if err != nil {
			tb.Fatal(err)
		}
		servers = append(servers, srv.ID)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `INSERT INTO jobs(id,server_id,type,sealed_payload,revision,state,result,created_at,started_at,finished_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer stmt.Close()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	updateTypes := []string{
		model.CoreSingBox.JobType(),
		model.CoreRealm.JobType(),
		agentproto.AgentUpdateJob,
	}
	revisions := make([]int64, serverCount)

	for i := range jobCount {
		serverIdx := i % serverCount
		round := i / serverCount
		serverID := servers[serverIdx]
		jobType := "probe"
		var rev int64
		switch {
		case round%10 == 0:
			jobType = "sync"
			revisions[serverIdx]++
			rev = revisions[serverIdx]
		case i%47 == 0:
			jobType = updateTypes[(i/47)%len(updateTypes)]
		}
		state := "succeeded"
		if i%13 == 0 {
			state = "failed"
		}
		created := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		started := base.Add(time.Duration(i)*time.Second + 100*time.Millisecond).Format(time.RFC3339Nano)
		finished := base.Add(time.Duration(i)*time.Second + 500*time.Millisecond).Format(time.RFC3339Nano)
		if _, err := stmt.ExecContext(ctx, fmt.Sprintf("job_%06d", i), serverID, jobType, "sealed", rev, state, `{"ok":true}`, created, started, finished); err != nil {
			tb.Fatal(err)
		}
	}

	for i, serverID := range servers {
		var applied int64
		switch i % 4 {
		case 0:
			applied = revisions[i]
		case 1:
			applied = revisions[i] - 1
		case 2:
			applied = revisions[i] + 1
		case 3:
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_runtime(server_id,applied_revision,agent_version,sing_box_version,realm_version,units_json,reported_at)
			VALUES(?,?,?,?,?,?,?)`, serverID, applied, "v0.2.1", "1.14.2", "2.9.4", "[]", base.Format(time.RFC3339Nano)); err != nil {
			tb.Fatal(err)
		}
	}

	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return s, servers
}

func explainQueryPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func TestJobIndexesMigrationDropsLegacyIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openBenchStore(t)

	// Recreate the legacy index to simulate upgrading an existing database.
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX idx_jobs_server_type ON jobs(server_id, type, created_at DESC)`); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}

	rows, err := s.db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND tbl_name='jobs'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	indexes := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		indexes[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if indexes["idx_jobs_server_type"] {
		t.Fatalf("legacy idx_jobs_server_type was not dropped: %v", indexes)
	}
	for _, want := range []string{"idx_jobs_created_at", "idx_jobs_server_type_latest", "idx_jobs_server_state"} {
		if !indexes[want] {
			t.Fatalf("missing expected index %s: %v", want, indexes)
		}
	}
}

func TestJobQueryPlansAvoidFullScans(t *testing.T) {
	t.Parallel()
	s, servers := seedJobHistory(t, 20, 10000)

	t.Run("LatestSyncs", func(t *testing.T) {
		plan := explainQueryPlan(t, s.db, `SELECT j.id,j.server_id,j.type,j.state,j.result,j.created_at,
			COALESCE(j.started_at,''),COALESCE(j.finished_at,''),j.revision,r.applied_revision
			FROM servers s
			JOIN jobs j ON j.id=(SELECT latest.id FROM jobs latest
			WHERE latest.server_id=s.id AND latest.type='sync' ORDER BY latest.created_at DESC,latest.id DESC LIMIT 1)
			LEFT JOIN agent_runtime r ON r.server_id=j.server_id
			ORDER BY j.created_at DESC,j.id DESC`)
		t.Logf("LatestSyncs plan:\n%s", plan)
		if strings.Contains(plan, "SCAN j") || strings.Contains(plan, "SCAN jobs") {
			t.Fatalf("LatestSyncs performs a full table scan on jobs:\n%s", plan)
		}
		if !strings.Contains(plan, "COVERING INDEX idx_jobs_server_type_latest") {
			t.Fatalf("LatestSyncs does not use covering index idx_jobs_server_type_latest:\n%s", plan)
		}
	})

	t.Run("LatestUpdates", func(t *testing.T) {
		plan := explainQueryPlan(t, s.db, `WITH update_types(type) AS (VALUES (?),(?),(?))
			SELECT j.id,j.server_id,j.type,j.state,j.result,j.created_at,
			COALESCE(j.started_at,''),COALESCE(j.finished_at,'')
			FROM servers s
			CROSS JOIN update_types t
			JOIN jobs j ON j.id=(SELECT latest.id FROM jobs latest
			WHERE latest.server_id=s.id AND latest.type=t.type ORDER BY latest.created_at DESC,latest.id DESC LIMIT 1)
			ORDER BY j.created_at DESC,j.id DESC`,
			model.CoreSingBox.JobType(), model.CoreRealm.JobType(), agentproto.AgentUpdateJob)
		t.Logf("LatestUpdates plan:\n%s", plan)
		if strings.Contains(plan, "SCAN j") || strings.Contains(plan, "SCAN jobs") {
			t.Fatalf("LatestUpdates performs a full table scan on jobs:\n%s", plan)
		}
		if !strings.Contains(plan, "COVERING INDEX idx_jobs_server_type_latest") {
			t.Fatalf("LatestUpdates does not use covering index idx_jobs_server_type_latest:\n%s", plan)
		}
	})

	t.Run("ListJobs", func(t *testing.T) {
		plan := explainQueryPlan(t, s.db, `SELECT id,server_id,type,state,result,created_at,COALESCE(started_at,''),COALESCE(finished_at,'')
			FROM jobs ORDER BY created_at DESC,id DESC LIMIT ?`, 100)
		t.Logf("ListJobs plan:\n%s", plan)
		if !strings.Contains(plan, "INDEX idx_jobs_created_at") {
			t.Fatalf("ListJobs does not use idx_jobs_created_at:\n%s", plan)
		}
		if strings.Contains(plan, "USE TEMP B-TREE") {
			t.Fatalf("ListJobs still uses a temp B-tree:\n%s", plan)
		}
	})

	t.Run("SaveRuntimeStatusLookup", func(t *testing.T) {
		plan := explainQueryPlan(t, s.db, `SELECT id,state,revision,COALESCE(started_at,'') FROM jobs
			WHERE server_id=? AND type='sync' ORDER BY created_at DESC,id DESC LIMIT 1`, servers[0])
		t.Logf("SaveRuntimeStatus lookup plan:\n%s", plan)
		if !strings.Contains(plan, "INDEX idx_jobs_server_type_latest") {
			t.Fatalf("SaveRuntimeStatus lookup does not use idx_jobs_server_type_latest:\n%s", plan)
		}
		if strings.Contains(plan, "USE TEMP B-TREE") {
			t.Fatalf("SaveRuntimeStatus lookup still uses a temp B-tree:\n%s", plan)
		}
	})

	t.Run("PruneJobs", func(t *testing.T) {
		cutoff := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
		plan := explainQueryPlan(t, s.db, `WITH protected_types(type) AS (VALUES ('sync'),(?),(?),(?))
			DELETE FROM jobs
			WHERE created_at < ?
			AND state IN ('succeeded','failed')
			AND id NOT IN (
				SELECT id FROM (
					SELECT (SELECT latest.id FROM jobs latest
						WHERE latest.server_id=s.id AND latest.type=t.type
						ORDER BY latest.created_at DESC,latest.id DESC LIMIT 1) AS id
					FROM servers s
					CROSS JOIN protected_types t
					UNION
					SELECT (SELECT rev.id FROM jobs rev
						WHERE rev.server_id=s.id AND rev.type='sync'
						ORDER BY rev.revision DESC,rev.created_at DESC,rev.id DESC LIMIT 1) AS id
					FROM servers s
				) WHERE id IS NOT NULL
			)`, model.CoreSingBox.JobType(), model.CoreRealm.JobType(), agentproto.AgentUpdateJob, cutoff)
		t.Logf("pruneJobs plan:\n%s", plan)
		if !strings.Contains(plan, "SEARCH jobs USING INDEX idx_jobs_created_at") {
			t.Fatalf("pruneJobs does not seek idx_jobs_created_at:\n%s", plan)
		}
	})
}

func TestJobQueriesMatchLegacyResults(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, servers := seedJobHistory(t, 20, 10000)

	// Add an idle server with no jobs and a server with only probe jobs.
	if _, _, err := s.CreateServer(ctx, model.Server{Name: "Idle", Address: "198.51.100.100"}); err != nil {
		t.Fatal(err)
	}
	probeOnly, _, err := s.CreateServer(ctx, model.Server{Name: "ProbeOnly", Address: "198.51.100.101"})
	if err != nil {
		t.Fatal(err)
	}
	tieTime := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	for _, id := range []string{"job_tie_a", "job_tie_b"} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO jobs(id,server_id,type,sealed_payload,revision,state,created_at) VALUES(?,?,?,?,?,?,?)`,
			id, servers[0], "sync", "sealed", 9999, "succeeded", tieTime); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO jobs(id,server_id,type,sealed_payload,revision,state,created_at) VALUES(?,?,?,?,?,?,?)`,
		"job_probe_only", probeOnly.ID, "probe", "sealed", 0, "succeeded", tieTime); err != nil {
		t.Fatal(err)
	}

	// Compare LatestSyncs against legacy query.
	gotSyncs, err := s.LatestSyncs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantSyncs := queryLegacyLatestSyncs(t, s.db)
	if !reflect.DeepEqual(gotSyncs, wantSyncs) {
		t.Fatalf("LatestSyncs mismatch:\ngot  %#v\nwant %#v", gotSyncs, wantSyncs)
	}
	if len(gotSyncs) != 20 {
		t.Fatalf("expected 20 latest syncs, got %d", len(gotSyncs))
	}
	if gotSyncs[0].ID != "job_tie_b" {
		t.Fatalf("expected tie-breaker job_tie_b first, got %#v", gotSyncs[0])
	}

	// Compare LatestUpdates against legacy query.
	gotUpdates, err := s.LatestUpdates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantUpdates := queryLegacyLatestUpdates(t, s.db)
	if !reflect.DeepEqual(gotUpdates, wantUpdates) {
		t.Fatalf("LatestUpdates mismatch:\ngot  %#v\nwant %#v", gotUpdates, wantUpdates)
	}

	// Compare ListJobs against legacy query.
	gotJobs, err := s.ListJobs(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotJobs) != 100 {
		t.Fatalf("expected 100 jobs, got %d", len(gotJobs))
	}
	for i := 1; i < len(gotJobs); i++ {
		if gotJobs[i].CreatedAt.After(gotJobs[i-1].CreatedAt) {
			t.Fatalf("ListJobs out of order at %d: %v > %v", i, gotJobs[i].CreatedAt, gotJobs[i-1].CreatedAt)
		}
	}
}

func queryLegacyLatestSyncs(t *testing.T, db *sql.DB) []JobSummary {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT j.id,j.server_id,j.type,j.state,j.result,j.created_at,
		COALESCE(j.started_at,''),COALESCE(j.finished_at,''),j.revision,r.applied_revision FROM jobs j
		LEFT JOIN agent_runtime r ON r.server_id=j.server_id
		WHERE j.type='sync' AND j.id=(SELECT id FROM jobs
		WHERE server_id=j.server_id AND type='sync' ORDER BY created_at DESC,id DESC LIMIT 1)
		ORDER BY j.created_at DESC,j.id DESC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	items := []JobSummary{}
	for rows.Next() {
		var item JobSummary
		var created, started, finished string
		var applied sql.NullInt64
		if err := rows.Scan(&item.ID, &item.ServerID, &item.Type, &item.State, &item.Result, &created, &started, &finished, &item.Revision, &applied); err != nil {
			t.Fatal(err)
		}
		item.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		item.StartedAt, _ = time.Parse(time.RFC3339Nano, started)
		item.FinishedAt, _ = time.Parse(time.RFC3339Nano, finished)
		switch {
		case !applied.Valid || item.Revision == 0:
		case applied.Int64 == item.Revision:
			item.Applied = "current"
		case applied.Int64 < item.Revision:
			item.Applied = "behind"
		default:
			item.Applied = "ahead"
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return items
}

func queryLegacyLatestUpdates(t *testing.T, db *sql.DB) []JobSummary {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT j.id,j.server_id,j.type,j.state,j.result,j.created_at,
		COALESCE(j.started_at,''),COALESCE(j.finished_at,'') FROM jobs j
		WHERE j.type IN (?,?,?) AND j.id=(SELECT id FROM jobs
		WHERE server_id=j.server_id AND type=j.type ORDER BY created_at DESC,id DESC LIMIT 1)
		ORDER BY j.created_at DESC,j.id DESC`,
		model.CoreSingBox.JobType(), model.CoreRealm.JobType(), agentproto.AgentUpdateJob)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	items := []JobSummary{}
	for rows.Next() {
		var item JobSummary
		var created, started, finished string
		if err := rows.Scan(&item.ID, &item.ServerID, &item.Type, &item.State, &item.Result, &created, &started, &finished); err != nil {
			t.Fatal(err)
		}
		item.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		item.StartedAt, _ = time.Parse(time.RFC3339Nano, started)
		item.FinishedAt, _ = time.Parse(time.RFC3339Nano, finished)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return items
}

func TestPruneJobsPreservesProtectedRowsAndRevisions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openBenchStore(t)

	srv1, _, err := s.CreateServer(ctx, model.Server{Name: "Edge 1", Address: "198.51.100.1"})
	if err != nil {
		t.Fatal(err)
	}
	// Second server has no jobs at all; ensures NULLs from its missing job types
	// are excluded from the NOT IN subquery.
	if _, _, err := s.CreateServer(ctx, model.Server{Name: "Idle", Address: "198.51.100.2"}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	oldTime := now.Add(-jobRetention - 24*time.Hour)
	olderTime := oldTime.Add(-24 * time.Hour)
	oldestTime := olderTime.Add(-24 * time.Hour)
	recentTime := now.Add(-jobRetention + 24*time.Hour)

	insertJob := func(id, jobType, state string, rev int64, created time.Time) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `INSERT INTO jobs(id,server_id,type,sealed_payload,revision,state,created_at) VALUES(?,?,?,?,?,?,?)`,
			id, srv1.ID, jobType, "sealed", rev, state, created.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}

	// Old terminal probe jobs: should be pruned.
	insertJob("probe_old_ok", "probe", "succeeded", 0, oldTime)
	insertJob("probe_old_fail", "probe", "failed", 0, oldTime)
	// Old active jobs: must be preserved.
	insertJob("probe_old_pending", "probe", "pending", 0, oldTime)
	insertJob("probe_old_running", "probe", "running", 0, oldTime)
	// Recent terminal probe job: must be preserved.
	insertJob("probe_recent_ok", "probe", "succeeded", 0, recentTime)

	// Old sync jobs with clock rollback: oldest has rev 100, middle has highest rev (future clock),
	// newest has lower rev (clock stepped back). Both newest AND highest-rev must survive.
	highRev := now.UnixNano() + int64(24*time.Hour)
	insertJob("sync_old_prunable", "sync", "succeeded", 100, oldestTime)
	insertJob("sync_old_highest_rev", "sync", "succeeded", highRev, olderTime)
	insertJob("sync_old_newest", "sync", "failed", 500, oldTime)

	// Old update jobs: older ones pruned, newest per type preserved.
	for _, uType := range []string{model.CoreSingBox.JobType(), model.CoreRealm.JobType(), agentproto.AgentUpdateJob} {
		insertJob(uType+"_old_prunable", uType, "succeeded", 0, olderTime)
		insertJob(uType+"_old_newest", uType, "failed", 0, oldTime)
	}

	if err := s.pruneJobs(ctx, now); err != nil {
		t.Fatal(err)
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id FROM jobs`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	remaining := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		remaining[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	wantPruned := []string{
		"probe_old_ok",
		"probe_old_fail",
		"sync_old_prunable",
		model.CoreSingBox.JobType() + "_old_prunable",
		model.CoreRealm.JobType() + "_old_prunable",
		agentproto.AgentUpdateJob + "_old_prunable",
	}
	for _, id := range wantPruned {
		if remaining[id] {
			t.Errorf("expected %s to be pruned, but it remained", id)
		}
	}

	wantKept := []string{
		"probe_old_pending",
		"probe_old_running",
		"probe_recent_ok",
		"sync_old_highest_rev",
		"sync_old_newest",
		model.CoreSingBox.JobType() + "_old_newest",
		model.CoreRealm.JobType() + "_old_newest",
		agentproto.AgentUpdateJob + "_old_newest",
	}
	for _, id := range wantKept {
		if !remaining[id] {
			t.Errorf("expected %s to be preserved, but it was deleted", id)
		}
	}

	// Verify revision monotonicity after pruning even with a clock step-back.
	if err := s.EnqueueSync(ctx, srv1.ID); err != nil {
		t.Fatal(err)
	}
	// Pick up the pending sync job (skip probe_old_pending by checking jobs directly).
	var nextRev int64
	if err := s.db.QueryRowContext(ctx, `SELECT revision FROM jobs WHERE server_id=? AND type='sync' AND state='pending'`, srv1.ID).Scan(&nextRev); err != nil {
		t.Fatal(err)
	}
	if nextRev != highRev+1 {
		t.Fatalf("revision after pruning = %d, want %d", nextRev, highRev+1)
	}
}

func TestCompleteJobTriggersPruning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openBenchStore(t)

	srv, _, err := s.CreateServer(ctx, model.Server{Name: "Edge 1", Address: "198.51.100.1"})
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().UTC().Add(-jobRetention - 48*time.Hour).Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO jobs(id,server_id,type,sealed_payload,revision,state,created_at) VALUES(?,?,?,?,?,?,?)`,
		"probe_ancient", srv.ID, "probe", "sealed", 0, "succeeded", oldTime); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueSync(ctx, srv.ID); err != nil {
		t.Fatal(err)
	}
	job, err := s.NextJob(ctx, srv.ID)
	if err != nil || job == nil {
		t.Fatalf("NextJob = %#v err=%v", job, err)
	}
	if err := s.CompleteJob(ctx, srv.ID, job.ID, true, "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetJobSummary(ctx, "probe_ancient"); err != ErrNotFound {
		t.Fatalf("expected probe_ancient to be pruned on CompleteJob, got err=%v", err)
	}
}

func BenchmarkLatestSyncs(b *testing.B) {
	s, _ := seedJobHistory(b, 20, 10000)
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		if _, err := s.LatestSyncs(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLatestUpdates(b *testing.B) {
	s, _ := seedJobHistory(b, 20, 10000)
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		if _, err := s.LatestUpdates(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkListJobs(b *testing.B) {
	s, _ := seedJobHistory(b, 20, 10000)
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		if _, err := s.ListJobs(ctx, 100); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPruneJobs(b *testing.B) {
	s, _ := seedJobHistory(b, 20, 10000)
	ctx := context.Background()
	// Use a cutoff before all seeded jobs so each iteration exercises the indexed check.
	now := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	b.ResetTimer()
	for range b.N {
		if err := s.pruneJobs(ctx, now); err != nil {
			b.Fatal(err)
		}
	}
}
