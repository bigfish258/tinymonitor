package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type TrafficCycleQuota struct {
	Value string `json:"value"`
	Unit  string `json:"unit"`
}

type TrafficCycleSettings struct {
	ResetDay  int                `json:"reset_day"`
	ResetTime string             `json:"reset_time"`
	Direction string             `json:"direction"`
	Quota     *TrafficCycleQuota `json:"quota"`
}

type TrafficCycleReport struct {
	State          string                `json:"state"`
	Settings       *TrafficCycleSettings `json:"settings"`
	StartAt        *time.Time            `json:"start_at,omitempty"`
	ResetAt        *time.Time            `json:"reset_at,omitempty"`
	TrackingSince  *time.Time            `json:"tracking_since,omitempty"`
	AsOf           *time.Time            `json:"as_of,omitempty"`
	UsedBytes      *uint64               `json:"used_bytes"`
	RemainingBytes *uint64               `json:"remaining_bytes"`
	Reason         string                `json:"reason,omitempty"`
}

type TrafficCycleSettingsError string

func (err TrafficCycleSettingsError) Error() string { return string(err) }

type trafficCyclePolicy struct {
	TrafficCycleSettings
	activeFrom time.Time
}

func migrateSchemaV8(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS traffic_cycle_settings (
			node_id TEXT PRIMARY KEY REFERENCES nodes(id), settings_json BLOB NOT NULL, active_from INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS traffic_cycle_usage (
			node_id TEXT NOT NULL REFERENCES traffic_cycle_settings(node_id), start_at INTEGER NOT NULL, end_at INTEGER NOT NULL,
			rx_bytes INTEGER NOT NULL CHECK(rx_bytes>=0 AND typeof(rx_bytes)='integer'),
			tx_bytes INTEGER NOT NULL CHECK(tx_bytes>=0 AND typeof(tx_bytes)='integer'),
			counted_ns INTEGER NOT NULL CHECK(counted_ns>=0),
			covered_ns INTEGER NOT NULL CHECK(covered_ns>=0 AND covered_ns<=counted_ns), PRIMARY KEY(node_id,start_at))`,
		`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(8,unixepoch('subsec')*1000000000)`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}

var quotaNumber = regexp.MustCompile(`^[0-9]{1,13}(\.[0-9]{1,3})?$`)

func (quota *TrafficCycleQuota) bytes() (uint64, error) {
	if quota == nil {
		return 0, nil
	}
	unit := map[string]uint64{"GB": 1_000_000_000, "TB": 1_000_000_000_000, "GiB": 1 << 30, "TiB": 1 << 40}[quota.Unit]
	if unit == 0 || !quotaNumber.MatchString(quota.Value) {
		return 0, TrafficCycleSettingsError("月额度请填写正数，最多三位小数，并选择单位。")
	}
	integer, decimal, _ := strings.Cut(quota.Value, ".")
	whole, _ := strconv.ParseUint(integer, 10, 64)
	fraction, _ := strconv.ParseUint((decimal + "000")[:3], 10, 64)
	if whole > math.MaxInt64/unit {
		return 0, TrafficCycleSettingsError("月额度超出支持范围。")
	}
	bytes := whole*unit + fraction*unit/1000
	if bytes == 0 || bytes > math.MaxInt64 {
		return 0, TrafficCycleSettingsError("月额度超出支持范围。")
	}
	return bytes, nil
}

func (settings TrafficCycleSettings) validate() error {
	if settings.ResetDay < 1 || settings.ResetDay > 31 {
		return TrafficCycleSettingsError("每月重置日须在 1 至 31 之间。")
	}
	if at, err := time.Parse("15:04", settings.ResetTime); err != nil || at.Format("15:04") != settings.ResetTime {
		return TrafficCycleSettingsError("重置时间请填写时和分。")
	}
	if settings.Direction != "rx" && settings.Direction != "tx" && settings.Direction != "both" {
		return TrafficCycleSettingsError("请选择流量计量方向。")
	}
	_, err := settings.Quota.bytes()
	return err
}

func (policy trafficCyclePolicy) window(at time.Time) (time.Time, time.Time) {
	at = at.In(trafficTimezone)
	clock, _ := time.Parse("15:04", policy.ResetTime)
	reset := func(month time.Time) time.Time {
		day := min(policy.ResetDay, month.AddDate(0, 1, -1).Day())
		return time.Date(month.Year(), month.Month(), day, clock.Hour(), clock.Minute(), 0, 0, trafficTimezone)
	}
	month := time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, trafficTimezone)
	if at.Before(reset(month)) {
		month = month.AddDate(0, -1, 0)
	}
	return reset(month), reset(month.AddDate(0, 1, 0))
}

func loadTrafficCycle(ctx context.Context, tx *sql.Tx, nodeID string) (*trafficCyclePolicy, error) {
	var payload []byte
	var activeFrom int64
	err := tx.QueryRowContext(ctx, `SELECT settings_json,active_from FROM traffic_cycle_settings WHERE node_id=?`, nodeID).Scan(&payload, &activeFrom)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeTrafficCycle(payload, activeFrom)
}

func decodeTrafficCycle(payload []byte, activeFrom int64) (*trafficCyclePolicy, error) {
	policy := &trafficCyclePolicy{activeFrom: time.Unix(0, activeFrom)}
	err := json.Unmarshal(payload, &policy.TrafficCycleSettings)
	return policy, err
}

// 把相邻样本的差值记入对应账期。长时间无样本且横跨边界时，无法知道差值属于哪一期。
func (policy trafficCyclePolicy) apply(ctx context.Context, tx *sql.Tx, nodeID string, from, to *trafficSample, sign int64) error {
	if from == nil || to == nil || !from.at.Before(to.at) || !policy.activeFrom.Before(to.at) {
		return nil
	}
	if gap, reset, swap := trafficDiscontinuity(from.observation, to.observation); gap+reset+swap != 0 {
		return nil
	}
	start := from.at
	if start.Before(policy.activeFrom) {
		start = policy.activeFrom
	}
	first, next := policy.window(start)
	continuous := to.at.Sub(from.at) <= trafficBoundaryWindow
	if !continuous && (start.After(from.at) || to.at.After(next)) {
		return nil
	}
	for start.Before(to.at) {
		end := to.at
		if next.Before(end) {
			end = next
		}
		rx, transmitted := trafficSlice(from, to, start, end)
		counted := end.Sub(start).Nanoseconds()
		var covered int64
		if continuous {
			covered = counted
		}
		var err error
		if sign < 0 {
			_, err = tx.ExecContext(ctx, `UPDATE traffic_cycle_usage SET rx_bytes=rx_bytes-?,tx_bytes=tx_bytes-?,counted_ns=counted_ns-?,covered_ns=covered_ns-?
				WHERE node_id=? AND start_at=?`, rx, transmitted, counted, covered, nodeID, first.UnixNano())
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO traffic_cycle_usage(node_id,start_at,end_at,rx_bytes,tx_bytes,counted_ns,covered_ns) VALUES(?,?,?,?,?,?,?)
				ON CONFLICT(node_id,start_at) DO UPDATE SET rx_bytes=rx_bytes+excluded.rx_bytes,tx_bytes=tx_bytes+excluded.tx_bytes,
				counted_ns=counted_ns+excluded.counted_ns,covered_ns=covered_ns+excluded.covered_ns`,
				nodeID, first.UnixNano(), next.UnixNano(), rx, transmitted, counted, covered)
		}
		if err != nil {
			return err
		}
		start = end
		if start.Before(to.at) {
			first, next = policy.window(start)
		}
	}
	return nil
}

