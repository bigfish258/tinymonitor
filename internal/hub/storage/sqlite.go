package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	sqlite "modernc.org/sqlite"

	"tinyprobe/internal/metrics"
	"tinyprobe/internal/protocol"
)

var ErrNodeNotFound = errors.New("node not found")
var ErrAlertEventNotFound = errors.New("alert event not found")

const CurrentSchemaVersion = 8

type Store struct {
	database *sql.DB
	writeMu  sync.Mutex
}

type Summary struct {
	NodeID       string                 `json:"node_id"`
	DisplayName  string                 `json:"display_name"`
	RegionLabel  string                 `json:"region_label"`
	LastSeenAt   time.Time              `json:"last_seen_at"`
	Online       bool                   `json:"online"`
	Revoked      bool                   `json:"revoked"`
	AgentVersion string                 `json:"agent_version"`
	ConfigDigest string                 `json:"config_digest"`
	System       *protocol.SystemSample `json:"system"`
	Targets      []TargetSummary        `json:"targets"`
	KnownTargets []string               `json:"known_targets"`
	ActiveAlerts int                    `json:"active_alerts"`
}

type NodeMetadata struct {
	DisplayName string
	RegionLabel string
}

type TargetSummary struct {
	TargetID   string    `json:"target_id"`
	ObservedAt time.Time `json:"observed_at"`
	metrics.Summary
}

func Open(path string) (*Store, error) {
	database, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	for _, statement := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA foreign_keys=ON",
		"PRAGMA busy_timeout=5000",
	} {
		if _, err := database.Exec(statement); err != nil {
			_ = database.Close()
			return nil, fmt.Errorf("configure sqlite: %w", err)
		}
	}
	if _, err := database.Exec(schemaV1); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}
	var schemaVersion int
	if err := database.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&schemaVersion); err != nil || schemaVersion > CurrentSchemaVersion {
		_ = database.Close()
		return nil, errors.New("unsupported database schema")
	}
	if err := migrateSchemaV2(database); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("migrate sqlite v2: %w", err)
	}
	if err := migrateSchemaV3(database); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("migrate sqlite v3: %w", err)
	}
	if err := migrateSchemaV4(database); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("migrate sqlite v4: %w", err)
	}
	if err := migrateSchemaV5(database); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("migrate sqlite v5: %w", err)
	}
	if _, err := database.Exec(`BEGIN;
		CREATE TABLE IF NOT EXISTS node_egress (node_id TEXT PRIMARY KEY REFERENCES nodes(id), observed_at INTEGER NOT NULL, observation_json BLOB NOT NULL);
		INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (6, unixepoch('subsec') * 1000000000);
		COMMIT;`); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("migrate sqlite v6: %w", err)
	}
	if err := migrateSchemaV7(database); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("migrate sqlite v7: %w", err)
	}
	if err := migrateSchemaV8(database); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("migrate sqlite v8: %w", err)
	}
	return &Store{database: database}, nil
}

func Inspect(path string) (int, error) {
	databaseURL := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}).String()
	database, err := sql.Open("sqlite", databaseURL)
	if err != nil {
		return 0, fmt.Errorf("open sqlite read-only: %w", err)
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	var integrity string
	if err := database.QueryRow("PRAGMA quick_check").Scan(&integrity); err != nil {
		return 0, fmt.Errorf("check sqlite integrity: %w", err)
	}
	if integrity != "ok" {
		return 0, errors.New("sqlite integrity check failed")
	}
	var version int
	if err := database.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		return 0, fmt.Errorf("read sqlite schema version: %w", err)
	}
	return version, nil
}

