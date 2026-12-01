package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"tinyprobe/internal/metrics"
)

type MinuteRollup struct {
	NodeID       string    `json:"node_id"`
	TargetID     string    `json:"target_id"`
	BucketAt     time.Time `json:"bucket_at"`
	Planned      int       `json:"planned"`
	Successful   int       `json:"successful"`
	P50MS        *float64  `json:"p50_ms"`
	P95MS        *float64  `json:"p95_ms"`
	JitterMS     *float64  `json:"jitter_ms"`
	CurrentRTTMS *float64  `json:"current_rtt_ms"`
	LossPercent  float64   `json:"loss_percent"`
	CPUAverage   float64   `json:"cpu_average"`
	CPUMax       float64   `json:"cpu_max"`
	RXDelta      uint64    `json:"rx_delta"`
	TXDelta      uint64    `json:"tx_delta"`
}

type systemAggregate struct {
	count           int
	cpuTotal        float64
	cpuMax          float64
	firstRX, lastRX uint64
	firstTX, lastTX uint64
}

type probeGroup struct {
	nodeID   string
	targetID string
	samples  []metrics.Sample
	latest   *float64
}

// RollupMinute recomputes one completed UTC minute from immutable raw samples.
// Its upsert semantics make a repeated or delayed maintenance pass safe.
func (store *Store) RollupMinute(ctx context.Context, bucket time.Time) error {
	bucket = bucket.UTC().Truncate(time.Minute)
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	return store.rollupMinuteLocked(ctx, bucket)
}

func (store *Store) rollupMinuteLocked(ctx context.Context, bucket time.Time) error {
	end := bucket.Add(time.Minute)
	systems, err := store.systemAggregates(ctx, bucket, end)
	if err != nil {
		return err
	}
	groups, err := store.probeGroups(ctx, bucket, end)
	if err != nil {
		return err
	}
	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin minute rollup: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()
	for _, group := range groups {
		summary, err := metrics.Summarize(len(group.samples), group.samples)
		if err != nil {
			return fmt.Errorf("summarize minute for %q/%q: %w", group.nodeID, group.targetID, err)
		}
		system := systems[group.nodeID]
		cpuAverage := 0.0
		if system.count > 0 {
			cpuAverage = system.cpuTotal / float64(system.count)
		}
		rxDelta := monotonicDelta(system.firstRX, system.lastRX)
		txDelta := monotonicDelta(system.firstTX, system.lastTX)
		if _, err := transaction.ExecContext(ctx, `
			INSERT INTO minute_rollups(
				node_id, target_id, bucket_at, planned, successful,
				p50_ms, p95_ms, jitter_ms, current_rtt_ms, loss_percent,
				cpu_average, cpu_max, rx_delta, tx_delta
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(node_id, target_id, bucket_at) DO UPDATE SET
				planned=excluded.planned, successful=excluded.successful,
				p50_ms=excluded.p50_ms, p95_ms=excluded.p95_ms,
				jitter_ms=excluded.jitter_ms, current_rtt_ms=excluded.current_rtt_ms,
				loss_percent=excluded.loss_percent,
				cpu_average=excluded.cpu_average, cpu_max=excluded.cpu_max,
				rx_delta=excluded.rx_delta, tx_delta=excluded.tx_delta`,
			group.nodeID, group.targetID, bucket.UnixNano(), summary.Planned, summary.Successful,
			summary.P50MS, summary.P95MS, summary.JitterMS, group.latest, summary.LossPercent,
			cpuAverage, system.cpuMax, rxDelta, txDelta,
		); err != nil {
			return fmt.Errorf("upsert minute rollup: %w", err)
		}
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("commit minute rollup: %w", err)
	}
	return nil
}

