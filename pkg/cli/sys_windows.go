//go:build windows

package cli

import (
	"os"
	"os/exec"
	"syscall"
)

func setupDaemon(cmd *exec.Cmd) {
	// Detached from the console of its parent, the daemon neither receives the
	// Ctrl+C pressed in that terminal nor dies when the terminal is closed.
	const detachedProcess = 0x00000008
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | detachedProcess,
	}
}

func getTerminateSignal() os.Signal {
	// Windows does not have SIGTERM; os.Interrupt is the standard cross-platform graceful signal.
	return os.Interrupt
}
