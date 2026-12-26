//go:build !windows

package utils

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"syscall"
)

// IsProcessAlive reports whether a process with the given PID is running.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	return !isZombie(pid)
}

// isZombie reports whether the process has exited but was not reaped by its
// parent yet. That state can last forever inside a container whose first
// process is not an init system. Always false where /proc is not available.
func isZombie(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// Format: pid (name) state ...; the name itself may contain parentheses.
	i := bytes.LastIndexByte(stat, ')')
	return i >= 0 && bytes.HasPrefix(stat[i+1:], []byte(" Z"))
}
