package systemd_test

import (
	"os"
	"strings"
	"testing"
)

func TestServiceUnitsEnforceDedicatedUsersAndResourceSandbox(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		path     string
		required []string
	}{
		{
			name: "Agent",
			path: "tinyprobe-agent.service",
			required: []string{
				"User=tinyprobe", "Group=tinyprobe",
				"ExecStartPre=/usr/local/bin/tinyprobe-agent validate --config /etc/tinyprobe/agent.json",
				"ExecStart=/usr/local/bin/tinyprobe-agent run --config /etc/tinyprobe/agent.json",
				"MemoryMax=64M", "CPUQuota=5%",
			},
		},
		{
			name: "Hub",
			path: "tinyprobe-hub.service",
			required: []string{
				"User=tinyprobe-hub", "Group=tinyprobe-hub",
				"ExecStartPre=/usr/local/bin/tinyprobe-hub validate --config /etc/tinyprobe/hub.json",
				"ExecStart=/usr/local/bin/tinyprobe-hub serve --config /etc/tinyprobe/hub.json",
				"MemoryMax=192M", "CPUQuota=10%", "ReadWritePaths=/var/lib/tinyprobe",
			},
		},
	}
	common := []string{
		"NoNewPrivileges=true", "PrivateTmp=true", "PrivateDevices=true",
		"ProtectSystem=strict", "ProtectHome=true", "ProtectKernelTunables=true",
		"ProtectKernelModules=true", "ProtectControlGroups=true", "ProtectClock=true",
		"RestrictSUIDSGID=true", "RestrictNamespaces=true", "RestrictRealtime=true",
		"LockPersonality=true", "MemoryDenyWriteExecute=true", "CapabilityBoundingSet=",
		"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6", "UMask=0077",
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			payload, err := os.ReadFile(test.path)
			if err != nil {
				t.Fatalf("read service unit: %v", err)
			}
			content := string(payload)
			for _, directive := range append(common, test.required...) {
				if !strings.Contains(content, directive+"\n") {
					t.Errorf("service unit missing %q", directive)
				}
			}
			for _, forbidden := range []string{"User=root", "/bin/sh", "/bin/bash", "InsecureSkipVerify"} {
				if strings.Contains(content, forbidden) {
					t.Errorf("service unit contains forbidden value %q", forbidden)
				}
			}
		})
	}
}

func TestAgentServiceChecksSandboxedUnprivilegedPingBeforeStarting(t *testing.T) {
	t.Parallel()

	payload, err := os.ReadFile("tinyprobe-agent.service")
	if err != nil {
		t.Fatalf("read Agent service unit: %v", err)
	}
	content := string(payload)
	pingCheck := "ExecStartPre=/usr/bin/ping -n -c 1 -W 1 127.0.0.1\n"
	start := "ExecStart=/usr/local/bin/tinyprobe-agent run --config /etc/tinyprobe/agent.json\n"
	pingIndex := strings.Index(content, pingCheck)
	startIndex := strings.Index(content, start)
	if pingIndex < 0 || startIndex < 0 || pingIndex > startIndex {
		t.Fatalf("Agent unit must prove unprivileged ICMP works inside its sandbox before starting")
	}
}
