package collect

import (
	"errors"
	"io/fs"
	"strconv"
	"strings"

	"tinyprobe/internal/protocol"
)

// collectTraffic 的失败只影响本项统计，不中断原有系统采样和线路监控。
func (collector *ProcCollector) collectTraffic() *protocol.TrafficObservation {
	name := collector.trafficInterface
	if name == "" {
		var reason string
		name, reason = collector.defaultTrafficInterface()
		if reason != "" {
			status := "interface_required"
			if reason == "read_failed" {
				status = "unavailable"
			}
			return &protocol.TrafficObservation{Status: status, Reason: reason}
		}
	}
	failed := func(reason string) *protocol.TrafficObservation {
		status := "unavailable"
		if reason == "unsupported_interface" {
			status = "interface_required"
		}
		return &protocol.TrafficObservation{Status: status, Reason: reason, Interface: name}
	}
	if !protocol.ValidTrafficInterface(name) {
		return &protocol.TrafficObservation{Status: "interface_required", Reason: "unsupported_interface"}
	}
	base := "/sys/class/net/" + name + "/"
	index, err := collector.readTrafficNumber(base + "ifindex")
	if errors.Is(err, fs.ErrNotExist) {
		return failed("interface_missing")
	}
	if err != nil {
		return failed("read_failed")
	}
	link, err := collector.readTrafficNumber(base + "iflink")
	if err != nil {
		return failed("read_failed")
	}
	kind, err := collector.readTrafficNumber(base + "type")
	if err != nil {
		return failed("read_failed")
	}
	// 普通 Ethernet/virtio 接口的 iflink 等于 ifindex；veth/VLAN 等不能自动当作公网计数源。
	if kind != 1 || link != index {
		return failed("unsupported_interface")
	}
	for _, marker := range []string{"bridge/bridge_id", "tun_flags"} {
		if _, err := collector.reader.ReadFile(base + marker); err == nil {
			return failed("unsupported_interface")
		} else if !errors.Is(err, fs.ErrNotExist) {
			return failed("read_failed")
		}
	}
	boot, err := collector.reader.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return failed("read_failed")
	}
	rx, err := collector.readTrafficNumber(base + "statistics/rx_bytes")
	if err != nil {
		return failed("read_failed")
	}
	tx, err := collector.readTrafficNumber(base + "statistics/tx_bytes")
	if err != nil {
		return failed("read_failed")
	}
	afterIndex, err := collector.readTrafficNumber(base + "ifindex")
	if err != nil || afterIndex != index {
		return failed("read_failed")
	}
	observation := &protocol.TrafficObservation{Status: "ok", Interface: name, IfIndex: int(index), BootID: strings.TrimSpace(string(boot)), RXBytes: rx, TXBytes: tx}
	if observation.Validate() != nil {
		return failed("read_failed")
	}
	return observation
}

func (collector *ProcCollector) readTrafficNumber(path string) (uint64, error) {
	payload, err := collector.reader.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(payload)), 10, 64)
}

func (collector *ProcCollector) defaultTrafficInterface() (string, string) {
	interfaces := make(map[string]bool)
	for _, version := range []int{4, 6} {
		path := "/proc/net/route"
		if version == 6 {
			path = "/proc/net/ipv6_route"
		}
		payload, err := collector.reader.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", "read_failed"
		}
		for _, line := range strings.Split(string(payload), "\n") {
			fields := strings.Fields(line)
			var name, flagText string
			if version == 4 {
				if len(fields) < 8 || fields[0] == "Iface" || fields[1] != "00000000" || fields[7] != "00000000" {
					continue
				}
				name, flagText = fields[0], fields[3]
			} else {
				if len(fields) != 10 || fields[0] != strings.Repeat("0", 32) || fields[1] != "00" {
					continue
				}
				// 源地址限定路由与其他默认出口并存时也须由用户明确选择。
				name, flagText = fields[9], fields[8]
			}
			flags, err := strconv.ParseUint(flagText, 16, 64)
			if err != nil {
				return "", "read_failed"
			}
			if flags&1 != 0 && flags&0x200 == 0 {
				interfaces[name] = true
			}
		}
	}
	if len(interfaces) == 0 {
		return "", "no_default_route"
	}
	if len(interfaces) != 1 {
		return "", "ambiguous_route"
	}
	for name := range interfaces {
		return name, ""
	}
	return "", "no_default_route"
}
