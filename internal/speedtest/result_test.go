package speedtest

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

// All records are synthetic: never commit personal IPs, cookies or raw reports.
func iperfFixture(protocol string) map[string]any {
	received := 12390000
	if protocol == "TCP" {
		received = 12500000
	}
	test := map[string]any{"protocol": protocol, "reverse": 1, "bidir": 0, "num_streams": 1, "omit": 0, "bytes": 0, "blocks": 0, "duration": 10, "target_bitrate": 10000000}
	serverTest := make(map[string]any, len(test))
	for key, value := range test {
		serverTest[key] = value
	}
	start := map[string]any{"test_start": test, "version": "iperf 3.21", "cookie": "fixture-cookie-123456", "timestamp": map[string]any{"timesecs": 1789569376}, "connecting_to": map[string]any{"host": "192.0.2.1", "port": 53971}, "connected": []any{map[string]any{"remote_host": "192.0.2.1", "remote_port": 53971, "local_host": "192.0.2.2"}}}
	var intervals []any
	for i := range 2 {
		sum := map[string]any{"sender": false, "omitted": false, "start": i * 5, "end": (i + 1) * 5, "seconds": 5, "bytes": received / 2, "packets": 5218, "lost_packets": 55 + i}
		stream := make(map[string]any, len(sum))
		for key, value := range sum {
			stream[key] = value
		}
		intervals = append(intervals, map[string]any{"sum": sum, "streams": []any{stream}})
	}
	return map[string]any{
		"start": start, "intervals": intervals,
		"end": map[string]any{"sum_received": map[string]any{"sender": false, "start": 0, "end": 10, "seconds": 10, "bytes": received, "bits_per_second": float64(received) * 8 / 10, "packets": 10436, "lost_packets": 111, "lost_percent": 111.0 / 10656 * 100, "jitter_ms": 1.2561}},
		"server_output_json": map[string]any{
			"start": map[string]any{"cookie": start["cookie"], "version": "iperf 3.12", "test_start": serverTest, "connected": []any{map[string]any{"local_host": "192.0.2.1", "local_port": 53971}}},
			"end":   map[string]any{"sum_sent": map[string]any{"sender": true, "retransmits": 0, "seconds": 10, "bytes": received}},
		},
	}
}

