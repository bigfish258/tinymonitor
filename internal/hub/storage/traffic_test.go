package storage

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"tinyprobe/internal/protocol"
)

func trafficFixture(at time.Time, rx, tx uint64) protocol.Batch {
	return protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: "traffic-node", BatchID: "batch-" + strconv.FormatInt(at.UnixNano(), 10), GeneratedAt: at, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64), SystemSamples: []protocol.SystemSample{{ObservedAt: at, MemoryTotalBytes: 1, DiskTotalBytes: 1, Traffic: &protocol.TrafficObservation{Status: "ok", Interface: "eth0", IfIndex: 2, BootID: "00000000-0000-0000-0000-000000000001", RXBytes: rx, TXBytes: tx}}}}
}

func acceptTrafficFixture(t *testing.T, store *Store, batch protocol.Batch) {
	t.Helper()
	if _, err := store.AcceptBatch(context.Background(), batch, batch.GeneratedAt); err != nil {
		t.Fatal(err)
	}
}

func readTrafficDay(t *testing.T, store *Store, now time.Time) TrafficDay {
	t.Helper()
	report, err := store.Traffic(context.Background(), "traffic-node", now, 1)
	if err != nil || len(report.Days) != 1 {
		t.Fatalf("report: %+v, %v", report, err)
	}
	return report.Days[0]
}

func TestTrafficAdjacentSamplesLateDuplicateAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	at := time.Date(2026, 10, 21, 4, 0, 45, 0, time.UTC)
	first := trafficFixture(at, 1000, 2000)
	acceptTrafficFixture(t, store, first)
	if day := readTrafficDay(t, store, at); day.State != "waiting" || day.RXBytes != nil {
		t.Fatalf("first sample became usage: %+v", day)
	}
	last := trafficFixture(at.Add(30*time.Second), 1400, 2600)
	// 公共目标数量不参与流量计算；跨分钟仍完整计入。
	for _, target := range []string{"target-a", "target-b", "target-c"} {
		rtt := 1.0
		last.ProbeSamples = append(last.ProbeSamples, protocol.ProbeSample{TargetID: target, ObservedAt: last.GeneratedAt, Method: "icmp", Success: true, RTTMS: &rtt})
	}
	acceptTrafficFixture(t, store, last)
	acceptTrafficFixture(t, store, trafficFixture(at.Add(15*time.Second), 1100, 2200))
	acceptTrafficFixture(t, store, last)
	copyBatch := last
	copyBatch.BatchID = "different-batch-same-time"
	acceptTrafficFixture(t, store, copyBatch)
	day := readTrafficDay(t, store, last.GeneratedAt)
	if day.RXBytes == nil || *day.RXBytes != 400 || *day.TXBytes != 600 {
		t.Fatalf("wrong adjacent total: %+v", day)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	acceptTrafficFixture(t, store, trafficFixture(at.Add(45*time.Second), 1500, 2900))
	day = readTrafficDay(t, store, at.Add(45*time.Second))
	if *day.RXBytes != 500 || *day.TXBytes != 900 || day.State != "partial" || !hasTrafficReason(day, "started_today") {
		t.Fatalf("lost restart baseline: %+v", day)
	}
}

func TestTrafficMidnightAllocationAndLongGapRepair(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "traffic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	before := time.Date(2026, 10, 20, 15, 59, 50, 0, time.UTC)
	acceptTrafficFixture(t, store, trafficFixture(before, 100, 200))
	after := before.Add(15 * time.Second)
	acceptTrafficFixture(t, store, trafficFixture(after, 1600, 3200))
	report, err := store.Traffic(ctx, "traffic-node", after, 7)
	if err != nil {
		t.Fatal(err)
	}
	yesterday, today := report.Days[5], report.Days[6]
	if *yesterday.RXBytes != 1000 || *today.RXBytes != 500 || *yesterday.TXBytes != 2000 || *today.TXBytes != 1000 {
		t.Fatalf("midnight split: %+v", report.Days)
	}
	if report.Days[0].RXBytes != nil || report.Days[0].State != "not_started" {
		t.Fatalf("invented history: %+v", report.Days[0])
	}
	// 新节点先收到跨日长断档，迟到样本补齐后撤销原缺段连接。
	lateBefore := before.Add(24*time.Hour - 3*time.Minute)
	acceptTrafficFixture(t, store, trafficFixture(lateBefore, 1700, 3400))
	lateAfter := before.Add(24*time.Hour + 3*time.Minute)
	acceptTrafficFixture(t, store, trafficFixture(lateAfter, 5300, 10600))
	day := readTrafficDay(t, store, lateAfter)
	if day.RXBytes != nil || !hasTrafficReason(day, "gap") {
		t.Fatalf("guessed cross-day long gap: %+v", day)
	}
	for i := 1; i < 6; i++ {
		acceptTrafficFixture(t, store, trafficFixture(lateBefore.Add(time.Duration(i)*time.Minute), uint64(1700+i*600), uint64(3400+i*1200)))
	}
	day = readTrafficDay(t, store, lateAfter)
	if day.RXBytes == nil || *day.RXBytes != 1700 || *day.TXBytes != 3400 || hasTrafficReason(day, "gap") {
		t.Fatalf("late samples did not repair day: %+v", day)
	}
}

