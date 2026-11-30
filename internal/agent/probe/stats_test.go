package probe

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestSummarizeReportsLatencyDistributionJitterAndLoss(t *testing.T) {
	t.Parallel()

	samples := []Sample{
		{RTT: 10 * time.Millisecond, Success: true},
		{RTT: 20 * time.Millisecond, Success: true},
		{Success: false},
		{RTT: 30 * time.Millisecond, Success: true},
		{RTT: 40 * time.Millisecond, Success: true},
	}

	summary, err := Summarize(5, samples)
	if err != nil {
		t.Fatalf("Summarize returned error: %v", err)
	}

	assertClose(t, "P50", requiredMetric(t, "P50", summary.P50MS), 25)
	assertClose(t, "P95", requiredMetric(t, "P95", summary.P95MS), 38.5)
	assertClose(t, "Jitter", requiredMetric(t, "Jitter", summary.JitterMS), 10)
	assertClose(t, "Loss", summary.LossPercent, 20)
}

func TestSummarizeSerializesUnavailableLatencyAsNull(t *testing.T) {
	t.Parallel()

	summary, err := Summarize(3, nil)
	if err != nil {
		t.Fatalf("Summarize returned error: %v", err)
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("Marshal returned error: %v", err)
	}
	for _, field := range []string{"current_rtt_ms", "min_ms", "average_ms", "p50_ms", "p95_ms", "max_ms", "jitter_ms"} {
		if !strings.Contains(string(encoded), `"`+field+`":null`) {
			t.Fatalf("summary JSON = %s, want %s to be null", encoded, field)
		}
	}
	assertClose(t, "Loss", summary.LossPercent, 100)
}

func requiredMetric(t *testing.T, name string, value *float64) float64 {
	t.Helper()
	if value == nil {
		t.Fatalf("%s is nil, want a measured value", name)
	}
	return *value
}

func assertClose(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 0.0001 {
		t.Fatalf("%s = %.4f, want %.4f", name, got, want)
	}
}