func marshalIperfFixture(t *testing.T, input any) []byte {
	t.Helper()
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func parseIperfFixture(t *testing.T, input any, protocol string) Result {
	t.Helper()
	result, err := ParseResult(marshalIperfFixture(t, input), protocol)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestParseResultTCP(t *testing.T) {
	result := parseIperfFixture(t, iperfFixture("TCP"), "TCP")
	if result.Protocol != "TCP" || result.ReceivedMbps != 10 || result.ReceivedBytes != 12500000 || result.Retransmits == nil || *result.Retransmits != 0 || result.LossPercent != nil || result.Packets != nil {
		t.Fatalf("unexpected TCP metrics: %+v", result)
	}
	if result.ServerVersion != "iperf 3.12" || result.ClientVersion != "iperf 3.21" || result.TargetMbps == nil || *result.TargetMbps != 10 || result.DurationSeconds != 10 || result.ConfiguredSeconds != 10 || result.Peer != "192.0.2.1" || result.Port != 53971 {
		t.Fatalf("unexpected metadata: %+v", result)
	}
	if result.ObservedAt == nil || !result.ObservedAt.Equal(time.Unix(1789569376, 0).UTC()) || len(result.Warnings) != 0 {
		t.Fatalf("unexpected time or warnings: %+v", result)
	}
	encoded := marshalIperfFixture(t, result)
	for _, private := range []string{"cookie", "fixture-cookie", "192.0.2.2", "local_host", "server_output_json"} {
		if bytes.Contains(encoded, []byte(private)) {
			t.Fatalf("normalized result retained private field %q", private)
		}
	}
}

func TestParseResultUDPReceiverCounts(t *testing.T) {
	result := parseIperfFixture(t, iperfFixture("UDP"), "UDP")
	if result.ReceivedMbps != 9.912 || result.LossPercent == nil || math.Abs(*result.LossPercent-111.0/10436*100) > 1e-12 || result.JitterMS == nil || *result.JitterMS != 1.2561 || result.Packets == nil || *result.Packets != 10436 || result.LostPackets == nil || *result.LostPackets != 111 || result.Retransmits != nil {
		t.Fatalf("unexpected UDP metrics: %+v", result)
	}
	if !strings.Contains(strings.Join(result.Warnings, " "), "百分比") {
		t.Fatalf("missing receiver-window percentage warning: %+v", result)
	}
}

func TestParseResultAllowsNegativeIntervalLoss(t *testing.T) {
	input := iperfFixture("UDP")
	for i, lost := range []int{-2, 113} {
		interval := iperfObject(input["intervals"].([]any)[i])
		iperfObject(interval["sum"])["lost_packets"] = lost
		iperfObject(interval["streams"].([]any)[0])["lost_packets"] = lost
	}
	result := parseIperfFixture(t, input, "UDP")
	if *result.LostPackets != 111 {
		t.Fatalf("negative interval loss was clamped: %+v", result)
	}
}

func TestParseResultRejectsPositiveBytesWithoutReceivedUDPPackets(t *testing.T) {
	for _, counts := range []struct {
		name    string
		packets int
		lost    int
	}{
		{name: "zero packets", packets: 0, lost: 0},
		{name: "all packets lost", packets: 200, lost: 200},
	} {
		t.Run(counts.name, func(t *testing.T) {
			input := iperfFixture("UDP")
			rx := iperfObject(iperfObject(input["end"])["sum_received"])
			rx["packets"], rx["lost_packets"] = counts.packets, counts.lost
			for _, value := range input["intervals"].([]any) {
				interval := iperfObject(value)
				for _, record := range []map[string]any{iperfObject(interval["sum"]), iperfObject(interval["streams"].([]any)[0])} {
					record["packets"], record["lost_packets"] = counts.packets/2, counts.lost/2
				}
			}
			if _, err := ParseResult(marshalIperfFixture(t, input), "UDP"); err == nil {
				t.Fatal("positive received bytes require at least one received UDP packet")
			}
		})
	}
}

func TestParseResultOnlyUsesMatchedOptionalServer(t *testing.T) {
	changes := map[string]func(map[string]any){
		"absent": func(root map[string]any) { delete(root, "server_output_json") },
		"cookie": func(root map[string]any) {
			iperfObject(iperfObject(root["server_output_json"])["start"])["cookie"] = "different-cookie"
		},
		"protocol": func(root map[string]any) {
			iperfObject(iperfObject(iperfObject(root["server_output_json"])["start"])["test_start"])["protocol"] = "UDP"
		},
		"duration": func(root map[string]any) {
			iperfObject(iperfObject(iperfObject(root["server_output_json"])["start"])["test_start"])["duration"] = 60
		},
		"streams": func(root map[string]any) {
			iperfObject(iperfObject(iperfObject(root["server_output_json"])["start"])["test_start"])["num_streams"] = 16
		},
		"rate": func(root map[string]any) {
			iperfObject(iperfObject(iperfObject(root["server_output_json"])["start"])["test_start"])["target_bitrate"] = 50000000
		},
		"null_connection": func(root map[string]any) {
			iperfObject(iperfObject(root["server_output_json"])["start"])["connected"] = []any{nil}
		},
		"object_connection": func(root map[string]any) {
			iperfObject(iperfObject(root["server_output_json"])["start"])["connected"] = map[string]any{"length": 1}
		},
		"wrong_endpoint": func(root map[string]any) {
			iperfObject(iperfObject(iperfObject(root["server_output_json"])["start"])["connected"].([]any)[0])["local_host"] = "192.0.2.9"
		},
		"missing_retransmits": func(root map[string]any) {
			delete(iperfObject(iperfObject(iperfObject(root["server_output_json"])["end"])["sum_sent"]), "retransmits")
		},
		"incomplete_sender": func(root map[string]any) {
			iperfObject(iperfObject(iperfObject(root["server_output_json"])["end"])["sum_sent"])["seconds"] = 3
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			input := iperfFixture("TCP")
			change(input)
			result := parseIperfFixture(t, input, "TCP")
			if result.ReceivedMbps != 10 || result.Retransmits != nil {
				t.Fatalf("invalid optional server must not affect reception or provide retransmits: %+v", result)
			}
		})
	}
}

func TestParseResultRejectsFailedOrServerRoot(t *testing.T) {
	failed := iperfFixture("TCP")
	failed["error"] = "private attacker-supplied message"
	server := iperfFixture("TCP")["server_output_json"]
	missingClient := iperfFixture("TCP")
	delete(iperfObject(missingClient["start"]), "connecting_to")
	for _, input := range []any{failed, server, missingClient, nil, []any{}, true} {
		if _, err := ParseResult(marshalIperfFixture(t, input), "TCP"); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("must reject without echoing report: %v", err)
		}
	}
}

