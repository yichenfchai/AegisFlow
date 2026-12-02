//go:build linux || windows

package main

import "errors"

var errSelfKill = errors.New("refusing to kill the agent process")
