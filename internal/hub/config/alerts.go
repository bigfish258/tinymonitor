package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"tinyprobe/internal/protocol"
)

var telegramChatIDPattern = regexp.MustCompile(`^-?[0-9]{1,20}$`)

type TelegramSecrets struct {
	BotToken string
	ChatID   string
}

func (config Config) validateAlerts() error {
	if config.Alerts == nil {
		return nil
	}
	alerts := config.Alerts
	if alerts.CPU.ThresholdPercent <= 0 || alerts.CPU.ThresholdPercent > 100 {
		return errors.New("alerts.cpu.threshold_percent must be greater than 0 and at most 100")
	}
	if alerts.CPU.WindowMinutes < 1 || alerts.CPU.WindowMinutes > 60 {
		return errors.New("alerts.cpu.window_minutes must be between 1 and 60")
	}
	if alerts.OfflineMinutes < 1 || alerts.OfflineMinutes > 60 {
		return errors.New("alerts.offline_minutes must be between 1 and 60")
	}
	if alerts.RecoveryMinutes < 1 || alerts.RecoveryMinutes > 60 {
		return errors.New("alerts.recovery_minutes must be between 1 and 60")
	}
	if alerts.CooldownMinutes < 0 || alerts.CooldownMinutes > 24*60 {
		return errors.New("alerts.cooldown_minutes must be between 0 and 1440")
	}
	seenTargets := make(map[string]struct{}, len(alerts.Targets))
	for index, target := range alerts.Targets {
		if !protocol.ValidIdentifier(target.TargetID) {
			return fmt.Errorf("alerts.targets[%d].target_id is invalid", index)
		}
		if _, exists := seenTargets[target.TargetID]; exists {
			return fmt.Errorf("duplicate alert target %q", target.TargetID)
		}
		seenTargets[target.TargetID] = struct{}{}
		if target.P95MS <= 0 || target.P95MS > 60_000 {
			return fmt.Errorf("alerts.targets[%d].p95_ms must be greater than 0 and at most 60000", index)
		}
		if target.LossPercent <= 0 || target.LossPercent > 100 {
			return fmt.Errorf("alerts.targets[%d].loss_percent must be greater than 0 and at most 100", index)
		}
		if target.TriggerMinutes < 1 || target.TriggerMinutes > 60 || target.RecoveryMinutes < 1 || target.RecoveryMinutes > 60 {
			return fmt.Errorf("alerts.targets[%d] trigger_minutes and recovery_minutes must be between 1 and 60", index)
		}
	}
	return nil
}

func (config Config) validateTelegram() error {
	if config.Telegram == nil || !config.Telegram.Enabled {
		return nil
	}
	if config.Alerts == nil {
		return errors.New("telegram cannot be enabled without alerts")
	}
	telegram := config.Telegram
	for name, path := range map[string]string{"bot_token_file": telegram.BotTokenFile, "chat_id_file": telegram.ChatIDFile} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("telegram.%s must be a clean absolute path", name)
		}
	}
	parsed, err := url.Parse(telegram.DashboardBaseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("telegram.dashboard_base_url must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	return nil
}

func (config Config) ReadTelegramSecrets() (TelegramSecrets, error) {
	if config.Telegram == nil || !config.Telegram.Enabled {
		return TelegramSecrets{}, nil
	}
	token, err := readRestrictedSecret(config.Telegram.BotTokenFile, "Telegram Bot Token")
	if err != nil {
		return TelegramSecrets{}, err
	}
	chatID, err := readRestrictedSecret(config.Telegram.ChatIDFile, "Telegram Chat ID")
	if err != nil {
		return TelegramSecrets{}, err
	}
	if len(token) < 20 || len(token) > 256 || !strings.Contains(token, ":") {
		return TelegramSecrets{}, errors.New("Telegram Bot Token has invalid format")
	}
	if !telegramChatIDPattern.MatchString(chatID) {
		return TelegramSecrets{}, errors.New("Telegram Chat ID has invalid format")
	}
	return TelegramSecrets{BotToken: token, ChatID: chatID}, nil
}

func readRestrictedSecret(path, label string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", protectedSecretError("stat", label, err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must not be accessible by group or others", label)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return "", protectedSecretError("read", label, err)
	}
	value := string(bytes.TrimSpace(payload))
	if value == "" {
		return "", fmt.Errorf("%s must not be empty", label)
	}
	return value, nil
}

func protectedSecretError(action, label string, err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%s %s: file does not exist", action, label)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("%s %s: permission denied", action, label)
	default:
		return fmt.Errorf("%s %s failed", action, label)
	}
}
