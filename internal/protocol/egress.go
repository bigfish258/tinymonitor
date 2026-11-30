package protocol

import (
	"errors"
	"net/netip"
	"time"
)

const EgressSource = "https://api.ipify.org?format=json"

type EgressObservation struct {
	Status     string    `json:"status"`
	IP         string    `json:"ip,omitempty"`
	Source     string    `json:"source"`
	ObservedAt time.Time `json:"observed_at"`
}

func PublicEgressIPv4(ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, cidr := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3"} {
		if netip.MustParsePrefix(cidr).Contains(ip) {
			return false
		}
	}
	return true
}

func (e EgressObservation) Validate() error {
	if e.Source != EgressSource || e.ObservedAt.IsZero() {
		return errors.New("invalid egress source or time")
	}
	if e.Status == "unavailable" && e.IP == "" {
		return nil
	}
	ip, err := netip.ParseAddr(e.IP)
	if e.Status != "ready" || err != nil || !PublicEgressIPv4(ip) {
		return errors.New("invalid egress observation")
	}
	return nil
}
