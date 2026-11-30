package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"tinyprobe/internal/hub/capacity"
	"tinyprobe/internal/protocol"
)

const maxConfigBytes = 64 << 10

type Config struct {
	MaxNodes        int         `json:"max_nodes,omitempty"`
	IPLookupEnabled bool        `json:"ip_lookup_enabled,omitempty"`
	Enrollment      *Enrollment `json:"enrollment,omitempty"`
	Speedtest       *Speedtest  `json:"speedtest,omitempty"`
	WebLogin        *WebLogin   `json:"web_login,omitempty"`
	IngestListen    string      `json:"ingest_listen"`
	DashboardListen string      `json:"dashboard_listen"`
	DatabasePath    string      `json:"database_path"`
	TLSCertFile     string      `json:"tls_cert_file"`
	TLSKeyFile      string      `json:"tls_key_file"`
	DomainTLS       *DomainTLS  `json:"domain_tls,omitempty"`
	Agents          []Agent     `json:"agents"`
	Alerts          *Alerts     `json:"alerts,omitempty"`
	Telegram        *Telegram   `json:"telegram,omitempty"`
}

type DomainTLS struct {
	ServerName string `json:"server_name"`
	CertFile   string `json:"cert_file"`
	KeyFile    string `json:"key_file"`
}

type Alerts struct {
	CPU             CPUAlert      `json:"cpu"`
	Targets         []TargetAlert `json:"targets"`
	OfflineMinutes  int           `json:"offline_minutes"`
	RecoveryMinutes int           `json:"recovery_minutes"`
	CooldownMinutes int           `json:"cooldown_minutes"`
	RouteChange     bool          `json:"route_change"`
}

type CPUAlert struct {
	ThresholdPercent float64 `json:"threshold_percent"`
	WindowMinutes    int     `json:"window_minutes"`
}

type TargetAlert struct {
	TargetID        string  `json:"target_id"`
	P95MS           float64 `json:"p95_ms"`
	LossPercent     float64 `json:"loss_percent"`
	TriggerMinutes  int     `json:"trigger_minutes"`
	RecoveryMinutes int     `json:"recovery_minutes"`
}

type Telegram struct {
	OfflineOnly      bool   `json:"offline_only,omitempty"`
	Enabled          bool   `json:"enabled"`
	BotTokenFile     string `json:"bot_token_file,omitempty"`
	ChatIDFile       string `json:"chat_id_file,omitempty"`
	DashboardBaseURL string `json:"dashboard_base_url,omitempty"`
}

type Agent struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	RegionLabel string `json:"region_label,omitempty"`
	KeyID       string `json:"key_id"`
	SecretFile  string `json:"secret_file"`
	Revoked     bool   `json:"revoked,omitempty"`
}

type Summary struct {
	MaxNodes        int            `json:"max_nodes"`
	IngestListen    string         `json:"ingest_listen"`
	DashboardListen string         `json:"dashboard_listen"`
	AgentCount      int            `json:"agent_count"`
	Agents          []AgentSummary `json:"agents"`
	AlertsEnabled   bool           `json:"alerts_enabled"`
	TelegramEnabled bool           `json:"telegram_enabled"`
}

type AgentSummary struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	RegionLabel string `json:"region_label"`
	KeyID       string `json:"key_id"`
	Revoked     bool   `json:"revoked"`
}

func Load(path string) (Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open Hub config: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Config{}, fmt.Errorf("stat Hub config: %w", err)
	}
	if info.Size() > maxConfigBytes {
		return Config{}, fmt.Errorf("Hub config exceeds %d bytes", maxConfigBytes)
	}
	decoder := json.NewDecoder(io.LimitReader(file, maxConfigBytes))
	decoder.DisallowUnknownFields()
	var config Config
	if err := decoder.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("decode Hub config: %w", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("Hub config must contain a single JSON object")
	}
	if err := config.Validate(); err != nil {
		return Config{}, err
	}
	return config, nil
}

