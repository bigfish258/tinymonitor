package notification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tinyprobe/internal/hub/storage"
)

const telegramResponseLimit = 32 << 10

type DeliveryError struct {
	Code string
}

func (err DeliveryError) Error() string { return "Telegram delivery failed: " + err.Code }

type TelegramSender struct {
	token        string
	chatID       string
	dashboardURL string
	baseURL      string
	client       *http.Client
}

func NewTelegramSender(token, chatID, dashboardURL string, client *http.Client) *TelegramSender {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &TelegramSender{token: token, chatID: chatID, dashboardURL: strings.TrimRight(dashboardURL, "/"), baseURL: "https://api.telegram.org", client: client}
}

func (sender *TelegramSender) Send(ctx context.Context, job storage.NotificationJob) error {
	form := url.Values{"chat_id": {sender.chatID}, "text": {formatMessage(job, sender.dashboardURL)}, "disable_web_page_preview": {"true"}}
	endpoint := strings.TrimRight(sender.baseURL, "/") + "/bot" + sender.token + "/sendMessage"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return DeliveryError{Code: "request_build"}
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := sender.client.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return DeliveryError{Code: "timeout"}
		}
		return DeliveryError{Code: "network"}
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, telegramResponseLimit+1))
	if err != nil {
		return DeliveryError{Code: "response_read"}
	}
	if len(payload) > telegramResponseLimit {
		return DeliveryError{Code: "response_too_large"}
	}
	if response.StatusCode == http.StatusTooManyRequests {
		return DeliveryError{Code: "http_429"}
	}
	if response.StatusCode >= 500 {
		return DeliveryError{Code: "http_5xx"}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return DeliveryError{Code: "rejected"}
	}
	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(payload, &result); err != nil || !result.OK {
		return DeliveryError{Code: "invalid_response"}
	}
	return nil
}

func ErrorCode(err error) string {
	var delivery DeliveryError
	if errors.As(err, &delivery) {
		return delivery.Code
	}
	return "unknown"
}

func formatMessage(job storage.NotificationJob, dashboardURL string) string {
	event := job.Event
	icon, heading := "🚨", "tinymonitor 告警"
	value := event.TriggerValue
	observedAt := event.StartedAt
	if job.Kind == "recovery" {
		icon, heading = "✅", "tinymonitor 已恢复"
		if event.RecoveryValue != nil {
			value = *event.RecoveryValue
		}
		if event.RecoveredAt != nil {
			observedAt = *event.RecoveredAt
		}
	}
	lines := []string{
		icon + " " + heading,
		"节点：" + event.DisplayName + " (" + event.NodeID + ")",
		"规则：" + ruleLabel(event.RuleType),
	}
	if event.TargetID != "" {
		lines = append(lines, "目标："+event.TargetID)
	}
	if event.RuleType != "route_change" {
		lines = append(lines, fmt.Sprintf("当前值：%.1f%s", value, ruleUnit(event.RuleType)), fmt.Sprintf("阈值：%.1f%s", event.Threshold, ruleUnit(event.RuleType)))
	}
	lines = append(lines, "时间："+observedAt.UTC().Format(time.RFC3339))
	if job.Kind == "recovery" && event.RecoveredAt != nil {
		lines = append(lines, "持续："+formatDuration(event.RecoveredAt.Sub(event.StartedAt)))
	}
	if dashboardURL != "" {
		lines = append(lines, "打开 tinymonitor："+dashboardURL+"/#/nodes/"+url.PathEscape(event.NodeID)+"?range="+eventRange(event)+"&alert="+fmt.Sprint(event.ID))
	}
	return strings.Join(lines, "\n")
}

func ruleLabel(rule string) string {
	switch rule {
	case "cpu":
		return "CPU 滚动平均"
	case "p95":
		return "P95 延迟"
	case "loss":
		return "丢包"
	case "offline":
		return "节点离线"
	case "route_change":
		return "确认的路径变化"
	default:
		return rule
	}
}

func ruleUnit(rule string) string {
	switch rule {
	case "cpu", "loss":
		return "%"
	case "p95":
		return " ms"
	case "offline":
		return " 分钟"
	default:
		return ""
	}
}

func eventRange(event storage.AlertEvent) string {
	duration := event.LastObservedAt.Sub(event.StartedAt)
	switch {
	case duration <= time.Hour:
		return "1h"
	case duration <= 6*time.Hour:
		return "6h"
	case duration <= 24*time.Hour:
		return "24h"
	case duration <= 7*24*time.Hour:
		return "7d"
	default:
		return "30d"
	}
}

func formatDuration(duration time.Duration) string {
	if duration < time.Minute {
		return "不足 1 分钟"
	}
	if duration < time.Hour {
		return fmt.Sprintf("%d 分钟", int(duration.Minutes()))
	}
	return fmt.Sprintf("%.1f 小时", duration.Hours())
}
