package config

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"tinyprobe/internal/protocol"
)

const MaxConfigBytes = 64 << 10

var domainLabelPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
var identifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

type Config struct {
	AgentID          string   `json:"agent_id"`
	Targets          []Target `json:"targets"`
	Hub              *Hub     `json:"hub,omitempty"`
	TrafficInterface string   `json:"traffic_interface,omitempty"`
}

type Target struct {
	ID      string `json:"id"`
	Address string `json:"address"`
}

type Hub struct {
	URL        string `json:"url"`
	CAFile     string `json:"ca_file"`
	KeyID      string `json:"key_id"`
	SecretFile string `json:"secret_file"`
}

type Summary struct {
	AgentID       string          `json:"agent_id"`
	TargetCount   int             `json:"target_count"`
	HubConfigured bool            `json:"hub_configured"`
	KeyID         string          `json:"key_id,omitempty"`
	Targets       []TargetSummary `json:"targets"`
}

type TargetSummary struct {
	ID          string `json:"id"`
	AddressKind string `json:"address_kind"`
}

func (cfg Config) RedactedSummary() Summary {
	targets := make([]TargetSummary, 0, len(cfg.Targets))
	for _, target := range cfg.Targets {
		kind := "dns"
		if net.ParseIP(target.Address) != nil {
			kind = "ip"
		}
		targets = append(targets, TargetSummary{ID: target.ID, AddressKind: kind})
	}
	summary := Summary{AgentID: cfg.AgentID, TargetCount: len(targets), HubConfigured: cfg.Hub != nil, Targets: targets}
	if cfg.Hub != nil {
		summary.KeyID = cfg.Hub.KeyID
	}
	return summary
}

func Load(path string) (Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open config: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Config{}, fmt.Errorf("stat config: %w", err)
	}
	if info.Size() > MaxConfigBytes {
		return Config{}, fmt.Errorf("config exceeds %d bytes", MaxConfigBytes)
	}
	return decodeConfig(io.LimitReader(file, MaxConfigBytes))
}

func Parse(payload []byte) (Config, error) {
	if len(payload) > MaxConfigBytes {
		return Config{}, fmt.Errorf("config exceeds %d bytes", MaxConfigBytes)
	}
	return decodeConfig(bytes.NewReader(payload))
}

func decodeConfig(data io.Reader) (Config, error) {
	decoder := json.NewDecoder(data)
	decoder.DisallowUnknownFields()
	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("config must contain a single JSON object")
	}
	if !identifierPattern.MatchString(cfg.AgentID) {
		return Config{}, errors.New("agent_id must be 1-64 letters, numbers, underscores, or hyphens")
	}
	if cfg.TrafficInterface != "" && !protocol.ValidTrafficInterface(cfg.TrafficInterface) {
		return Config{}, errors.New("traffic_interface must be a valid non-loopback interface name")
	}
	if len(cfg.Targets) == 0 {
		return Config{}, errors.New("at least one target is required")
	}
	seenTargetIDs := make(map[string]struct{}, len(cfg.Targets))
	for index, target := range cfg.Targets {
		if !identifierPattern.MatchString(target.ID) {
			return Config{}, fmt.Errorf("targets[%d].id must be 1-64 letters, numbers, underscores, or hyphens", index)
		}
		if _, exists := seenTargetIDs[target.ID]; exists {
			return Config{}, fmt.Errorf("duplicate target id %q", target.ID)
		}
		seenTargetIDs[target.ID] = struct{}{}
		if !validAddress(target.Address) {
			return Config{}, fmt.Errorf("targets[%d].address must be an IP address or DNS name", index)
		}
	}
	if cfg.Hub != nil {
		if err := cfg.Hub.Validate(); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

func (hub Hub) Validate() error {
	parsed, err := url.Parse(hub.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return errors.New("Hub URL must be an HTTPS origin without credentials, path, query, or fragment")
	}
	if !identifierPattern.MatchString(hub.KeyID) {
		return errors.New("Hub key_id must be a valid identifier")
	}
	for name, path := range map[string]string{"ca_file": hub.CAFile, "secret_file": hub.SecretFile} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("Hub %s must be a clean absolute path", name)
		}
	}
	return nil
}

func (cfg Config) ValidateRuntime() error {
	if cfg.Hub == nil {
		return errors.New("Hub configuration is required for Agent run")
	}
	return cfg.Hub.Validate()
}

func (cfg Config) Digest() (string, error) {
	payload, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("encode config digest: %w", err)
	}
	digest := sha256.Sum256(payload)
	return fmt.Sprintf("%x", digest[:]), nil
}

func (hub Hub) ReadSecret() ([]byte, error) {
	info, err := os.Stat(hub.SecretFile)
	if err != nil {
		return nil, secretFileError("stat Agent Secret", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("Agent Secret must not be accessible by group or others")
	}
	payload, err := os.ReadFile(hub.SecretFile)
	if err != nil {
		return nil, secretFileError("read Agent Secret", err)
	}
	secret := bytes.TrimSpace(payload)
	if len(secret) < 32 || len(secret) > 256 {
		return nil, errors.New("Agent Secret must contain 32-256 bytes")
	}
	return append([]byte(nil), secret...), nil
}

func secretFileError(action string, err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%s: file does not exist", action)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("%s: permission denied", action)
	default:
		return fmt.Errorf("%s failed", action)
	}
}

func (hub Hub) ReadRootCAs() (*x509.CertPool, error) {
	payload, err := os.ReadFile(hub.CAFile)
	if err != nil {
		return nil, fmt.Errorf("read Hub CA: %w", err)
	}
	if len(payload) == 0 || len(payload) > 1<<20 {
		return nil, errors.New("Hub CA file must contain 1 byte to 1 MiB")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(payload) {
		return nil, errors.New("Hub CA file contains no valid PEM certificates")
	}
	return roots, nil
}

func validAddress(address string) bool {
	if net.ParseIP(address) != nil {
		return true
	}
	if len(address) == 0 || len(address) > 253 || strings.HasSuffix(address, ".") {
		return false
	}
	labels := strings.Split(address, ".")
	for _, label := range labels {
		if !domainLabelPattern.MatchString(label) {
			return false
		}
	}
	return true
}
