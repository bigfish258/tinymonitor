package speedtest

import (
	"encoding/json"
	"errors"
	"math"
	"time"
	"unicode/utf8"
)

// MaxResultBytes bounds a single untrusted iperf3 client report.
const MaxResultBytes = 2 * 1024 * 1024

// Result contains normalized reception evidence, not the raw report. Peer and
// Port let the caller match an expected test endpoint; remove them before
// publishing if the endpoint should remain private. No cookie or local address
// is retained. Parsing verifies consistency, not the report's authenticity.
type Result struct {
	Protocol          string     `json:"protocol"`
	Peer              string     `json:"peer,omitempty"`
	Port              int        `json:"port,omitempty"`
	ObservedAt        *time.Time `json:"observed_at"`
	DurationSeconds   float64    `json:"duration_seconds"`
	ConfiguredSeconds int        `json:"configured_seconds"`
	TargetMbps        *float64   `json:"target_mbps"`
	ReceivedMbps      float64    `json:"received_mbps"`
	ReceivedBytes     int64      `json:"received_bytes"`
	LossPercent       *float64   `json:"loss_percent"`
	LostPackets       *int64     `json:"lost_packets"`
	Packets           *int64     `json:"packets"`
	JitterMS          *float64   `json:"jitter_ms"`
	Retransmits       *int64     `json:"retransmits"`
	ClientVersion     string     `json:"client_version"`
	ServerVersion     string     `json:"server_version"`
	Warnings          []string   `json:"warnings"`
}

