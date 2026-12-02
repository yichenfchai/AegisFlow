//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processEntry struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
}

func processList(_ context.Context) (map[string]any, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("snapshot processes: %v", err)
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	processes := make([]processEntry, 0)
	if err = windows.Process32First(snapshot, &entry); err != nil {
		return nil, err
	}
	for {
		processes = append(processes, processEntry{
			PID:  int(entry.ProcessID),
			Name: windows.UTF16ToString(entry.ExeFile[:]),
		})
		if len(processes) >= 500 {
			break
		}
		if err = windows.Process32Next(snapshot, &entry); err != nil {
			break
		}
	}
	return map[string]any{"processes": processes}, nil
}

func processKill(_ context.Context, pid int) (map[string]any, error) {
	if pid == os.Getpid() {
		return nil, errSelfKill
	}
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return nil, fmt.Errorf("open process %d: %v", pid, err)
	}
	defer windows.CloseHandle(handle)
	if err = windows.TerminateProcess(handle, 1); err != nil {
		return nil, fmt.Errorf("terminate process %d: %v", pid, err)
	}
	return map[string]any{"pid": pid}, nil
}
