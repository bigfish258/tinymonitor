package collect

import (
	"context"
	"time"

	"tinyprobe/internal/protocol"
)

type Snapshot struct {
	ObservedAt       time.Time                    `json:"observed_at"`
	CPUPercent       float64                      `json:"cpu_percent"`
	Load1            float64                      `json:"load_1"`
	MemoryUsedBytes  uint64                       `json:"memory_used_bytes"`
	MemoryTotalBytes uint64                       `json:"memory_total_bytes"`
	SwapUsedBytes    uint64                       `json:"swap_used_bytes"`
	SwapTotalBytes   uint64                       `json:"swap_total_bytes"`
	DiskUsedBytes    uint64                       `json:"disk_used_bytes"`
	DiskTotalBytes   uint64                       `json:"disk_total_bytes"`
	RXBytes          uint64                       `json:"rx_bytes"`
	TXBytes          uint64                       `json:"tx_bytes"`
	UptimeSeconds    float64                      `json:"uptime_seconds"`
	Traffic          *protocol.TrafficObservation `json:"traffic,omitempty"`
}

type Collector interface {
	Collect(context.Context) (Snapshot, error)
}
