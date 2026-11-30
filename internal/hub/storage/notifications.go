package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type NotificationJob struct {
	ID           int64
	Kind         string
	CreatedAt    time.Time
	AttemptCount int
	Event        AlertEvent
}

func (store *Store) DueNotifications(ctx context.Context, now time.Time, limit int) ([]NotificationJob, error) {
	if limit < 1 || limit > 100 {
		return nil, errors.New("notification limit must be between 1 and 100")
	}
	rows, err := store.database.QueryContext(ctx, `
		SELECT o.id,o.kind,o.attempt_count,o.created_at,
			e.id,e.rule_type,e.node_id,n.display_name,n.region_label,e.target_id,e.state,e.started_at,e.recovered_at,
			e.trigger_value,e.recovery_value,e.threshold,e.last_observed_at,
			COALESCE((SELECT status FROM notification_outbox t WHERE t.alert_event_id=e.id AND t.kind='trigger'), ''),
			COALESCE((SELECT status FROM notification_outbox r WHERE r.alert_event_id=e.id AND r.kind='recovery'), '')
		FROM notification_outbox o
		JOIN alert_events e ON e.id=o.alert_event_id
		JOIN nodes n ON n.id=e.node_id
		WHERE o.status='pending' AND o.next_attempt_at<=?
		ORDER BY o.next_attempt_at,o.id LIMIT ?`, now.UTC().UnixNano(), limit)
	if err != nil {
		return nil, fmt.Errorf("query due notifications: %w", err)
	}
	defer rows.Close()
	jobs := make([]NotificationJob, 0)
	for rows.Next() {
		var job NotificationJob
		var createdAt, startedAt, lastObservedAt int64
		var recoveredAt sql.NullInt64
		var recoveryValue sql.NullFloat64
		if err := rows.Scan(&job.ID, &job.Kind, &job.AttemptCount, &createdAt, &job.Event.ID, &job.Event.RuleType, &job.Event.NodeID, &job.Event.DisplayName, &job.Event.RegionLabel, &job.Event.TargetID, &job.Event.State, &startedAt, &recoveredAt, &job.Event.TriggerValue, &recoveryValue, &job.Event.Threshold, &lastObservedAt, &job.Event.TriggerNotificationStatus, &job.Event.RecoveryNotificationStatus); err != nil {
			return nil, fmt.Errorf("scan due notification: %w", err)
		}
		job.CreatedAt = time.Unix(0, createdAt).UTC()
		job.Event.StartedAt = time.Unix(0, startedAt).UTC()
		job.Event.LastObservedAt = time.Unix(0, lastObservedAt).UTC()
		if recoveredAt.Valid {
			value := time.Unix(0, recoveredAt.Int64).UTC()
			job.Event.RecoveredAt = &value
		}
		if recoveryValue.Valid {
			value := recoveryValue.Float64
			job.Event.RecoveryValue = &value
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due notifications: %w", err)
	}
	return jobs, nil
}

func (store *Store) DisablePendingNotification(ctx context.Context, id int64) error {
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	_, err := store.database.ExecContext(ctx, "UPDATE notification_outbox SET status='disabled' WHERE id=? AND status='pending'", id)
	return err
}

func (store *Store) RecordNotificationAttempt(ctx context.Context, job NotificationJob, attemptedAt time.Time, sent bool, errorCode string, maxAttempts int, nextAttemptAt time.Time) error {
	if job.ID <= 0 || job.Event.ID <= 0 || (job.Kind != "trigger" && job.Kind != "recovery") {
		return errors.New("invalid notification job")
	}
	if maxAttempts < 1 || maxAttempts > 10 {
		return errors.New("max notification attempts must be between 1 and 10")
	}
	if len(errorCode) > 64 {
		return errors.New("notification error code is too long")
	}
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin notification attempt: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()
	result := "failed"
	status := "pending"
	deliveredAt := any(nil)
	if sent {
		result, status, errorCode = "sent", "sent", ""
		deliveredAt = attemptedAt.UTC().UnixNano()
	} else if job.AttemptCount+1 >= maxAttempts {
		status = "failed"
	}
	updated, err := transaction.ExecContext(ctx, `UPDATE notification_outbox SET status=?,attempt_count=attempt_count+1,next_attempt_at=?,delivered_at=?,last_error_code=? WHERE id=? AND status='pending'`, status, nextAttemptAt.UTC().UnixNano(), deliveredAt, errorCode, job.ID)
	if err != nil {
		return fmt.Errorf("update notification outbox: %w", err)
	}
	count, err := updated.RowsAffected()
	if err != nil || count != 1 {
		return fmt.Errorf("notification job was not pending")
	}
	if _, err := transaction.ExecContext(ctx, `INSERT INTO notification_attempts(alert_event_id,kind,attempted_at,result,error_code) VALUES(?,?,?,?,?)`, job.Event.ID, job.Kind, attemptedAt.UTC().UnixNano(), result, errorCode); err != nil {
		return fmt.Errorf("insert notification attempt: %w", err)
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("commit notification attempt: %w", err)
	}
	return nil
}