func (config Config) Validate() error {
	limit, err := capacity.Resolve(config.MaxNodes)
	if err != nil {
		return err
	}
	if d := config.DomainTLS; d != nil {
		if net.ParseIP(d.ServerName) != nil || len(d.ServerName) > 253 || !strings.Contains(d.ServerName, ".") {
			return errors.New("domain TLS requires a DNS name")
		}
		for _, label := range strings.Split(d.ServerName, ".") {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return errors.New("invalid domain TLS name")
			}
			for _, c := range label {
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
					return errors.New("invalid domain TLS name")
				}
			}
		}
		for _, path := range []string{d.CertFile, d.KeyFile} {
			if !filepath.IsAbs(path) || filepath.Clean(path) != path {
				return errors.New("domain TLS paths must be absolute")
			}
		}
	}
	if config.Enrollment != nil {
		if err := config.Enrollment.Validate(); err != nil {
			return err
		}
	}
	if config.WebLogin != nil {
		if config.Enrollment == nil {
			return errors.New("web_login requires an enrollment HTTPS origin")
		}
		if path := config.WebLogin.PasswordFile; !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return errors.New("web_login password_file must be a clean absolute path")
		}
	}
	if config.Speedtest != nil {
		if config.Enrollment == nil {
			return errors.New("speedtest requires the existing protected management entry")
		}
		if err := config.Speedtest.Validate(); err != nil {
			return err
		}
	}
	if err := validateListener(config.IngestListen, false); err != nil {
		return fmt.Errorf("ingest_listen: %w", err)
	}
	if err := validateListener(config.DashboardListen, true); err != nil {
		return fmt.Errorf("dashboard_listen: %w", err)
	}
	for name, path := range map[string]string{
		"database_path": config.DatabasePath,
		"tls_cert_file": config.TLSCertFile,
		"tls_key_file":  config.TLSKeyFile,
	} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("%s must be a clean absolute path", name)
		}
	}
	if len(config.Agents) > capacity.MaxRecords || len(config.Agents) == 0 && config.Enrollment == nil {
		return errors.New("agents must contain 1-128 records, or enable enrollment for an empty Hub")
	}
	active := 0
	for _, agent := range config.Agents {
		if !agent.Revoked {
			active++
		}
	}
	if active > limit {
		return fmt.Errorf("active static nodes (%d) exceed max_nodes (%d)", active, limit)
	}
	seenAgents := make(map[string]struct{}, len(config.Agents))
	seenKeys := make(map[string]struct{}, len(config.Agents))
	for index, agent := range config.Agents {
		if !protocol.ValidIdentifier(agent.ID) || !protocol.ValidIdentifier(agent.KeyID) {
			return fmt.Errorf("agents[%d] has invalid id or key_id", index)
		}
		if err := validateDisplayText(agent.DisplayName, 64); err != nil {
			return fmt.Errorf("agents[%d].display_name: %w", index, err)
		}
		if err := validateDisplayText(agent.RegionLabel, 32); err != nil {
			return fmt.Errorf("agents[%d].region_label: %w", index, err)
		}
		if !filepath.IsAbs(agent.SecretFile) || filepath.Clean(agent.SecretFile) != agent.SecretFile {
			return fmt.Errorf("agents[%d].secret_file must be a clean absolute path", index)
		}
		if _, exists := seenAgents[agent.ID]; exists {
			return fmt.Errorf("duplicate Agent ID %q", agent.ID)
		}
		if _, exists := seenKeys[agent.KeyID]; exists {
			return fmt.Errorf("duplicate Key ID %q", agent.KeyID)
		}
		seenAgents[agent.ID] = struct{}{}
		seenKeys[agent.KeyID] = struct{}{}
	}
	if err := config.validateAlerts(); err != nil {
		return err
	}
	if err := config.validateTelegram(); err != nil {
		return err
	}
	return nil
}

func (config Config) RedactedSummary() Summary {
	agents := make([]AgentSummary, 0, len(config.Agents))
	for _, agent := range config.Agents {
		displayName := agent.DisplayName
		if displayName == "" {
			displayName = agent.ID
		}
		agents = append(agents, AgentSummary{
			ID: agent.ID, DisplayName: displayName, RegionLabel: agent.RegionLabel,
			KeyID: agent.KeyID, Revoked: agent.Revoked,
		})
	}
	return Summary{MaxNodes: config.NodeLimit(), IngestListen: config.IngestListen, DashboardListen: config.DashboardListen, AgentCount: len(agents), Agents: agents, AlertsEnabled: config.Alerts != nil, TelegramEnabled: config.Telegram != nil && config.Telegram.Enabled}
}

// NodeLimit is the effective capacity of a validated configuration.
func (config Config) NodeLimit() int {
	limit, _ := capacity.Resolve(config.MaxNodes)
	return limit
}

func validateDisplayText(value string, maximum int) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) != value {
		return errors.New("must not have leading or trailing whitespace")
	}
	if len([]rune(value)) > maximum {
		return fmt.Errorf("must contain at most %d characters", maximum)
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return errors.New("must not contain control characters")
		}
	}
	return nil
}

func (config Config) ReadSecrets() (map[string][]byte, error) {
	secrets := make(map[string][]byte, len(config.Agents))
	for _, agent := range config.Agents {
		if agent.Revoked {
			continue
		}
		info, err := os.Stat(agent.SecretFile)
		if err != nil {
			return nil, secretFileError("stat Secret", agent.ID, err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("Secret for Agent %q must not be accessible by group or others", agent.ID)
		}
		payload, err := os.ReadFile(agent.SecretFile)
		if err != nil {
			return nil, secretFileError("read Secret", agent.ID, err)
		}
		secret := bytes.TrimSpace(payload)
		if len(secret) < 32 || len(secret) > 256 {
			return nil, fmt.Errorf("Secret for Agent %q must contain 32-256 bytes", agent.ID)
		}
		secrets[agent.ID] = append([]byte(nil), secret...)
	}
	return secrets, nil
}

func secretFileError(action, agentID string, err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%s for Agent %q: file does not exist", action, agentID)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("%s for Agent %q: permission denied", action, agentID)
	default:
		return fmt.Errorf("%s for Agent %q failed", action, agentID)
	}
}

func validateListener(value string, loopbackOnly bool) error {
	host, portValue, err := net.SplitHostPort(value)
	if err != nil {
		return errors.New("must use IP:port form")
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return errors.New("host must be a literal IP address")
	}
	if loopbackOnly && !ip.IsLoopback() {
		return errors.New("must bind a loopback IP address")
	}
	port, err := strconv.Atoi(portValue)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	return nil
}
