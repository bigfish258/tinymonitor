package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmptyHubRequiresEnrollment(t *testing.T) {
	base := Config{IngestListen: "0.0.0.0:9443", DashboardListen: "127.0.0.1:4312", DatabasePath: "/var/lib/tinyprobe/tinyprobe.db", TLSCertFile: "/etc/tinyprobe/domain-tls/current/fullchain.pem", TLSKeyFile: "/etc/tinyprobe/domain-tls/current/privkey.pem", Agents: []Agent{}}
	if err := base.Validate(); err == nil {
		t.Fatal("empty Hub without enrollment must fail")
	}
	base.Enrollment = &Enrollment{PublicURL: "https://probe.example.com:8443", HubURL: "https://probe.example.com:9443", CAFile: "/etc/tinyprobe/domain-roots.pem", ManagementTokenFile: "/etc/tinyprobe/enrollment-management.key", ReleaseDir: "/opt/tinyprobe-releases/v2"}
	if err := base.Validate(); err != nil {
		t.Fatalf("empty self-service Hub: %v", err)
	}
	if secrets, err := base.ReadSecrets(); err != nil || len(secrets) != 0 {
		t.Fatalf("empty static secrets: %v", err)
	}
	for i := 0; i < 33; i++ {
		base.Agents = append(base.Agents, Agent{ID: fmt.Sprintf("node-%d", i), KeyID: fmt.Sprintf("key-%d", i), SecretFile: "/etc/tinyprobe/key"})
	}
	if err := base.Validate(); err == nil {
		t.Fatal("enrollment must not bypass capacity")
	}
}

func TestMaxNodesConfiguration(t *testing.T) {
	for _, tc := range []struct {
		field string
		limit int
		valid bool
	}{
		{"", 32, true}, {`,"max_nodes":0`, 32, true}, {`,"max_nodes":null`, 32, true}, {`,"max_nodes":1`, 1, true},
		{`,"max_nodes":64`, 64, true}, {`,"max_nodes":128`, 128, true},
		{`,"max_nodes":-1`, 0, false}, {`,"max_nodes":129`, 0, false},
		{`,"max_nodes":1.5`, 0, false}, {`,"max_nodes":"32"`, 0, false},
	} {
		t.Run(tc.field, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.json")
			body := `{"ingest_listen":"0.0.0.0:9443","dashboard_listen":"127.0.0.1:4312","database_path":"/var/lib/tinyprobe/db","tls_cert_file":"/etc/tinyprobe/cert","tls_key_file":"/etc/tinyprobe/key","agents":[{"id":"n","key_id":"k","secret_file":"/etc/tinyprobe/secret"}]` + tc.field + `}`
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if !tc.valid {
				if err == nil {
					t.Fatal("invalid max_nodes accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.NodeLimit() != tc.limit || cfg.RedactedSummary().MaxNodes != tc.limit {
				t.Fatalf("unexpected limit: %+v", cfg.RedactedSummary())
			}
			cfg.Agents = nil
			for i := 0; i < tc.limit; i++ {
				cfg.Agents = append(cfg.Agents, Agent{ID: fmt.Sprintf("n%d", i), KeyID: fmt.Sprintf("k%d", i), SecretFile: "/etc/tinyprobe/key"})
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("at capacity: %v", err)
			}
			if tc.limit < 128 {
				cfg.Agents = append(cfg.Agents, Agent{ID: "extra", KeyID: "extra", SecretFile: "/etc/tinyprobe/key"})
				if err := cfg.Validate(); err == nil {
					t.Fatal("over capacity accepted")
				}
				cfg.Agents[len(cfg.Agents)-1].Revoked = true
				if err := cfg.Validate(); err != nil {
					t.Fatalf("revoked static must not consume capacity: %v", err)
				}
			}
		})
	}
}

func TestLoadRejectsPublicDashboardListener(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "hub.json")
	payload := `{
  "ingest_listen": "0.0.0.0:9443",
  "dashboard_listen": "0.0.0.0:4312",
  "database_path": "/var/lib/tinyprobe/tinyprobe.db",
  "tls_cert_file": "/etc/tinyprobe/tls/hub.crt",
  "tls_key_file": "/etc/tinyprobe/tls/hub.key",
  "agents": [{
    "id": "tokyo-01",
    "key_id": "key-01",
    "secret_file": "/etc/tinyprobe/secrets/tokyo-01.key"
  }]
}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "dashboard_listen") {
		t.Fatalf("Load error = %v, want fail-closed public Dashboard rejection", err)
	}
}

func TestRevokedAgentDoesNotRequireCompromisedSecretFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "hub.json")
	payload := `{
  "ingest_listen": "0.0.0.0:9443",
  "dashboard_listen": "127.0.0.1:4312",
  "database_path": "/var/lib/tinyprobe/tinyprobe.db",
  "tls_cert_file": "/etc/tinyprobe/tls/hub.crt",
  "tls_key_file": "/etc/tinyprobe/tls/hub.key",
  "agents": [{
    "id": "tokyo-01",
    "key_id": "key-01",
    "secret_file": "/etc/tinyprobe/secrets/removed.key",
    "revoked": true
  }]
}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	config, err := Load(path)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	secrets, err := config.ReadSecrets()
	if err != nil {
		t.Fatalf("ReadSecrets returned error for revoked Agent: %v", err)
	}
	if !config.Agents[0].Revoked || len(secrets) != 0 {
		t.Fatalf("revoked Agent = %#v, secrets = %#v", config.Agents[0], secrets)
	}
}

