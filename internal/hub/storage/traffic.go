package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"time"

	"tinyprobe/internal/protocol"
)

var trafficTimezone = time.FixedZone("Asia/Shanghai", 8*60*60)

const trafficBoundaryWindow = 2 * time.Minute

type TrafficDay struct {
	Date          string     `json:"date"`
	RXBytes       *uint64    `json:"rx_bytes"`
	TXBytes       *uint64    `json:"tx_bytes"`
	State         string     `json:"state"`
	Reasons       []string   `json:"reasons"`
	FirstSampleAt *time.Time `json:"first_sample_at"`
	LastSampleAt  *time.Time `json:"last_sample_at"`
}

type TrafficReport struct {
	NodeID    string       `json:"node_id"`
	Timezone  string       `json:"timezone"`
	Interface string       `json:"interface"`
	Status    string       `json:"status"`
	Reason    string       `json:"reason"`
	StartedAt *time.Time   `json:"started_at"`
	UpdatedAt *time.Time   `json:"updated_at"`
	Days      []TrafficDay `json:"days"`
}

func migrateSchemaV7(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS traffic_samples (node_id TEXT NOT NULL REFERENCES nodes(id), observed_at INTEGER NOT NULL, observation_json BLOB NOT NULL, PRIMARY KEY(node_id,observed_at))`,
		`CREATE INDEX IF NOT EXISTS traffic_samples_age ON traffic_samples(observed_at)`,
		`CREATE TABLE IF NOT EXISTS node_traffic (node_id TEXT PRIMARY KEY REFERENCES nodes(id), latest_at INTEGER NOT NULL, latest_json BLOB NOT NULL, interface TEXT NOT NULL, started_at INTEGER)`,
		`CREATE TABLE IF NOT EXISTS traffic_days (node_id TEXT NOT NULL REFERENCES nodes(id), date TEXT NOT NULL, rx_bytes INTEGER NOT NULL DEFAULT 0 CHECK(rx_bytes>=0 AND typeof(rx_bytes)='integer'), tx_bytes INTEGER NOT NULL DEFAULT 0 CHECK(tx_bytes>=0 AND typeof(tx_bytes)='integer'), intervals INTEGER NOT NULL DEFAULT 0 CHECK(intervals>=0), gaps INTEGER NOT NULL DEFAULT 0 CHECK(gaps>=0), resets INTEGER NOT NULL DEFAULT 0 CHECK(resets>=0), source_changes INTEGER NOT NULL DEFAULT 0 CHECK(source_changes>=0), first_at INTEGER NOT NULL, last_at INTEGER NOT NULL, PRIMARY KEY(node_id,date))`,
		`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(7,unixepoch('subsec')*1000000000)`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type trafficSample struct {
	at          time.Time
	observation *protocol.TrafficObservation
}

func trafficNeighbor(ctx context.Context, tx *sql.Tx, nodeID string, at time.Time, before bool) (*trafficSample, error) {
	comparison, order := ">", "ASC"
	if before {
		comparison, order = "<", "DESC"
	}
	var timestamp int64
	var payload []byte
	err := tx.QueryRowContext(ctx, `SELECT observed_at,observation_json FROM traffic_samples WHERE node_id=? AND observed_at `+comparison+` ? ORDER BY observed_at `+order+` LIMIT 1`, nodeID, at.UnixNano()).Scan(&timestamp, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result := &trafficSample{at: time.Unix(0, timestamp).UTC()}
	err = json.Unmarshal(payload, &result.observation)
	return result, err
}

// 每次只修正新样本前后的两条连接，迟到样本不会重复入账，也不用重扫整日历史。
func acceptTrafficSample(ctx context.Context, tx *sql.Tx, nodeID string, sample protocol.SystemSample) error {
	if sample.Traffic == nil {
		var hasTraffic bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM node_traffic WHERE node_id=?)`, nodeID).Scan(&hasTraffic); err != nil {
			return err
		}
		if !hasTraffic {
			return nil
		}
	}
	payload, err := json.Marshal(sample.Traffic)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO traffic_samples(node_id,observed_at,observation_json) VALUES(?,?,?)`, nodeID, sample.ObservedAt.UnixNano(), payload)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	previous, err := trafficNeighbor(ctx, tx, nodeID, sample.ObservedAt, true)
	if err != nil {
		return err
	}
	next, err := trafficNeighbor(ctx, tx, nodeID, sample.ObservedAt, false)
	if err != nil {
		return err
	}
	current := &trafficSample{at: sample.ObservedAt, observation: sample.Traffic}
	policy, err := loadTrafficCycle(ctx, tx, nodeID)
	if err != nil {
		return err
	}
	for _, change := range []struct {
		from, to *trafficSample
		sign     int64
	}{{previous, next, -1}, {previous, current, 1}, {current, next, 1}} {
		for _, contribution := range trafficContributions(change.from, change.to) {
			if err := applyTrafficContribution(ctx, tx, nodeID, contribution, change.sign); err != nil {
				return err
			}
		}
		if policy != nil {
			if err := policy.apply(ctx, tx, nodeID, change.from, change.to, change.sign); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_days(node_id,date,first_at,last_at) VALUES(?,?,?,?) ON CONFLICT(node_id,date) DO UPDATE SET first_at=min(first_at,excluded.first_at),last_at=max(last_at,excluded.last_at)`, nodeID, trafficDate(sample.ObservedAt), sample.ObservedAt.UnixNano(), sample.ObservedAt.UnixNano()); err != nil {
		return err
	}
	var started any
	iface := ""
	if sample.Traffic != nil {
		iface = sample.Traffic.Interface
		if sample.Traffic.Status == "ok" {
			started = sample.ObservedAt.UnixNano()
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO node_traffic(node_id,latest_at,latest_json,interface,started_at) VALUES(?,?,?,?,?)
		ON CONFLICT(node_id) DO UPDATE SET
		latest_json=CASE WHEN excluded.latest_at>latest_at THEN excluded.latest_json ELSE latest_json END,
		interface=CASE WHEN excluded.latest_at>latest_at AND excluded.interface!='' THEN excluded.interface ELSE interface END,
		latest_at=max(latest_at,excluded.latest_at),
		started_at=CASE WHEN started_at IS NULL THEN excluded.started_at WHEN excluded.started_at IS NULL THEN started_at ELSE min(started_at,excluded.started_at) END`, nodeID, sample.ObservedAt.UnixNano(), payload, iface, started)
	return err
}

type trafficContribution struct {
	date             string
	rx, tx           uint64
	intervals        int64
	gap, reset, swap int64
	start, end       time.Time
}

func trafficDate(at time.Time) string { return at.In(trafficTimezone).Format("2006-01-02") }

func trafficMidnight(at time.Time) time.Time {
	local := at.In(trafficTimezone)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, trafficTimezone)
}

func trafficDiscontinuity(a, b *protocol.TrafficObservation) (gap, reset, swap int64) {
	switch {
	case a == nil || b == nil || a.Status != "ok" || b.Status != "ok":
		return 1, 0, 0
	case a.Interface != b.Interface || a.IfIndex != b.IfIndex:
		return 0, 0, 1
	case a.BootID != b.BootID || b.RXBytes < a.RXBytes || b.TXBytes < a.TXBytes:
		return 0, 1, 0
	}
	return 0, 0, 0
}

func trafficContributions(from, to *trafficSample) []trafficContribution {
	if from == nil || to == nil || !from.at.Before(to.at) {
		return nil
	}
	gap, reset, swap := trafficDiscontinuity(from.observation, to.observation)
	if gap+reset+swap == 0 && trafficDate(from.at) != trafficDate(to.at.Add(-time.Nanosecond)) && to.at.Sub(from.at) > trafficBoundaryWindow {
		gap = 1
	}
	valid := gap+reset+swap == 0
	start := from.at
	// 长期离线恢复只标记仍保留的三十个自然日，避免构造无界日期区间。
	if earliest := trafficMidnight(to.at).AddDate(0, 0, -29); start.Before(earliest) {
		start = earliest
	}
	var parts []trafficContribution
	for start.Before(to.at) {
		end := trafficMidnight(start).AddDate(0, 0, 1)
		if end.After(to.at) {
			end = to.at
		}
		part := trafficContribution{date: trafficDate(start), gap: gap, reset: reset, swap: swap, start: start, end: end}
		if valid {
			part.intervals = 1
			part.rx, part.tx = trafficSlice(from, to, start, end)
		}
		parts = append(parts, part)
		start = end
	}
	return parts
}

func trafficSlice(from, to *trafficSample, start, end time.Time) (rx, tx uint64) {
	duration := uint64(to.at.Sub(from.at))
	offsetStart, offsetEnd := uint64(start.Sub(from.at)), uint64(end.Sub(from.at))
	rxDelta := to.observation.RXBytes - from.observation.RXBytes
	txDelta := to.observation.TXBytes - from.observation.TXBytes
	return trafficFraction(rxDelta, offsetEnd, duration) - trafficFraction(rxDelta, offsetStart, duration),
		trafficFraction(txDelta, offsetEnd, duration) - trafficFraction(txDelta, offsetStart, duration)
}

func trafficFraction(value, elapsed, duration uint64) uint64 {
	hi, lo := bits.Mul64(value, elapsed)
	quotient, _ := bits.Div64(hi, lo, duration)
	return quotient
}

func applyTrafficContribution(ctx context.Context, tx *sql.Tx, nodeID string, part trafficContribution, sign int64) error {
	if sign < 0 {
		_, err := tx.ExecContext(ctx, `UPDATE traffic_days SET rx_bytes=rx_bytes-?,tx_bytes=tx_bytes-?,intervals=intervals-?,gaps=gaps-?,resets=resets-?,source_changes=source_changes-? WHERE node_id=? AND date=?`, part.rx, part.tx, part.intervals, part.gap, part.reset, part.swap, nodeID, part.date)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO traffic_days(node_id,date,rx_bytes,tx_bytes,intervals,gaps,resets,source_changes,first_at,last_at) VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(node_id,date) DO UPDATE SET
		rx_bytes=rx_bytes+excluded.rx_bytes,tx_bytes=tx_bytes+excluded.tx_bytes,intervals=intervals+excluded.intervals,
		gaps=gaps+excluded.gaps,resets=resets+excluded.resets,source_changes=source_changes+excluded.source_changes,
		first_at=min(first_at,excluded.first_at),last_at=max(last_at,excluded.last_at)`,
		nodeID, part.date, sign*int64(part.rx), sign*int64(part.tx), sign*part.intervals, sign*part.gap, sign*part.reset, sign*part.swap, part.start.UnixNano(), part.end.UnixNano())
	return err
}

