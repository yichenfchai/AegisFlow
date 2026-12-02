//go:build windows

package main

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/yichenfchai/AegisFlow/backend/internal/hostcommand"
)

func serviceList(_ context.Context) (map[string]any, error) {
	manager, err := mgr.Connect()
	if err != nil {
		return nil, fmt.Errorf("connect to Windows service manager: %v", err)
	}
	defer manager.Disconnect()
	names, err := manager.ListServices()
	if err != nil {
		return nil, err
	}
	services := make([]map[string]string, 0, len(names))
	for _, name := range names {
		service, err := manager.OpenService(name)
		if err != nil {
			continue
		}
		status, queryErr := service.Query()
		display := name
		if config, configErr := service.Config(); configErr == nil && config.DisplayName != "" {
			display = config.DisplayName
		}
		service.Close()
		if queryErr != nil {
			continue
		}
		services = append(services, map[string]string{
			"name":        name,
			"displayName": display,
			"state":       serviceState(status.State),
		})
		if len(services) >= 500 {
			break
		}
	}
	return map[string]any{"services": services}, nil
}

func serviceAction(_ context.Context, kind, name string) (map[string]any, error) {
	manager, err := mgr.Connect()
	if err != nil {
		return nil, fmt.Errorf("connect to Windows service manager: %v", err)
	}
	defer manager.Disconnect()
	service, err := manager.OpenService(name)
	if err != nil {
		return nil, fmt.Errorf("open service %s: %v", name, err)
	}
	defer service.Close()
	switch kind {
	case hostcommand.ServiceStart:
		if err = service.Start(); err != nil {
			return nil, fmt.Errorf("start service %s: %v", name, err)
		}
		if err = waitServiceState(service, svc.Running); err != nil {
			return nil, err
		}
	case hostcommand.ServiceStop:
		if _, err = service.Control(svc.Stop); err != nil {
			return nil, fmt.Errorf("stop service %s: %v", name, err)
		}
		if err = waitServiceState(service, svc.Stopped); err != nil {
			return nil, err
		}
	case hostcommand.ServiceRestart:
		if _, err = service.Control(svc.Stop); err != nil {
			return nil, fmt.Errorf("stop service %s: %v", name, err)
		}
		if err = waitServiceState(service, svc.Stopped); err != nil {
			return nil, err
		}
		if err = service.Start(); err != nil {
			return nil, fmt.Errorf("start service %s: %v", name, err)
		}
		if err = waitServiceState(service, svc.Running); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported service action")
	}
	return map[string]any{"name": name, "action": kind}, nil
}

func waitServiceState(service *mgr.Service, wanted svc.State) error {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		status, err := service.Query()
		if err != nil {
			return err
		}
		if status.State == wanted {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("service did not reach %s within 20s", serviceState(wanted))
}

func serviceState(state svc.State) string {
	switch state {
	case svc.Stopped:
		return "stopped"
	case svc.StartPending:
		return "start_pending"
	case svc.StopPending:
		return "stop_pending"
	case svc.Running:
		return "running"
	case svc.ContinuePending:
		return "continue_pending"
	case svc.PausePending:
		return "pause_pending"
	case svc.Paused:
		return "paused"
	default:
		return "unknown"
	}
}
