package probe

import "time"

type Result struct {
	ObservedAt      time.Time `json:"observed_at"`
	Method          string    `json:"method"`
	ResolvedAddress string    `json:"resolved_address"`
	Summary         Summary   `json:"summary"`
	Route           Route     `json:"route"`
}
