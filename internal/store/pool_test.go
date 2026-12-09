package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func testVault(t *testing.T, seed byte) *vault.Vault {
	t.Helper()
	v, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestReadPoolEnforcesQueryOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "state.db"), testVault(t, 31))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if s.readDB == nil || s.readDB == s.db {
		t.Fatalf("file-backed store should use distinct reader and writer pools")
	}
	if got := s.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("writer MaxOpenConnections = %d, want 1", got)
	}
	wantReadMax := max(4, runtime.NumCPU())
	if got := s.readDB.Stats().MaxOpenConnections; got != wantReadMax {
		t.Fatalf("reader MaxOpenConnections = %d, want %d", got, wantReadMax)
	}

	var journalMode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("writer journal_mode = %q, want wal", journalMode)
	}
	var synchronous int
	if err := s.db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if synchronous != 1 {
		t.Fatalf("writer synchronous = %d, want 1 (NORMAL)", synchronous)
	}

	var queryOnly int
	if err := s.readDB.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&queryOnly); err != nil {
		t.Fatal(err)
	}
	if queryOnly != 1 {
		t.Fatalf("reader query_only = %d, want 1", queryOnly)
	}

	_, err = s.readDB.ExecContext(ctx, `INSERT INTO core_targets(core,version,sha256_amd64,sha256_arm64,updated_at) VALUES('sing-box','1.0.0','a','b','2026-01-01T00:00:00Z')`)
	if err == nil {
		t.Fatal("expected write statement on s.readDB to fail under PRAGMA query_only(1)")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "readonly") {
		t.Fatalf("expected readonly error on s.readDB write, got: %v", err)
	}
}