// RollupDirtyMinutes processes completed minutes marked by accepted batches.
// Dirty markers live in SQLite, so late samples and Hub restarts cannot silently
// leave an already-aggregated minute stale.
func (store *Store) RollupDirtyMinutes(ctx context.Context, before time.Time, limit int) (int, error) {
	if limit <= 0 || limit > 1_440 {
		return 0, fmt.Errorf("dirty rollup limit must be between 1 and 1440")
	}
	cutoff := before.UTC().Truncate(time.Minute)
	rows, err := store.database.QueryContext(ctx, `
		SELECT bucket_at FROM rollup_dirty_minutes
		WHERE bucket_at < ? ORDER BY bucket_at LIMIT ?`, cutoff.UnixNano(), limit)
	if err != nil {
		return 0, fmt.Errorf("query dirty rollup minutes: %w", err)
	}
	var buckets []time.Time
	for rows.Next() {
		var bucket int64
		if err := rows.Scan(&bucket); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan dirty rollup minute: %w", err)
		}
		buckets = append(buckets, time.Unix(0, bucket).UTC())
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterate dirty rollup minutes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("close dirty rollup minutes: %w", err)
	}
	for _, bucket := range buckets {
		store.writeMu.Lock()
		err := store.rollupMinuteLocked(ctx, bucket)
		if err == nil {
			_, err = store.database.ExecContext(ctx, `DELETE FROM rollup_dirty_minutes WHERE bucket_at = ?`, bucket.UnixNano())
		}
		store.writeMu.Unlock()
		if err != nil {
			return 0, fmt.Errorf("process dirty rollup minute %s: %w", bucket.Format(time.RFC3339), err)
		}
	}
	return len(buckets), nil
}

func (store *Store) systemAggregates(ctx context.Context, start, end time.Time) (map[string]systemAggregate, error) {
	rows, err := store.database.QueryContext(ctx, `
		SELECT node_id, cpu_percent, rx_bytes, tx_bytes
		FROM system_samples
		WHERE observed_at >= ? AND observed_at < ?
		ORDER BY node_id, observed_at`, start.UnixNano(), end.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("query system minute: %w", err)
	}
	defer rows.Close()
	result := make(map[string]systemAggregate)
	for rows.Next() {
		var nodeID string
		var cpu float64
		var rx, tx uint64
		if err := rows.Scan(&nodeID, &cpu, &rx, &tx); err != nil {
			return nil, fmt.Errorf("scan system minute: %w", err)
		}
		aggregate := result[nodeID]
		if aggregate.count == 0 {
			aggregate.cpuMax = cpu
			aggregate.firstRX, aggregate.firstTX = rx, tx
		}
		aggregate.count++
		aggregate.cpuTotal += cpu
		if cpu > aggregate.cpuMax {
			aggregate.cpuMax = cpu
		}
		aggregate.lastRX, aggregate.lastTX = rx, tx
		result[nodeID] = aggregate
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate system minute: %w", err)
	}
	return result, nil
}

