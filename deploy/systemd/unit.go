// Package systemd provides the original unit used by the self-service Agent installer.
package systemd

import _ "embed"

//go:embed tinyprobe-agent.service
var AgentUnit string