func TestTrafficResetSourceErrorsAndZero(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "traffic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Date(2026, 10, 21, 0, 0, 0, 0, trafficTimezone)
	acceptTrafficFixture(t, store, trafficFixture(at, 1000, 2000))
	acceptTrafficFixture(t, store, trafficFixture(at.Add(15*time.Second), 1000, 2000))
	day := readTrafficDay(t, store, at.Add(15*time.Second))
	if day.RXBytes == nil || *day.RXBytes != 0 || *day.TXBytes != 0 || day.State != "collecting" {
		t.Fatalf("valid zero missing: %+v", day)
	}
	reset := trafficFixture(at.Add(30*time.Second), 10, 20)
	reset.SystemSamples[0].Traffic.BootID = "00000000-0000-0000-0000-000000000002"
	acceptTrafficFixture(t, store, reset)
	reset.BatchID = "source-change"
	reset.GeneratedAt = at.Add(45 * time.Second)
	reset.SystemSamples[0].ObservedAt = reset.GeneratedAt
	reset.SystemSamples[0].Traffic.IfIndex = 3
	acceptTrafficFixture(t, store, reset)
	failure := trafficFixture(at.Add(time.Minute), 0, 0)
	failure.SystemSamples[0].Traffic = &protocol.TrafficObservation{Status: "interface_required", Reason: "ambiguous_route"}
	acceptTrafficFixture(t, store, failure)
	report, err := store.Traffic(context.Background(), "traffic-node", failure.GeneratedAt, 1)
	if err != nil {
		t.Fatal(err)
	}
	day = report.Days[0]
	if report.Status != "interface_required" || report.Reason != "ambiguous_route" || day.State != "partial" || !hasTrafficReason(day, "reset") || !hasTrafficReason(day, "source_changed") || !hasTrafficReason(day, "gap") || *day.RXBytes != 0 {
		t.Fatalf("bad boundary state: %+v", report)
	}
	legacy := trafficFixture(at.Add(75*time.Second), 1, 1)
	legacy.SystemSamples[0].Traffic = nil
	acceptTrafficFixture(t, store, legacy)
	report, err = store.Traffic(context.Background(), "traffic-node", legacy.GeneratedAt, 1)
	if err != nil || report.Status != "upgrade_required" {
		t.Fatalf("downgrade not reflected: %+v %v", report, err)
	}
}

func TestTrafficPruneKeepsBaselineAndDailyHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Date(2026, 10, 21, 4, 0, 0, 0, time.UTC)
	for _, offset := range []time.Duration{-26 * time.Hour, -25 * time.Hour, -24 * time.Hour, 0} {
		elapsed := uint64(offset+26*time.Hour) / uint64(time.Second)
		acceptTrafficFixture(t, store, trafficFixture(at.Add(offset), 100+elapsed, 200+elapsed))
	}
	if _, err := store.Prune(context.Background(), at, 100); err != nil {
		t.Fatal(err)
	}
	var timestamps []int64
	rows, err := store.database.Query(`SELECT observed_at FROM traffic_samples ORDER BY observed_at`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var ns int64
		if err := rows.Scan(&ns); err != nil {
			t.Fatal(err)
		}
		timestamps = append(timestamps, ns)
	}
	rows.Close()
	want := []int64{at.Add(-25 * time.Hour).UnixNano(), at.Add(-24 * time.Hour).UnixNano(), at.UnixNano()}
	if !reflect.DeepEqual(timestamps, want) {
		t.Fatalf("baseline prune: %v want %v", timestamps, want)
	}
	acceptTrafficFixture(t, store, trafficFixture(at.Add(time.Minute), 100+26*3600+60, 200+26*3600+60))
	day := readTrafficDay(t, store, at.Add(time.Minute))
	if day.RXBytes == nil || *day.RXBytes != 60 {
		t.Fatalf("pruned baseline lost new total: %+v", day)
	}
	if _, err := store.database.Exec(`INSERT INTO traffic_days(node_id,date,first_at,last_at) VALUES('traffic-node','2026-09-21',1,1),('traffic-node','2026-09-22',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Prune(context.Background(), at, 100); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.database.QueryRow(`SELECT count(*) FROM traffic_days WHERE date<'2026-09-22'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("old calendar day kept: %d %v", count, err)
	}
}