// ParseResult accepts one complete single-stream reverse TCP or UDP client
// report. An empty protocol accepts either; otherwise it must match exactly.
// Error messages are fixed strings and never echo untrusted report contents.
func ParseResult(data []byte, protocol string) (Result, error) {
	if len(data) > MaxResultBytes {
		return Result{}, errors.New("测速结果超过 2 MiB 限制")
	}
	var root map[string]any
	if !utf8.Valid(data) || json.Unmarshal(data, &root) != nil || root == nil {
		return Result{}, errors.New("不是有效的单份 iperf3 JSON")
	}
	if err, exists := root["error"]; exists && err != nil {
		return Result{}, errors.New("结果记录了失败或中断的测试")
	}
	start, end := iperfObject(root["start"]), iperfObject(root["end"])
	test, connecting := iperfObject(start["test_start"]), iperfObject(start["connecting_to"])
	if start == nil || end == nil || test == nil || connecting == nil {
		return Result{}, errors.New("缺少客户端结果，不能使用服务端根报告")
	}
	kind, _ := test["protocol"].(string)
	if (kind != "TCP" && kind != "UDP") || (protocol != "" && kind != protocol) {
		return Result{}, errors.New("测速协议不匹配")
	}
	if !(test["reverse"] == float64(1) || test["reverse"] == true) || !(iperfZero(test, "bidir") || test["bidir"] == false) || test["num_streams"] != float64(1) {
		return Result{}, errors.New("仅支持单流反向测试，不支持上行或双向")
	}
	duration, durationOK := iperfCount(test["duration"])
	if test["omit"] != float64(0) || !iperfZero(test, "bytes") || !iperfZero(test, "blocks") || !durationOK || duration < 5 || duration > 60 {
		return Result{}, errors.New("仅支持 5–60 秒、无预热、按时长运行的测试")
	}
	target, targetOK := iperfNumber(test["target_bitrate"])
	if !targetOK || target < 0 {
		return Result{}, errors.New("缺少有效目标速率")
	}
	connections, _ := start["connected"].([]any)
	if len(connections) != 1 {
		return Result{}, errors.New("缺少唯一连接记录")
	}
	connection := iperfObject(connections[0])
	peer, _ := connection["remote_host"].(string)
	port, portOK := iperfCount(connection["remote_port"])
	if peer == "" || utf8.RuneCountInString(peer) > 160 || !portOK || port == 0 || port > 65535 || connection["remote_port"] != connecting["port"] {
		return Result{}, errors.New("连接目标或端口不完整")
	}
	rx := iperfObject(end["sum_received"])
	rxBytes, bytesOK := iperfCount(rx["bytes"])
	rxSeconds, secondsOK := iperfNumber(rx["seconds"])
	if rx == nil || rx["sender"] != false || !bytesOK || rxBytes == 0 || !secondsOK || rxSeconds <= 0 {
		return Result{}, errors.New("没有有效的接收统计")
	}
	rxStart, startOK := iperfNumber(rx["start"])
	rxEnd, endOK := iperfNumber(rx["end"])
	if !startOK || !endOK || !iperfClose(rxStart, 0) || !iperfClose(rxEnd-rxStart, rxSeconds) || rxSeconds < float64(duration)-0.5 || rxSeconds > float64(duration)+2 {
		return Result{}, errors.New("接收窗口不完整或与配置时长不符")
	}
	intervals, _ := root["intervals"].([]any)
	if len(intervals) == 0 || len(intervals) > 120 {
		return Result{}, errors.New("缺少完整区间数据或超过 120 个区间")
	}
	var totalBytes, packets, lost int64
	var cursor float64
	for _, value := range intervals {
		interval := iperfObject(value)
		sum := iperfObject(interval["sum"])
		streams, _ := interval["streams"].([]any)
		if sum == nil || sum["sender"] != false || sum["omitted"] != false || len(streams) != 1 || iperfObject(streams[0])["sender"] != false {
			return Result{}, errors.New("区间不是单流客户端接收记录")
		}
		bytes, validBytes := iperfCount(sum["bytes"])
		seconds, validSeconds := iperfNumber(sum["seconds"])
		begin, validBegin := iperfNumber(sum["start"])
		finish, validEnd := iperfNumber(sum["end"])
		if !validBytes || !validSeconds || seconds <= 0 || !validBegin || !validEnd || !iperfClose(begin, cursor) || !iperfClose(finish-begin, seconds) {
			return Result{}, errors.New("接收区间缺失、重叠或计数无效")
		}
		stream := iperfObject(streams[0])
		if stream["bytes"] != sum["bytes"] || !iperfCloseValues(stream["start"], sum["start"]) || !iperfCloseValues(stream["end"], sum["end"]) || !iperfCloseValues(stream["seconds"], sum["seconds"]) || stream["omitted"] != false {
			return Result{}, errors.New("单流统计与区间汇总不一致")
		}
		totalBytes += bytes
		if totalBytes > iperfMaxSafeInteger {
			return Result{}, errors.New("接收字节超出可精确计算范围")
		}
		cursor = finish
		if kind == "UDP" {
			intervalPackets, validPackets := iperfCount(sum["packets"])
			intervalLost, validLost := iperfInteger(sum["lost_packets"])
			if !validPackets || !validLost || stream["packets"] != sum["packets"] || stream["lost_packets"] != sum["lost_packets"] {
				return Result{}, errors.New("UDP 区间缺少有效接收计数或与单流不一致")
			}
			// Late/out-of-order arrivals can reduce loss in one interval.
			packets += intervalPackets
			lost += intervalLost
			if packets > iperfMaxSafeInteger || lost > iperfMaxSafeInteger || lost < -iperfMaxSafeInteger {
				return Result{}, errors.New("UDP 计数超出可精确计算范围")
			}
		}
	}
	if totalBytes != rxBytes || !iperfClose(cursor, rxSeconds) {
		return Result{}, errors.New("接收区间与最终字节或时长汇总不一致")
	}
	bps := float64(totalBytes) * 8 / rxSeconds
	result := Result{Protocol: kind, Peer: peer, Port: int(port), DurationSeconds: rxSeconds, ConfiguredSeconds: int(duration), ReceivedMbps: bps / 1e6, ReceivedBytes: rxBytes, ClientVersion: iperfLabel(start["version"]), ServerVersion: "未提供", Warnings: []string{}}
	if target > 0 {
		mbps := target / 1e6
		result.TargetMbps = &mbps
	}
	if original, valid := iperfNumber(rx["bits_per_second"]); !valid || math.Abs(original-bps) > math.Max(1, bps*0.001) {
		result.Warnings = append(result.Warnings, "原始实收速率缺失或与接收字节/时长不一致，已按接收计数复算。")
	}
	if kind == "UDP" {
		rxPackets, validPackets := iperfCount(rx["packets"])
		rxLost, validLost := iperfCount(rx["lost_packets"])
		if !validPackets || !validLost || packets != rxPackets || lost != rxLost || lost >= packets || lost < 0 {
			return Result{}, errors.New("UDP 区间与最终接收计数冲突")
		}
		result.Packets, result.LostPackets = &packets, &lost
		percent := float64(lost) / float64(packets) * 100
		result.LossPercent = &percent
		if original, valid := iperfNumber(rx["lost_percent"]); !valid || math.Abs(original-percent) > 0.01 {
			result.Warnings = append(result.Warnings, "原始丢包百分比与接收窗口计数不一致；已按总丢失 / 总包数复算。")
		}
		if jitter, valid := iperfNumber(rx["jitter_ms"]); valid && jitter >= 0 {
			result.JitterMS = &jitter
		} else {
			result.Warnings = append(result.Warnings, "接收端抖动缺失，显示为未提供。")
		}
	}
	server := iperfObject(root["server_output_json"])
	if iperfMatchingServer(server, start, test, connection) {
		result.ServerVersion = iperfLabel(iperfObject(server["start"])["version"])
		tx := iperfObject(iperfObject(server["end"])["sum_sent"])
		txBytes, validBytes := iperfCount(tx["bytes"])
		txSeconds, validSeconds := iperfNumber(tx["seconds"])
		retransmits, validRetransmits := iperfCount(tx["retransmits"])
		if kind == "TCP" && tx["sender"] == true && validBytes && txBytes > 0 && validSeconds && txSeconds >= float64(duration)-0.5 && txSeconds <= float64(duration)+3 && validRetransmits {
			result.Retransmits = &retransmits
		}
	} else if root["server_output_json"] != nil {
		result.Warnings = append(result.Warnings, "嵌套服务端报告无法与本次连接匹配，不采用其版本或重传数据。")
	}
	if seconds, valid := iperfNumber(iperfObject(start["timestamp"])["timesecs"]); valid && seconds >= 946684800 && seconds <= 4102444800 {
		whole, fraction := math.Modf(seconds)
		observed := time.Unix(int64(whole), int64(fraction*1e9)).UTC()
		result.ObservedAt = &observed
	} else {
		result.Warnings = append(result.Warnings, "结果没有可用测试时间，不以提交时间代替。")
	}
	return result, nil
}

