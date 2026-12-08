package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func TestGetForwardProbeHistoriesMatchesSingleForwardHistory(t *testing.T) {
	t.Parallel()
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{23}, 32)))
	database, err := Open(filepath.Join(t.TempDir(), "batch-probe-history.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()

	server, _, err := database.CreateServer(ctx, model.Server{Name: "Batch probe entry"})
	if err != nil {
		t.Fatal(err)
	}
	tcpOne, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "TCP one", ListenPort: 26100,
		Networks: []string{"tcp"}, TargetHost: "target-1.example.com", TargetPort: 443,
		Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tcpTwo, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "TCP two", ListenPort: 26101,
		Networks: []string{"tcp"}, TargetHost: "target-2.example.com", TargetPort: 443,
		Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	emptyForward, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "Empty TCP", ListenPort: 26102,
		Networks: []string{"tcp"}, TargetHost: "target-3.example.com", TargetPort: 443,
		Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	udpForward, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID, Name: "UDP only", ListenPort: 26103,
		Networks: []string{"udp"}, TargetHost: "target-4.example.com", TargetPort: 53,
		Engine: model.ForwardSingBox, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	from := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
	to := from.Add(time.Hour)
	probes := []model.ForwardProbe{
		{ForwardID: tcpOne.ID, CheckedAt: from.Add(5 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 10, JitterMS: 1, Status: "stable"},
		{ForwardID: tcpOne.ID, CheckedAt: from.Add(10 * time.Minute), Attempts: 3, Successes: 2, LatencyMS: 30, JitterMS: 4, LossPct: 100.0 / 3, Status: "degraded"},
		{ForwardID: tcpOne.ID, CheckedAt: from.Add(35 * time.Minute), Attempts: 3, Successes: 0, LossPct: 100, Status: "down"},
		{ForwardID: tcpOne.ID, CheckedAt: from.Add(50 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 15, JitterMS: 2, Status: "stable"},
		{ForwardID: tcpOne.ID, CheckedAt: from.Add(55 * time.Minute), Attempts: 3, Successes: 0, Status: "unsupported"},
		{ForwardID: tcpTwo.ID, CheckedAt: from.Add(12 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 520, JitterMS: 35, Status: "degraded"},
		{ForwardID: tcpTwo.ID, CheckedAt: from.Add(42 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 22, JitterMS: 1.5, Status: "stable"},
		{ForwardID: udpForward.ID, CheckedAt: from.Add(20 * time.Minute), Attempts: 3, Successes: 0, Status: "unsupported"},
		// Outside the requested window; must be ignored.
		{ForwardID: emptyForward.ID, CheckedAt: from.Add(-5 * time.Minute), Attempts: 3, Successes: 3, LatencyMS: 99, JitterMS: 5, Status: "stable"},
	}
	if err := database.SaveForwardProbes(ctx, server.ID, probes); err != nil {
		t.Fatal(err)
	}

	bucket := 30 * time.Minute
	allIDs := []string{tcpOne.ID, tcpTwo.ID, emptyForward.ID, udpForward.ID}

	// Verify unfiltered batch matches single-forward GetForwardProbeHistory for every forward.
	allBatch, err := database.GetForwardProbeHistories(ctx, nil, from, to, bucket)
	if err != nil {
		t.Fatal(err)
	}
	if len(allBatch) != len(allIDs) {
		t.Fatalf("unfiltered batch returned %d forwards, want %d", len(allBatch), len(allIDs))
	}
	for _, id := range allIDs {
		single, err := database.GetForwardProbeHistory(ctx, id, from, to, bucket)
		if err != nil {
			t.Fatalf("single history for %s: %v", id, err)
		}
		got, ok := allBatch[id]
		if !ok {
			t.Fatalf("batch response missing forward %s", id)
		}
		if !reflect.DeepEqual(got, single) {
			t.Fatalf("batch history mismatch for %s:\ngot:  %#v\nwant: %#v", id, got, single)
		}
	}

	// Verify single-ID filter.
	singleBatch, err := database.GetForwardProbeHistories(ctx, []string{tcpOne.ID}, from, to, bucket)
	if err != nil {
		t.Fatal(err)
	}
	if len(singleBatch) != 1 || !reflect.DeepEqual(singleBatch[tcpOne.ID], allBatch[tcpOne.ID]) {
		t.Fatalf("single-ID batch mismatch: %#v", singleBatch)
	}

	// Verify multi-ID filter with duplicates and unknown IDs.
	filteredBatch, err := database.GetForwardProbeHistories(ctx, []string{tcpTwo.ID, emptyForward.ID, udpForward.ID, tcpTwo.ID, "missing-id"}, from, to, bucket)
	if err != nil {
		t.Fatal(err)
	}
	if len(filteredBatch) != 3 {
		t.Fatalf("filtered batch returned %d forwards, want 3", len(filteredBatch))
	}
	for _, id := range []string{tcpTwo.ID, emptyForward.ID, udpForward.ID} {
		if !reflect.DeepEqual(filteredBatch[id], allBatch[id]) {
			t.Fatalf("filtered batch mismatch for %s", id)
		}
	}
	if _, exists := filteredBatch["missing-id"]; exists {
		t.Fatalf("unknown forward ID should not be included in batch result")
	}

	// Verify invalid windows are rejected.
	if _, err := database.GetForwardProbeHistories(ctx, nil, to, from, bucket); err == nil {
		t.Fatal("expected error when from >= to")
	}
	if _, err := database.GetForwardProbeHistories(ctx, nil, from, to, 0); err == nil {
		t.Fatal("expected error when bucket <= 0")
	}
	if _, err := database.GetForwardProbeHistories(ctx, nil, from, from.Add(2000*time.Minute), time.Minute); err == nil {
		t.Fatal("expected error when bucket count exceeds 1000")
	}
}

func BenchmarkForwardProbeHistory24Forwards(b *testing.B) {
	secretVault, _ := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{29}, 32)))
	database, err := Open(filepath.Join(b.TempDir(), "bench.db"), secretVault)
	if err != nil {
		b.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()

	server, _, err := database.CreateServer(ctx, model.Server{Name: "Bench entry"})
	if err != nil {
		b.Fatal(err)
	}

	const forwardCount = 24
	ids := make([]string, 0, forwardCount)
	to := time.Now().UTC()
	from := to.Add(-24 * time.Hour)
	probes := make([]model.ForwardProbe, 0, forwardCount*48)

	for i := 0; i < forwardCount; i++ {
		fwd, err := database.CreateForward(ctx, model.Forward{
			IngressServerID: server.ID,
			Name:            fmt.Sprintf("Route %02d", i+1),
			ListenPort:      uint16(27000 + i),
			Networks:        []string{"tcp"},
			TargetHost:      "target.example.com",
			TargetPort:      443,
			Engine:          model.ForwardSingBox,
			Enabled:         true,
		})
		if err != nil {
			b.Fatal(err)
		}
		ids = append(ids, fwd.ID)
		for sample := 0; sample < 48; sample++ {
			probes = append(probes, model.ForwardProbe{
				ForwardID: fwd.ID,
				CheckedAt: from.Add(time.Duration(sample) * 30 * time.Minute),
				Attempts:  3,
				Successes: 3,
				LatencyMS: 20 + float64(sample%10),
				JitterMS:  1.2,
				Status:    "stable",
			})
		}
	}
	if err := database.SaveForwardProbes(ctx, server.ID, probes); err != nil {
		b.Fatal(err)
	}

	b.Run("N_SingleQueries", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for _, id := range ids {
				if _, err := database.GetForwardProbeHistory(ctx, id, from, to, 15*time.Minute); err != nil {
					b.Fatal(err)
				}
			}
		}
	})

	b.Run("SingleBatchQuery", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			histories, err := database.GetForwardProbeHistories(ctx, ids, from, to, 15*time.Minute)
			if err != nil {
				b.Fatal(err)
			}
			if len(histories) != forwardCount {
				b.Fatalf("got %d histories, want %d", len(histories), forwardCount)
			}
		}
	})
}
