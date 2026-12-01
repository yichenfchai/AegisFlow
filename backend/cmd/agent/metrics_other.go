//go:build !linux && !windows

package main

func collectMetrics() map[string]any {
	return map[string]any{}
}