func TestReadSecretsDoesNotExposeSecretPath(t *testing.T) {
	t.Parallel()

	secretPath := filepath.Join(t.TempDir(), "private-hub-secret.key")
	config := Config{Agents: []Agent{{ID: "tokyo-01", KeyID: "key-01", SecretFile: secretPath}}}
	_, err := config.ReadSecrets()
	if err == nil || !strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), secretPath) || strings.Contains(err.Error(), "private-hub-secret.key") {
		t.Fatalf("ReadSecrets error = %q, want useful reason without Secret path", err)
	}
}

func TestDisplayMetadataIsValidatedAndRedactedSummaryUsesIDFallback(t *testing.T) {
	t.Parallel()
	base := Config{
		IngestListen: "0.0.0.0:9443", DashboardListen: "127.0.0.1:4312",
		DatabasePath: "/var/lib/tinyprobe/tinyprobe.db", TLSCertFile: "/etc/tinyprobe/tls/hub.crt", TLSKeyFile: "/etc/tinyprobe/tls/hub.key",
		Agents: []Agent{{ID: "tokyo-01", KeyID: "key-01", SecretFile: "/etc/tinyprobe/secrets/tokyo-01.key"}},
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid display metadata: %v", err)
	}
	if summary := base.RedactedSummary(); summary.Agents[0].DisplayName != "tokyo-01" {
		t.Fatalf("display fallback = %#v", summary.Agents[0])
	}
	invalid := base
	invalid.Agents = append([]Agent(nil), base.Agents...)
	invalid.Agents[0].DisplayName = " 东京主节点"
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "display_name") {
		t.Fatalf("leading whitespace error = %v", err)
	}
	invalid.Agents[0].DisplayName = "东京\n主节点"
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "control") {
		t.Fatalf("control character error = %v", err)
	}
}

func TestAlertAndTelegramConfigurationFailClosed(t *testing.T) {
	t.Parallel()
	base := Config{
		IngestListen: "0.0.0.0:9443", DashboardListen: "127.0.0.1:4312",
		DatabasePath: "/var/lib/tinyprobe/tinyprobe.db", TLSCertFile: "/etc/tinyprobe/tls/hub.crt", TLSKeyFile: "/etc/tinyprobe/tls/hub.key",
		Agents:   []Agent{{ID: "tokyo-01", KeyID: "key-01", SecretFile: "/etc/tinyprobe/secrets/tokyo-01.key"}},
		Alerts:   &Alerts{CPU: CPUAlert{ThresholdPercent: 10, WindowMinutes: 10}, Targets: []TargetAlert{{TargetID: "return-path", P95MS: 250, LossPercent: 5, TriggerMinutes: 3, RecoveryMinutes: 3}}, OfflineMinutes: 3, RecoveryMinutes: 3, CooldownMinutes: 60, RouteChange: true},
		Telegram: &Telegram{Enabled: true, BotTokenFile: "/etc/tinyprobe/secrets/telegram-token", ChatIDFile: "/etc/tinyprobe/secrets/telegram-chat-id", DashboardBaseURL: "http://127.0.0.1:4312"},
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid alert config: %v", err)
	}
	invalid := base
	alerts := *base.Alerts
	invalid.Alerts = &alerts
	invalid.Alerts.Targets = append([]TargetAlert(nil), alerts.Targets...)
	invalid.Alerts.Targets[0].LossPercent = 0
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "loss_percent") {
		t.Fatalf("invalid loss threshold error = %v", err)
	}
	invalid = base
	telegram := *base.Telegram
	invalid.Telegram = &telegram
	invalid.Telegram.DashboardBaseURL = "https://user:password@example.com/dashboard"
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "dashboard_base_url") {
		t.Fatalf("credential-bearing Dashboard URL error = %v", err)
	}
	invalid = base
	invalid.Alerts = nil
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "without alerts") {
		t.Fatalf("Telegram without alerts error = %v", err)
	}
}

func TestReadTelegramSecretsDoesNotExposePathsOrValues(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	tokenPath := filepath.Join(directory, "telegram-token")
	chatPath := filepath.Join(directory, "telegram-chat-id")
	if err := os.WriteFile(tokenPath, []byte("123456789:abcdefghijklmnopqrstuvwxyz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chatPath, []byte("-1001234567890\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := Config{Telegram: &Telegram{Enabled: true, BotTokenFile: tokenPath, ChatIDFile: chatPath}}
	secrets, err := config.ReadTelegramSecrets()
	if err != nil || secrets.ChatID != "-1001234567890" || !strings.HasPrefix(secrets.BotToken, "123456789:") {
		t.Fatalf("ReadTelegramSecrets = %#v, error %v", secrets, err)
	}
	if err := os.Chmod(tokenPath, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = config.ReadTelegramSecrets()
	if err == nil || strings.Contains(err.Error(), tokenPath) || strings.Contains(err.Error(), "telegram-token") || strings.Contains(err.Error(), "123456789") {
		t.Fatalf("secret error leaked path or value: %v", err)
	}
}
