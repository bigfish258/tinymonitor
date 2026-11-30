package web_test

import (
	"os"
	"strings"
	"testing"
)

// Guardrail checks supplement (not replace) the real nginx black-box smoke test.
func TestPublicEntranceBoundary(t *testing.T) {
	data, err := os.ReadFile("nginx.conf")
	if err != nil {
		t.Fatal(err)
	}
	config := string(data)
	for _, required := range []string{
		"listen 8443 ssl default_server;", "ssl_protocols TLSv1.2 TLSv1.3;",
		"auth_basic_user_file /etc/tinyprobe-web/dashboard.htpasswd;",
		"proxy_pass http://127.0.0.1:4312;", `proxy_set_header Authorization "";`,
		`proxy_set_header Cookie "";`, `proxy_set_header X-Forwarded-For "";`,
		"proxy_cache off;", "proxy_max_temp_file_size 0;", "limit_req_status 429;",
		`add_header Cache-Control "no-store" always;`, "error_log stderr crit;",
	} {
		if !strings.Contains(config, required) {
			t.Errorf("missing %q", required)
		}
	}
	for _, forbidden := range []string{"auth_basic off", "satisfy any", "include ", "error_page", "listen 80", "$http_x_forwarded_for", "$request_uri", "$remote_user", "proxy_store"} {
		if strings.Contains(config, forbidden) {
			t.Errorf("unexpected %q", forbidden)
		}
	}
	if strings.Count(config, "proxy_pass ") != 1 || strings.Count(config, "location ") != 1 {
		t.Fatal("extra locations/upstreams require a fresh authentication boundary review")
	}
	if strings.Index(config, "auth_basic ") > strings.Index(config, "location /") {
		t.Fatal("authentication must be inherited from the server")
	}
}

func TestReadAndWriteBudgetsAreSeparate(t *testing.T) {
	data, err := os.ReadFile("nginx.conf")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{`map $request_method $write_client { default $binary_remote_addr; GET ""; HEAD ""; }`, "zone=write_client:1m rate=2r/s;", "zone=write_total:1m rate=3r/s;", "zone=read_client:1m rate=10r/s;", "zone=read_total:1m rate=20r/s;", "limit_req zone=read_client burst=30 nodelay;", "limit_req zone=read_total burst=60 nodelay;"} {
		if !strings.Contains(string(data), required) {
			t.Errorf("missing %q", required)
		}
	}
}

func TestRenewalAndResourceBoundaries(t *testing.T) {
	for file, required := range map[string][]string{
		"tinyprobe-web.service":       {"MemoryMax=64M", "CPUQuota=15%", "NoNewPrivileges=true", "ProtectSystem=strict", "nginx -t -c /etc/tinyprobe-web/nginx.conf"},
		"tinyprobe-web-renew.service": {"certbot renew", "--deploy-hook /etc/tinyprobe-web/reload-certificate.sh", "ExecStartPost=/etc/tinyprobe-web/reload-certificate.sh", "TimeoutStartSec=10min"},
		"tinyprobe-web-renew.timer":   {"00,06,12,18:00:00", "Persistent=true"},
	} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range required {
			if !strings.Contains(string(data), value) {
				t.Errorf("%s missing %q", file, value)
			}
		}
	}
}
