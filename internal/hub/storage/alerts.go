package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	hubalert "tinyprobe/internal/hub/alert"
)

type AlertEvaluation struct {
	RuleKey     string
	RuleType    string
	NodeID      string
	TargetID    string
	Condition   hubalert.Condition
	Value       float64
	Threshold   float64
	ObservedAt  time.Time
	ConditionAt time.Time
	Cooldown    time.Duration
	Notify      bool
}

type AlertTransition struct {
	Action hubalert.Action
	Event  *AlertEvent
}

type AlertEvent struct {
	ID                         int64      `json:"id"`
	RuleType                   string     `json:"rule_type"`
	NodeID                     string     `json:"node_id"`
	DisplayName                string     `json:"display_name"`
	RegionLabel                string     `json:"region_label"`
	TargetID                   string     `json:"target_id,omitempty"`
	State                      string     `json:"state"`
	StartedAt                  time.Time  `json:"started_at"`
	RecoveredAt                *time.Time `json:"recovered_at,omitempty"`
	TriggerValue               float64    `json:"trigger_value"`
	RecoveryValue              *float64   `json:"recovery_value,omitempty"`
	Threshold                  float64    `json:"threshold"`
	LastObservedAt             time.Time  `json:"last_observed_at"`
	TriggerNotificationStatus  string     `json:"trigger_notification_status"`
	RecoveryNotificationStatus string     `json:"recovery_notification_status,omitempty"`
}

type AlertQuery struct {
	State  string
	NodeID string
	Start  time.Time
	Limit  int
}

type SystemWindow struct {
	Count      int
	AverageCPU float64
	FirstAt    time.Time
	LastAt     time.Time
}

