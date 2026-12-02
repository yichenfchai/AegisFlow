//go:build windows

package main

import (
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func collectMetrics() map[string]any {
	metrics := map[string]any{
		"collectedAt": time.Now().Unix(),
		"os":          runtime.GOOS,
	}
	if used, total, ok := memoryMetrics(); ok {
		metrics["memoryUsedBytes"] = used
		metrics["memoryTotalBytes"] = total
	}
	if used, total, ok := diskMetrics(`C:\`); ok {
		metrics["diskUsedBytes"] = used
		metrics["diskTotalBytes"] = total
	}
	return metrics
}

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func memoryMetrics() (uint64, uint64, bool) {
	status := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	kernel32 := windows.NewLazySystemDLL("kernel32.dll")
	result, _, _ := kernel32.NewProc("GlobalMemoryStatusEx").Call(uintptr(unsafe.Pointer(&status)))
	if result == 0 || status.TotalPhys == 0 {
		return 0, 0, false
	}
	return status.TotalPhys - status.AvailPhys, status.TotalPhys, true
}

func diskMetrics(root string) (uint64, uint64, bool) {
	path, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return 0, 0, false
	}
	var freeAvailable, total, totalFree uint64
	kernel32 := windows.NewLazySystemDLL("kernel32.dll")
	result, _, _ := kernel32.NewProc("GetDiskFreeSpaceExW").Call(
		uintptr(unsafe.Pointer(path)),
		uintptr(unsafe.Pointer(&freeAvailable)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if result == 0 || total == 0 {
		return 0, 0, false
	}
	return total - totalFree, total, true
}
