package alerter

import (
	"context"
	"fmt"
	"time"

	hubalert "tinyprobe/internal/hub/alert"
	"tinyprobe/internal/hub/config"
	"tinyprobe/internal/hub/storage"
)

type Engine struct {
	Store              *storage.Store
	Config             config.Alerts
	NotifyEnabled      bool
	OfflineOnly        bool
	NotificationPolicy func() (enabled, offlineOnly bool)
}

type Result struct {
	Triggered int
	Recovered int
	Route     int
}

func (engine *Engine) notify(rule string) bool {
	return engine.NotifyEnabled && (!engine.OfflineOnly || rule == "offline")
}

func (engine Engine) Evaluate(ctx context.Context, now time.Time) (Result, error) {
	if engine.NotificationPolicy != nil {
		engine.NotifyEnabled, engine.OfflineOnly = engine.NotificationPolicy()
	}
	now = now.UTC()
	summaries, err := engine.Store.AllSummaries(ctx, now)
	if err != nil {
		return Result{}, fmt.Errorf("list nodes for alerts: %w", err)
	}
	result := Result{}
	for _, summary := range summaries {
		if summary.Revoked {
			continue
		}
		if err := engine.evaluateCPU(ctx, summary, now, &result); err != nil {
			return Result{}, err
		}
		if err := engine.evaluateOffline(ctx, summary, now, &result); err != nil {
			return Result{}, err
		}
		for _, target := range summary.Targets {
			rule, ok := engine.targetRule(target.TargetID)
			if !ok {
				continue
			}
			if err := engine.evaluateTarget(ctx, summary.NodeID, target.TargetID, "p95", rule.P95MS, rule, now, &result); err != nil {
				return Result{}, err
			}
			if err := engine.evaluateTarget(ctx, summary.NodeID, target.TargetID, "loss", rule.LossPercent, rule, now, &result); err != nil {
				return Result{}, err
			}
			if engine.Config.RouteChange {
				route, err := engine.Store.LatestRoute(ctx, summary.NodeID, target.TargetID)
				if err != nil {
					return Result{}, fmt.Errorf("read route alert evidence for %s/%s: %w", summary.NodeID, target.TargetID, err)
				}
				if route != nil && route.ChangeConfirmed && route.ChangedAt != nil {
					event, err := engine.Store.RecordRouteChange(ctx, summary.NodeID, target.TargetID, *route.ChangedAt, now, engine.notify("route_change"))
					if err != nil {
						return Result{}, fmt.Errorf("record route alert for %s/%s: %w", summary.NodeID, target.TargetID, err)
					}
					if event != nil {
						result.Route++
					}
				}
			}
		}
	}
	return result, nil
}

func (engine Engine) evaluateCPU(ctx context.Context, summary storage.Summary, now time.Time, result *Result) error {
	threshold := engine.Config.CPU.ThresholdPercent
	triggerDuration := time.Duration(engine.Config.CPU.WindowMinutes) * time.Minute
	condition, value, conditionAt, err := engine.systemCondition(ctx, summary.NodeID, now, triggerDuration, time.Duration(engine.Config.RecoveryMinutes)*time.Minute, threshold)
	if err != nil {
		return err
	}
	return engine.apply(ctx, storage.AlertEvaluation{RuleKey: "cpu:" + summary.NodeID, RuleType: "cpu", NodeID: summary.NodeID, Condition: condition, Value: value, Threshold: threshold, ObservedAt: now, ConditionAt: conditionAt, Cooldown: time.Duration(engine.Config.CooldownMinutes) * time.Minute, Notify: engine.notify("cpu")}, result)
}

func (engine Engine) evaluateOffline(ctx context.Context, summary storage.Summary, now time.Time, result *Result) error {
	threshold := time.Duration(engine.Config.OfflineMinutes) * time.Minute
	condition := hubalert.ConditionUnknown
	value := now.Sub(summary.LastSeenAt).Minutes()
	conditionAt := summary.LastSeenAt.Add(threshold)
	if value >= float64(engine.Config.OfflineMinutes) {
		condition = hubalert.ConditionFiring
	} else {
		recovery := time.Duration(engine.Config.RecoveryMinutes) * time.Minute
		window, err := engine.Store.SystemWindow(ctx, summary.NodeID, now.Add(-recovery), now.Add(time.Nanosecond))
		if err != nil {
			return fmt.Errorf("read offline recovery evidence for %s: %w", summary.NodeID, err)
		}
		if completeSystemWindow(window, now.Add(-recovery), now, recovery) {
			condition = hubalert.ConditionHealthy
			conditionAt = window.FirstAt
		}
	}
	return engine.apply(ctx, storage.AlertEvaluation{RuleKey: "offline:" + summary.NodeID, RuleType: "offline", NodeID: summary.NodeID, Condition: condition, Value: value, Threshold: float64(engine.Config.OfflineMinutes), ObservedAt: now, ConditionAt: conditionAt, Cooldown: time.Duration(engine.Config.CooldownMinutes) * time.Minute, Notify: engine.notify("offline")}, result)
}