func (store *Store) SystemWindow(ctx context.Context, nodeID string, start, end time.Time) (SystemWindow, error) {
	var result SystemWindow
	var firstAt, lastAt sql.NullInt64
	err := store.database.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(AVG(cpu_percent), 0), MIN(observed_at), MAX(observed_at) FROM system_samples WHERE node_id=? AND observed_at>=? AND observed_at<?`, nodeID, start.UTC().UnixNano(), end.UTC().UnixNano()).Scan(&result.Count, &result.AverageCPU, &firstAt, &lastAt)
	if err != nil {
		return SystemWindow{}, fmt.Errorf("query system alert window: %w", err)
	}
	if firstAt.Valid {
		result.FirstAt = time.Unix(0, firstAt.Int64).UTC()
		result.LastAt = time.Unix(0, lastAt.Int64).UTC()
	}
	return result, nil
}

func (store *Store) ApplyAlertEvaluation(ctx context.Context, evaluation AlertEvaluation) (AlertTransition, error) {
	if evaluation.RuleKey == "" || evaluation.RuleType == "" || evaluation.NodeID == "" || evaluation.ObservedAt.IsZero() {
		return AlertTransition{}, errors.New("alert evaluation identity and observed_at are required")
	}
	if evaluation.Condition == hubalert.ConditionUnknown {
		return AlertTransition{}, nil
	}
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return AlertTransition{}, fmt.Errorf("begin alert transaction: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()
	state := hubalert.State{}
	var activeEventID sql.NullInt64
	var coolUntil int64
	err = transaction.QueryRowContext(ctx, `SELECT active_event_id, cool_until FROM alert_rule_states WHERE rule_key = ?`, evaluation.RuleKey).Scan(&activeEventID, &coolUntil)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AlertTransition{}, fmt.Errorf("query alert rule state: %w", err)
	}
	state.Active = activeEventID.Valid
	if coolUntil != 0 {
		state.CoolUntil = time.Unix(0, coolUntil).UTC()
	}
	next, action := hubalert.Advance(state, evaluation.Condition, evaluation.ObservedAt.UTC(), evaluation.Cooldown)
	transition := AlertTransition{Action: action}
	var transitionedEventID int64
	switch action {
	case hubalert.ActionTrigger:
		startedAt := evaluation.ConditionAt
		if startedAt.IsZero() {
			startedAt = evaluation.ObservedAt
		}
		dedupeKey := fmt.Sprintf("%s:%d", evaluation.RuleKey, startedAt.UTC().UnixNano())
		result, err := transaction.ExecContext(ctx, `
			INSERT INTO alert_events(dedupe_key, rule_type, node_id, target_id, state, started_at, trigger_value, threshold, last_observed_at)
			VALUES(?, ?, ?, ?, 'active', ?, ?, ?, ?)`,
			dedupeKey, evaluation.RuleType, evaluation.NodeID, evaluation.TargetID, startedAt.UTC().UnixNano(), evaluation.Value, evaluation.Threshold, evaluation.ObservedAt.UTC().UnixNano())
		if err != nil {
			return AlertTransition{}, fmt.Errorf("insert alert event: %w", err)
		}
		eventID, err := result.LastInsertId()
		if err != nil {
			return AlertTransition{}, fmt.Errorf("read alert event id: %w", err)
		}
		activeEventID = sql.NullInt64{Int64: eventID, Valid: true}
		transitionedEventID = eventID
		if err := insertOutbox(ctx, transaction, eventID, "trigger", evaluation.Notify, evaluation.ObservedAt); err != nil {
			return AlertTransition{}, err
		}
	case hubalert.ActionRecover:
		if !activeEventID.Valid {
			return AlertTransition{}, errors.New("active alert state lost its event")
		}
		transitionedEventID = activeEventID.Int64
		if _, err := transaction.ExecContext(ctx, `UPDATE alert_events SET state='recovered', recovered_at=?, recovery_value=?, last_observed_at=? WHERE id=? AND state='active'`, evaluation.ObservedAt.UTC().UnixNano(), evaluation.Value, evaluation.ObservedAt.UTC().UnixNano(), transitionedEventID); err != nil {
			return AlertTransition{}, fmt.Errorf("recover alert event: %w", err)
		}
		if err := insertOutbox(ctx, transaction, transitionedEventID, "recovery", evaluation.Notify, evaluation.ObservedAt); err != nil {
			return AlertTransition{}, err
		}
		activeEventID = sql.NullInt64{}
	}
	var stateEvent any
	if activeEventID.Valid {
		stateEvent = activeEventID.Int64
	}
	coolUntilNanos := int64(0)
	if !next.CoolUntil.IsZero() {
		coolUntilNanos = next.CoolUntil.UnixNano()
	}
	if _, err := transaction.ExecContext(ctx, `
		INSERT INTO alert_rule_states(rule_key, rule_type, node_id, target_id, active_event_id, cool_until, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(rule_key) DO UPDATE SET active_event_id=excluded.active_event_id, cool_until=excluded.cool_until, updated_at=excluded.updated_at`,
		evaluation.RuleKey, evaluation.RuleType, evaluation.NodeID, evaluation.TargetID, stateEvent, coolUntilNanos, evaluation.ObservedAt.UTC().UnixNano()); err != nil {
		return AlertTransition{}, fmt.Errorf("upsert alert rule state: %w", err)
	}
	if err := transaction.Commit(); err != nil {
		return AlertTransition{}, fmt.Errorf("commit alert transaction: %w", err)
	}
	if action != hubalert.ActionNone {
		event, err := store.alertEventByID(ctx, transitionedEventID)
		if err != nil {
			return AlertTransition{}, err
		}
		transition.Event = &event
	}
	return transition, nil
}

func insertOutbox(ctx context.Context, transaction *sql.Tx, eventID int64, kind string, enabled bool, now time.Time) error {
	status := "disabled"
	if enabled {
		status = "pending"
	}
	if _, err := transaction.ExecContext(ctx, `INSERT OR IGNORE INTO notification_outbox(alert_event_id, kind, status, next_attempt_at, created_at) VALUES(?, ?, ?, ?, ?)`, eventID, kind, status, now.UTC().UnixNano(), now.UTC().UnixNano()); err != nil {
		return fmt.Errorf("queue alert notification: %w", err)
	}
	return nil
}

func (store *Store) RecordRouteChange(ctx context.Context, nodeID, targetID string, changedAt, observedAt time.Time, notify bool) (*AlertEvent, error) {
	if nodeID == "" || targetID == "" || changedAt.IsZero() || observedAt.IsZero() {
		return nil, errors.New("route change identity and timestamps are required")
	}
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin route alert transaction: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()
	dedupeKey := fmt.Sprintf("route_change:%s:%s:%d", nodeID, targetID, changedAt.UTC().UnixNano())
	var exists bool
	if err := transaction.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM alert_events WHERE dedupe_key=?)`, dedupeKey).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check route change alert: %w", err)
	}
	if exists {
		return nil, transaction.Commit()
	}
	result, err := transaction.ExecContext(ctx, `INSERT OR IGNORE INTO alert_events(dedupe_key,rule_type,node_id,target_id,state,started_at,recovered_at,trigger_value,recovery_value,threshold,last_observed_at) VALUES(?, 'route_change', ?, ?, 'recovered', ?, ?, 1, 1, 1, ?)`, dedupeKey, nodeID, targetID, changedAt.UTC().UnixNano(), changedAt.UTC().UnixNano(), observedAt.UTC().UnixNano())
	if err != nil {
		return nil, fmt.Errorf("insert route change alert: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("inspect route change alert: %w", err)
	}
	if inserted == 0 {
		return nil, transaction.Commit()
	}
	eventID, err := result.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("read route change alert id: %w", err)
	}
	if err := insertOutbox(ctx, transaction, eventID, "trigger", notify, observedAt); err != nil {
		return nil, err
	}
	if err := transaction.Commit(); err != nil {
		return nil, fmt.Errorf("commit route change alert: %w", err)
	}
	event, err := store.alertEventByID(ctx, eventID)
	if err != nil {
		return nil, err
	}
	return &event, nil
}

