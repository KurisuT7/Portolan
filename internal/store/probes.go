package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
)

func (s *Store) SaveForwardProbes(ctx context.Context, serverID string, probes []model.ForwardProbe) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, probe := range probes {
		if err := probe.Validate(); err != nil {
			return err
		}
		var owner string
		if err := tx.QueryRowContext(ctx, `SELECT ingress_server_id FROM forwards WHERE id=?`, probe.ForwardID).Scan(&owner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if owner != serverID {
			return errors.New("forward does not belong to authenticated agent")
		}
		checkedAt := probe.CheckedAt.UTC()
		if checkedAt.IsZero() || checkedAt.After(time.Now().UTC().Add(2*time.Minute)) {
			checkedAt = time.Now().UTC()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO forward_probes
		  (forward_id,server_id,checked_at,attempts,successes,latency_ms,jitter_ms,loss_percent,status,last_error)
		  VALUES(?,?,?,?,?,?,?,?,?,?)`, probe.ForwardID, serverID, checkedAt.Format(time.RFC3339Nano), probe.Attempts,
			probe.Successes, probe.LatencyMS, probe.JitterMS, probe.LossPct, probe.Status, probe.LastError); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM forward_probes WHERE checked_at < ?`, time.Now().UTC().Add(-7*24*time.Hour).Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) LatestForwardProbes(ctx context.Context) ([]model.ForwardProbe, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.forward_id,p.server_id,p.checked_at,p.attempts,p.successes,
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

type probeHistoryBuilder struct {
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

func newProbeHistoryBuilder() *probeHistoryBuilder {
	return &probeHistoryBuilder{
		buckets:          make(map[int]*probeBucket),
		summaryLatencies: []float64{},
	}
}

func (b *probeHistoryBuilder) addSample(from time.Time, bucket time.Duration, checkedAt time.Time, attempts, successes int, latencyMS, jitterMS float64, status string) {
	index := int(checkedAt.Sub(from) / bucket)
	item := b.buckets[index]
	if item == nil {
		item = &probeBucket{}
		b.buckets[index] = item
	}
	b.sampleCount++

	if status == "unsupported" {
		return
	}
	if status == "down" {
		item.sawDown = true
	}
	item.attempts += attempts
	item.successes += successes
	b.summaryAttempts += attempts
	b.summarySuccesses += successes
	if successes > 0 {
		item.latencies = append(item.latencies, latencyMS)
		item.jitterTotal += jitterMS
		b.summaryLatencies = append(b.summaryLatencies, latencyMS)
		b.summaryJitterTotal += jitterMS
		b.summaryMetricSamples++
	}
	unhealthy := status == "degraded" || status == "down"
	if unhealthy && !b.inIncident {
		b.incidents++
	}
	b.inIncident = unhealthy
}

func (b *probeHistoryBuilder) build(from, to time.Time, bucket time.Duration, bucketCount int) ForwardProbeHistory {
	history := ForwardProbeHistory{
		Summary: ForwardProbeHistorySummary{
			From:        from.UTC(),
			To:          to.UTC(),
			SampleCount: b.sampleCount,
			Incidents:   b.incidents,
		},
		Points: make([]ForwardProbeHistoryPoint, 0, bucketCount),
	}
	if b.summaryAttempts > 0 {
		availability := 100 * float64(b.summarySuccesses) / float64(b.summaryAttempts)
		history.Summary.AvailabilityPercent = &availability
		history.Summary.LossPercent = 100 - availability
	}
	if b.summaryMetricSamples > 0 {
		history.Summary.AverageLatencyMS = averageProbeMetric(b.summaryLatencies)
		history.Summary.P95LatencyMS = percentileProbeMetric(b.summaryLatencies, 0.95)
		history.Summary.AverageJitterMS = b.summaryJitterTotal / float64(b.summaryMetricSamples)
	}

	for index := 0; index < bucketCount; index++ {
		item := b.buckets[index]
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

func validateProbeHistoryWindow(from, to time.Time, bucket time.Duration) (int, error) {
	if !from.Before(to) || bucket <= 0 {
		return 0, errors.New("invalid forward probe history range")
	}
	bucketCount := int(math.Ceil(float64(to.Sub(from)) / float64(bucket)))
	if bucketCount > 1000 {
		return 0, errors.New("forward probe history range contains too many buckets")
	}
	return bucketCount, nil
}

func (s *Store) GetForwardProbeHistory(ctx context.Context, forwardID string, from, to time.Time, bucket time.Duration) (ForwardProbeHistory, error) {
	if strings.TrimSpace(forwardID) == "" {
		return ForwardProbeHistory{}, errors.New("invalid forward probe history range")
	}
	bucketCount, err := validateProbeHistoryWindow(from, to, bucket)
	if err != nil {
		return ForwardProbeHistory{}, err
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM forwards WHERE id=?`, forwardID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ForwardProbeHistory{}, ErrNotFound
		}
		return ForwardProbeHistory{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT checked_at,attempts,successes,latency_ms,jitter_ms,status
	  FROM forward_probes WHERE forward_id=? AND checked_at>=? AND checked_at<?
	  ORDER BY checked_at`,
		forwardID, from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return ForwardProbeHistory{}, err
	}
	defer rows.Close()

	builder := newProbeHistoryBuilder()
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
		builder.addSample(from, bucket, checkedAt, attempts, successes, latencyMS, jitterMS, status)
	}
	if err := rows.Err(); err != nil {
		return ForwardProbeHistory{}, err
	}
	return builder.build(from, to, bucket, bucketCount), nil
}

func (s *Store) GetForwardProbeHistories(ctx context.Context, forwardIDs []string, from, to time.Time, bucket time.Duration) (map[string]ForwardProbeHistory, error) {
	bucketCount, err := validateProbeHistoryWindow(from, to, bucket)
	if err != nil {
		return nil, err
	}

	args := make([]any, 0, len(forwardIDs)+2)
	args = append(args, from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano))

	var query strings.Builder
	query.WriteString(`SELECT f.id, p.checked_at, p.attempts, p.successes, p.latency_ms, p.jitter_ms, p.status
	  FROM forwards f
	  LEFT JOIN forward_probes p ON p.forward_id = f.id AND p.checked_at >= ? AND p.checked_at < ?`)

	if len(forwardIDs) > 0 {
		seen := make(map[string]struct{}, len(forwardIDs))
		filtered := make([]string, 0, len(forwardIDs))
		for _, id := range forwardIDs {
			trimmed := strings.TrimSpace(id)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			filtered = append(filtered, trimmed)
		}
		if len(filtered) > 0 {
			query.WriteString(` WHERE f.id IN (?`)
			args = append(args, filtered[0])
			for _, id := range filtered[1:] {
				query.WriteString(`,?`)
				args = append(args, id)
			}
			query.WriteString(`)`)
		}
	}
	query.WriteString(` ORDER BY f.id, p.checked_at`)

	rows, err := s.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	builders := make(map[string]*probeHistoryBuilder)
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
		builder := builders[forwardID]
		if builder == nil {
			builder = newProbeHistoryBuilder()
			builders[forwardID] = builder
		}
		if !checkedAtText.Valid {
			continue
		}
		checkedAt, err := time.Parse(time.RFC3339Nano, checkedAtText.String)
		if err != nil {
			return nil, err
		}
		builder.addSample(from, bucket, checkedAt, int(attempts.Int64), int(successes.Int64), latencyMS.Float64, jitterMS.Float64, status.String)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	histories := make(map[string]ForwardProbeHistory, len(builders))
	for forwardID, builder := range builders {
		histories[forwardID] = builder.build(from, to, bucket, bucketCount)
	}
	return histories, nil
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
