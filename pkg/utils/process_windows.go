//go:build windows

package utils

import "syscall"

const (
	processQueryLimitedInformation = 0x1000
	stillActive                    = 259
)

// IsProcessAlive reports whether a process with the given PID is running.
//
// os.FindProcess is not enough on Windows: it also succeeds for a process that
// has exited while some other program still holds a handle to it.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		// Access denied means the process exists but belongs to someone else.
		return err == syscall.ERROR_ACCESS_DENIED
	}
	defer func() { _ = syscall.CloseHandle(h) }()

	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}