type trafficDayRow struct {
	date                          string
	rx, tx                        uint64
	intervals, gaps, resets, swap int64
	first, last                   int64
}

type trafficStateRow struct {
	latest  sql.NullInt64
	payload []byte
	iface   sql.NullString
	started sql.NullInt64
}

func trafficReport(nodeID string, state trafficStateRow) (TrafficReport, error) {
	report := TrafficReport{NodeID: nodeID, Timezone: "Asia/Shanghai", Interface: state.iface.String, Status: "upgrade_required", Days: []TrafficDay{}}
	if state.latest.Valid {
		report.UpdatedAt = trafficTime(state.latest.Int64)
		var observation *protocol.TrafficObservation
		if err := json.Unmarshal(state.payload, &observation); err != nil {
			return report, err
		}
		if observation != nil {
			report.Status, report.Reason = observation.Status, observation.Reason
		}
	}
	if state.started.Valid {
		report.StartedAt = trafficTime(state.started.Int64)
	}
	return report, nil
}

func trafficTime(ns int64) *time.Time { value := time.Unix(0, ns).UTC(); return &value }

func trafficDay(at, now time.Time, report TrafficReport, row *trafficDayRow) TrafficDay {
	day := TrafficDay{Date: trafficDate(at), State: "not_started", Reasons: []string{}}
	if report.StartedAt == nil || day.Date < trafficDate(*report.StartedAt) {
		return day
	}
	if row == nil {
		day.State, day.Reasons = "partial", []string{"gap"}
		return day
	}
	day.FirstSampleAt, day.LastSampleAt = trafficTime(row.first), trafficTime(row.last)
	if row.intervals == 0 {
		day.State = "waiting"
	} else {
		rx, tx := row.rx, row.tx
		day.RXBytes, day.TXBytes, day.State = &rx, &tx, "complete"
	}
	if row.gaps > 0 {
		day.Reasons = append(day.Reasons, "gap")
	}
	if row.resets > 0 {
		day.Reasons = append(day.Reasons, "reset")
	}
	if row.swap > 0 {
		day.Reasons = append(day.Reasons, "source_changed")
	}
	if row.intervals == 0 && row.gaps+row.resets+row.swap == 0 && day.Date == trafficDate(now) && now.Sub(*day.LastSampleAt) <= 2*time.Minute {
		return day
	}
	start, end := trafficMidnight(at), trafficMidnight(at).AddDate(0, 0, 1)
	if day.Date == trafficDate(*report.StartedAt) && report.StartedAt.After(start.Add(2*time.Minute)) {
		day.Reasons = append(day.Reasons, "started_today")
	} else if day.FirstSampleAt.After(start.Add(2*time.Minute)) && !slices.Contains(day.Reasons, "gap") {
		day.Reasons = append(day.Reasons, "gap")
	}
	if end.After(now) {
		end = now
		if day.State == "complete" {
			day.State = "collecting"
		}
	}
	if end.Sub(*day.LastSampleAt) > 2*time.Minute && !slices.Contains(day.Reasons, "gap") {
		day.Reasons = append(day.Reasons, "gap")
	}
	if len(day.Reasons) > 0 {
		day.State = "partial"
	} else if trafficMidnight(at).AddDate(0, 0, 1).After(now.Add(-time.Hour)) && day.Date != trafficDate(now) {
		day.State = "collecting"
		day.Reasons = append(day.Reasons, "pending_late_samples")
	}
	return day
}

