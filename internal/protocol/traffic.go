package protocol

import (
	"errors"
	"math"
	"regexp"
)

var trafficInterfacePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
var trafficBootPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

// TrafficObservation 与原全网卡累计值分开，明确每日统计使用的接口和计数身份。
type TrafficObservation struct {
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	Interface string `json:"interface,omitempty"`
	IfIndex   int    `json:"if_index,omitempty"`
	BootID    string `json:"boot_id,omitempty"`
	RXBytes   uint64 `json:"rx_bytes"`
	TXBytes   uint64 `json:"tx_bytes"`
}

func ValidTrafficInterface(name string) bool {
	return trafficInterfacePattern.MatchString(name) && name != "lo"
}

func (observation TrafficObservation) Validate() error {
	if observation.Status == "ok" {
		if observation.Reason != "" || !ValidTrafficInterface(observation.Interface) || observation.IfIndex < 1 || observation.IfIndex > math.MaxInt32 || !trafficBootPattern.MatchString(observation.BootID) {
			return errors.New("invalid traffic counter identity")
		}
		if observation.RXBytes > math.MaxInt64/2 || observation.TXBytes > math.MaxInt64/2 {
			return errors.New("traffic counters exceed supported range")
		}
		return nil
	}
	if observation.Status != "interface_required" && observation.Status != "unavailable" {
		return errors.New("invalid traffic status")
	}
	switch observation.Reason {
	case "ambiguous_route", "no_default_route", "unsupported_interface", "interface_missing", "read_failed":
	default:
		return errors.New("invalid traffic failure reason")
	}
	if observation.Interface != "" && !ValidTrafficInterface(observation.Interface) || observation.IfIndex != 0 || observation.BootID != "" || observation.RXBytes != 0 || observation.TXBytes != 0 {
		return errors.New("unavailable traffic must not include counters or identity")
	}
	return nil
}
