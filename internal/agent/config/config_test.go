package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRejectsNonHTTPSHubURL(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "agent.json")
	payload := `{
  "agent_id": "tokyo-01",
  "targets": [{"id":"return-path","address":"202.96.209.5"}],
  "hub": {
    "url": "http://hub.example.com:9443",
    "ca_file": "/etc/tinyprobe/ca.crt",
    "key_id": "key-01",
    "secret_file": "/etc/tinyprobe/agent.key"
  }
}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("Load error = %v, want HTTPS-only Hub rejection", err)
	}
}

func TestReadSecretDoesNotExposeSecretPath(t *testing.T) {
	t.Parallel()

	secretPath := filepath.Join(t.TempDir(), "private-agent-secret.key")
	_, err := (Hub{SecretFile: secretPath}).ReadSecret()
	if err == nil || !strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), secretPath) || strings.Contains(err.Error(), "private-agent-secret.key") {
		t.Fatalf("ReadSecret error = %q, want useful reason without Secret path", err)
	}
}

func TestLoadTrafficInterface(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", "eth0", "ens3", "../eth0", "lo", "eth0;id"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "agent.json")
			payload := `{"agent_id":"node","targets":[{"id":"dns","address":"1.1.1.1"}],"traffic_interface":"` + name + `"}`
			if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			valid := name == "" || name == "eth0" || name == "ens3"
			if valid && (err != nil || cfg.TrafficInterface != name) || !valid && err == nil {
				t.Fatalf("interface=%q config=%+v error=%v", name, cfg, err)
			}
		})
	}
}