func TestParseResultRejectsUnsupportedModes(t *testing.T) {
	changes := []map[string]any{{"protocol": "SCTP"}, {"reverse": 0}, {"bidir": 1}, {"num_streams": 2}, {"omit": 1}, {"bytes": 100}, {"bytes": "invalid"}, {"blocks": nil}, {"blocks": 1}, {"duration": 2}, {"duration": 61}, {"duration": 10.5}, {"target_bitrate": -1}, {"target_bitrate": nil}}
	for _, change := range changes {
		input := iperfFixture("UDP")
		for key, value := range change {
			iperfObject(iperfObject(input["start"])["test_start"])[key] = value
		}
		if _, err := ParseResult(marshalIperfFixture(t, input), "UDP"); err == nil {
			t.Errorf("accepted unsupported change: %v", change)
		}
	}
	if _, err := ParseResult(marshalIperfFixture(t, iperfFixture("UDP")), "TCP"); err == nil {
		t.Error("accepted wrong selected protocol")
	}
}

func TestParseResultRejectsInconsistentReception(t *testing.T) {
	changes := []map[string]any{{"bytes": 0}, {"bytes": nil}, {"bytes": "12390000"}, {"seconds": 0}, {"seconds": 8}, {"packets": nil}, {"packets": 0}, {"lost_packets": 99999}, {"sender": true}, {"end": "10"}, {"start": 1}}
	for _, change := range changes {
		input := iperfFixture("UDP")
		for key, value := range change {
			iperfObject(iperfObject(input["end"])["sum_received"])[key] = value
		}
		if _, err := ParseResult(marshalIperfFixture(t, input), "UDP"); err == nil {
			t.Errorf("accepted inconsistent reception: %v", change)
		}
	}
	changes = []map[string]any{{"bytes": 1}, {"bytes": uint64(1) << 53}, {"start": 2}, {"seconds": 0}, {"sender": true}, {"omitted": true}, {"lost_packets": nil}, {"packets": 0}}
	for _, change := range changes {
		input := iperfFixture("UDP")
		for key, value := range change {
			iperfObject(iperfObject(input["intervals"].([]any)[0])["sum"])[key] = value
		}
		if _, err := ParseResult(marshalIperfFixture(t, input), "UDP"); err == nil {
			t.Errorf("accepted inconsistent interval: %v", change)
		}
	}
	input := iperfFixture("UDP")
	iperfObject(iperfObject(input["intervals"].([]any)[0])["streams"].([]any)[0])["bytes"] = 0
	if _, err := ParseResult(marshalIperfFixture(t, input), "UDP"); err == nil {
		t.Error("accepted conflicting single-stream bytes")
	}
}

func TestParseResultOptionalUnknownAndRecomputedRate(t *testing.T) {
	input := iperfFixture("UDP")
	start := iperfObject(input["start"])
	delete(start, "timestamp")
	iperfObject(start["test_start"])["target_bitrate"] = 0
	rx := iperfObject(iperfObject(input["end"])["sum_received"])
	delete(rx, "jitter_ms")
	rx["bits_per_second"] = 0
	result := parseIperfFixture(t, input, "")
	if result.ObservedAt != nil || result.JitterMS != nil || result.TargetMbps != nil || result.ReceivedMbps != 9.912 || len(result.Warnings) < 3 {
		t.Fatalf("missing values must stay unknown, rate must be recomputed: %+v", result)
	}
}

func TestParseResultRejectsMalformedAndOversizedInput(t *testing.T) {
	for _, input := range [][]byte{[]byte("{}\n{}"), []byte("null"), []byte("{bad"), []byte("{\"start\":1e999}"), bytes.Repeat([]byte{' '}, MaxResultBytes+1), bytes.Repeat([]byte("中"), MaxResultBytes/2), {0xff}} {
		if _, err := ParseResult(input, ""); err == nil {
			t.Error("accepted malformed or oversized result")
		}
	}
}

func TestParseResultNeverCopiesUnknownFields(t *testing.T) {
	input := iperfFixture("UDP")
	iperfObject(input["start"])["version"] = "<img src=x onerror=alert(1)>"
	input["extra_secret"] = map[string]any{"secret": "do-not-copy"}
	result := parseIperfFixture(t, input, "UDP")
	if result.ClientVersion != "<img src=x onerror=alert(1)>" || strings.Contains(string(marshalIperfFixture(t, result)), "do-not-copy") {
		t.Fatal("must preserve bounded labels as text and omit unknown fields")
	}
}

func FuzzParseResultDoesNotPanic(f *testing.F) {
	for _, protocol := range []string{"TCP", "UDP"} {
		data, err := json.Marshal(iperfFixture(protocol))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	for _, data := range []string{"null", "{}", "[]", "{\"start\":[]}", "{\"error\":{}}"} {
		f.Add([]byte(data))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ParseResult(data, "")
	})
}
