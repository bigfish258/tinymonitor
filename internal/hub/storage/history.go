package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"tinyprobe/internal/protocol"
)

type HistoryPoint struct {
	BucketAt     time.Time `json:"bucket_at"`
	GapBefore    bool      `json:"gap_before"`
	Planned      int       `json:"planned"`
	Successful   int       `json:"successful"`
	CurrentRTTMS *float64  `json:"current_rtt_ms"`
	P50MS        *float64  `json:"p50_ms"`
	P95MS        *float64  `json:"p95_ms"`
	JitterMS     *float64  `json:"jitter_ms"`
	LossPercent  float64   `json:"loss_percent"`
	CPUAverage   float64   `json:"cpu_average"`
	CPUMax       float64   `json:"cpu_max"`
	RXDelta      uint64    `json:"rx_delta"`
	TXDelta      uint64    `json:"tx_delta"`
}

type RouteSummary struct {
	TargetID        string              `json:"target_id"`
	ObservedAt      time.Time           `json:"observed_at"`
	Visibility      string              `json:"visibility"`
	FailureKind     string              `json:"failure_kind,omitempty"`
	Hops            []protocol.RouteHop `json:"hops"`
	ChangeConfirmed bool                `json:"change_confirmed"`
	ChangedAt       *time.Time          `json:"changed_at,omitempty"`
	PreviousHops    []protocol.RouteHop `json:"previous_hops,omitempty"`
	Method          string              `json:"method,omitempty"`
	ResolvedAddress string              `json:"resolved_address,omitempty"`
	Reached         *bool               `json:"reached,omitempty"`
}

type routeMetadata struct {
	Method          string `json:"method,omitempty"`
	ResolvedAddress string `json:"resolved_address,omitempty"`
	Reached         *bool  `json:"reached,omitempty"`
}

func (store *Store) History(ctx context.Context, nodeID, targetID string, start, end time.Time, resolution time.Duration) ([]HistoryPoint, error) {
	if nodeID == "" || targetID == "" {
		return nil, errors.New("node_id and target_id are required")
	}
	if !start.Before(end) || end.Sub(start) > 31*24*time.Hour {
		return nil, errors.New("history range must be positive and at most 31 days")
	}
	if resolution < time.Minute || resolution > 24*time.Hour || resolution%time.Minute != 0 {
		return nil, errors.New("history resolution must be whole minutes between 1 minute and 24 hours")
	}
	type aggregate struct {
		point       HistoryPoint
		minuteCount int
		cpuTotal    float64
	}
	var groups []aggregate
	err := store.walkMinuteRollups(ctx, nodeID, targetID, start, end, func(rollup MinuteRollup) error {
		bucket := rollup.BucketAt.Truncate(resolution)
		if len(groups) == 0 || !groups[len(groups)-1].point.BucketAt.Equal(bucket) {
			groups = append(groups, aggregate{point: HistoryPoint{BucketAt: bucket}})
		}
		group := &groups[len(groups)-1]
		group.minuteCount++
		group.point.Planned += rollup.Planned
		group.point.Successful += rollup.Successful
		group.point.CurrentRTTMS = cloneFloat(rollup.CurrentRTTMS)
		group.point.P50MS = maximumFloat(group.point.P50MS, rollup.P50MS)
		group.point.P95MS = maximumFloat(group.point.P95MS, rollup.P95MS)
		group.point.JitterMS = maximumFloat(group.point.JitterMS, rollup.JitterMS)
		group.cpuTotal += rollup.CPUAverage
		if rollup.CPUMax > group.point.CPUMax {
			group.point.CPUMax = rollup.CPUMax
		}
		group.point.RXDelta += rollup.RXDelta
		group.point.TXDelta += rollup.TXDelta
		return nil
	})
	if err != nil {
		return nil, err
	}
	points := make([]HistoryPoint, 0, len(groups))
	for index, group := range groups {
		if group.point.Planned > 0 {
			group.point.LossPercent = float64(group.point.Planned-group.point.Successful) / float64(group.point.Planned) * 100
		}
		if group.minuteCount > 0 {
			group.point.CPUAverage = group.cpuTotal / float64(group.minuteCount)
		}
		if index > 0 && group.point.BucketAt.Sub(groups[index-1].point.BucketAt) > resolution {
			group.point.GapBefore = true
		}
		points = append(points, group.point)
	}
	return points, nil
}