func Backup(ctx context.Context, sourcePath, outputPath string) (int, error) {
	if !filepath.IsAbs(sourcePath) || filepath.Clean(sourcePath) != sourcePath || !filepath.IsAbs(outputPath) || filepath.Clean(outputPath) != outputPath {
		return 0, errors.New("source and output paths must be clean absolute paths")
	}
	if sourcePath == outputPath {
		return 0, errors.New("backup output must differ from source")
	}
	directory := filepath.Dir(outputPath)
	directoryInfo, err := os.Stat(directory)
	if err != nil || !directoryInfo.IsDir() {
		return 0, errors.New("backup directory is unavailable")
	}
	if directoryInfo.Mode().Perm()&0o077 != 0 {
		return 0, errors.New("backup directory must not be accessible by group or others")
	}
	if _, err := os.Lstat(outputPath); err == nil {
		return 0, errors.New("backup output already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, errors.New("backup output is unavailable")
	}
	version, err := Inspect(sourcePath)
	if err != nil {
		return 0, fmt.Errorf("inspect source database: %w", err)
	}
	if version != CurrentSchemaVersion {
		return 0, fmt.Errorf("source schema version %d is not current", version)
	}
	temporaryFile, err := os.CreateTemp(directory, ".tinyprobe-backup-*.db")
	if err != nil {
		return 0, errors.New("create temporary backup path failed")
	}
	temporaryPath := temporaryFile.Name()
	if err := temporaryFile.Close(); err != nil {
		_ = os.Remove(temporaryPath)
		return 0, errors.New("close temporary backup path failed")
	}
	if err := os.Remove(temporaryPath); err != nil {
		return 0, errors.New("prepare temporary backup path failed")
	}
	defer os.Remove(temporaryPath)

	databaseURL := (&url.URL{Scheme: "file", Path: sourcePath, RawQuery: "mode=ro"}).String()
	database, err := sql.Open("sqlite", databaseURL)
	if err != nil {
		return 0, fmt.Errorf("open source database: %w", err)
	}
	defer database.Close()
	connection, err := database.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("connect to source database: %w", err)
	}
	defer connection.Close()
	type backuper interface {
		NewBackup(string) (*sqlite.Backup, error)
	}
	if err := connection.Raw(func(driverConnection any) error {
		backupProvider, ok := driverConnection.(backuper)
		if !ok {
			return errors.New("sqlite driver does not support online backup")
		}
		backup, err := backupProvider.NewBackup(temporaryPath)
		if err != nil {
			return err
		}
		for more := true; more; {
			more, err = backup.Step(-1)
			if err != nil {
				_ = backup.Finish()
				return err
			}
		}
		return backup.Finish()
	}); err != nil {
		return 0, fmt.Errorf("copy sqlite database: %w", err)
	}
	if err := os.Chmod(temporaryPath, 0o600); err != nil {
		return 0, errors.New("restrict backup permissions failed")
	}
	backupVersion, err := Inspect(temporaryPath)
	if err != nil || backupVersion != CurrentSchemaVersion {
		return 0, errors.New("verify backup failed")
	}
	file, err := os.Open(temporaryPath)
	if err != nil {
		return 0, errors.New("open completed backup failed")
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return 0, errors.New("sync completed backup failed")
	}
	if err := file.Close(); err != nil {
		return 0, errors.New("close completed backup failed")
	}
	if err := os.Link(temporaryPath, outputPath); err != nil {
		return 0, errors.New("publish backup failed")
	}
	if err := os.Remove(temporaryPath); err != nil {
		_ = os.Remove(outputPath)
		return 0, errors.New("finalize backup failed")
	}
	return backupVersion, nil
}

func (store *Store) Close() error {
	return store.database.Close()
}

func (store *Store) AcceptBatch(ctx context.Context, batch protocol.Batch, receivedAt time.Time) (bool, error) {
	return store.AcceptBatchWithMetadata(ctx, batch, receivedAt, NodeMetadata{DisplayName: batch.AgentID})
}