func (store *Store) probeGroups(ctx context.Context, start, end time.Time) ([]probeGroup, error) {
	rows, err := store.database.QueryContext(ctx, `
		SELECT node_id, target_id, rtt_ms, success
		FROM probe_samples
		WHERE observed_at >= ? AND observed_at < ?
		ORDER BY node_id, target_id, observed_at`, start.UnixNano(), end.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("query probe minute: %w", err)
	}
	defer rows.Close()
	var groups []probeGroup
	for rows.Next() {
		var nodeID, targetID string
		var rtt sql.NullFloat64
		var success bool
		if err := rows.Scan(&nodeID, &targetID, &rtt, &success); err != nil {
			return nil, fmt.Errorf("scan probe minute: %w", err)
		}
		if len(groups) == 0 || groups[len(groups)-1].nodeID != nodeID || groups[len(groups)-1].targetID != targetID {
			groups = append(groups, probeGroup{nodeID: nodeID, targetID: targetID})
		}
		sample := metrics.Sample{Success: success}
		if success && rtt.Valid {
			sample.RTT = time.Duration(rtt.Float64 * float64(time.Millisecond))
			value := rtt.Float64
			groups[len(groups)-1].latest = &value
		} else {
			groups[len(groups)-1].latest = nil
		}
		groups[len(groups)-1].samples = append(groups[len(groups)-1].samples, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate probe minute: %w", err)
	}
	return groups, nil
}

func (store *Store) MinuteRollups(ctx context.Context, nodeID, targetID string, start, end time.Time) ([]MinuteRollup, error) {
	rollups := make([]MinuteRollup, 0)
	err := store.walkMinuteRollups(ctx, nodeID, targetID, start, end, func(rollup MinuteRollup) error {
		rollups = append(rollups, rollup)
		return nil
	})
	return rollups, err
}

type ProbeMinuteCounts struct {
	Samples  int
	Sent     int
	Received int
}

// CompareProbeCounts reads the sample outcomes that the existing rollups do not store.
// A successful probe or a ping timeout provides evidence of a send.
func (store *Store) CompareProbeCounts(ctx context.Context, nodeID, targetID string, start, end time.Time) (map[time.Time]ProbeMinuteCounts, error) {
	minute := int64(time.Minute)
	rows, err := store.database.QueryContext(ctx, `
		SELECT observed_at / ?1, COUNT(*),
			SUM(CASE WHEN success = 1 OR failure_kind = 'timeout' THEN 1 ELSE 0 END),
			SUM(success)
		FROM probe_samples
		WHERE node_id = ?2 AND target_id = ?3 AND observed_at >= ?4 AND observed_at < ?5 AND method = 'icmp'
		GROUP BY 1`, minute, nodeID, targetID, start.UnixNano(), end.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("query comparison probe counts: %w", err)
	}
	defer rows.Close()
	counts := make(map[time.Time]ProbeMinuteCounts)
	for rows.Next() {
		var bucket int64
		var point ProbeMinuteCounts
		if err := rows.Scan(&bucket, &point.Samples, &point.Sent, &point.Received); err != nil {
			return nil, fmt.Errorf("scan comparison probe counts: %w", err)
		}
		counts[time.Unix(0, bucket*minute).UTC()] = point
	}
	return counts, rows.Err()
}

func (store *Store) walkMinuteRollups(ctx context.Context, nodeID, targetID string, start, end time.Time, visit func(MinuteRollup) error) error {
	rows, err := store.database.QueryContext(ctx, `
		SELECT bucket_at, planned, successful, p50_ms, p95_ms, jitter_ms, current_rtt_ms,
			loss_percent, cpu_average, cpu_max, rx_delta, tx_delta
		FROM minute_rollups
		WHERE node_id = ? AND target_id = ? AND bucket_at >= ? AND bucket_at < ?
		ORDER BY bucket_at`, nodeID, targetID, start.UnixNano(), end.UnixNano())
	if err != nil {
		return fmt.Errorf("query minute rollups: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		rollup := MinuteRollup{NodeID: nodeID, TargetID: targetID}
		var bucketAt int64
		var p50, p95, jitter, current sql.NullFloat64
		if err := rows.Scan(
			&bucketAt, &rollup.Planned, &rollup.Successful, &p50, &p95, &jitter, &current,
			&rollup.LossPercent, &rollup.CPUAverage, &rollup.CPUMax, &rollup.RXDelta, &rollup.TXDelta,
		); err != nil {
			return fmt.Errorf("scan minute rollup: %w", err)
		}
		rollup.BucketAt = time.Unix(0, bucketAt).UTC()
		rollup.P50MS = nullableFloat(p50)
		rollup.P95MS = nullableFloat(p95)
		rollup.JitterMS = nullableFloat(jitter)
		rollup.CurrentRTTMS = nullableFloat(current)
		if err := visit(rollup); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate minute rollups: %w", err)
	}
	return nil
}

func monotonicDelta(first, last uint64) uint64 {
	if last < first {
		return 0
	}
	return last - first
}

func nullableFloat(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	result := value.Float64
	return &result
}
