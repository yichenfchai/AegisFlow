//go:build windows

package main

import (
	"context"
	"net/http"
	"time"

	"golang.org/x/sys/windows/svc"
)

type agentWindowsService struct {
	client   *http.Client
	cfg      config
	interval time.Duration
}

// runAsServiceIfNeeded detects an SCM launch, reports service state and runs the
// same outbound heartbeat loop until the service is stopped.
func runAsServiceIfNeeded(client *http.Client, cfg config, interval time.Duration) (bool, error) {
	isService, err := svc.IsWindowsService()
	if err != nil || !isService {
		return false, err
	}
	handler := &agentWindowsService{client: client, cfg: cfg, interval: interval}
	if err = svc.Run("AegisFlowAgent", handler); err != nil {
		return true, err
	}
	return true, nil
}

func (s *agentWindowsService) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAgent(ctx, s.client, s.cfg, s.interval)
	}()
	changes <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for request := range requests {
		switch request.Cmd {
		case svc.Interrogate:
			changes <- request.CurrentStatus
		case svc.Stop, svc.Shutdown:
			changes <- svc.Status{State: svc.StopPending}
			cancel()
			<-done
			return false, 0
		}
	}
	cancel()
	<-done
	return false, 0
}