func TestOpenInMemoryReusesWriterPool(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(":memory:", testVault(t, 33))
	if err != nil {
		t.Fatal(err)
	}
	if s.readDB != s.db {
		t.Fatalf("in-memory store must reuse writer pool for reads")
	}
	server, _, err := s.CreateServer(ctx, model.Server{Name: "InMemory", Address: "198.51.100.10"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetServer(ctx, server.ID)
	if err != nil || got.ID != server.ID {
		t.Fatalf("GetServer on in-memory store failed: %#v, err=%v", got, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close on in-memory store returned error: %v", err)
	}
}

func TestCloseLeavesNoWALSidecarsAfterCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "sidecar.db")
	s, err := Open(dbPath, testVault(t, 35))
	if err != nil {
		t.Fatal(err)
	}

	server, _, err := s.CreateServer(ctx, model.Server{Name: "Sidecar", Address: "203.0.113.5"})
	if err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	// Exercise both pools concurrently so reader connections are open against WAL.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.GetServer(ctx, server.ID)
			_, _ = s.ListServers(ctx)
		}()
	}
	wg.Wait()

	if err := s.Close(); err != nil {
		t.Fatalf("Store.Close failed: %v", err)
	}

	checkDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		_ = checkDB.Close()
		t.Fatal(err)
	}
	if err := checkDB.Close(); err != nil {
		t.Fatal(err)
	}

	for _, sidecar := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if _, err := os.Lstat(sidecar); err == nil {
			t.Fatalf("SQLite sidecar remained after closing both pools and checkpointing: %s", sidecar)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func TestConcurrentReadsAndAgentWritesNoBusy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "stress.db"), testVault(t, 37))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const numServers = 4
	serverIDs := make([]string, numServers)
	forwardIDs := make([]string, numServers)
	for i := range numServers {
		srv, token, err := s.CreateServer(ctx, model.Server{
			Name:    fmt.Sprintf("srv-%d", i),
			Address: fmt.Sprintf("203.0.113.%d", 10+i),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Enroll(ctx, token, srv.Address); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateNode(ctx, model.Node{
			ServerID:   srv.ID,
			Name:       fmt.Sprintf("node-%d", i),
			Protocol:   model.ProtocolShadowsocks,
			ListenPort: uint16(21000 + i),
			Enabled:    true,
			SS:         &model.SSSpec{Method: "aes-256-gcm", Password: "example-password"},
		}, "aes-256-gcm"); err != nil {
			t.Fatal(err)
		}
		fwd, err := s.CreateForward(ctx, model.Forward{
			IngressServerID: srv.ID,
			Name:            fmt.Sprintf("fwd-%d", i),
			ListenPort:      uint16(31000 + i),
			Networks:        []string{"tcp"},
			TargetHost:      "example.com",
			TargetPort:      443,
			Engine:          model.ForwardSingBox,
			Enabled:         true,
		})
		if err != nil {
			t.Fatal(err)
		}
		serverIDs[i] = srv.ID
		forwardIDs[i] = fwd.ID
	}

	errCh := make(chan error, 64)
	reportErr := func(op string, err error) {
		if err == nil {
			return
		}
		select {
		case errCh <- fmt.Errorf("%s: %w", op, err):
		default:
		}
	}

	var wg sync.WaitGroup
	const iterations = 40

	// Concurrent readers simulating parallel console refresh queries.
	for r := range 6 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range iterations {
				switch (worker + i) % 8 {
				case 0:
					_, err := s.ListServers(ctx)
					reportErr("ListServers", err)
				case 1:
					_, err := s.ListNodes(ctx)
					reportErr("ListNodes", err)
				case 2:
					_, err := s.ListForwards(ctx)
					reportErr("ListForwards", err)
				case 3:
					_, err := s.LatestForwardProbes(ctx)
					reportErr("LatestForwardProbes", err)
				case 4:
					_, err := s.LatestSyncs(ctx)
					reportErr("LatestSyncs", err)
				case 5:
					_, err := s.CoreTargets(ctx)
					reportErr("CoreTargets", err)
				case 6:
					_, err := s.TrafficSummary(ctx, time.UTC)
					reportErr("TrafficSummary", err)
				case 7:
					_, _, _, err := s.AdminTOTP(ctx)
					reportErr("AdminTOTP", err)
				}
			}
		}(r)
	}

	// Concurrent agent writers: SaveForwardProbes, SaveTraffic, SaveRuntimeStatus, NextJob.
	for idx := range numServers {
		serverID := serverIDs[idx]
		forwardID := forwardIDs[idx]

		wg.Add(4)
		go func() {
			defer wg.Done()
			for i := range iterations {
				err := s.SaveForwardProbes(ctx, serverID, []model.ForwardProbe{{
					ForwardID: forwardID,
					CheckedAt: time.Now().UTC(),
					Attempts:  3,
					Successes: 3,
					LatencyMS: float64(10 + i%5),
					JitterMS:  1.2,
					Status:    "stable",
				}})
				reportErr("SaveForwardProbes", err)
			}
		}()

		go func() {
			defer wg.Done()
			for i := range iterations {
				err := s.SaveTraffic(ctx, serverID, model.TrafficReport{
					BootID:    "boot-1",
					PortEpoch: "epoch-1",
					Interfaces: []model.InterfaceTraffic{{
						Name: "eth0",
						RX:   uint64((i + 1) * 1024),
						TX:   uint64((i + 1) * 2048),
					}},
					Ports: []model.PortTraffic{{
						Port: uint16(31000 + idx),
						RX:   uint64((i + 1) * 512),
						TX:   uint64((i + 1) * 512),
					}},
				})
				reportErr("SaveTraffic", err)
			}
		}()

		go func() {
			defer wg.Done()
			for i := range iterations {
				err := s.SaveRuntimeStatus(ctx, serverID, model.RuntimeStatus{
					AppliedRevision: int64(i + 1),
					AgentVersion:    "v0.0.0-test",
					SingBoxVersion:  "1.14.2",
					RealmVersion:    "2.7.0",
				})
				reportErr("SaveRuntimeStatus", err)
			}
		}()

		go func() {
			defer wg.Done()
			for i := range iterations {
				if i%5 == 0 {
					reportErr("EnqueueSync", s.EnqueueSync(ctx, serverID))
				}
				job, err := s.NextJob(ctx, serverID)
				reportErr("NextJob", err)
				if job != nil {
					reportErr("CompleteJob", s.CompleteJob(ctx, serverID, job.ID, true, "ok"))
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent store operation failed: %v", err)
	}
}
