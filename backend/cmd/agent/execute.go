package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/hostcommand"
)

const commandTimeout = 30 * time.Second

// executeCommand is the agent-side allowlist. It validates the payload again
// even though the control plane already did, so a compromised or stale control
// plane cannot inject an untyped action.
func executeCommand(ctx context.Context, command hostCommand) commandResult {
	normalized, err := hostcommand.Normalize(command.Kind, command.Payload)
	if err != nil {
		return commandResult{Status: "failed", Error: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	var result map[string]any
	switch command.Kind {
	case hostcommand.ServiceList:
		result, err = serviceList(ctx)
	case hostcommand.ServiceStart, hostcommand.ServiceStop, hostcommand.ServiceRestart:
		var payload hostcommand.ServicePayload
		if err = json.Unmarshal(normalized, &payload); err == nil {
			result, err = serviceAction(ctx, command.Kind, payload.Name)
		}
	case hostcommand.ProcessList:
		result, err = processList(ctx)
	case hostcommand.ProcessKill:
		var payload hostcommand.ProcessPayload
		if err = json.Unmarshal(normalized, &payload); err == nil {
			result, err = processKill(ctx, payload.PID)
		}
	case hostcommand.ContainerList:
		result, err = containerList(ctx)
	case hostcommand.ContainerStart, hostcommand.ContainerStop, hostcommand.ContainerRestart:
		var payload hostcommand.ContainerPayload
		if err = json.Unmarshal(normalized, &payload); err == nil {
			result, err = containerAction(ctx, command.Kind, payload.ID)
		}
	case hostcommand.ContainerLogs:
		var payload hostcommand.ContainerLogsPayload
		if err = json.Unmarshal(normalized, &payload); err == nil {
			result, err = containerLogs(ctx, payload.ID, payload.Tail)
		}
	default:
		err = fmt.Errorf("unsupported command kind %q", command.Kind)
	}
	if err != nil {
		return commandResult{Status: "failed", Error: trimError(err.Error(), 500)}
	}
	if result == nil {
		result = map[string]any{}
	}
	return commandResult{Status: "succeeded", Result: result}
}

func trimError(value string, max int) string {
	value = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, value)
	value = strings.TrimSpace(value)
	if len(value) <= max {
		return value
	}
	return value[:max]
}