func (store *Store) AcceptBatchWithMetadata(ctx context.Context, batch protocol.Batch, receivedAt time.Time, metadata NodeMetadata) (bool, error) {
	if err := batch.Validate(); err != nil {
		return false, err
	}
	if receivedAt.IsZero() {
		return false, errors.New("received_at is required")
	}
	store.writeMu.Lock()
	defer store.writeMu.Unlock()

	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin batch transaction: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()
	var revoked bool
	if err := transaction.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM registered_agents WHERE agent_id=? AND revoked_at IS NOT NULL)`, batch.AgentID).Scan(&revoked); err != nil {
		return false, err
	}
	if revoked {
		return false, ErrNodeRevoked
	}
	receipt, err := transaction.ExecContext(ctx,
		`INSERT OR IGNORE INTO request_receipts(agent_id, batch_id, received_at) VALUES (?, ?, ?)`,
		batch.AgentID, batch.BatchID, receivedAt.UnixNano(),
	)
	if err != nil {
		return false, fmt.Errorf("insert request receipt: %w", err)
	}
	inserted, err := receipt.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("inspect request receipt: %w", err)
	}
	if inserted == 0 {
		if err := transaction.Commit(); err != nil {
			return false, fmt.Errorf("commit duplicate batch: %w", err)
		}
		return true, nil
	}
	displayName := metadata.DisplayName
	if displayName == "" {
		displayName = batch.AgentID
	}
	if _, err := transaction.ExecContext(ctx, `
		INSERT INTO nodes(id, display_name, region_label, agent_version, config_digest, last_seen_at, last_batch_id)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			display_name=excluded.display_name,
			region_label=excluded.region_label,
			agent_version=excluded.agent_version,
			config_digest=excluded.config_digest,
			last_seen_at=excluded.last_seen_at,
			last_batch_id=excluded.last_batch_id`,
		batch.AgentID, displayName, metadata.RegionLabel, batch.AgentVersion, batch.ConfigDigest, receivedAt.UnixNano(), batch.BatchID,
	); err != nil {
		return false, fmt.Errorf("upsert node: %w", err)
	}
	dirtyBuckets := make(map[int64]struct{})
	for _, sample := range batch.SystemSamples {
		if err := acceptTrafficSample(ctx, transaction, batch.AgentID, sample); err != nil {
			return false, fmt.Errorf("store traffic sample: %w", err)
		}
		if _, err := transaction.ExecContext(ctx, `
			INSERT OR IGNORE INTO system_samples(
				node_id, observed_at, cpu_percent, load_1,
				memory_used_bytes, memory_total_bytes, swap_used_bytes, swap_total_bytes,
				disk_used_bytes, disk_total_bytes, rx_bytes, tx_bytes, uptime_seconds
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			batch.AgentID, sample.ObservedAt.UnixNano(), sample.CPUPercent, sample.Load1,
			sample.MemoryUsedBytes, sample.MemoryTotalBytes, sample.SwapUsedBytes, sample.SwapTotalBytes,
			sample.DiskUsedBytes, sample.DiskTotalBytes, sample.RXBytes, sample.TXBytes, sample.UptimeSeconds,
		); err != nil {
			return false, fmt.Errorf("insert system sample: %w", err)
		}
		dirtyBuckets[sample.ObservedAt.UTC().Truncate(time.Minute).UnixNano()] = struct{}{}
	}
	for _, sample := range batch.ProbeSamples {
		if _, err := transaction.ExecContext(ctx, `
			INSERT OR IGNORE INTO probe_samples(
				node_id, target_id, observed_at, method, rtt_ms, success, failure_kind
			) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			batch.AgentID, sample.TargetID, sample.ObservedAt.UnixNano(), sample.Method, sample.RTTMS, sample.Success, sample.FailureKind,
		); err != nil {
			return false, fmt.Errorf("insert probe sample: %w", err)
		}
		dirtyBuckets[sample.ObservedAt.UTC().Truncate(time.Minute).UnixNano()] = struct{}{}
	}
	for bucket := range dirtyBuckets {
		if _, err := transaction.ExecContext(ctx, `
			INSERT OR IGNORE INTO rollup_dirty_minutes(bucket_at) VALUES (?)`, bucket,
		); err != nil {
			return false, fmt.Errorf("mark dirty rollup minute: %w", err)
		}
	}
	for _, route := range batch.Routes {
		hops, err := json.Marshal(route.Hops)
		if err != nil {
			return false, fmt.Errorf("encode route hops: %w", err)
		}
		metadata, err := json.Marshal(routeMetadata{Method: route.Method, ResolvedAddress: route.ResolvedAddress, Reached: route.Reached})
		if err != nil {
			return false, err
		}
		if _, err := transaction.ExecContext(ctx, `
			INSERT OR IGNORE INTO route_snapshots(
				node_id, target_id, observed_at, visibility, failure_kind, hops_json, metadata_json
			) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			batch.AgentID, route.TargetID, route.ObservedAt.UnixNano(), route.Visibility, route.FailureKind, hops, metadata,
		); err != nil {
			return false, fmt.Errorf("insert route snapshot: %w", err)
		}
	}
	if batch.Egress != nil {
		payload, err := json.Marshal(batch.Egress)
		if err != nil {
			return false, err
		}
		if _, err := transaction.ExecContext(ctx, `INSERT INTO node_egress(node_id, observed_at, observation_json) VALUES (?, ?, ?)
			ON CONFLICT(node_id) DO UPDATE SET observed_at=excluded.observed_at, observation_json=excluded.observation_json WHERE excluded.observed_at > node_egress.observed_at`, batch.AgentID, batch.Egress.ObservedAt.UnixNano(), payload); err != nil {
			return false, err
		}
	}
	if err := transaction.Commit(); err != nil {
		return false, fmt.Errorf("commit batch: %w", err)
	}
	return false, nil
}