const iperfMaxSafeInteger int64 = 1<<53 - 1

func iperfObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func iperfNumber(value any) (float64, bool) {
	number, valid := value.(float64)
	return number, valid && !math.IsNaN(number) && !math.IsInf(number, 0)
}

func iperfInteger(value any) (int64, bool) {
	number, valid := iperfNumber(value)
	if !valid || math.Trunc(number) != number || math.Abs(number) > float64(iperfMaxSafeInteger) {
		return 0, false
	}
	return int64(number), true
}

func iperfCount(value any) (int64, bool) {
	number, valid := iperfInteger(value)
	return number, valid && number >= 0
}

func iperfZero(object map[string]any, key string) bool {
	value, exists := object[key]
	return !exists || value == float64(0)
}

func iperfClose(a, b float64) bool { return math.Abs(a-b) <= 0.002 }

func iperfCloseValues(a, b any) bool {
	x, validX := iperfNumber(a)
	y, validY := iperfNumber(b)
	return validX && validY && iperfClose(x, y)
}

func iperfLabel(value any) string {
	if label, valid := value.(string); valid && label != "" && utf8.RuneCountInString(label) <= 160 {
		return label
	}
	return "未提供"
}

func iperfMatchingServer(server, start, test, connection map[string]any) bool {
	if server == nil || server["error"] != nil {
		return false
	}
	serverStart := iperfObject(server["start"])
	serverTest := iperfObject(serverStart["test_start"])
	cookie, validCookie := start["cookie"].(string)
	if !validCookie || len(cookie) < 8 || serverStart["cookie"] != cookie || serverTest == nil {
		return false
	}
	for _, key := range []string{"protocol", "reverse", "num_streams", "duration", "omit", "target_bitrate"} {
		if serverTest[key] != test[key] {
			return false
		}
	}
	if !iperfZero(serverTest, "bytes") || !iperfZero(serverTest, "blocks") || !(iperfZero(serverTest, "bidir") || serverTest["bidir"] == false) {
		return false
	}
	connections, _ := serverStart["connected"].([]any)
	return len(connections) == 1 && iperfObject(connections[0]) != nil && iperfObject(connections[0])["local_host"] == connection["remote_host"] && iperfObject(connections[0])["local_port"] == connection["remote_port"]
}
