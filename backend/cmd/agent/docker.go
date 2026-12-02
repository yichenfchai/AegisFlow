package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"github.com/yichenfchai/AegisFlow/backend/internal/hostcommand"
)

const maxContainerLogBytes = 64 << 10

// runDockerCLI runs the fixed docker CLI with arguments that never come from a
// shell. The agent requires docker-cli on the host; the Engine API is a later
// improvement, not a reason to accept a shell string.
func runDockerCLI(ctx context.Context, args ...string) ([]byte, error) {
	path, err := exec.LookPath("docker")
	if err != nil {
		return nil, fmt.Errorf("docker CLI is not available on this host")
	}
	command := exec.CommandContext(ctx, path, args...)
	output, err := command.CombinedOutput()
	if len(output) > 2<<20 {
		output = output[:2<<20]
	}
	if err != nil {
		return nil, fmt.Errorf("docker %s failed: %s", args[0], trimError(string(output), 400))
	}
	return output, nil
}

func containerList(ctx context.Context) (map[string]any, error) {
	output, err := runDockerCLI(ctx, "ps", "-a", "--no-trunc", "--format", "{{json .}}")
	if err != nil {
		return nil, err
	}
	containers := make([]map[string]string, 0)
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry map[string]string
		if err = json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		containers = append(containers, map[string]string{
			"id":     entry["ID"],
			"name":   entry["Names"],
			"image":  entry["Image"],
			"state":  entry["State"],
			"status": entry["Status"],
		})
		if len(containers) >= 500 {
			break
		}
	}
	return map[string]any{"containers": containers}, nil
}

func containerAction(ctx context.Context, kind, id string) (map[string]any, error) {
	var action string
	switch kind {
	case hostcommand.ContainerStart:
		action = "start"
	case hostcommand.ContainerStop:
		action = "stop"
	case hostcommand.ContainerRestart:
		action = "restart"
	default:
		return nil, fmt.Errorf("unsupported container action")
	}
	if _, err := runDockerCLI(ctx, action, id); err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "action": action}, nil
}

func containerLogs(ctx context.Context, id string, tail int) (map[string]any, error) {
	output, err := runDockerCLI(ctx, "logs", "--tail", fmt.Sprintf("%d", tail), id)
	if err != nil {
		return nil, err
	}
	if len(output) > maxContainerLogBytes {
		output = output[len(output)-maxContainerLogBytes:]
	}
	return map[string]any{"id": id, "tail": tail, "logs": string(output)}, nil
}