func TestTrafficLegacyUnknownRevokedAndSchemaUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Date(2026, 10, 21, 4, 0, 0, 0, time.UTC)
	batch := trafficFixture(at, 1, 1)
	batch.SystemSamples[0].Traffic = nil
	acceptTrafficFixture(t, store, batch)
	report, err := store.Traffic(context.Background(), "traffic-node", at, 30)
	if err != nil || report.Status != "upgrade_required" || len(report.Days) != 30 || report.Days[29].RXBytes != nil {
		t.Fatalf("legacy: %+v %v", report, err)
	}
	if _, err := store.Traffic(context.Background(), "missing", at, 1); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("missing node: %v", err)
	}
	if _, err := store.Traffic(context.Background(), "traffic-node", at, 2); err == nil {
		t.Fatal("accepted invalid days")
	}
	all, err := store.AllTraffic(context.Background(), at)
	if err != nil || len(all) != 1 || len(all[0].Days) != 1 {
		t.Fatalf("all traffic: %+v %v", all, err)
	}
	if _, err := store.database.Exec(`INSERT INTO registered_agents VALUES('traffic-node','traffic-key','traffic-node','test','nonce',1,2)`); err != nil {
		t.Fatal(err)
	}
	all, err = store.AllTraffic(context.Background(), at)
	if err != nil || len(all) != 0 {
		t.Fatalf("retired node leaked: %+v %v", all, err)
	}
	// 模拟已有 schema 6 库：重开后补齐流量表，已有节点仍在。
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE traffic_cycle_usage;DROP TABLE traffic_cycle_settings;DROP TABLE traffic_samples;DROP TABLE node_traffic;DROP TABLE traffic_days;DELETE FROM schema_migrations WHERE version>6;`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if version, err := Inspect(path); err != nil || version != CurrentSchemaVersion {
		t.Fatalf("migration: %d %v", version, err)
	}
	if _, err := store.Traffic(context.Background(), "traffic-node", at, 1); err != nil {
		t.Fatal(err)
	}
}

func hasTrafficReason(day TrafficDay, reason string) bool {
	for _, value := range day.Reasons {
		if value == reason {
			return true
		}
	}
	return false
}

func TestTrafficLateFailureRemovesUnrecoverableUsage(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "traffic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Date(2026, 10, 21, 0, 0, 0, 0, trafficTimezone)
	acceptTrafficFixture(t, store, trafficFixture(at, 0, 0))
	acceptTrafficFixture(t, store, trafficFixture(at.Add(time.Minute), 100, 200))
	acceptTrafficFixture(t, store, trafficFixture(at.Add(75*time.Second), 110, 230))
	failed := trafficFixture(at.Add(30*time.Second), 0, 0)
	failed.SystemSamples[0].Traffic = &protocol.TrafficObservation{Status: "unavailable", Reason: "read_failed"}
	acceptTrafficFixture(t, store, failed)
	day := readTrafficDay(t, store, at.Add(75*time.Second))
	if day.RXBytes == nil || *day.RXBytes != 10 || *day.TXBytes != 30 || day.State != "partial" || !hasTrafficReason(day, "gap") || !day.FirstSampleAt.Equal(at) || !day.LastSampleAt.Equal(at.Add(75*time.Second)) {
		t.Fatalf("late failed counter retained invented usage or bad coverage: %+v", day)
	}
}

func TestTrafficMidnightEndpointAndOverflowRollback(t *testing.T) {
	from := &trafficSample{at: time.Date(2026, 10, 20, 23, 30, 0, 0, trafficTimezone), observation: &protocol.TrafficObservation{Status: "ok", Interface: "eth0", IfIndex: 2, BootID: "same", RXBytes: 100}}
	to := &trafficSample{at: from.at.Add(30 * time.Minute), observation: &protocol.TrafficObservation{Status: "ok", Interface: "eth0", IfIndex: 2, BootID: "same", RXBytes: 300}}
	parts := trafficContributions(from, to)
	if len(parts) != 1 || parts[0].rx != 200 || parts[0].gap != 0 || parts[0].date != "2026-10-20" {
		t.Fatalf("midnight endpoint is wholly previous day: %+v", parts)
	}
	store, err := Open(filepath.Join(t.TempDir(), "traffic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Date(2026, 10, 21, 0, 0, 0, 0, trafficTimezone)
	for index, value := range []uint64{0, math.MaxInt64 / 2, 0, math.MaxInt64 / 2, 0} {
		batch := trafficFixture(at.Add(time.Duration(index)*15*time.Second), value, 0)
		if index >= 2 {
			batch.SystemSamples[0].Traffic.BootID = "00000000-0000-0000-0000-000000000002"
		}
		if index >= 4 {
			batch.SystemSamples[0].Traffic.BootID = "00000000-0000-0000-0000-000000000003"
		}
		acceptTrafficFixture(t, store, batch)
	}
	before := readTrafficDay(t, store, at.Add(time.Minute))
	overflow := trafficFixture(at.Add(75*time.Second), math.MaxInt64/2, 0)
	overflow.SystemSamples[0].Traffic.BootID = "00000000-0000-0000-0000-000000000003"
	if _, err := store.AcceptBatch(context.Background(), overflow, overflow.GeneratedAt); err == nil {
		t.Fatal("accepted daily signed integer overflow")
	}
	after := readTrafficDay(t, store, at.Add(time.Minute))
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("overflow partially committed: before=%+v after=%+v", before, after)
	}
	var count int
	if err := store.database.QueryRow(`SELECT count(*) FROM traffic_samples WHERE observed_at=?`, overflow.GeneratedAt.UnixNano()).Scan(&count); err != nil || count != 0 {
		t.Fatalf("overflow sample persisted: %d %v", count, err)
	}
}