func (store *Store) AlertEvents(ctx context.Context, query AlertQuery) ([]AlertEvent, error) {
	if query.Limit < 1 || query.Limit > 500 {
		return nil, errors.New("alert query limit must be between 1 and 500")
	}
	if query.State != "all" && query.State != "active" && query.State != "recovered" && query.State != "notification_failed" {
		return nil, errors.New("invalid alert state filter")
	}
	// Include events overlapping the range, especially still-active events that
	// started before it. Recovery is relevant even when the trigger was older.
	where := `(e.state = 'active' OR e.started_at >= ? OR e.recovered_at >= ?)`
	arguments := []any{query.Start.UTC().UnixNano(), query.Start.UTC().UnixNano()}
	if query.State == "active" || query.State == "recovered" {
		where += ` AND e.state = ?`
		arguments = append(arguments, query.State)
	} else if query.State == "notification_failed" {
		where += ` AND EXISTS (SELECT 1 FROM notification_outbox failed WHERE failed.alert_event_id=e.id AND failed.status='failed')`
	}
	if query.NodeID != "" {
		where += ` AND e.node_id = ?`
		arguments = append(arguments, query.NodeID)
	}
	arguments = append(arguments, query.Limit)
	rows, err := store.database.QueryContext(ctx, `
		SELECT e.id,e.rule_type,e.node_id,n.display_name,n.region_label,e.target_id,e.state,e.started_at,e.recovered_at,
			e.trigger_value,e.recovery_value,e.threshold,e.last_observed_at,
			COALESCE((SELECT status FROM notification_outbox o WHERE o.alert_event_id=e.id AND o.kind='trigger'), ''),
			COALESCE((SELECT status FROM notification_outbox o WHERE o.alert_event_id=e.id AND o.kind='recovery'), '')
		FROM alert_events e JOIN nodes n ON n.id=e.node_id
		WHERE `+where+` ORDER BY e.started_at DESC, e.id DESC LIMIT ?`, arguments...)
	if err != nil {
		return nil, fmt.Errorf("query alert events: %w", err)
	}
	defer rows.Close()
	events := make([]AlertEvent, 0)
	for rows.Next() {
		event, err := scanAlertEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate alert events: %w", err)
	}
	return events, nil
}

type rowScanner interface {
	Scan(...any) error
}

func scanAlertEvent(row rowScanner) (AlertEvent, error) {
	var event AlertEvent
	var startedAt, lastObservedAt int64
	var recoveredAt sql.NullInt64
	var recoveryValue sql.NullFloat64
	if err := row.Scan(&event.ID, &event.RuleType, &event.NodeID, &event.DisplayName, &event.RegionLabel, &event.TargetID, &event.State, &startedAt, &recoveredAt, &event.TriggerValue, &recoveryValue, &event.Threshold, &lastObservedAt, &event.TriggerNotificationStatus, &event.RecoveryNotificationStatus); err != nil {
		return AlertEvent{}, fmt.Errorf("scan alert event: %w", err)
	}
	event.StartedAt = time.Unix(0, startedAt).UTC()
	event.LastObservedAt = time.Unix(0, lastObservedAt).UTC()
	if recoveredAt.Valid {
		value := time.Unix(0, recoveredAt.Int64).UTC()
		event.RecoveredAt = &value
	}
	if recoveryValue.Valid {
		value := recoveryValue.Float64
		event.RecoveryValue = &value
	}
	return event, nil
}

func (store *Store) alertEventByID(ctx context.Context, eventID int64) (AlertEvent, error) {
	row := store.database.QueryRowContext(ctx, `
		SELECT e.id,e.rule_type,e.node_id,n.display_name,n.region_label,e.target_id,e.state,e.started_at,e.recovered_at,
			e.trigger_value,e.recovery_value,e.threshold,e.last_observed_at,
			COALESCE((SELECT status FROM notification_outbox o WHERE o.alert_event_id=e.id AND o.kind='trigger'), ''),
			COALESCE((SELECT status FROM notification_outbox o WHERE o.alert_event_id=e.id AND o.kind='recovery'), '')
		FROM alert_events e JOIN nodes n ON n.id=e.node_id WHERE e.id=?`, eventID)
	event, err := scanAlertEvent(row)
	if err != nil {
		return AlertEvent{}, err
	}
	return event, nil
}

func (store *Store) AlertEventByID(ctx context.Context, eventID int64) (AlertEvent, error) {
	if eventID < 1 {
		return AlertEvent{}, errors.New("alert event id must be positive")
	}
	event, err := store.alertEventByID(ctx, eventID)
	if errors.Is(err, sql.ErrNoRows) {
		return AlertEvent{}, ErrAlertEventNotFound
	}
	return event, err
}
