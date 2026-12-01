//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func collectMetrics() map[string]any {
	metrics := map[string]any{
		"cpuPercent":  cpuPercent(),
		"collectedAt": time.Now().Unix(),
	}
	if used, total, ok := memoryMetrics(); ok {
		metrics["memoryUsedBytes"] = used
		metrics["memoryTotalBytes"] = total
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/", &stat); err == nil {
		total := stat.Blocks * uint64(stat.Bsize)
		free := stat.Bavail * uint64(stat.Bsize)
		metrics["diskUsedBytes"] = total - free
		metrics["diskTotalBytes"] = total
	}
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) > 0 {
			if load, err := strconv.ParseFloat(fields[0], 64); err == nil {
				metrics["load1"] = load
			}
		}
	}
	if data, err := os.ReadFile("/proc/uptime"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) > 0 {
			if uptime, err := strconv.ParseFloat(fields[0], 64); err == nil {
				metrics["uptimeSeconds"] = uint64(uptime)
			}
		}
	}
	metrics["processCount"] = processCount()
	return metrics
}

func cpuPercent() float64 {
	first, ok := readCPUStat()
	if !ok {
		return 0
	}
	time.Sleep(150 * time.Millisecond)
	second, ok := readCPUStat()
	if !ok || second.total <= first.total {
		return 0
	}
	idle := float64(second.idle - first.idle)
	total := float64(second.total - first.total)
	percent := (total - idle) / total * 100
	if percent < 0 {
		return 0
	}
	return percent
}

type cpuStat struct {
	idle  uint64
	total uint64
}

func readCPUStat() (cpuStat, bool) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuStat{}, false
	}
	line := strings.SplitN(string(data), "\n", 2)[0]
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return cpuStat{}, false
	}
	var values []uint64
	for _, field := range fields[1:] {
		value, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return cpuStat{}, false
		}
		values = append(values, value)
	}
	var total uint64
	for _, value := range values {
		total += value
	}
	idle := values[3]
	if len(values) > 4 {
		idle += values[4]
	}
	return cpuStat{idle: idle, total: total}, true
}

func memoryMetrics() (uint64, uint64, bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	var totalKB, availableKB uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			totalKB = value
		case "MemAvailable:":
			availableKB = value
		}
	}
	if totalKB == 0 {
		return 0, 0, false
	}
	return (totalKB - availableKB) * 1024, totalKB * 1024, true
}

func processCount() int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		if entry.IsDir() && isDigits(entry.Name()) {
			count++
		}
	}
	return count
}

func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
