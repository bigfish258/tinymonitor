package collect

import (
	"io/fs"
	"testing"
)

type trafficFixture map[string]string

func (fixture trafficFixture) ReadFile(path string) ([]byte, error) {
	value, ok := fixture[path]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(value), nil
}

func ordinaryTrafficFixture() trafficFixture {
	return trafficFixture{
		"/proc/net/route":                         "Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\neth0 00000000 0100000A 0003 0 0 100 00000000 0 0 0\n",
		"/proc/net/ipv6_route":                    "",
		"/proc/sys/kernel/random/boot_id":         "12345678-abcd-abcd-abcd-1234567890ab\n",
		"/sys/class/net/eth0/type":                "1\n",
		"/sys/class/net/eth0/ifindex":             "2\n",
		"/sys/class/net/eth0/iflink":              "2\n",
		"/sys/class/net/eth0/statistics/rx_bytes": "100\n",
		"/sys/class/net/eth0/statistics/tx_bytes": "200\n",
	}
}

func TestTrafficCollectorUsesOneOrdinaryDefaultInterface(t *testing.T) {
	t.Parallel()
	for _, ipv6 := range []bool{false, true} {
		fixture := ordinaryTrafficFixture()
		if ipv6 {
			fixture["/proc/net/route"] = ""
			fixture["/proc/net/ipv6_route"] = "00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000000 00000000 00000003 eth0\n"
		}
		observation := NewProcCollector(fixture, nil, 0, nil).collectTraffic()
		if observation.Status != "ok" || observation.Interface != "eth0" || observation.IfIndex != 2 || observation.RXBytes != 100 || observation.TXBytes != 200 || observation.Validate() != nil {
			t.Fatalf("IPv6=%v observation=%+v", ipv6, observation)
		}
	}
}

func TestTrafficCollectorDoesNotGuessAmongInterfaces(t *testing.T) {
	t.Parallel()
	for _, ipv6 := range []bool{false, true} {
		fixture := ordinaryTrafficFixture()
		if ipv6 {
			fixture["/proc/net/ipv6_route"] = "00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000000 00000000 00000003 eth1\n"
		} else {
			fixture["/proc/net/route"] += "eth1 00000000 0100000A 0003 0 0 200 00000000 0 0 0\n"
		}
		observation := NewProcCollector(fixture, nil, 0, nil).collectTraffic()
		if observation.Status != "interface_required" || observation.Reason != "ambiguous_route" || observation.Validate() != nil {
			t.Fatalf("IPv6=%v observation=%+v", ipv6, observation)
		}
	}
}

func TestTrafficCollectorExplicitInterfaceBypassesAmbiguousRoutes(t *testing.T) {
	t.Parallel()
	fixture := ordinaryTrafficFixture()
	fixture["/proc/net/route"] += "eth1 00000000 0100000A 0003 0 0 200 00000000 0 0 0\n"
	collector := NewProcCollector(fixture, nil, 0, nil)
	collector.SetTrafficInterface("eth0")
	if observation := collector.collectTraffic(); observation.Status != "ok" {
		t.Fatalf("observation=%+v", observation)
	}
}

func TestTrafficCollectorRejectsVirtualAndMissingCounterSources(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(trafficFixture)
		reason string
	}{
		{"tun", func(f trafficFixture) { f["/sys/class/net/eth0/type"] = "65534" }, "unsupported_interface"},
		{"tap-ethernet", func(f trafficFixture) { f["/sys/class/net/eth0/tun_flags"] = "0x1002" }, "unsupported_interface"},
		{"veth", func(f trafficFixture) { f["/sys/class/net/eth0/iflink"] = "3" }, "unsupported_interface"},
		{"bridge", func(f trafficFixture) { f["/sys/class/net/eth0/bridge/bridge_id"] = "8000.000000000001" }, "unsupported_interface"},
		{"missing-interface", func(f trafficFixture) { delete(f, "/sys/class/net/eth0/ifindex") }, "interface_missing"},
		{"missing-boot", func(f trafficFixture) { delete(f, "/proc/sys/kernel/random/boot_id") }, "read_failed"},
		{"missing-counter", func(f trafficFixture) { delete(f, "/sys/class/net/eth0/statistics/rx_bytes") }, "read_failed"},
		{"bad-counter", func(f trafficFixture) { f["/sys/class/net/eth0/statistics/tx_bytes"] = "not-a-number" }, "read_failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := ordinaryTrafficFixture()
			test.change(fixture)
			observation := NewProcCollector(fixture, nil, 0, nil).collectTraffic()
			if observation.Reason != test.reason || observation.RXBytes != 0 || observation.TXBytes != 0 || observation.Validate() != nil {
				t.Fatalf("observation=%+v", observation)
			}
		})
	}
}

func TestTrafficCollectorNoDefaultRouteAndDualStackSingleSource(t *testing.T) {
	t.Parallel()
	fixture := ordinaryTrafficFixture()
	fixture["/proc/net/route"] = ""
	collector := NewProcCollector(fixture, nil, 0, nil)
	if observation := collector.collectTraffic(); observation.Reason != "no_default_route" || observation.Validate() != nil {
		t.Fatalf("observation=%+v", observation)
	}
	fixture["/proc/net/route"] = ordinaryTrafficFixture()["/proc/net/route"]
	fixture["/proc/net/ipv6_route"] = "00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000000 00000000 00000003 eth0\n"
	if observation := collector.collectTraffic(); observation.Status != "ok" {
		t.Fatalf("observation=%+v", observation)
	}
}
