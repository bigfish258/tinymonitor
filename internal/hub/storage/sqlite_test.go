package storage

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"tinyprobe/internal/protocol"
)

func TestNodeSummaryKeepsTargetsFromEveryHistoricalSource(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "targets.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	for _, node := range []string{"node-a", "node-b", "empty-node"} {
		_, err := store.database.Exec(`INSERT INTO nodes(id, agent_version, config_digest, last_seen_at, last_batch_id) VALUES (?, 'test', '', ?, '')`, node, now.Add(-time.Hour).UnixNano())
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []string{
		`INSERT INTO probe_samples VALUES ('node-a','probe-only',1,'icmp',10,1,''),('node-a','probe-only',2,'icmp',20,1,''),('node-b','other-node',1,'icmp',30,1,'')`,
		`INSERT INTO route_snapshots(node_id,target_id,observed_at,visibility,failure_kind,hops_json) VALUES ('node-a','route-only',1,'partial','','[]'),('node-a','probe-only',1,'partial','','[]')`,
		`INSERT INTO minute_rollups VALUES ('node-a','rollup-only',1,1,1,10,10,0,10,0,0,0,0,0),('node-a','rollup-only',2,1,1,10,10,0,10,0,0,0,0,0)`,
		`INSERT INTO alert_events(dedupe_key,rule_type,node_id,target_id,state,started_at,trigger_value,threshold,last_observed_at) VALUES ('target','p95','node-a','alert-only','recovered',1,10,5,1),('cpu','cpu','node-a','','active',1,10,5,1)`,
	} {
		if _, err := store.database.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for node, want := range map[string][]string{
		"node-a": {"alert-only", "probe-only", "rollup-only", "route-only"},
		"node-b": {"other-node"}, "empty-node": {},
	} {
		summary, err := store.NodeSummary(ctx, node, now)
		if err != nil {
			t.Fatal(err)
		}
		if summary.Online || len(summary.Targets) != 0 || !reflect.DeepEqual(summary.KnownTargets, want) {
			t.Fatalf("historical targets for %s: %+v, want %v", node, summary, want)
		}
	}
	// 轻量曲线读取必须与完整摘要的身份、撤销和目标边界一致。
	if _, err := store.database.Exec(`UPDATE nodes SET last_seen_at=? WHERE id='node-b';
		INSERT INTO registered_agents VALUES ('node-b','key-b','node-b','test-secret','test-nonce',1,2)`, now.UnixNano()); err != nil {
		t.Fatal(err)
	}
	for _, clock := range []time.Time{now, now.Add(time.Hour), now.Add(-2 * time.Hour)} {
		for _, target := range []string{"probe-only", "route-only", "rollup-only", "alert-only", "other-node", "missing-target"} {
			nodes, err := store.NodesForTarget(ctx, target, clock)
			if err != nil {
				t.Fatal(err)
			}
			if len(nodes) != 3 {
				t.Fatalf("lost nodes: %+v", nodes)
			}
			for _, node := range nodes {
				full, err := store.NodeSummary(ctx, node.NodeID, clock)
				if err != nil {
					t.Fatal(err)
				}
				available := false
				for _, id := range full.KnownTargets {
					available = available || id == target
				}
				if node.Online != full.Online || node.Revoked != full.Revoked || node.LastSeenAt != full.LastSeenAt || node.DisplayName != full.DisplayName || node.RegionLabel != full.RegionLabel || (len(node.KnownTargets) == 1) != available {
					t.Fatalf("comparison differs from summary for %s/%s: %+v vs %+v", node.NodeID, target, node, full)
				}
				if available && node.KnownTargets[0] != target {
					t.Fatalf("borrowed target: %+v", node)
				}
			}
		}
	}
}

func BenchmarkNodeSummaryHistoricalTargets(b *testing.B) {
	store, err := Open(filepath.Join(b.TempDir(), "history.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })
	if _, err := store.database.Exec(`
		INSERT INTO nodes(id,agent_version,config_digest,last_seen_at,last_batch_id) VALUES ('node-a','test','',1,'');
		WITH RECURSIVE samples(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM samples WHERE n<100000)
		INSERT INTO probe_samples SELECT 'node-a','target-'||(n%4),n,'icmp',10,1,'' FROM samples;
	`); err != nil {
		b.Fatal(err)
	}
	ctx, now := context.Background(), time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		summary, err := store.NodeSummary(ctx, "node-a", now)
		if err != nil || len(summary.KnownTargets) != 4 {
			b.Fatalf("summary: %+v %v", summary, err)
		}
	}
}

func TestInspectReportsCurrentSchemaWithoutModifyingDatabase(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "tinyprobe.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat database before inspect: %v", err)
	}

	version, err := Inspect(path)
	if err != nil {
		t.Fatalf("Inspect returned error: %v", err)
	}
	if version != CurrentSchemaVersion {
		t.Fatalf("schema version = %d, want %d", version, CurrentSchemaVersion)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat database after inspect: %v", err)
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("Inspect modified database: before size/time %d/%s, after %d/%s", before.Size(), before.ModTime(), after.Size(), after.ModTime())
	}
}