// Traffic 只读已持久化的日桶；公共目标不会改变节点流量。
func (store *Store) Traffic(ctx context.Context, nodeID string, now time.Time, days int) (TrafficReport, error) {
	if days != 1 && days != 7 && days != 30 {
		return TrafficReport{}, errors.New("traffic days must be 1, 7, or 30")
	}
	var state trafficStateRow
	err := store.database.QueryRowContext(ctx, `SELECT s.latest_at,s.latest_json,s.interface,s.started_at FROM nodes n LEFT JOIN node_traffic s ON s.node_id=n.id WHERE n.id=?`, nodeID).Scan(&state.latest, &state.payload, &state.iface, &state.started)
	if errors.Is(err, sql.ErrNoRows) {
		return TrafficReport{}, ErrNodeNotFound
	}
	if err != nil {
		return TrafficReport{}, err
	}
	report, err := trafficReport(nodeID, state)
	if err != nil {
		return report, err
	}
	start := trafficMidnight(now).AddDate(0, 0, 1-days)
	rows, err := store.database.QueryContext(ctx, `SELECT date,rx_bytes,tx_bytes,intervals,gaps,resets,source_changes,first_at,last_at FROM traffic_days WHERE node_id=? AND date>=? AND date<=? ORDER BY date`, nodeID, trafficDate(start), trafficDate(now))
	if err != nil {
		return report, err
	}
	defer rows.Close()
	byDate := make(map[string]trafficDayRow, days)
	for rows.Next() {
		var row trafficDayRow
		if err := rows.Scan(&row.date, &row.rx, &row.tx, &row.intervals, &row.gaps, &row.resets, &row.swap, &row.first, &row.last); err != nil {
			return report, err
		}
		byDate[row.date] = row
	}
	if err := rows.Err(); err != nil {
		return report, err
	}
	for i := 0; i < days; i++ {
		at := start.AddDate(0, 0, i)
		var entry *trafficDayRow
		if row, ok := byDate[trafficDate(at)]; ok {
			entry = &row
		}
		report.Days = append(report.Days, trafficDay(at, now, report, entry))
	}
	return report, nil
}

