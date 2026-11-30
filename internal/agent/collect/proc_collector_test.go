package collect

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestProcCollectorReturnsOneCoherentSystemSnapshot(t *testing.T) {
	t.Parallel()

	reader := &fixtureReader{
		files: map[string][][]byte{
			"/proc/stat": {
				[]byte("cpu  100 0 50 850 0 0 0 0 0 0\n"),
				[]byte("cpu  120 0 60 920 0 0 0 0 0 0\n"),
			},
			"/proc/meminfo": {[]byte("MemTotal: 2048 kB\nMemAvailable: 1536 kB\nSwapTotal: 1024 kB\nSwapFree: 768 kB\n")},
			"/proc/loadavg": {[]byte("1.25 0.80 0.42 1/120 1234\n")},
			"/proc/uptime":  {[]byte("3600.50 7200.00\n")},
			"/proc/net/dev": {[]byte("Inter-| Receive | Transmit\n lo: 50 0 0 0 0 0 0 0 60 0 0 0 0 0 0 0\n eth0: 100 0 0 0 0 0 0 0 200 0 0 0 0 0 0 0\n")},
		},
	}
	observedAt := time.Date(2026, 9, 1, 15, 0, 0, 0, time.UTC)
	collector := NewProcCollector(reader, func(string) (uint64, uint64, error) {
		return 100, 1000, nil
	}, 0, func() time.Time { return observedAt })

	snapshot, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect returned error: %v", err)
	}

	if snapshot.ObservedAt != observedAt || snapshot.CPUPercent != 30 || snapshot.MemoryUsedBytes != 512<<10 || snapshot.SwapUsedBytes != 256<<10 || snapshot.RXBytes != 100 || snapshot.TXBytes != 200 || snapshot.UptimeSeconds != 3600.5 || snapshot.Load1 != 1.25 || snapshot.DiskUsedBytes != 100 || snapshot.DiskTotalBytes != 1000 {
		t.Fatalf("snapshot = %#v, want coherent fixture values", snapshot)
	}
	if snapshot.Traffic == nil || snapshot.Traffic.Status != "unavailable" || snapshot.Traffic.Reason != "read_failed" {
		t.Fatalf("traffic read failure must remain isolated: %+v", snapshot.Traffic)
	}
}

func TestParseCPUPercentDoesNotDoubleCountGuestTime(t *testing.T) {
	t.Parallel()

	before := []byte("cpu  100 0 0 900 0 0 0 0 40 10\n")
	after := []byte("cpu  120 0 0 980 0 0 0 0 50 10\n")
	percent, err := parseCPUPercent(before, after)
	if err != nil {
		t.Fatalf("parseCPUPercent returned error: %v", err)
	}
	if percent != 20 {
		t.Fatalf("CPU percent = %v, want 20 without double-counted guest time", percent)
	}
}

func TestParseCPUPercentRejectsIdleDeltaLargerThanTotalDelta(t *testing.T) {
	t.Parallel()

	before := []byte("cpu  100 0 100 800 0 0 0 0 0 0\n")
	after := []byte("cpu  50 0 50 950 0 0 0 0 0 0\n")
	if _, err := parseCPUPercent(before, after); err == nil {
		t.Fatal("parseCPUPercent returned nil error for incoherent counter deltas")
	}
}

type fixtureReader struct {
	files map[string][][]byte
}

func (reader *fixtureReader) ReadFile(path string) ([]byte, error) {
	values := reader.files[path]
	if len(values) == 0 {
		return nil, errors.New("fixture not found")
	}
	value := values[0]
	reader.files[path] = values[1:]
	return value, nil
}