func TestInspectDoesNotCreateMissingDatabase(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "missing.db")
	if _, err := Inspect(path); err == nil {
		t.Fatal("Inspect returned nil error for missing database")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("missing database exists after Inspect: %v", err)
	}
}

func TestBackupCapturesCommittedWALDataWhileStoreIsRunning(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	sourcePath := filepath.Join(directory, "tinyprobe.db")
	store, err := Open(sourcePath)
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "backup-live-0001",
		GeneratedAt: now, AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SystemSamples: []protocol.SystemSample{{ObservedAt: now, CPUPercent: 4, MemoryTotalBytes: 1024, DiskTotalBytes: 2048}},
	}
	if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatalf("AcceptBatch returned error: %v", err)
	}
	backupDirectory := filepath.Join(directory, "backups")
	if err := os.Mkdir(backupDirectory, 0o700); err != nil {
		t.Fatalf("create backup directory: %v", err)
	}
	backupPath := filepath.Join(backupDirectory, "tinyprobe-backup.db")
	version, err := Backup(context.Background(), sourcePath, backupPath)
	if err != nil {
		t.Fatalf("Backup returned error: %v", err)
	}
	if version != CurrentSchemaVersion {
		t.Fatalf("backup schema version = %d", version)
	}
	backupStore, err := Open(backupPath)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer backupStore.Close()
	summary, err := backupStore.NodeSummary(context.Background(), "tokyo-01", now)
	if err != nil || summary.System == nil || summary.System.CPUPercent != 4 {
		t.Fatalf("backup summary = %#v, error %v", summary, err)
	}
}

func TestStoreAcceptsBatchOnceAndSurvivesReopen(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "tinyprobe.db")
	observedAt := time.Date(2026, 9, 2, 0, 0, 10, 0, time.UTC)
	receivedAt := time.Date(2026, 9, 2, 0, 0, 15, 0, time.UTC)
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion,
		AgentID:       "tokyo-01",
		BatchID:       "batch-0001",
		GeneratedAt:   receivedAt,
		AgentVersion:  "dev",
		ConfigDigest:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SystemSamples: []protocol.SystemSample{{
			ObservedAt: observedAt, CPUPercent: 4.5, MemoryUsedBytes: 512, MemoryTotalBytes: 1024,
			DiskUsedBytes: 100, DiskTotalBytes: 1000,
		}},
		ProbeSamples: []protocol.ProbeSample{{
			TargetID: "shanghai-telecom", ObservedAt: observedAt, Method: "icmp", RTTMS: number(42.5), Success: true,
		}},
	}

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	duplicate, err := store.AcceptBatch(context.Background(), batch, receivedAt)
	if err != nil || duplicate {
		t.Fatalf("first AcceptBatch = duplicate %v, error %v", duplicate, err)
	}
	duplicate, err = store.AcceptBatch(context.Background(), batch, receivedAt.Add(time.Second))
	if err != nil || !duplicate {
		t.Fatalf("second AcceptBatch = duplicate %v, error %v", duplicate, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen returned error: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	summary, err := reopened.NodeSummary(context.Background(), "tokyo-01", receivedAt.Add(time.Minute))
	if err != nil {
		t.Fatalf("NodeSummary returned error: %v", err)
	}
	if summary.NodeID != "tokyo-01" || summary.System == nil || summary.System.CPUPercent != 4.5 {
		t.Fatalf("summary = %#v, want persisted node and system evidence", summary)
	}
	if len(summary.Targets) != 1 || summary.Targets[0].Planned != 1 || summary.Targets[0].Successful != 1 {
		t.Fatalf("target summaries = %#v, want one idempotently persisted probe", summary.Targets)
	}
	offline, err := reopened.NodeSummary(context.Background(), "tokyo-01", receivedAt.Add(4*time.Minute))
	if err != nil || offline.Online || offline.System == nil {
		t.Fatalf("offline summary = %#v, error %v; want last evidence retained but marked offline", offline, err)
	}
	processed, err := reopened.RollupDirtyMinutes(context.Background(), observedAt.Add(time.Minute), 60)
	if err != nil || processed != 1 {
		t.Fatalf("reopened dirty rollups = processed %d, error %v; want persisted maintenance marker", processed, err)
	}
}

func TestNodeSummaryCalculatesFiveMinuteMetricsFromRawSamples(t *testing.T) {
	t.Parallel()

	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 0, 5, 0, 0, time.UTC)
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion,
		AgentID:       "tokyo-01",
		BatchID:       "batch-window",
		GeneratedAt:   now,
		AgentVersion:  "dev",
		ConfigDigest:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ProbeSamples: []protocol.ProbeSample{
			{TargetID: "return-path", ObservedAt: now.Add(-4 * time.Minute), Method: "icmp", RTTMS: number(10), Success: true},
			{TargetID: "return-path", ObservedAt: now.Add(-3 * time.Minute), Method: "icmp", RTTMS: number(20), Success: true},
			{TargetID: "return-path", ObservedAt: now.Add(-2 * time.Minute), Method: "icmp", Success: false, FailureKind: "timeout"},
			{TargetID: "return-path", ObservedAt: now.Add(-time.Minute), Method: "icmp", RTTMS: number(30), Success: true},
			{TargetID: "return-path", ObservedAt: now, Method: "icmp", RTTMS: number(40), Success: true},
		},
	}
	if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatalf("AcceptBatch returned error: %v", err)
	}

	summary, err := store.NodeSummary(context.Background(), "tokyo-01", now)
	if err != nil {
		t.Fatalf("NodeSummary returned error: %v", err)
	}
	target := summary.Targets[0]
	if value(target.CurrentRTTMS) != 40 || value(target.P50MS) != 25 || value(target.P95MS) != 38.5 || value(target.JitterMS) != 10 || target.LossPercent != 20 {
		t.Fatalf("target summary = %#v, want worked five-minute metric example", target)
	}
}

