package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
)

const (
	MaxBatchProbeHistoryIDs     = 200
	forwardOwnerLookupChunkSize = 500
)

func (s *Store) SaveForwardProbes(ctx context.Context, serverID string, probes []model.ForwardProbe) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	if len(probes) > 0 {
		owners, err := loadForwardOwners(ctx, tx, probes)
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO forward_probes
		  (forward_id,server_id,checked_at,attempts,successes,latency_ms,jitter_ms,loss_percent,status,last_error)
		  VALUES(?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for _, probe := range probes {
			if err := probe.Validate(); err != nil {
				return err
			}
			owner, ok := owners[probe.ForwardID]
			if !ok {
				return ErrNotFound
			}
			if owner != serverID {
				return errors.New("forward does not belong to authenticated agent")
			}
			checkedAt := probe.CheckedAt.UTC()
			if checkedAt.IsZero() || checkedAt.After(now.Add(2*time.Minute)) {
				checkedAt = now
			}
			if _, err := stmt.ExecContext(ctx, probe.ForwardID, serverID, checkedAt.Format(time.RFC3339Nano), probe.Attempts,
				probe.Successes, probe.LatencyMS, probe.JitterMS, probe.LossPct, probe.Status, probe.LastError); err != nil {
				return err
			}
		}
		if err := stmt.Close(); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM forward_probes WHERE checked_at < ?`, now.Add(-7*24*time.Hour).Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

func loadForwardOwners(ctx context.Context, tx *sql.Tx, probes []model.ForwardProbe) (map[string]string, error) {
	seen := make(map[string]struct{}, len(probes))
	ids := make([]string, 0, len(probes))
	for _, probe := range probes {
		if strings.TrimSpace(probe.ForwardID) == "" {
			continue
		}
		if _, ok := seen[probe.ForwardID]; ok {
			continue
		}
		seen[probe.ForwardID] = struct{}{}
		ids = append(ids, probe.ForwardID)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	owners := make(map[string]string, len(ids))
	for start := 0; start < len(ids); start += forwardOwnerLookupChunkSize {
		end := start + forwardOwnerLookupChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		query := `SELECT id, ingress_server_id FROM forwards WHERE id IN (` + strings.Repeat("?,", len(chunk)-1) + `?)`
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, owner string
			if err := rows.Scan(&id, &owner); err != nil {
				rows.Close()
				return nil, err
			}
			owners[id] = owner
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return owners, nil
}

func (s *Store) LatestForwardProbes(ctx context.Context) ([]model.ForwardProbe, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT p.forward_id,p.server_id,p.checked_at,p.attempts,p.successes,
	  p.latency_ms,p.jitter_ms,p.loss_percent,p.status,p.last_error
	  FROM forwards f JOIN forward_probes p ON p.id=(SELECT latest.id FROM forward_probes latest
	  WHERE latest.forward_id=f.id ORDER BY latest.checked_at DESC,latest.id DESC LIMIT 1)
	  ORDER BY p.checked_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	probes := []model.ForwardProbe{}
	for rows.Next() {
		var probe model.ForwardProbe
		var checked string
		if err := rows.Scan(&probe.ForwardID, &probe.ServerID, &checked, &probe.Attempts, &probe.Successes, &probe.LatencyMS,
			&probe.JitterMS, &probe.LossPct, &probe.Status, &probe.LastError); err != nil {
			return nil, err
		}
		probe.CheckedAt, _ = time.Parse(time.RFC3339Nano, checked)
		probes = append(probes, probe)
	}
	return probes, rows.Err()
}

type probeBucket struct {
	attempts    int
	successes   int
	jitterTotal float64
	latencies   []float64
	sawDown     bool
}

type probeHistoryAccumulator struct {
	buckets              map[int]*probeBucket
	summaryLatencies     []float64
	summaryJitterTotal   float64
	summaryMetricSamples int
	summaryAttempts      int
	summarySuccesses     int
	sampleCount          int
	incidents            int
	inIncident           bool
}

func newProbeHistoryAccumulator() *probeHistoryAccumulator {
	return &probeHistoryAccumulator{
		buckets: make(map[int]*probeBucket),
	}
}

func (a *probeHistoryAccumulator) add(from time.Time, bucket time.Duration, checkedAt time.Time, attempts, successes int, latencyMS, jitterMS float64, status string) {
	index := int(checkedAt.Sub(from) / bucket)
	item := a.buckets[index]
	if item == nil {
		item = &probeBucket{}
		a.buckets[index] = item
	}
	a.sampleCount++

	if status == "unsupported" {
		return
	}
	if status == "down" {
		item.sawDown = true
	}
	item.attempts += attempts
	item.successes += successes
	a.summaryAttempts += attempts
	a.summarySuccesses += successes
	if successes > 0 {
		item.latencies = append(item.latencies, latencyMS)
		item.jitterTotal += jitterMS
		a.summaryLatencies = append(a.summaryLatencies, latencyMS)
		a.summaryJitterTotal += jitterMS
		a.summaryMetricSamples++
	}
	unhealthy := status == "degraded" || status == "down"
	if unhealthy && !a.inIncident {
		a.incidents++
	}
	a.inIncident = unhealthy
}

func (a *probeHistoryAccumulator) build(from, to time.Time, bucket time.Duration) ForwardProbeHistory {
	history := ForwardProbeHistory{
		Summary: ForwardProbeHistorySummary{
			Incidents:   a.incidents,
			SampleCount: a.sampleCount,
			From:        from.UTC(),
			To:          to.UTC(),
		},
		Points: []ForwardProbeHistoryPoint{},
	}
	if a.summaryAttempts > 0 {
		availability := 100 * float64(a.summarySuccesses) / float64(a.summaryAttempts)
		history.Summary.AvailabilityPercent = &availability
		history.Summary.LossPercent = 100 - availability
	}
	if a.summaryMetricSamples > 0 {
		history.Summary.AverageLatencyMS = averageProbeMetric(a.summaryLatencies)
		history.Summary.P95LatencyMS = percentileProbeMetric(a.summaryLatencies, 0.95)
		history.Summary.AverageJitterMS = a.summaryJitterTotal / float64(a.summaryMetricSamples)
	}

	bucketCount := int(math.Ceil(float64(to.Sub(from)) / float64(bucket)))
	for index := 0; index < bucketCount; index++ {
		item := a.buckets[index]
		if item == nil {
			history.Points = append(history.Points, ForwardProbeHistoryPoint{
				CheckedAt: from.UTC().Add(time.Duration(index) * bucket),
				Status:    "unknown",
			})
			continue
		}
		point := ForwardProbeHistoryPoint{
			CheckedAt: from.UTC().Add(time.Duration(index) * bucket),
			Status:    "unsupported",
			Attempts:  item.attempts,
			Successes: item.successes,
		}
		averageLatency := 0.0
		averageJitter := 0.0
		if len(item.latencies) > 0 {
			averageLatency = averageProbeMetric(item.latencies)
			averageJitter = item.jitterTotal / float64(len(item.latencies))
			point.LatencyMS = averageLatency
			point.JitterMS = averageJitter
		}
		if item.attempts > 0 {
			availability := 100 * float64(item.successes) / float64(item.attempts)
			point.Availability = &availability
			point.LossPercent = 100 - availability
			if item.successes == 0 {
				point.Status = "down"
				point.Reasons = append(point.Reasons, "unreachable")
			} else {
				if item.sawDown {
					point.Reasons = append(point.Reasons, "unreachable")
				}
				if item.successes < item.attempts {
					point.Reasons = append(point.Reasons, "packet_loss")
				}
				if averageLatency > 500 {
					point.Reasons = append(point.Reasons, "high_latency")
				}
				if averageJitter > 30 {
					point.Reasons = append(point.Reasons, "high_jitter")
				}
				if len(point.Reasons) > 0 {
					point.Status = "degraded"
				} else {
					point.Status = "stable"
				}
			}
		}
		history.Points = append(history.Points, point)
	}
	return history
}

func validateProbeHistoryRange(from, to time.Time, bucket time.Duration) error {
	if !from.Before(to) || bucket <= 0 {
		return fmt.Errorf("%w: invalid forward probe history range", ErrInvalidInput)
	}
	if bucketCount := int(math.Ceil(float64(to.Sub(from)) / float64(bucket))); bucketCount > 1000 {
		return fmt.Errorf("%w: forward probe history range contains too many buckets", ErrInvalidInput)
	}
	return nil
}

func (s *Store) GetForwardProbeHistory(ctx context.Context, forwardID string, from, to time.Time, bucket time.Duration) (ForwardProbeHistory, error) {
	if strings.TrimSpace(forwardID) == "" {
		return ForwardProbeHistory{}, fmt.Errorf("%w: invalid forward probe history range", ErrInvalidInput)
	}
	if err := validateProbeHistoryRange(from, to, bucket); err != nil {
		return ForwardProbeHistory{}, err
	}
	var exists int
	if err := s.readDB.QueryRowContext(ctx, `SELECT 1 FROM forwards WHERE id=?`, forwardID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ForwardProbeHistory{}, ErrNotFound
		}
		return ForwardProbeHistory{}, err
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT checked_at,attempts,successes,latency_ms,jitter_ms,status
	  FROM forward_probes WHERE forward_id=? AND checked_at>=? AND checked_at<?
	  ORDER BY checked_at`,
		forwardID, from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return ForwardProbeHistory{}, err
	}
	defer rows.Close()

	acc := newProbeHistoryAccumulator()
	for rows.Next() {
		var (
			checkedAtText string
			attempts      int
			successes     int
			latencyMS     float64
			jitterMS      float64
			status        string
		)
		if err := rows.Scan(&checkedAtText, &attempts, &successes, &latencyMS, &jitterMS, &status); err != nil {
			return ForwardProbeHistory{}, err
		}
		checkedAt, err := time.Parse(time.RFC3339Nano, checkedAtText)
		if err != nil {
			return ForwardProbeHistory{}, err
		}
		acc.add(from, bucket, checkedAt, attempts, successes, latencyMS, jitterMS, status)
	}
	if err := rows.Err(); err != nil {
		return ForwardProbeHistory{}, err
	}
	return acc.build(from, to, bucket), nil
}

