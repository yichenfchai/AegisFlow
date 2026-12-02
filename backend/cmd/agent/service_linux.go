//go:build linux

package main

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/yichenfchai/AegisFlow/backend/internal/hostcommand"
)

func serviceList(ctx context.Context) (map[string]any, error) {
	output, err := exec.CommandContext(ctx, "systemctl", "list-units", "--type=service", "--all", "--no-pager", "--no-legend", "--plain").Output()
	if err != nil {
		return nil, fmt.Errorf("systemctl list-units failed: %v", err)
	}
	services := make([]map[string]string, 0)
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		description := ""
		if len(fields) > 4 {
			description = strings.Join(fields[4:], " ")
		}
		services = append(services, map[string]string{
			"name":        fields[0],
			"load":        fields[1],
			"state":       fields[2],
			"subState":    fields[3],
			"description": description,
		})
		if len(services) >= 500 {
			break
		}
	}
	return map[string]any{"services": services}, nil
}

func serviceAction(ctx context.Context, kind, name string) (map[string]any, error) {
	var action string
	switch kind {
	case hostcommand.ServiceStart:
		action = "start"
	case hostcommand.ServiceStop:
		action = "stop"
	case hostcommand.ServiceRestart:
		action = "restart"
	default:
		return nil, fmt.Errorf("unsupported service action")
	}
	output, err := exec.CommandContext(ctx, "systemctl", action, name).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("systemctl %s %s failed: %s", action, name, trimError(string(output), 400))
	}
	return map[string]any{"name": name, "action": action}, nil
}