func TestRollupMinutePersistsProbeAndSystemAggregate(t *testing.T) {
	t.Parallel()

	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	bucket := time.Date(2026, 9, 2, 2, 3, 0, 0, time.UTC)
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion,
		AgentID:       "tokyo-01",
		BatchID:       "batch-rollup",
		GeneratedAt:   bucket.Add(time.Minute),
		AgentVersion:  "dev",
		ConfigDigest:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SystemSamples: []protocol.SystemSample{
			{ObservedAt: bucket.Add(10 * time.Second), CPUPercent: 4, MemoryTotalBytes: 1024, DiskTotalBytes: 1000, RXBytes: 100, TXBytes: 200},
			{ObservedAt: bucket.Add(50 * time.Second), CPUPercent: 8, MemoryTotalBytes: 1024, DiskTotalBytes: 1000, RXBytes: 160, TXBytes: 290},
		},
		ProbeSamples: []protocol.ProbeSample{
			{TargetID: "return-path", ObservedAt: bucket.Add(5 * time.Second), Method: "icmp", RTTMS: number(20), Success: true},
			{TargetID: "return-path", ObservedAt: bucket.Add(10 * time.Second), Method: "icmp", Success: false, FailureKind: "timeout"},
			{TargetID: "return-path", ObservedAt: bucket.Add(15 * time.Second), Method: "icmp", RTTMS: number(40), Success: true},
		},
	}
	if _, err := store.AcceptBatch(context.Background(), batch, batch.GeneratedAt); err != nil {
		t.Fatalf("AcceptBatch returned error: %v", err)
	}
	processed, err := store.RollupDirtyMinutes(context.Background(), bucket.Add(time.Minute), 60)
	if err != nil || processed != 1 {
		t.Fatalf("RollupDirtyMinutes = processed %d, error %v", processed, err)
	}
	// A repeated maintenance pass must update the same bucket, not duplicate it.
	if err := store.RollupMinute(context.Background(), bucket); err != nil {
		t.Fatalf("second RollupMinute returned error: %v", err)
	}
	rollups, err := store.MinuteRollups(context.Background(), "tokyo-01", "return-path", bucket, bucket.Add(time.Minute))
	if err != nil {
		t.Fatalf("MinuteRollups returned error: %v", err)
	}
	if len(rollups) != 1 {
		t.Fatalf("rollup count = %d, want one idempotent minute bucket", len(rollups))
	}
	rollup := rollups[0]
	if rollup.Planned != 3 || rollup.Successful != 2 || !closeEnough(value(rollup.CurrentRTTMS), 40) || !closeEnough(value(rollup.P50MS), 30) || !closeEnough(value(rollup.P95MS), 39) || !closeEnough(value(rollup.JitterMS), 20) || !closeEnough(rollup.LossPercent, 100.0/3.0) {
		t.Fatalf("probe rollup = %#v, want worked aggregate", rollup)
	}
	if rollup.CPUAverage != 6 || rollup.CPUMax != 8 || rollup.RXDelta != 60 || rollup.TXDelta != 90 {
		t.Fatalf("system rollup = %#v, want CPU average/max and counter deltas", rollup)
	}
	processed, err = store.RollupDirtyMinutes(context.Background(), bucket.Add(time.Minute), 60)
	if err != nil || processed != 0 {
		t.Fatalf("clean RollupDirtyMinutes = processed %d, error %v", processed, err)
	}

	batch.BatchID = "batch-rollup-late"
	batch.GeneratedAt = bucket.Add(2 * time.Minute)
	batch.SystemSamples = nil
	batch.ProbeSamples = []protocol.ProbeSample{
		{TargetID: "return-path", ObservedAt: bucket.Add(20 * time.Second), Method: "icmp", RTTMS: number(60), Success: true},
	}
	if _, err := store.AcceptBatch(context.Background(), batch, batch.GeneratedAt); err != nil {
		t.Fatalf("AcceptBatch late sample returned error: %v", err)
	}
	processed, err = store.RollupDirtyMinutes(context.Background(), bucket.Add(3*time.Minute), 60)
	if err != nil || processed != 1 {
		t.Fatalf("late RollupDirtyMinutes = processed %d, error %v", processed, err)
	}
	rollups, err = store.MinuteRollups(context.Background(), "tokyo-01", "return-path", bucket, bucket.Add(time.Minute))
	if err != nil || len(rollups) != 1 {
		t.Fatalf("late MinuteRollups = %#v, error %v", rollups, err)
	}
	rollup = rollups[0]
	if rollup.Planned != 4 || rollup.Successful != 3 || !closeEnough(value(rollup.CurrentRTTMS), 60) || !closeEnough(value(rollup.P50MS), 40) || !closeEnough(value(rollup.P95MS), 58) || !closeEnough(rollup.LossPercent, 25) {
		t.Fatalf("late probe rollup = %#v, want recomputed minute", rollup)
	}
}

