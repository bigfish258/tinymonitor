package notification

import (
	"context"
	"fmt"
	"time"

	"tinyprobe/internal/hub/storage"
)

const maxAttempts = 3

var retryDelays = []time.Duration{time.Minute, 5 * time.Minute}

type notificationStore interface {
	DisablePendingNotification(context.Context, int64) error
	DueNotifications(context.Context, time.Time, int) ([]storage.NotificationJob, error)
	RecordNotificationAttempt(context.Context, storage.NotificationJob, time.Time, bool, string, int, time.Time) error
}

type Sender interface {
	Send(context.Context, storage.NotificationJob) error
}

type Worker struct {
	Store    notificationStore
	Sender   Sender
	Delivery func() (*TelegramSender, bool, time.Time)
}

type WorkerResult struct {
	Processed int
	Sent      int
	Failed    int
}

func (worker Worker) Process(ctx context.Context, now time.Time) (WorkerResult, error) {
	if worker.Delivery != nil {
		if sender, _, _ := worker.Delivery(); sender == nil {
			return WorkerResult{}, nil
		}
	}
	jobs, err := worker.Store.DueNotifications(ctx, now, 20)
	if err != nil {
		return WorkerResult{}, err
	}
	result := WorkerResult{}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return result, nil
		}
		sender := worker.Sender
		if worker.Delivery != nil {
			current, offlineOnly, since := worker.Delivery()
			if current == nil {
				return result, nil
			}
			if job.CreatedAt.Before(since) || (offlineOnly && job.Event.RuleType != "offline") {
				if err := worker.Store.DisablePendingNotification(ctx, job.ID); err != nil {
					return result, err
				}
				continue
			}
			sender = current
		}
		result.Processed++
		deliveryErr := sender.Send(ctx, job)
		sent := deliveryErr == nil
		errorCode := ErrorCode(deliveryErr)
		next := now
		if !sent && job.AttemptCount < len(retryDelays) {
			next = now.Add(retryDelays[job.AttemptCount])
		}
		if err := worker.Store.RecordNotificationAttempt(ctx, job, now, sent, errorCode, maxAttempts, next); err != nil {
			return result, fmt.Errorf("record notification attempt: %w", err)
		}
		if sent {
			result.Sent++
		} else {
			result.Failed++
		}
	}
	return result, nil
}
