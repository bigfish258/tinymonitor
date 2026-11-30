package collect

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type FileReader interface {
	ReadFile(string) ([]byte, error)
}

type DiskUsage func(path string) (usedBytes uint64, totalBytes uint64, err error)

type ProcCollector struct {
	reader           FileReader
	diskUsage        DiskUsage
	cpuWindow        time.Duration
	now              func() time.Time
	trafficInterface string
}

func NewProcCollector(reader FileReader, diskUsage DiskUsage, cpuWindow time.Duration, now func() time.Time) *ProcCollector {
	return &ProcCollector{reader: reader, diskUsage: diskUsage, cpuWindow: cpuWindow, now: now}
}

// SetTrafficInterface 仅在启动采集前设置；空值使用唯一默认出口。
func (collector *ProcCollector) SetTrafficInterface(name string) {
	collector.trafficInterface = name
}

func (collector *ProcCollector) Collect(ctx context.Context) (Snapshot, error) {
	firstStat, err := collector.reader.ReadFile("/proc/stat")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/stat: %w", err)
	}
	if collector.cpuWindow > 0 {
		timer := time.NewTimer(collector.cpuWindow)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return Snapshot{}, ctx.Err()
		case <-timer.C:
		}
	}
	secondStat, err := collector.reader.ReadFile("/proc/stat")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/stat: %w", err)
	}
	cpuPercent, err := parseCPUPercent(firstStat, secondStat)
	if err != nil {
		return Snapshot{}, err
	}

	memInfo, err := collector.reader.ReadFile("/proc/meminfo")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/meminfo: %w", err)
	}
	memoryUsed, memoryTotal, swapUsed, swapTotal, err := parseMemInfo(memInfo)
	if err != nil {
		return Snapshot{}, err
	}

	loadAverage, err := collector.reader.ReadFile("/proc/loadavg")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/loadavg: %w", err)
	}
	load1, err := parseFirstFloat(loadAverage, "/proc/loadavg")
	if err != nil {
		return Snapshot{}, err
	}

	uptime, err := collector.reader.ReadFile("/proc/uptime")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/uptime: %w", err)
	}
	uptimeSeconds, err := parseFirstFloat(uptime, "/proc/uptime")
	if err != nil {
		return Snapshot{}, err
	}

	network, err := collector.reader.ReadFile("/proc/net/dev")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read /proc/net/dev: %w", err)
	}
	rxBytes, txBytes, err := parseNetworkTotals(network)
	if err != nil {
		return Snapshot{}, err
	}

	diskUsed, diskTotal, err := collector.diskUsage("/")
	if err != nil {
		return Snapshot{}, fmt.Errorf("read disk usage: %w", err)
	}
	now := time.Now
	if collector.now != nil {
		now = collector.now
	}
	return Snapshot{
		ObservedAt:       now().UTC(),
		CPUPercent:       cpuPercent,
		Load1:            load1,
		MemoryUsedBytes:  memoryUsed,
		MemoryTotalBytes: memoryTotal,
		SwapUsedBytes:    swapUsed,
		SwapTotalBytes:   swapTotal,
		DiskUsedBytes:    diskUsed,
		DiskTotalBytes:   diskTotal,
		RXBytes:          rxBytes,
		TXBytes:          txBytes,
		UptimeSeconds:    uptimeSeconds,
		Traffic:          collector.collectTraffic(),
	}, nil
}

type cpuCounters struct {
	total uint64
	idle  uint64
}

func parseCPUPercent(first, second []byte) (float64, error) {
	before, err := parseCPUCounters(first)
	if err != nil {
		return 0, err
	}
	after, err := parseCPUCounters(second)
	if err != nil {
		return 0, err
	}
	if after.total <= before.total || after.idle < before.idle {
		return 0, errors.New("/proc/stat counters did not advance")
	}
	totalDelta := after.total - before.total
	idleDelta := after.idle - before.idle
	if idleDelta > totalDelta {
		return 0, errors.New("/proc/stat idle delta exceeds total delta")
	}
	return float64(totalDelta-idleDelta) / float64(totalDelta) * 100, nil
}

func parseCPUCounters(data []byte) (cpuCounters, error) {
	line := strings.SplitN(string(data), "\n", 2)[0]
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return cpuCounters{}, errors.New("invalid /proc/stat cpu line")
	}
	values := make([]uint64, 0, len(fields)-1)
	for _, field := range fields[1:] {
		value, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return cpuCounters{}, fmt.Errorf("parse /proc/stat counter: %w", err)
		}
		values = append(values, value)
	}
	var total uint64
	for index, value := range values {
		if index >= 8 {
			break
		}
		total += value
	}
	idle := values[3]
	if len(values) > 4 {
		idle += values[4]
	}
	return cpuCounters{total: total, idle: idle}, nil
}

func parseMemInfo(data []byte) (memoryUsed, memoryTotal, swapUsed, swapTotal uint64, err error) {
	values := make(map[string]uint64)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.TrimSuffix(fields[0], ":")
		if key != "MemTotal" && key != "MemAvailable" && key != "SwapTotal" && key != "SwapFree" {
			continue
		}
		value, parseErr := strconv.ParseUint(fields[1], 10, 64)
		if parseErr != nil {
			return 0, 0, 0, 0, fmt.Errorf("parse /proc/meminfo %s: %w", key, parseErr)
		}
		values[key] = value << 10
	}
	for _, key := range []string{"MemTotal", "MemAvailable", "SwapTotal", "SwapFree"} {
		if _, ok := values[key]; !ok {
			return 0, 0, 0, 0, fmt.Errorf("/proc/meminfo missing %s", key)
		}
	}
	if values["MemAvailable"] > values["MemTotal"] || values["SwapFree"] > values["SwapTotal"] {
		return 0, 0, 0, 0, errors.New("/proc/meminfo free values exceed totals")
	}
	return values["MemTotal"] - values["MemAvailable"], values["MemTotal"], values["SwapTotal"] - values["SwapFree"], values["SwapTotal"], nil
}

func parseFirstFloat(data []byte, source string) (float64, error) {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, fmt.Errorf("%s is empty", source)
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", source, err)
	}
	return value, nil
}

func parseNetworkTotals(data []byte) (uint64, uint64, error) {
	var rxTotal uint64
	var txTotal uint64
	for _, line := range strings.Split(string(data), "\n") {
		name, counters, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "lo" {
			continue
		}
		fields := strings.Fields(counters)
		if len(fields) < 9 {
			continue
		}
		rx, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("parse receive bytes: %w", err)
		}
		tx, err := strconv.ParseUint(fields[8], 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("parse transmit bytes: %w", err)
		}
		rxTotal += rx
		txTotal += tx
	}
	return rxTotal, txTotal, nil
}
