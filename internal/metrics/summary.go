package metrics

import (
	"errors"
	"math"
	"slices"
	"time"
)

type Sample struct {
	RTT     time.Duration
	Success bool
}

type Summary struct {
	Planned      int      `json:"planned"`
	Successful   int      `json:"successful"`
	CurrentRTTMS *float64 `json:"current_rtt_ms"`
	MinMS        *float64 `json:"min_ms"`
	AverageMS    *float64 `json:"average_ms"`
	P50MS        *float64 `json:"p50_ms"`
	P95MS        *float64 `json:"p95_ms"`
	MaxMS        *float64 `json:"max_ms"`
	JitterMS     *float64 `json:"jitter_ms"`
	LossPercent  float64  `json:"loss_percent"`
}

func Summarize(planned int, samples []Sample) (Summary, error) {
	if planned <= 0 {
		return Summary{}, errors.New("planned sample count must be positive")
	}
	if len(samples) > planned {
		return Summary{}, errors.New("observed samples exceed planned sample count")
	}

	latencies := make([]float64, 0, len(samples))
	ordered := make([]float64, 0, len(samples))
	for _, sample := range samples {
		if !sample.Success {
			continue
		}
		milliseconds := float64(sample.RTT) / float64(time.Millisecond)
		latencies = append(latencies, milliseconds)
		ordered = append(ordered, milliseconds)
	}

	result := Summary{
		Planned:     planned,
		Successful:  len(latencies),
		LossPercent: float64(planned-len(latencies)) / float64(planned) * 100,
	}
	if len(latencies) == 0 {
		return result, nil
	}

	current := latencies[len(latencies)-1]
	minimum := slices.Min(latencies)
	maximum := slices.Max(latencies)
	result.CurrentRTTMS = &current
	result.MinMS = &minimum
	result.MaxMS = &maximum
	average := 0.0
	for _, latency := range latencies {
		average += latency
	}
	average /= float64(len(latencies))
	result.AverageMS = &average

	slices.Sort(ordered)
	p50 := percentile(ordered, 0.50)
	p95 := percentile(ordered, 0.95)
	result.P50MS = &p50
	result.P95MS = &p95

	if len(latencies) > 1 {
		jitter := 0.0
		for index := 1; index < len(latencies); index++ {
			jitter += math.Abs(latencies[index] - latencies[index-1])
		}
		jitter /= float64(len(latencies) - 1)
		result.JitterMS = &jitter
	}
	return result, nil
}

func percentile(sorted []float64, probability float64) float64 {
	if len(sorted) == 1 {
		return sorted[0]
	}
	position := probability * float64(len(sorted)-1)
	lower := int(math.Floor(position))
	upper := int(math.Ceil(position))
	if lower == upper {
		return sorted[lower]
	}
	fraction := position - float64(lower)
	return sorted[lower] + (sorted[upper]-sorted[lower])*fraction
}
