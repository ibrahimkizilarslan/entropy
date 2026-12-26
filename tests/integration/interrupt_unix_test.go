//go:build integration && !windows

package integration

import (
	"os"
	"os/exec"
)

func prepareInterrupt(*exec.Cmd) {}

// interrupt does what Ctrl+C in a terminal does.
func interrupt(cmd *exec.Cmd) error {
	return cmd.Process.Signal(os.Interrupt)
}