func number(value float64) *float64 {
	return &value
}

func value(metric *float64) float64 {
	if metric == nil {
		return -1
	}
	return *metric
}

func closeEnough(got, want float64) bool {
	return math.Abs(got-want) <= 0.0001
}

func TestNodeOnlineAtRequestStart(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "online.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	now := time.Now().UTC()
	for _, tc := range []struct {
		id              string
		offset          time.Duration
		online, revoked bool
	}{
		{"new-report", time.Millisecond, true, false},
		{"at-cutoff", -3 * time.Minute, true, false},
		{"expired", -3*time.Minute - time.Nanosecond, false, false},
		{"revoked", time.Millisecond, false, true},
	} {
		t.Run(tc.id, func(t *testing.T) {
			_, err := store.database.Exec("INSERT INTO nodes(id,agent_version,config_digest,last_seen_at,last_batch_id) VALUES (?, 'test', '', ?, '')", tc.id, now.Add(tc.offset).UnixNano())
			if err != nil {
				t.Fatal(err)
			}
			if tc.revoked {
				if _, err := store.database.Exec("INSERT INTO registered_agents VALUES (?, 'key', 'revoked', 'secret', 'nonce', 1, 2)", tc.id); err != nil {
					t.Fatal(err)
				}
			}
			check := func(s Summary) {
				if s.Online != tc.online || s.Revoked != tc.revoked {
					t.Errorf("online=%t revoked=%t, want %t/%t", s.Online, s.Revoked, tc.online, tc.revoked)
				}
			}
			s, err := store.NodeSummary(ctx, tc.id, now)
			if err != nil {
				t.Fatal(err)
			}
			check(s)
			nodes, err := store.NodesForTarget(ctx, "target", now)
			if err != nil {
				t.Fatal(err)
			}
			for _, node := range nodes {
				if node.NodeID == tc.id {
					check(node)
					return
				}
			}
			t.Fatal("comparison missing node")
		})
	}
}
