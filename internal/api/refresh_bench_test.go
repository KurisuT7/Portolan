package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/cores/corestest"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/store"
	"github.com/KurisuT7/Portolan/internal/vault"
	_ "modernc.org/sqlite"
)

func BenchmarkConsoleRefreshConcurrency(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "bench.db")
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{41}, 32)))
	if err != nil {
		b.Fatal(err)
	}
	database, err := store.Open(dbPath, secretVault)
	if err != nil {
		b.Fatal(err)
	}

	const (
		numServers  = 20
		numNodes    = 2
		numForwards = 2
	)
	for s := range numServers {
		srv, _, err := database.CreateServer(ctx, model.Server{
			Name:            fmt.Sprintf("bench-srv-%02d", s),
			Address:         fmt.Sprintf("203.0.113.%d", 10+s),
			TrafficResetDay: (s % 10) + 1,
		})
		if err != nil {
			b.Fatal(err)
		}
		for n := range numNodes {
			if _, err := database.CreateNode(ctx, model.Node{
				ServerID:   srv.ID,
				Name:       fmt.Sprintf("node-%d-%d", s, n),
				Protocol:   model.ProtocolShadowsocks,
				ListenPort: uint16(21000 + n),
				Enabled:    true,
				SS:         &model.SSSpec{Method: "aes-256-gcm", Password: "example-password"},
			}, "aes-256-gcm"); err != nil {
				b.Fatal(err)
			}
		}
		for f := range numForwards {
			fwd, err := database.CreateForward(ctx, model.Forward{
				IngressServerID: srv.ID,
				Name:            fmt.Sprintf("fwd-%d-%d", s, f),
				ListenPort:      uint16(31000 + f),
				Networks:        []string{"tcp"},
				TargetHost:      "example.com",
				TargetPort:      443,
				Engine:          model.ForwardSingBox,
				Enabled:         true,
			})
			if err != nil {
				b.Fatal(err)
			}
			if err := database.SaveForwardProbes(ctx, srv.ID, []model.ForwardProbe{{
				ForwardID: fwd.ID,
				CheckedAt: time.Now().UTC(),
				Attempts:  3,
				Successes: 3,
				LatencyMS: 18.5,
				JitterMS:  1.1,
				Status:    "stable",
			}}); err != nil {
				b.Fatal(err)
			}
		}
	}
	if err := database.Close(); err != nil {
		b.Fatal(err)
	}

	// Bulk-seed traffic_hourly rows so /api/v1/traffic performs realistic aggregation work.
	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		b.Fatal(err)
	}
	tx, err := rawDB.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM servers`)
	if err != nil {
		b.Fatal(err)
	}
	var serverIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			b.Fatal(err)
		}
		serverIDs = append(serverIDs, id)
	}
	_ = rows.Close()

	baseHour := time.Now().UTC().Truncate(time.Hour).Add(-720 * time.Hour).Unix()
	insertRef, err := tx.PrepareContext(ctx, `INSERT INTO traffic_refs(kind,ref_id,server_id) VALUES(?,?,?) RETURNING id`)
	if err != nil {
		b.Fatal(err)
	}
	insertHour, err := tx.PrepareContext(ctx, `INSERT INTO traffic_hourly(ref,hour,rx,tx) VALUES(?,?,?,?)`)
	if err != nil {
		b.Fatal(err)
	}
	for _, srvID := range serverIDs {
		var refID int64
		if err := insertRef.QueryRowContext(ctx, store.TrafficServer, srvID, srvID).Scan(&refID); err != nil {
			b.Fatal(err)
		}
		for h := range int64(2500) {
			if _, err := insertHour.ExecContext(ctx, refID, baseHour+h*3600, 1024*1024, 2048*1024); err != nil {
				b.Fatal(err)
			}
		}
	}
	_ = insertRef.Close()
	_ = insertHour.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		b.Fatal(err)
	}

	database, err = store.Open(dbPath, secretVault)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = database.Close() })

	github := corestest.GitHub(b,
		corestest.Release{Core: model.CoreSingBox, Version: "1.14.2", Binary: []byte("sing-box 1.14.2")},
		corestest.Release{Core: model.CoreRealm, Version: "2.9.6", Binary: []byte("realm 2.9.6")},
	)
	srv, err := New(Config{
		Store:      database,
		AdminToken: "this-is-a-long-random-admin-token",
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Cores:      corestest.Client(b, github),
	})
	if err != nil {
		b.Fatal(err)
	}
	handler := srv.Handler()

	login := httptest.NewRequest(http.MethodPost, "/api/v1/session", bytes.NewReader([]byte(`{"token":"this-is-a-long-random-admin-token"}`)))
	login.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, login)
	if rec.Code != http.StatusOK {
		b.Fatalf("login failed: %d", rec.Code)
	}
	cookie := rec.Result().Cookies()[0]

	endpoints := []string{
		"/api/v1/traffic?tz=UTC",
		"/api/v1/servers",
		"/api/v1/nodes",
		"/api/v1/forwards",
		"/api/v1/forward-probes",
		"/api/v1/config-status",
		"/api/v1/cores",
	}

	doGET := func(path string) time.Duration {
		start := time.Now()
		req := authenticatedRequest(http.MethodGet, path, nil, cookie, "")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		elapsed := time.Since(start)
		if w.Code != http.StatusOK {
			b.Fatalf("GET %s returned %d: %s", path, w.Code, w.Body.String())
		}
		return elapsed
	}

	// Warm up both pools.
	for _, ep := range endpoints {
		doGET(ep)
	}

	const rounds = 15
	seqTotals := make(map[string]time.Duration, len(endpoints))
	for range rounds {
		for _, ep := range endpoints {
			seqTotals[ep] += doGET(ep)
		}
	}

	concTotals := make(map[string]time.Duration, len(endpoints))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, ep := range endpoints {
			wg.Add(1)
			go func(path string) {
				defer wg.Done()
				d := doGET(path)
				mu.Lock()
				concTotals[path] += d
				mu.Unlock()
			}(ep)
		}
		wg.Wait()
	}
	b.StopTimer()

	for _, ep := range endpoints {
		seqAvg := seqTotals[ep] / rounds
		concAvg := concTotals[ep] / time.Duration(b.N)
		ratio := float64(concAvg) / float64(max(seqAvg, time.Nanosecond))
		b.Logf("%-22s sequential=%-10v concurrent=%-10v ratio=%.2fx", ep, seqAvg.Round(time.Microsecond), concAvg.Round(time.Microsecond), ratio)
	}
}