func trafficCycleLatest(ctx context.Context, tx *sql.Tx, nodeID string) (sql.NullInt64, error) {
	var latest sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT t.latest_at FROM nodes n LEFT JOIN node_traffic t ON t.node_id=n.id
		WHERE n.id=? AND NOT EXISTS(SELECT 1 FROM registered_agents WHERE agent_id=n.id AND revoked_at IS NOT NULL)`, nodeID).Scan(&latest)
	if errors.Is(err, sql.ErrNoRows) {
		return latest, ErrNodeNotFound
	}
	return latest, err
}

// The same lookup serves a single node and the fleet using the stored current period.
const trafficCycleReportQuery = `SELECT n.id,p.settings_json,p.active_from,t.latest_at,
	COALESCE(u.rx_bytes,0),COALESCE(u.tx_bytes,0),COALESCE(u.counted_ns,0),COALESCE(u.covered_ns,0)
	FROM nodes n
	LEFT JOIN traffic_cycle_settings p ON p.node_id=n.id
	LEFT JOIN node_traffic t ON t.node_id=n.id
	LEFT JOIN traffic_cycle_usage u ON u.node_id=p.node_id AND u.start_at<=? AND u.end_at>?
	WHERE NOT EXISTS(SELECT 1 FROM registered_agents WHERE agent_id=n.id AND revoked_at IS NOT NULL)`

func (store *Store) TrafficCycle(ctx context.Context, nodeID string, now time.Time) (TrafficCycleReport, error) {
	at := now.UnixNano()
	_, report, err := scanTrafficCycleReport(store.database.QueryRowContext(ctx, trafficCycleReportQuery+` AND n.id=?`, at, at, nodeID), now)
	if errors.Is(err, sql.ErrNoRows) {
		return TrafficCycleReport{}, ErrNodeNotFound
	}
	return report, err
}

func (store *Store) AllTrafficCycles(ctx context.Context, now time.Time) (map[string]TrafficCycleReport, error) {
	at := now.UnixNano()
	rows, err := store.database.QueryContext(ctx, trafficCycleReportQuery, at, at)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reports := make(map[string]TrafficCycleReport)
	for rows.Next() {
		nodeID, report, err := scanTrafficCycleReport(rows, now)
		if err != nil {
			return nil, err
		}
		reports[nodeID] = report
	}
	return reports, rows.Err()
}

func (store *Store) SaveTrafficCycle(ctx context.Context, nodeID string, now time.Time, settings TrafficCycleSettings) (TrafficCycleReport, error) {
	var report TrafficCycleReport
	if err := settings.validate(); err != nil {
		return report, err
	}
	payload, err := json.Marshal(settings)
	if err != nil {
		return report, err
	}
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	tx, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return report, err
	}
	defer tx.Rollback()
	latest, err := trafficCycleLatest(ctx, tx, nodeID)
	if err != nil {
		return report, err
	}
	previous, err := loadTrafficCycle(ctx, tx, nodeID)
	if err != nil {
		return report, err
	}
	policy := trafficCyclePolicy{TrafficCycleSettings: settings, activeFrom: now}
	if previous != nil && previous.ResetDay == settings.ResetDay && previous.ResetTime == settings.ResetTime {
		// 只改计量方向或额度时，两种原始方向的累计仍然适用。
		policy.activeFrom = previous.activeFrom
	} else {
		// 旧连接没有按新规则记账，不让迟到样本尝试撤销它的差值。
		if latest.Valid && latest.Int64 > now.UnixNano() {
			policy.activeFrom = time.Unix(0, latest.Int64)
		}
		if previous != nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM traffic_cycle_usage WHERE node_id=?`, nodeID); err != nil {
				return report, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_cycle_settings(node_id,settings_json,active_from) VALUES(?,?,?)
		ON CONFLICT(node_id) DO UPDATE SET settings_json=excluded.settings_json,active_from=excluded.active_from`, nodeID, payload, policy.activeFrom.UnixNano()); err != nil {
		return report, err
	}
	at := now.UnixNano()
	_, report, err = scanTrafficCycleReport(tx.QueryRowContext(ctx, trafficCycleReportQuery+` AND n.id=?`, at, at, nodeID), now)
	if err != nil {
		return report, err
	}
	return report, tx.Commit()
}

type trafficCycleTotals struct {
	rx, tx           uint64
	counted, covered int64
}

func scanTrafficCycleReport(row interface{ Scan(...any) error }, now time.Time) (string, TrafficCycleReport, error) {
	var nodeID string
	var payload []byte
	var activeFrom, latest sql.NullInt64
	var totals trafficCycleTotals
	if err := row.Scan(&nodeID, &payload, &activeFrom, &latest, &totals.rx, &totals.tx, &totals.counted, &totals.covered); err != nil {
		return "", TrafficCycleReport{}, err
	}
	if !activeFrom.Valid {
		return nodeID, TrafficCycleReport{State: "unconfigured"}, nil
	}
	policy, err := decodeTrafficCycle(payload, activeFrom.Int64)
	if err != nil {
		return nodeID, TrafficCycleReport{}, err
	}
	report, err := policy.report(now, latest, totals)
	return nodeID, report, err
}

func (policy *trafficCyclePolicy) report(now time.Time, latest sql.NullInt64, totals trafficCycleTotals) (TrafficCycleReport, error) {
	start, next := policy.window(now)
	trackingSince := policy.activeFrom.In(trafficTimezone)
	report := TrafficCycleReport{State: "waiting", Settings: &policy.TrafficCycleSettings, StartAt: &start, ResetAt: &next,
		TrackingSince: &trackingSince, Reason: "missing_samples"}
	if policy.activeFrom.After(start) {
		report.Reason = "started_mid_cycle"
	}
	if !latest.Valid || latest.Int64 <= start.UnixNano() {
		return report, nil
	}
	observed := time.Unix(0, latest.Int64).In(start.Location())
	if observed.After(now) {
		report.Reason = "future_sample"
		return report, nil
	}
	if totals.counted == 0 {
		return report, nil
	}
	used := totals.rx + totals.tx
	switch policy.Direction {
	case "rx":
		used = totals.rx
	case "tx":
		used = totals.tx
	}
	report.State, report.UsedBytes, report.AsOf = "partial", &used, &observed
	if policy.activeFrom.After(start) || totals.covered != observed.Sub(start).Nanoseconds() {
		return report, nil
	}
	if now.Sub(observed) > trafficBoundaryWindow {
		report.Reason = "stale_data"
		return report, nil
	}
	report.State, report.Reason = "complete", ""
	if policy.Quota != nil {
		quota, err := policy.Quota.bytes()
		if err != nil {
			return report, err
		}
		remaining := max(quota, used) - used
		report.RemainingBytes = &remaining
	}
	return report, nil
}