// GetForwardProbeHistories loads probe histories for all requested forward IDs
// (or all enabled forwards when forwardIDs is empty) in a single SQLite query.
func (s *Store) GetForwardProbeHistories(ctx context.Context, forwardIDs []string, from, to time.Time, bucket time.Duration) (map[string]ForwardProbeHistory, error) {
	if err := validateProbeHistoryRange(from, to, bucket); err != nil {
		return nil, err
	}

	var cleanedIDs []string
	if len(forwardIDs) > 0 {
		seen := make(map[string]struct{}, len(forwardIDs))
		for _, raw := range forwardIDs {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			cleanedIDs = append(cleanedIDs, id)
		}
		if len(cleanedIDs) == 0 {
			return map[string]ForwardProbeHistory{}, nil
		}
		if len(cleanedIDs) > MaxBatchProbeHistoryIDs {
			return nil, fmt.Errorf("%w: too many forward ids (maximum %d)", ErrInvalidInput, MaxBatchProbeHistoryIDs)
		}
	}

	fromStr := from.UTC().Format(time.RFC3339Nano)
	toStr := to.UTC().Format(time.RFC3339Nano)

	var (
		query string
		args  []any
	)
	if len(cleanedIDs) > 0 {
		placeholders := strings.Repeat("?,", len(cleanedIDs))
		placeholders = placeholders[:len(placeholders)-1]
		query = `SELECT f.id, p.checked_at, p.attempts, p.successes, p.latency_ms, p.jitter_ms, p.status
		  FROM forwards f
		  LEFT JOIN forward_probes p
		    ON p.forward_id = f.id AND p.checked_at >= ? AND p.checked_at < ?
		  WHERE f.id IN (` + placeholders + `)
		  ORDER BY f.id, p.checked_at`
		args = make([]any, 0, 2+len(cleanedIDs))
		args = append(args, fromStr, toStr)
		for _, id := range cleanedIDs {
			args = append(args, id)
		}
	} else {
		query = `SELECT f.id, p.checked_at, p.attempts, p.successes, p.latency_ms, p.jitter_ms, p.status
		  FROM forwards f
		  LEFT JOIN forward_probes p
		    ON p.forward_id = f.id AND p.checked_at >= ? AND p.checked_at < ?
		  WHERE json_extract(f.spec_json, '$.enabled') = 1
		  ORDER BY f.id, p.checked_at`
		args = []any{fromStr, toStr}
	}

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	accumulators := make(map[string]*probeHistoryAccumulator)
	for rows.Next() {
		var (
			forwardID     string
			checkedAtText sql.NullString
			attempts      sql.NullInt64
			successes     sql.NullInt64
			latencyMS     sql.NullFloat64
			jitterMS      sql.NullFloat64
			status        sql.NullString
		)
		if err := rows.Scan(&forwardID, &checkedAtText, &attempts, &successes, &latencyMS, &jitterMS, &status); err != nil {
			return nil, err
		}
		acc := accumulators[forwardID]
		if acc == nil {
			acc = newProbeHistoryAccumulator()
			accumulators[forwardID] = acc
		}
		if !checkedAtText.Valid {
			continue
		}
		checkedAt, err := time.Parse(time.RFC3339Nano, checkedAtText.String)
		if err != nil {
			return nil, err
		}
		acc.add(from, bucket, checkedAt, int(attempts.Int64), int(successes.Int64), latencyMS.Float64, jitterMS.Float64, status.String)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	result := make(map[string]ForwardProbeHistory, len(accumulators))
	for forwardID, acc := range accumulators {
		result[forwardID] = acc.build(from, to, bucket)
	}
	return result, nil
}

func averageProbeMetric(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	total := 0.0
	for _, value := range values {
		total += value
	}
	return total / float64(len(values))
}

func percentileProbeMetric(values []float64, percentile float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	index := int(math.Ceil(percentile*float64(len(sorted)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return sorted[index]
}