// last_seen_at 由 Hub 在接收上报时写入，可能晚于当前查询的开始时间。
func (s Summary) onlineAt(requestStart time.Time) bool {
	return !s.Revoked && !s.LastSeenAt.Before(requestStart.Add(-3*time.Minute))
}

func (store *Store) NodeSummary(ctx context.Context, nodeID string, now time.Time) (Summary, error) {
	var summary Summary
	var lastSeen int64
	err := store.database.QueryRowContext(ctx, `
		SELECT id, display_name, region_label, agent_version, config_digest, last_seen_at
		FROM nodes WHERE id = ?`, nodeID,
	).Scan(&summary.NodeID, &summary.DisplayName, &summary.RegionLabel, &summary.AgentVersion, &summary.ConfigDigest, &lastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return Summary{}, ErrNodeNotFound
	}
	if err != nil {
		return Summary{}, fmt.Errorf("query node: %w", err)
	}
	summary.LastSeenAt = time.Unix(0, lastSeen).UTC()
	if err := store.database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM registered_agents WHERE agent_id=? AND revoked_at IS NOT NULL)`, nodeID).Scan(&summary.Revoked); err != nil {
		return Summary{}, err
	}
	summary.Online = summary.onlineAt(now)

	var observedAt int64
	var system protocol.SystemSample
	err = store.database.QueryRowContext(ctx, `
		SELECT observed_at, cpu_percent, load_1,
			memory_used_bytes, memory_total_bytes, swap_used_bytes, swap_total_bytes,
			disk_used_bytes, disk_total_bytes, rx_bytes, tx_bytes, uptime_seconds
		FROM system_samples WHERE node_id = ? ORDER BY observed_at DESC LIMIT 1`, nodeID,
	).Scan(
		&observedAt, &system.CPUPercent, &system.Load1,
		&system.MemoryUsedBytes, &system.MemoryTotalBytes, &system.SwapUsedBytes, &system.SwapTotalBytes,
		&system.DiskUsedBytes, &system.DiskTotalBytes, &system.RXBytes, &system.TXBytes, &system.UptimeSeconds,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Summary{}, fmt.Errorf("query latest system sample: %w", err)
	}
	if err == nil {
		system.ObservedAt = time.Unix(0, observedAt).UTC()
		summary.System = &system
	}

	windowStart := now.Add(-5 * time.Minute).UnixNano()
	rows, err := store.database.QueryContext(ctx, `
		SELECT target_id, rtt_ms, success, observed_at
		FROM probe_samples
		WHERE node_id = ? AND observed_at >= ?
		ORDER BY target_id, observed_at`, nodeID, windowStart)
	if err != nil {
		return Summary{}, fmt.Errorf("query target summaries: %w", err)
	}
	defer rows.Close()
	type targetSamples struct {
		id         string
		samples    []metrics.Sample
		latest     *float64
		observedAt int64
	}
	var groups []targetSamples
	for rows.Next() {
		var targetID string
		var rtt sql.NullFloat64
		var success bool
		var sampledAt int64
		if err := rows.Scan(&targetID, &rtt, &success, &sampledAt); err != nil {
			return Summary{}, fmt.Errorf("scan target summary: %w", err)
		}
		if len(groups) == 0 || groups[len(groups)-1].id != targetID {
			groups = append(groups, targetSamples{id: targetID})
		}
		group := &groups[len(groups)-1]
		group.observedAt = sampledAt
		sample := metrics.Sample{Success: success}
		if success && rtt.Valid {
			sample.RTT = time.Duration(rtt.Float64 * float64(time.Millisecond))
			value := rtt.Float64
			group.latest = &value
		} else {
			group.latest = nil
		}
		group.samples = append(group.samples, sample)
	}
	if err := rows.Err(); err != nil {
		return Summary{}, fmt.Errorf("iterate target summaries: %w", err)
	}
	for _, group := range groups {
		aggregate, err := metrics.Summarize(len(group.samples), group.samples)
		if err != nil {
			return Summary{}, fmt.Errorf("summarize target %q: %w", group.id, err)
		}
		aggregate.CurrentRTTMS = group.latest
		summary.Targets = append(summary.Targets, TargetSummary{TargetID: group.id, ObservedAt: time.Unix(0, group.observedAt).UTC(), Summary: aggregate})
	}
	// Keep historical targets selectable even when the five-minute window is empty.
	// This is observed inventory, not a remote configuration surface.
	// 按已有索引跳到下一个不同目标，避免遍历同一目标的全部历史采样。
	known, err := store.database.QueryContext(ctx, `
		WITH RECURSIVE probe_targets(target_id) AS (
			SELECT min(target_id) FROM probe_samples WHERE node_id = ?1
			UNION ALL
			SELECT (SELECT min(target_id) FROM probe_samples WHERE node_id = ?1 AND target_id > probe_targets.target_id)
			FROM probe_targets WHERE target_id IS NOT NULL
		), rollup_targets(target_id) AS (
			SELECT min(target_id) FROM minute_rollups WHERE node_id = ?1
			UNION ALL
			SELECT (SELECT min(target_id) FROM minute_rollups WHERE node_id = ?1 AND target_id > rollup_targets.target_id)
			FROM rollup_targets WHERE target_id IS NOT NULL
		)
		SELECT target_id FROM probe_targets WHERE target_id IS NOT NULL
		UNION SELECT target_id FROM route_snapshots WHERE node_id = ?1
		UNION SELECT target_id FROM rollup_targets WHERE target_id IS NOT NULL
		UNION SELECT target_id FROM alert_events WHERE node_id = ?1 AND target_id != ''
		ORDER BY target_id`, nodeID)
	if err != nil {
		return Summary{}, fmt.Errorf("query observed targets: %w", err)
	}
	summary.KnownTargets = []string{}
	for known.Next() {
		var id string
		if err := known.Scan(&id); err != nil {
			_ = known.Close()
			return Summary{}, err
		}
		summary.KnownTargets = append(summary.KnownTargets, id)
	}
	if err := known.Err(); err != nil {
		_ = known.Close()
		return Summary{}, err
	}
	if err := known.Close(); err != nil {
		return Summary{}, err
	}
	if err := store.database.QueryRowContext(ctx, `SELECT COUNT(*) FROM alert_events WHERE node_id=? AND state='active'`, nodeID).Scan(&summary.ActiveAlerts); err != nil {
		return Summary{}, fmt.Errorf("count active alerts: %w", err)
	}
	return summary, nil
}

func (store *Store) AllSummaries(ctx context.Context, now time.Time) ([]Summary, error) {
	rows, err := store.database.QueryContext(ctx, `SELECT id FROM nodes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("query node ids: %w", err)
	}
	var nodeIDs []string
	for rows.Next() {
		var nodeID string
		if err := rows.Scan(&nodeID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan node id: %w", err)
		}
		nodeIDs = append(nodeIDs, nodeID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate node ids: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close node ids: %w", err)
	}
	summaries := make([]Summary, 0, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		summary, err := store.NodeSummary(ctx, nodeID, now)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

// NodesForTarget 只读取曲线需要的节点身份、在线状态和目标可用性，不计算近期指标。
func (store *Store) NodesForTarget(ctx context.Context, targetID string, now time.Time) ([]Summary, error) {
	rows, err := store.database.QueryContext(ctx, `
		SELECT n.id, n.display_name, n.region_label, n.last_seen_at,
			EXISTS(SELECT 1 FROM registered_agents WHERE agent_id = n.id AND revoked_at IS NOT NULL),
			EXISTS(SELECT 1 FROM probe_samples WHERE node_id = n.id AND target_id = ?1)
			OR EXISTS(SELECT 1 FROM route_snapshots WHERE node_id = n.id AND target_id = ?1)
			OR EXISTS(SELECT 1 FROM minute_rollups WHERE node_id = n.id AND target_id = ?1)
			OR EXISTS(SELECT 1 FROM alert_events WHERE node_id = n.id AND target_id = ?1 AND target_id != '')
		FROM nodes n ORDER BY n.id`, targetID)
	if err != nil {
		return nil, fmt.Errorf("query comparison nodes: %w", err)
	}
	defer rows.Close()
	nodes := []Summary{}
	for rows.Next() {
		var node Summary
		var lastSeen int64
		var available bool
		if err := rows.Scan(&node.NodeID, &node.DisplayName, &node.RegionLabel, &lastSeen, &node.Revoked, &available); err != nil {
			return nil, fmt.Errorf("scan comparison node: %w", err)
		}
		node.LastSeenAt = time.Unix(0, lastSeen).UTC()
		node.Online = node.onlineAt(now)
		node.KnownTargets = []string{}
		if available {
			node.KnownTargets = append(node.KnownTargets, targetID)
		}
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}

const schemaV1 = `
CREATE TABLE IF NOT EXISTS schema_migrations (
  version INTEGER PRIMARY KEY,
  applied_at INTEGER NOT NULL
);
INSERT OR IGNORE INTO schema_migrations(version, applied_at)
VALUES (1, unixepoch('subsec') * 1000000000);

CREATE TABLE IF NOT EXISTS nodes (
  id TEXT PRIMARY KEY,
  display_name TEXT NOT NULL DEFAULT '',
  region_label TEXT NOT NULL DEFAULT '',
  agent_version TEXT NOT NULL,
  config_digest TEXT NOT NULL,
  last_seen_at INTEGER NOT NULL,
  last_batch_id TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS request_receipts (
  agent_id TEXT NOT NULL,
  batch_id TEXT NOT NULL,
  received_at INTEGER NOT NULL,
  PRIMARY KEY(agent_id, batch_id)
);

CREATE TABLE IF NOT EXISTS system_samples (
  node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  observed_at INTEGER NOT NULL,
  cpu_percent REAL NOT NULL,
  load_1 REAL NOT NULL,
  memory_used_bytes INTEGER NOT NULL,
  memory_total_bytes INTEGER NOT NULL,
  swap_used_bytes INTEGER NOT NULL,
  swap_total_bytes INTEGER NOT NULL,
  disk_used_bytes INTEGER NOT NULL,
  disk_total_bytes INTEGER NOT NULL,
  rx_bytes INTEGER NOT NULL,
  tx_bytes INTEGER NOT NULL,
  uptime_seconds REAL NOT NULL,
  PRIMARY KEY(node_id, observed_at)
);

CREATE TABLE IF NOT EXISTS probe_samples (
  node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  target_id TEXT NOT NULL,
  observed_at INTEGER NOT NULL,
  method TEXT NOT NULL,
  rtt_ms REAL,
  success INTEGER NOT NULL,
  failure_kind TEXT NOT NULL,
  PRIMARY KEY(node_id, target_id, observed_at)
);
CREATE INDEX IF NOT EXISTS probe_samples_window
ON probe_samples(node_id, observed_at, target_id);

CREATE TABLE IF NOT EXISTS route_snapshots (
  node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  target_id TEXT NOT NULL,
  observed_at INTEGER NOT NULL,
  visibility TEXT NOT NULL,
  failure_kind TEXT NOT NULL,
  hops_json BLOB NOT NULL,
  PRIMARY KEY(node_id, target_id, observed_at)
);

CREATE TABLE IF NOT EXISTS minute_rollups (
  node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  target_id TEXT NOT NULL,
  bucket_at INTEGER NOT NULL,
  planned INTEGER NOT NULL,
  successful INTEGER NOT NULL,
  p50_ms REAL,
  p95_ms REAL,
  jitter_ms REAL,
  current_rtt_ms REAL,
  loss_percent REAL NOT NULL,
  cpu_average REAL NOT NULL,
  cpu_max REAL NOT NULL,
  rx_delta INTEGER NOT NULL,
  tx_delta INTEGER NOT NULL,
  PRIMARY KEY(node_id, target_id, bucket_at)
);

CREATE TABLE IF NOT EXISTS rollup_dirty_minutes (
  bucket_at INTEGER PRIMARY KEY
);
`

func migrateSchemaV2(database *sql.DB) error {
	columns := map[string][]struct {
		name       string
		definition string
	}{
		"nodes": {
			{name: "display_name", definition: "TEXT NOT NULL DEFAULT ''"},
			{name: "region_label", definition: "TEXT NOT NULL DEFAULT ''"},
		},
		"minute_rollups": {
			{name: "current_rtt_ms", definition: "REAL"},
		},
	}
	for table, required := range columns {
		present, err := tableColumns(database, table)
		if err != nil {
			return err
		}
		for _, column := range required {
			if present[column.name] {
				continue
			}
			statement := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column.name, column.definition)
			if _, err := database.Exec(statement); err != nil {
				return fmt.Errorf("add %s.%s: %w", table, column.name, err)
			}
		}
	}
	if _, err := database.Exec(`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (2, unixepoch('subsec') * 1000000000)`); err != nil {
		return fmt.Errorf("record schema v2: %w", err)
	}
	return nil
}

func tableColumns(database *sql.DB, table string) (map[string]bool, error) {
	rows, err := database.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, fmt.Errorf("inspect table %s: %w", table, err)
	}
	defer rows.Close()
	present := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, kind string
		var notNull int
		var defaultValue any
		var primaryKey int
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return nil, fmt.Errorf("scan table %s: %w", table, err)
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate table %s: %w", table, err)
	}
	return present, nil
}