func (store *Store) AllTraffic(ctx context.Context, now time.Time) ([]TrafficReport, error) {
	rows, err := store.database.QueryContext(ctx, `SELECT n.id,s.latest_at,s.latest_json,s.interface,s.started_at,d.date,d.rx_bytes,d.tx_bytes,d.intervals,d.gaps,d.resets,d.source_changes,d.first_at,d.last_at
		FROM nodes n LEFT JOIN node_traffic s ON s.node_id=n.id LEFT JOIN traffic_days d ON d.node_id=n.id AND d.date=?
		WHERE NOT EXISTS(SELECT 1 FROM registered_agents a WHERE a.agent_id=n.id AND a.revoked_at IS NOT NULL) ORDER BY n.id`, trafficDate(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reports := []TrafficReport{}
	for rows.Next() {
		var id string
		var state trafficStateRow
		var date sql.NullString
		var rx, tx, intervals, gaps, resets, swap, first, last sql.NullInt64
		if err := rows.Scan(&id, &state.latest, &state.payload, &state.iface, &state.started, &date, &rx, &tx, &intervals, &gaps, &resets, &swap, &first, &last); err != nil {
			return nil, err
		}
		report, err := trafficReport(id, state)
		if err != nil {
			return nil, err
		}
		var entry *trafficDayRow
		if date.Valid {
			entry = &trafficDayRow{date.String, uint64(rx.Int64), uint64(tx.Int64), intervals.Int64, gaps.Int64, resets.Int64, swap.Int64, first.Int64, last.Int64}
		}
		report.Days = append(report.Days, trafficDay(now, now, report, entry))
		reports = append(reports, report)
	}
	return reports, rows.Err()
}

func pruneTraffic(ctx context.Context, tx *sql.Tx, now time.Time, limit int) error {
	cutoff := now.Add(-24 * time.Hour).UnixNano()
	if _, err := tx.ExecContext(ctx, `DELETE FROM traffic_samples WHERE rowid IN (SELECT rowid FROM traffic_samples s WHERE observed_at<? AND observed_at<(SELECT max(observed_at) FROM traffic_samples baseline WHERE baseline.node_id=s.node_id AND baseline.observed_at<?) ORDER BY observed_at LIMIT ?)`, cutoff, cutoff, limit); err != nil {
		return fmt.Errorf("prune traffic samples: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM traffic_days WHERE rowid IN (SELECT rowid FROM traffic_days WHERE date<? LIMIT ?)`, trafficDate(trafficMidnight(now).AddDate(0, 0, -29)), limit); err != nil {
		return err
	}
	// 已结束的账期至少保留到原始样本的修正窗口结束。
	_, err := tx.ExecContext(ctx, `DELETE FROM traffic_cycle_usage WHERE rowid IN (SELECT rowid FROM traffic_cycle_usage WHERE end_at<=? LIMIT ?)`, cutoff, limit)
	return err
}
