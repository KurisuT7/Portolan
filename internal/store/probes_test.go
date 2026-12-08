package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func openProbeTestStore(t *testing.T) *Store {
	t.Helper()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{31}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "probe-batch.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestGetForwardProbeHistoriesMatchesSingleAndFiltersEnabledAndIDs(t *testing.T) {
	t.Parallel()
	database := openProbeTestStore(t)
	ctx := context.Background()

	server, _, err := database.CreateServer(ctx, model.Server{Name: "Batch ingress"})
	if err != nil {
		t.Fatal(err)
	}
	enabledWithProbes, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "Enabled A", ListenPort: 27001,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 443, Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	enabledNoProbes, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "Enabled B", ListenPort: 27002,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 444, Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	disabledForward, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "Disabled C", ListenPort: 27003,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 445, Engine: model.ForwardSingBox, Enabled: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	deletedForward, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "Deleted D", ListenPort: 27004,
		Networks: []string{"tcp"}, TargetHost: "target.example", TargetPort: 446, Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	from := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
	to := from.Add(time.Hour)
	probes := []model.ForwardProbe{
		{ForwardID: enabledWithProbes.ID, CheckedAt: from.Add(5 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 12, JitterMS: 1, Status: "stable"},
		{ForwardID: enabledWithProbes.ID, CheckedAt: from.Add(35 * time.Minute), Attempts: 3, Successes: 2, LatencyMS: 42, JitterMS: 5, LossPct: 100.0 / 3, Status: "degraded"},
		{ForwardID: disabledForward.ID, CheckedAt: from.Add(10 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 20, JitterMS: 2, Status: "stable"},
		{ForwardID: deletedForward.ID, CheckedAt: from.Add(15 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 18, JitterMS: 1, Status: "stable"},
	}
	if err := database.SaveForwardProbes(ctx, server.ID, probes); err != nil {
		t.Fatal(err)
	}
	if err := database.DeleteForward(ctx, deletedForward.ID); err != nil {
		t.Fatal(err)
	}

	// Nil IDs returns all enabled forwards (including those without probes) and excludes disabled/deleted forwards.
	allEnabled, err := database.GetForwardProbeHistories(ctx, nil, from, to, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(allEnabled) != 2 {
		t.Fatalf("expected 2 enabled forwards, got %d (%v)", len(allEnabled), allEnabled)
	}
	if _, ok := allEnabled[disabledForward.ID]; ok {
		t.Fatal("disabled forward should not be included when ids is omitted")
	}
	if _, ok := allEnabled[deletedForward.ID]; ok {
		t.Fatal("deleted forward should not be included")
	}

	singleA, err := database.GetForwardProbeHistory(ctx, enabledWithProbes.ID, from, to, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(allEnabled[enabledWithProbes.ID], singleA) {
		t.Fatalf("batch history differs from single history:\ngot:  %#v\nwant: %#v", allEnabled[enabledWithProbes.ID], singleA)
	}

	singleB, err := database.GetForwardProbeHistory(ctx, enabledNoProbes.ID, from, to, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(allEnabled[enabledNoProbes.ID], singleB) {
		t.Fatalf("batch empty-probe history differs from single history:\ngot:  %#v\nwant: %#v", allEnabled[enabledNoProbes.ID], singleB)
	}

	// Explicit IDs returns requested existing forwards (even disabled), deduplicates, and omits deleted/missing IDs.
	byIDs, err := database.GetForwardProbeHistories(ctx, []string{enabledWithProbes.ID, disabledForward.ID, deletedForward.ID, "fwd_missing", enabledWithProbes.ID}, from, to, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(byIDs) != 2 {
		t.Fatalf("expected 2 existing requested forwards, got %d", len(byIDs))
	}
	if _, ok := byIDs[enabledWithProbes.ID]; !ok {
		t.Fatal("missing enabledWithProbes in explicit IDs result")
	}
	if _, ok := byIDs[disabledForward.ID]; !ok {
		t.Fatal("missing disabledForward in explicit IDs result")
	}
	if _, ok := byIDs[deletedForward.ID]; ok {
		t.Fatal("deleted forward should be omitted")
	}
}

func TestGetForwardProbeHistoriesEmptyAndValidation(t *testing.T) {
	t.Parallel()
	database := openProbeTestStore(t)
	ctx := context.Background()

	from := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
	to := from.Add(time.Hour)

	// Empty database returns empty map without error.
	empty, err := database.GetForwardProbeHistories(ctx, nil, from, to, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected empty map, got %d items", len(empty))
	}

	// Blank-only IDs slice returns empty map without error.
	blank, err := database.GetForwardProbeHistories(ctx, []string{"", "  "}, from, to, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(blank) != 0 {
		t.Fatalf("expected empty map for blank ids, got %d items", len(blank))
	}

	// Invalid range returns ErrInvalidInput.
	if _, err := database.GetForwardProbeHistories(ctx, nil, to, from, 15*time.Minute); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for reversed range, got %v", err)
	}
	if _, err := database.GetForwardProbeHistories(ctx, nil, from, to, 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for zero bucket, got %v", err)
	}
	if _, err := database.GetForwardProbeHistories(ctx, nil, from, to, time.Second); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for too many buckets, got %v", err)
	}

	// Too many IDs returns ErrInvalidInput.
	tooMany := make([]string, MaxBatchProbeHistoryIDs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("fwd_%d", i)
	}
	if _, err := database.GetForwardProbeHistories(ctx, tooMany, from, to, 15*time.Minute); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for too many ids, got %v", err)
	}
}