func migrateSchemaV3(database *sql.DB) error {
	if _, err := database.Exec(`
		CREATE TABLE IF NOT EXISTS alert_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			dedupe_key TEXT NOT NULL UNIQUE,
			rule_type TEXT NOT NULL,
			node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			target_id TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL CHECK(state IN ('active', 'recovered')),
			started_at INTEGER NOT NULL,
			recovered_at INTEGER,
			trigger_value REAL NOT NULL,
			recovery_value REAL,
			threshold REAL NOT NULL,
			last_observed_at INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_alert_events_state_started ON alert_events(state, started_at DESC);
		CREATE INDEX IF NOT EXISTS idx_alert_events_node_started ON alert_events(node_id, started_at DESC);
		CREATE TABLE IF NOT EXISTS alert_rule_states (
			rule_key TEXT PRIMARY KEY,
			rule_type TEXT NOT NULL,
			node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			target_id TEXT NOT NULL DEFAULT '',
			active_event_id INTEGER REFERENCES alert_events(id),
			cool_until INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS notification_outbox (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			alert_event_id INTEGER NOT NULL REFERENCES alert_events(id) ON DELETE CASCADE,
			kind TEXT NOT NULL CHECK(kind IN ('trigger', 'recovery')),
			status TEXT NOT NULL CHECK(status IN ('pending', 'sent', 'failed', 'disabled')),
			attempt_count INTEGER NOT NULL DEFAULT 0,
			next_attempt_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			delivered_at INTEGER,
			last_error_code TEXT NOT NULL DEFAULT '',
			UNIQUE(alert_event_id, kind)
		);
		CREATE INDEX IF NOT EXISTS idx_notification_outbox_due ON notification_outbox(status, next_attempt_at);
		CREATE TABLE IF NOT EXISTS notification_attempts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			alert_event_id INTEGER NOT NULL REFERENCES alert_events(id) ON DELETE CASCADE,
			kind TEXT NOT NULL,
			attempted_at INTEGER NOT NULL,
			result TEXT NOT NULL CHECK(result IN ('sent', 'failed')),
			error_code TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX IF NOT EXISTS idx_notification_attempts_event ON notification_attempts(alert_event_id, attempted_at);
		INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (3, unixepoch('subsec') * 1000000000);
	`); err != nil {
		return fmt.Errorf("create alert schema: %w", err)
	}
	return nil
}
