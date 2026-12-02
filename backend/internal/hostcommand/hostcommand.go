// Package hostcommand defines the closed set of actions a host agent may
// execute. The control plane validates every payload with this package before
// queueing a command, and the agent validates the same payload again before
// running anything. No command accepts a shell string: each kind has a small
// typed payload built from fixed arguments.
package hostcommand

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"unicode/utf8"
)

var ErrValidation = errors.New("command validation failed")

const (
	ServiceList    = "service.list"
	ServiceStart   = "service.start"
	ServiceStop    = "service.stop"
	ServiceRestart = "service.restart"

	ProcessList = "process.list"
	ProcessKill = "process.kill"

	ContainerList    = "container.list"
	ContainerStart   = "container.start"
	ContainerStop    = "container.stop"
	ContainerRestart = "container.restart"
	ContainerLogs    = "container.logs"
)

const (
	MaxPayloadBytes = 32 << 10
	MaxLogTail      = 1000
	DefaultLogTail  = 200
)

var unitPattern = regexp.MustCompile(`^[A-Za-z0-9_@:.\-]{1,128}$`)
var containerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.\-]{0,127}$`)

// Kinds returns the complete allowlist. Order is stable for UI/help output.
func Kinds() []string {
	return []string{
		ServiceList, ServiceStart, ServiceStop, ServiceRestart,
		ProcessList, ProcessKill,
		ContainerList, ContainerStart, ContainerStop, ContainerRestart, ContainerLogs,
	}
}

func Allowed(kind string) bool {
	for _, candidate := range Kinds() {
		if candidate == kind {
			return true
		}
	}
	return false
}

type ServicePayload struct {
	Name string `json:"name"`
}

type ProcessPayload struct {
	PID int `json:"pid"`
}

type ContainerPayload struct {
	ID string `json:"id"`
}

type ContainerLogsPayload struct {
	ID   string `json:"id"`
	Tail int    `json:"tail"`
}

// Normalize validates the typed payload for kind and returns the canonical JSON
// object that is stored in host_commands.payload. Unknown fields, null, arrays
// and shell-like strings are rejected.
func Normalize(kind string, raw json.RawMessage) (json.RawMessage, error) {
	if !Allowed(kind) {
		return nil, fmt.Errorf("%w: unsupported command kind", ErrValidation)
	}
	if len(raw) > MaxPayloadBytes {
		return nil, fmt.Errorf("%w: payload is too large", ErrValidation)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, fmt.Errorf("%w: payload must be one JSON object", ErrValidation)
	}
	switch kind {
	case ServiceList, ProcessList, ContainerList:
		var empty map[string]json.RawMessage
		decoder := json.NewDecoder(bytes.NewReader(trimmed))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&empty); err != nil || len(empty) != 0 {
			return nil, fmt.Errorf("%w: %s expects an empty object", ErrValidation, kind)
		}
		return json.RawMessage(`{}`), nil
	case ServiceStart, ServiceStop, ServiceRestart:
		var payload ServicePayload
		if err := decodeStrict(trimmed, &payload); err != nil {
			return nil, err
		}
		if !unitPattern.MatchString(payload.Name) || len(payload.Name) > 128 || !utf8.ValidString(payload.Name) {
			return nil, fmt.Errorf("%w: service name contains unsupported characters", ErrValidation)
		}
		return marshalCanonical(payload)
	case ProcessKill:
		var payload ProcessPayload
		if err := decodeStrict(trimmed, &payload); err != nil {
			return nil, err
		}
		if payload.PID < 2 || payload.PID > 1<<31-1 {
			return nil, fmt.Errorf("%w: pid must be between 2 and 2147483647", ErrValidation)
		}
		return marshalCanonical(payload)
	case ContainerStart, ContainerStop, ContainerRestart:
		var payload ContainerPayload
		if err := decodeStrict(trimmed, &payload); err != nil {
			return nil, err
		}
		if !containerPattern.MatchString(payload.ID) {
			return nil, fmt.Errorf("%w: container id/name contains unsupported characters", ErrValidation)
		}
		return marshalCanonical(payload)
	case ContainerLogs:
		var payload ContainerLogsPayload
		if err := decodeStrict(trimmed, &payload); err != nil {
			return nil, err
		}
		if !containerPattern.MatchString(payload.ID) {
			return nil, fmt.Errorf("%w: container id/name contains unsupported characters", ErrValidation)
		}
		if payload.Tail == 0 {
			payload.Tail = DefaultLogTail
		}
		if payload.Tail < 10 || payload.Tail > MaxLogTail {
			return nil, fmt.Errorf("%w: tail must be between 10 and %d", ErrValidation, MaxLogTail)
		}
		return marshalCanonical(payload)
	default:
		return nil, fmt.Errorf("%w: unsupported command kind", ErrValidation)
	}
}

func decodeStrict(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("%w: %v", ErrValidation, err)
	}
	return nil
}

func marshalCanonical(value any) (json.RawMessage, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}
