//go:build linux

package utils

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestIsProcessAlive_Zombie(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }() // until then the process is a zombie

	deadline := time.Now().Add(10 * time.Second)
	for IsProcessAlive(cmd.Process.Pid) {
		if time.Now().After(deadline) {
			t.Fatal("a finished process that was not reaped is reported as alive")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