func (store *Store) LatestRoute(ctx context.Context, nodeID, targetID string) (*RouteSummary, error) {
	rows, err := store.database.QueryContext(ctx, `
		SELECT observed_at, visibility, failure_kind, hops_json, metadata_json
		FROM route_snapshots
		WHERE node_id = ? AND target_id = ?
		ORDER BY observed_at DESC LIMIT 16`, nodeID, targetID)
	if err != nil {
		return nil, fmt.Errorf("query route snapshots: %w", err)
	}
	defer rows.Close()
	type snapshot struct {
		observedAt     time.Time
		visibility     string
		failureKind    string
		hops           []protocol.RouteHop
		digest         string
		visibleNumbers string
		metadata       routeMetadata
	}
	var snapshots []snapshot
	for rows.Next() {
		var observedAt int64
		var item snapshot
		var hopsJSON, metadataJSON []byte
		if err := rows.Scan(&observedAt, &item.visibility, &item.failureKind, &hopsJSON, &metadataJSON); err != nil {
			return nil, fmt.Errorf("scan route snapshot: %w", err)
		}
		if err := json.Unmarshal(hopsJSON, &item.hops); err != nil {
			return nil, fmt.Errorf("decode route hops: %w", err)
		}
		item.observedAt = time.Unix(0, observedAt).UTC()
		if err := json.Unmarshal(metadataJSON, &item.metadata); err != nil {
			return nil, fmt.Errorf("decode route metadata: %w", err)
		}
		// RTT is not path identity. Retain the old visible-hop identity across rollout.
		var identity []struct {
			Number  int
			Address string
		}
		var numbers []int
		for _, hop := range item.hops {
			if hop.Address != "" {
				address := hop.Address
				if ip := net.ParseIP(address); ip != nil {
					address = ip.String()
				}
				numbers = append(numbers, hop.Number)
				identity = append(identity, struct {
					Number  int
					Address string
				}{hop.Number, address})
			}
		}
		digest, _ := json.Marshal(identity)
		item.digest = string(digest)
		numberJSON, _ := json.Marshal(numbers)
		item.visibleNumbers = string(numberJSON)
		snapshots = append(snapshots, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate route snapshots: %w", err)
	}
	if len(snapshots) == 0 {
		return nil, nil
	}
	latest := snapshots[0]
	result := &RouteSummary{
		TargetID: targetID, ObservedAt: latest.observedAt, Visibility: latest.visibility,
		FailureKind: latest.failureKind, Hops: latest.hops,
		Method: latest.metadata.Method, ResolvedAddress: latest.metadata.ResolvedAddress, Reached: latest.metadata.Reached,
	}
	if latest.visibility != "visible" || len(snapshots) < 3 || snapshots[1].visibility != "visible" || snapshots[1].digest != latest.digest || snapshots[1].metadata.Method != latest.metadata.Method || snapshots[1].metadata.ResolvedAddress != latest.metadata.ResolvedAddress {
		return result, nil
	}
	for index, previous := range snapshots[2:] {
		if previous.metadata.Method != latest.metadata.Method || previous.metadata.ResolvedAddress != latest.metadata.ResolvedAddress || previous.visibleNumbers != latest.visibleNumbers {
			break
		}
		if previous.visibility == "visible" && previous.digest != latest.digest {
			// Keep the identity at the second snapshot of this stable run,
			// rather than moving it forward whenever an unchanged route arrives.
			changedAt := snapshots[index].observedAt
			result.ChangeConfirmed = true
			result.ChangedAt = &changedAt
			result.PreviousHops = previous.hops
			break
		}
	}
	return result, nil
}

type RetentionResult struct {
	SystemSamples   int64 `json:"system_samples"`
	ProbeSamples    int64 `json:"probe_samples"`
	RouteSnapshots  int64 `json:"route_snapshots"`
	MinuteRollups   int64 `json:"minute_rollups"`
	RequestReceipts int64 `json:"request_receipts"`
	AlertEvents     int64 `json:"alert_events"`
}

func (store *Store) Prune(ctx context.Context, now time.Time, limit int) (RetentionResult, error) {
	if limit <= 0 || limit > 10_000 {
		return RetentionResult{}, errors.New("retention limit must be between 1 and 10000")
	}
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return RetentionResult{}, fmt.Errorf("begin retention transaction: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()
	result := RetentionResult{}
	rawCutoff := now.UTC().Add(-24 * time.Hour).UnixNano()
	rollupCutoff := now.UTC().Add(-30 * 24 * time.Hour).UnixNano()
	receiptCutoff := now.UTC().Add(-time.Hour).UnixNano()
	alertCutoff := now.UTC().Add(-90 * 24 * time.Hour).UnixNano()
	minuteNanos := int64(time.Minute)
	deletions := []struct {
		table  string
		where  string
		cutoff int64
		count  *int64
	}{
		{table: "system_samples", where: `observed_at < ? AND NOT EXISTS (SELECT 1 FROM rollup_dirty_minutes d WHERE d.bucket_at = (system_samples.observed_at / ?) * ?)`, cutoff: rawCutoff, count: &result.SystemSamples},
		{table: "probe_samples", where: `observed_at < ? AND NOT EXISTS (SELECT 1 FROM rollup_dirty_minutes d WHERE d.bucket_at = (probe_samples.observed_at / ?) * ?)`, cutoff: rawCutoff, count: &result.ProbeSamples},
		// A one-time observation must not disappear after 30 days. Keep the latest
		// snapshot per observed node/target; only superseded history expires.
		{table: "route_snapshots", where: `observed_at < ? AND EXISTS (SELECT 1 FROM route_snapshots newer WHERE newer.node_id = route_snapshots.node_id AND newer.target_id = route_snapshots.target_id AND newer.observed_at > route_snapshots.observed_at)`, cutoff: rollupCutoff, count: &result.RouteSnapshots},
		{table: "minute_rollups", where: "bucket_at < ?", cutoff: rollupCutoff, count: &result.MinuteRollups},
		{table: "request_receipts", where: "received_at < ?", cutoff: receiptCutoff, count: &result.RequestReceipts},
		{table: "alert_events", where: "state = 'recovered' AND recovered_at < ?", cutoff: alertCutoff, count: &result.AlertEvents},
	}
	for _, deletion := range deletions {
		arguments := []any{deletion.cutoff}
		if deletion.table == "system_samples" || deletion.table == "probe_samples" {
			arguments = append(arguments, minuteNanos, minuteNanos)
		}
		arguments = append(arguments, limit)
		query := fmt.Sprintf("DELETE FROM %s WHERE rowid IN (SELECT rowid FROM %s WHERE %s LIMIT ?)", deletion.table, deletion.table, deletion.where)
		deleted, err := transaction.ExecContext(ctx, query, arguments...)
		if err != nil {
			return RetentionResult{}, fmt.Errorf("prune %s: %w", deletion.table, err)
		}
		*deletion.count, err = deleted.RowsAffected()
		if err != nil {
			return RetentionResult{}, fmt.Errorf("count pruned %s: %w", deletion.table, err)
		}
	}
	if err := pruneTraffic(ctx, transaction, now, limit); err != nil {
		return RetentionResult{}, err
	}
	if err := transaction.Commit(); err != nil {
		return RetentionResult{}, fmt.Errorf("commit retention transaction: %w", err)
	}
	return result, nil
}

func cloneFloat(value *float64) *float64 {
	if value == nil {
		return nil
	}
	result := *value
	return &result
}

func maximumFloat(current, candidate *float64) *float64 {
	if candidate == nil {
		return current
	}
	if current == nil || *candidate > *current {
		return cloneFloat(candidate)
	}
	return current
}
