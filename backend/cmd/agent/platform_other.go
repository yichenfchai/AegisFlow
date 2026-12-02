//go:build !linux && !windows

package main

import (
	"context"
	"errors"
)

var errSelfKill = errors.New("refusing to kill the agent process")

func serviceList(_ context.Context) (map[string]any, error) {
	return nil, errors.New("service management is not supported on this platform")
}

func serviceAction(_ context.Context, _, _ string) (map[string]any, error) {
	return nil, errors.New("service management is not supported on this platform")
}

func processList(_ context.Context) (map[string]any, error) {
	return nil, errors.New("process management is not supported on this platform")
}

func processKill(_ context.Context, _ int) (map[string]any, error) {
	return nil, errors.New("process management is not supported on this platform")
}
