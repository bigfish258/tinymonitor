package main

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	hubalert "tinyprobe/internal/hub/alert"
	"tinyprobe/internal/hub/dashboard"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

func main() {
	dir, err := os.MkdirTemp("", "tinyprobe-overview-preview-")
	must(err)
	store, err := storage.Open(filepath.Join(dir, "demo.db"))
	must(err)
	now := time.Now().UTC()
	ctx := context.Background()
	fixtures := []struct {
		id, name string
		targets  []string
		values   []float64
		age      time.Duration
		revoked  bool
	}{
		{"demo-a", "演示 A · 已接入重庆", []string{"chongqing-unicom", "chongqing-unicom-v5"}, []float64{277, 280}, 0, false},
		{"demo-b", "演示 B · 仅公共 DNS", []string{"public-dns"}, []float64{22}, 0, false},
		{"demo-offline", "演示 C · 暂时离线", []string{"chongqing-unicom"}, []float64{190}, 10 * time.Minute, false},
		{"demo-traffic-unavailable", "演示 D · 待指定统计网卡", []string{"chongqing-unicom"}, []float64{135}, 0, false},
		{"demo-retired", "演示 A · 已接入重庆", []string{"chongqing-unicom"}, []float64{290}, time.Hour, true},
	}
	for _, f := range fixtures {
		sampleAt := now.Add(-f.age)
		traffic := seedTraffic(ctx, store, f.id, sampleAt)
		batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: f.id, BatchID: "demo", GeneratedAt: sampleAt, AgentVersion: "isolated-demo", ConfigDigest: strings.Repeat("a", 64), SystemSamples: []protocol.SystemSample{{ObservedAt: sampleAt, CPUPercent: 4.5, MemoryUsedBytes: 400000000, MemoryTotalBytes: 2000000000, DiskUsedBytes: 2000000000, DiskTotalBytes: 20000000000, Traffic: traffic}}}
		for i, id := range f.targets {
			for m := 1; m <= 30; m++ {
				value := f.values[i] + float64(m%4)
				batch.ProbeSamples = append(batch.ProbeSamples, protocol.ProbeSample{TargetID: id, ObservedAt: sampleAt.Add(-time.Duration(m) * time.Minute), Method: "icmp", Success: true, RTTMS: &value})
			}
			value := f.values[i]
			batch.ProbeSamples = append(batch.ProbeSamples, protocol.ProbeSample{TargetID: id, ObservedAt: sampleAt, Method: "icmp", Success: true, RTTMS: &value})
		}
		_, err := store.AcceptBatchWithMetadata(ctx, batch, now.Add(-f.age), storage.NodeMetadata{DisplayName: f.name, RegionLabel: "隔离样例，不是线上数据"})
		must(err)
		if f.revoked {
			// 仅在临时样例库标记旧身份，验证同名重新接入后的展示。
			db, err := sql.Open("sqlite", filepath.Join(dir, "demo.db"))
			must(err)
			_, err = db.ExecContext(ctx, `INSERT INTO registered_agents(agent_id,key_id,display_name,secret,nonce_hash,created_at,revoked_at) VALUES(?,?,?,?,?,?,?)`, f.id, "preview-retired-key", f.name, "", strings.Repeat("0", 64), now.Add(-f.age).UnixNano(), now.UnixNano())
			must(err)
			must(db.Close())
		}
	}
	for m := 1; m <= 30; m++ {
		must(store.RollupMinute(ctx, now.Add(-time.Duration(m)*time.Minute)))
	}
	_, err = store.ApplyAlertEvaluation(ctx, storage.AlertEvaluation{RuleKey: "demo-p95", RuleType: "p95", NodeID: "demo-b", TargetID: "public-dns", Condition: hubalert.ConditionFiring, ConditionAt: now.Add(-48 * time.Hour), ObservedAt: now, Value: 180, Threshold: 170})
	must(err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	fmt.Println("PREVIEW http://" + listener.Addr().String() + "/")
	must(http.Serve(listener, dashboard.NewHandler(store, func() time.Time { return now })))
}

// 演示数据仅写入启动时创建的临时库，不连接正式节点或运行测速。
func seedTraffic(ctx context.Context, store *storage.Store, nodeID string, now time.Time) *protocol.TrafficObservation {
	if nodeID == "demo-b" {
		return nil // 保留一个旧 Agent，验证待升级状态。
	}
	if nodeID == "demo-traffic-unavailable" {
		return &protocol.TrafficObservation{Status: "interface_required", Reason: "ambiguous_route"}
	}
	zone := time.FixedZone("Asia/Shanghai", 8*60*60)
	local := now.In(zone)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, zone)
	observation := protocol.TrafficObservation{Status: "ok", Interface: "eth0", IfIndex: 2, BootID: "01234567-89ab-cdef-0123-456789abcdef", RXBytes: 1 << 30, TXBytes: 2 << 30}
	for day := 6; day >= 0; day-- {
		start := today.AddDate(0, 0, -day)
		end := start.Add(24*time.Hour - 15*time.Second)
		if end.After(now) {
			end = now
		}
		before := observation
		observation.RXBytes += uint64(3+day) * (1 << 29)
		observation.TXBytes += uint64(9+day*2) * (1 << 29)
		sample := func(at time.Time, value protocol.TrafficObservation) protocol.SystemSample {
			return protocol.SystemSample{ObservedAt: at.UTC(), MemoryTotalBytes: 2_000_000_000, DiskTotalBytes: 20_000_000_000, Traffic: &value}
		}
		// 今日最后一点留给主样例批次，避免同一时间的系统样本覆盖资源摘要。
		samples := []protocol.SystemSample{sample(start, before)}
		if day > 0 {
			samples = append(samples, sample(end, observation))
		}
		batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: nodeID, BatchID: fmt.Sprintf("traffic-demo-%d", day), GeneratedAt: end.UTC(), AgentVersion: "isolated-demo", ConfigDigest: strings.Repeat("a", 64), SystemSamples: samples}
		_, err := store.AcceptBatch(ctx, batch, now)
		must(err)
	}
	return &observation
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
