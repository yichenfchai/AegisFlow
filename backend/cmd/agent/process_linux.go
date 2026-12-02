//go:build linux

package main

import (
	"context"
	"os"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

type processEntry struct {
	PID         int    `json:"pid"`
	Name        string `json:"name"`
	State       string `json:"state"`
	MemoryBytes uint64 `json:"memoryBytes"`
}

func processList(_ context.Context) (map[string]any, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	processes := make([]processEntry, 0)
	for _, entry := range entries {
		if !entry.IsDir() || !isNumeric(entry.Name()) {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		name, _ := os.ReadFile("/proc/" + entry.Name() + "/comm")
		stat, _ := os.ReadFile("/proc/" + entry.Name() + "/stat")
		fields := strings.Fields(string(stat))
		state := ""
		var memory uint64
		if len(fields) > 23 {
			state = fields[2]
			if rss, err := strconv.ParseUint(fields[23], 10, 64); err == nil {
				memory = rss * uint64(os.Getpagesize())
			}
		}
		processes = append(processes, processEntry{
			PID:         pid,
			Name:        strings.TrimSpace(string(name)),
			State:       state,
			MemoryBytes: memory,
		})
	}
	sort.Slice(processes, func(i, j int) bool {
		if processes[i].MemoryBytes == processes[j].MemoryBytes {
			return processes[i].PID < processes[j].PID
		}
		return processes[i].MemoryBytes > processes[j].MemoryBytes
	})
	if len(processes) > 200 {
		processes = processes[:200]
	}
	return map[string]any{"processes": processes}, nil
}

func processKill(_ context.Context, pid int) (map[string]any, error) {
	if pid == os.Getpid() {
		return nil, errSelfKill
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return nil, err
	}
	return map[string]any{"pid": pid}, nil
}

func isNumeric(value string) bool {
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