func (engine Engine) systemCondition(ctx context.Context, nodeID string, now time.Time, triggerDuration, recoveryDuration time.Duration, threshold float64) (hubalert.Condition, float64, time.Time, error) {
	triggerStart := now.Add(-triggerDuration)
	trigger, err := engine.Store.SystemWindow(ctx, nodeID, triggerStart, now.Add(time.Nanosecond))
	if err != nil {
		return hubalert.ConditionUnknown, 0, time.Time{}, fmt.Errorf("read CPU trigger evidence for %s: %w", nodeID, err)
	}
	if completeSystemWindow(trigger, triggerStart, now, triggerDuration) && trigger.AverageCPU > threshold {
		return hubalert.ConditionFiring, trigger.AverageCPU, trigger.FirstAt, nil
	}
	recoveryStart := now.Add(-recoveryDuration)
	recovery, err := engine.Store.SystemWindow(ctx, nodeID, recoveryStart, now.Add(time.Nanosecond))
	if err != nil {
		return hubalert.ConditionUnknown, 0, time.Time{}, fmt.Errorf("read CPU recovery evidence for %s: %w", nodeID, err)
	}
	if completeSystemWindow(recovery, recoveryStart, now, recoveryDuration) && recovery.AverageCPU <= threshold {
		return hubalert.ConditionHealthy, recovery.AverageCPU, recovery.FirstAt, nil
	}
	return hubalert.ConditionUnknown, trigger.AverageCPU, time.Time{}, nil
}

func completeSystemWindow(window storage.SystemWindow, start, end time.Time, duration time.Duration) bool {
	minimumSamples := int(duration / time.Minute)
	return window.Count >= minimumSamples && !window.FirstAt.After(start.Add(time.Minute)) && !window.LastAt.Before(end.Add(-time.Minute))
}

func (engine Engine) evaluateTarget(ctx context.Context, nodeID, targetID, metric string, threshold float64, rule config.TargetAlert, now time.Time, result *Result) error {
	end := now.Truncate(time.Minute)
	triggerDuration := time.Duration(rule.TriggerMinutes) * time.Minute
	condition, value, conditionAt, err := engine.targetCondition(ctx, nodeID, targetID, metric, threshold, end, triggerDuration, time.Duration(rule.RecoveryMinutes)*time.Minute)
	if err != nil {
		return err
	}
	ruleKey := metric + ":" + nodeID + ":" + targetID
	return engine.apply(ctx, storage.AlertEvaluation{RuleKey: ruleKey, RuleType: metric, NodeID: nodeID, TargetID: targetID, Condition: condition, Value: value, Threshold: threshold, ObservedAt: now, ConditionAt: conditionAt, Cooldown: time.Duration(engine.Config.CooldownMinutes) * time.Minute, Notify: engine.notify(metric)}, result)
}

func (engine Engine) targetCondition(ctx context.Context, nodeID, targetID, metric string, threshold float64, end time.Time, triggerDuration, recoveryDuration time.Duration) (hubalert.Condition, float64, time.Time, error) {
	triggerStart := end.Add(-triggerDuration)
	trigger, err := engine.Store.History(ctx, nodeID, targetID, triggerStart, end, time.Minute)
	if err != nil {
		return hubalert.ConditionUnknown, 0, time.Time{}, fmt.Errorf("read %s trigger evidence for %s/%s: %w", metric, nodeID, targetID, err)
	}
	if value, ok := completeTargetWindow(trigger, triggerStart, triggerDuration, metric, threshold, true); ok {
		return hubalert.ConditionFiring, value, triggerStart, nil
	}
	recoveryStart := end.Add(-recoveryDuration)
	recovery, err := engine.Store.History(ctx, nodeID, targetID, recoveryStart, end, time.Minute)
	if err != nil {
		return hubalert.ConditionUnknown, 0, time.Time{}, fmt.Errorf("read %s recovery evidence for %s/%s: %w", metric, nodeID, targetID, err)
	}
	if value, ok := completeTargetWindow(recovery, recoveryStart, recoveryDuration, metric, threshold, false); ok {
		return hubalert.ConditionHealthy, value, recoveryStart, nil
	}
	return hubalert.ConditionUnknown, 0, time.Time{}, nil
}

func completeTargetWindow(points []storage.HistoryPoint, start time.Time, duration time.Duration, metric string, threshold float64, firing bool) (float64, bool) {
	expected := int(duration / time.Minute)
	if len(points) != expected {
		return 0, false
	}
	var latest float64
	for index, point := range points {
		if point.GapBefore || !point.BucketAt.Equal(start.Add(time.Duration(index)*time.Minute)) || point.Planned == 0 {
			return 0, false
		}
		var value *float64
		switch metric {
		case "p95":
			value = point.P95MS
		case "loss":
			item := point.LossPercent
			value = &item
		}
		if value == nil || (firing && *value <= threshold) || (!firing && *value > threshold) {
			return 0, false
		}
		latest = *value
	}
	return latest, true
}

func (engine Engine) targetRule(targetID string) (config.TargetAlert, bool) {
	for _, rule := range engine.Config.Targets {
		if rule.TargetID == targetID {
			return rule, true
		}
	}
	return config.TargetAlert{}, false
}

func (engine Engine) apply(ctx context.Context, evaluation storage.AlertEvaluation, result *Result) error {
	transition, err := engine.Store.ApplyAlertEvaluation(ctx, evaluation)
	if err != nil {
		return fmt.Errorf("apply %s alert for %s: %w", evaluation.RuleType, evaluation.NodeID, err)
	}
	switch transition.Action {
	case hubalert.ActionTrigger:
		result.Triggered++
	case hubalert.ActionRecover:
		result.Recovered++
	}
	return nil
}
