//go:build !windows

package main

import (
	"net/http"
	"time"
)

// runAsServiceIfNeeded is a no-op outside Windows; systemd launches the same
// foreground agent binary.
func runAsServiceIfNeeded(_ *http.Client, _ config, _ time.Duration) (bool, error) {
	return false, nil
}
