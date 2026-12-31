//go:build !linux

package agent

import "syscall"

// Only Linux can do this. Elsewhere, killing slipway with SIGKILL leaves the app running.
func dieWithParent(*syscall.SysProcAttr, syscall.Signal) {}
