//go:build integration

// Package integration checks against a real Docker daemon that every fault is
// reverted on every way a run can end. Run it with:
//
//	go test -tags integration ./tests/integration
//
// ENTROPY_BINARY selects an already built binary instead of the current source.
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const image = "entropy-integration-target"

var (
	binary     string
	targetSeqs atomic.Int64
)

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "entropy-integration")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer func() { _ = os.RemoveAll(dir) }()

		binary = filepath.Join(dir, "entropy")
		if runtime.GOOS == "windows" {
			binary += ".exe"
		}
		if prebuilt := os.Getenv("ENTROPY_BINARY"); prebuilt != "" {
			binary = prebuilt
		} else if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/entropy").CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build failed: %v\n%s", err, out)
			return 1
		}

		build := exec.Command("docker", "build", "-q", "-t", image, "-")
		build.Stdin = strings.NewReader("FROM alpine:3\nRUN apk add --no-cache iproute2-tc\n")
		if out, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "building the target image failed: %v\n%s", err, out)
			return 1
		}
		return m.Run()
	}())
}

// target is one container that faults are injected into.
type target struct {
	name string
	dir  string // working directory of the entropy processes
}

func newTarget(t *testing.T, runArgs ...string) *target {
	t.Helper()
	name := fmt.Sprintf("entropy-it-%d-%d", os.Getpid(), targetSeqs.Add(1))
	args := append([]string{"run", "-d", "--init", "--name", name, "--cap-add", "NET_ADMIN"}, runArgs...)
	docker(t, append(args, image, "sleep", "3600")...)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	return &target{name: name, dir: t.TempDir()}
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

type state struct {
	Status     string
	NanoCPUs   int64
	CPUQuota   int64
	Memory     int64
	MemorySwap int64
	Netem      bool
}

var hostMemory = sync.OnceValue(func() int64 {
	var total int64
	out, _ := exec.Command("docker", "info", "-f", "{{.MemTotal}}").Output()
	_, _ = fmt.Sscan(string(out), &total)
	return total
})

func (c *target) state(t *testing.T) state {
	t.Helper()
	var info []struct {
		State      struct{ Status string }
		HostConfig struct{ NanoCpus, CpuQuota, Memory, MemorySwap int64 }
	}
	if err := json.Unmarshal([]byte(docker(t, "inspect", c.name)), &info); err != nil {
		t.Fatal(err)
	}
	h := info[0].HostConfig
	s := state{info[0].State.Status, h.NanoCpus, h.CpuQuota, h.Memory, h.MemorySwap, false}
	if s.CPUQuota < 0 {
		s.CPUQuota = 0 // -1 and 0 both mean "no quota"
	}
	if s.Memory >= hostMemory() {
		s.Memory, s.MemorySwap = 0, 0 // a limit of all memory is no limit
	}
	if s.Status == "running" {
		// An exec that arrives while the container is being paused hangs.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "docker", "exec", c.name, "tc", "qdisc", "show", "dev", "eth0").Output()
		if err != nil {
			return c.state(t) // the container went down or was paused in the meantime
		}
		s.Netem = strings.Contains(string(out), "netem")
	}
	return s
}

func (c *target) waitFor(t *testing.T, what string, timeout time.Duration, ok func(state) bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		s := c.state(t)
		if ok(s) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s, state is %+v", what, s)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (c *target) entropy(args ...string) *exec.Cmd {
	cmd := exec.Command(binary, args...)
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "ENTROPY_REGISTRY_PATH="+filepath.Join(c.dir, "registry.json"))
	return cmd
}

func (c *target) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// scenario writes a scenario that injects the action and then runs the steps.
func (c *target) scenario(t *testing.T, name, action, steps string) {
	c.write(t, name, fmt.Sprintf("name: rollback\nhypothesis: rolled back\nsteps:\n  - inject:\n      target: %s\n      action: %s\n%s", c.name, action, steps))
}

// daemonConfig writes a chaos.yaml that injects the action exactly once.
func (c *target) daemonConfig(t *testing.T, action string) {
	c.write(t, "chaos.yaml", fmt.Sprintf(
		"interval: 1\ntargets: [%s]\nactions:\n  - %s\nsafety: {max_down: 1, cooldown: 600, dry_run: false}\n", c.name, action))
}

func (c *target) assertNoOpenFaults(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.dir, "registry.json"))
	if err != nil {
		t.Fatalf("no fault registry was written: %v", err)
	}
	var reg struct {
		Records []struct {
			FaultType string `json:"fault_type"`
			Reverted  bool   `json:"reverted"`
		} `json:"records"`
	}
	if err := json.Unmarshal(data, &reg); err != nil {
		t.Fatal(err)
	}
	for _, r := range reg.Records {
		if !r.Reverted {
			t.Errorf("the %s record is still open", r.FaultType)
		}
	}
}

// assertExit checks the exit code of a finished command.
func assertExit(t *testing.T, err error, want int, output string) {
	t.Helper()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	if code != want {
		t.Errorf("exit code %d, want %d\n%s", code, want, output)
	}
}

var limited = []string{"--cpus", "0.5", "--memory", "256m", "--memory-swap", "512m"}

var faults = []struct {
	name    string
	action  string
	runArgs []string // of the container
}{
	{"stop", "{name: stop}", nil},
	{"pause", "{name: pause}", nil},
	{"delay", "{name: delay, latency_ms: 200}", nil},
	{"loss", "{name: loss, loss_percent: 30}", nil},
	{"cpu", "{name: limit_cpu, cpus: 0.1}", nil},
	{"cpu-had-limit", "{name: limit_cpu, cpus: 0.1}", limited},
	{"cpu-had-quota", "{name: limit_cpu, cpus: 0.1}", []string{"--cpu-quota", "30000"}},
	{"memory", "{name: limit_memory, memory_mb: 32}", nil},
	{"memory-had-limit", "{name: limit_memory, memory_mb: 32}", limited},
}

// exits are the ways a run can end. Each function returns after the point at
// which the fault has to be gone.
var exits = []struct {
	name string
	run  func(t *testing.T, c *target, action string, injected func())
}{
	{"success", func(t *testing.T, c *target, action string, _ func()) {
		c.scenario(t, "s.yaml", action, "  - wait: 1s\n")
		out, err := c.entropy("scenario", "run", "s.yaml").CombinedOutput()
		assertExit(t, err, 0, string(out))
	}},
	{"failed-probe", func(t *testing.T, c *target, action string, _ func()) {
		// Nothing listens on port 1.
		c.scenario(t, "s.yaml", action, "  - probe: {type: tcp, host_port: \"127.0.0.1:1\", timeout: 1}\n")
		out, err := c.entropy("scenario", "run", "s.yaml").CombinedOutput()
		assertExit(t, err, 1, string(out))
	}},
	{"interrupt", func(t *testing.T, c *target, action string, injected func()) {
		c.scenario(t, "s.yaml", action, "  - wait: 1m\n")
		assertExit(t, runInterrupted(t, c, injected, "scenario", "run", "s.yaml"), 130, "")
	}},
	{"daemon-interrupt", func(t *testing.T, c *target, action string, injected func()) {
		c.daemonConfig(t, action)
		assertExit(t, runInterrupted(t, c, injected, "start"), 0, "")
	}},
	{"kill-then-cleanup", func(t *testing.T, c *target, action string, injected func()) {
		c.scenario(t, "s.yaml", action, "  - wait: 1m\n")
		kill(t, c, injected)
		out, err := c.entropy("cleanup").CombinedOutput()
		assertExit(t, err, 0, string(out))
	}},
	{"kill-then-next-run", func(t *testing.T, c *target, action string, injected func()) {
		c.scenario(t, "s.yaml", action, "  - wait: 1m\n")
		kill(t, c, injected)
		c.scenario(t, "s.yaml", action, "  - wait: 0s\n")
		out, err := c.entropy("scenario", "run", "s.yaml").CombinedOutput()
		assertExit(t, err, 0, string(out))
	}},
	{"daemon-stop", func(t *testing.T, c *target, action string, injected func()) {
		c.daemonConfig(t, action)
		if out, err := c.entropy("start", "--detach").CombinedOutput(); err != nil {
			t.Fatalf("start: %v\n%s", err, out)
		}
		injected()
		out, err := c.entropy("stop").CombinedOutput()
		assertExit(t, err, 0, string(out))
	}},
	{"inject-duration", func(t *testing.T, c *target, action string, _ func()) {
		args := []string{"inject", "--skip-validation", "--duration", "1"}
		args = append(args, strings.Fields(strings.NewReplacer(
			"{name: ", "", "}", "", ", latency_ms: ", " --latency ", ", loss_percent: ", " --loss ",
			", cpus: ", " --cpu ", ", memory_mb: ", " --memory ").Replace(action))...)
		out, err := c.entropy(append(args, c.name)...).CombinedOutput()
		assertExit(t, err, 0, string(out))
	}},
}

// runInterrupted starts entropy, presses Ctrl+C once the fault is active and
// returns the result of the process.
func runInterrupted(t *testing.T, c *target, injected func(), args ...string) error {
	t.Helper()
	cmd := c.entropy(args...)
	prepareInterrupt(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	injected()
	if err := interrupt(cmd); err != nil {
		t.Fatalf("could not interrupt entropy: %v", err)
	}
	return cmd.Wait()
}

func kill(t *testing.T, c *target, injected func()) {
	t.Helper()
	cmd := c.entropy("scenario", "run", "s.yaml")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	injected()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

func TestRollback(t *testing.T) {
	for _, e := range exits {
		for _, f := range faults {
			t.Run(e.name+"/"+f.name, func(t *testing.T) {
				t.Parallel()
				c := newTarget(t, f.runArgs...)
				before := c.state(t)

				e.run(t, c, f.action, func() {
					c.waitFor(t, "the fault is active", 30*time.Second, func(s state) bool { return s != before })
				})

				if after := c.state(t); after != before {
					t.Errorf("not reverted\nbefore: %+v\nafter:  %+v", before, after)
				}
				c.assertNoOpenFaults(t)
			})
		}
	}
}

// A paused container cannot execute tc, so the order of the rollback matters.
func TestRollback_SeveralFaultsOnOneTarget(t *testing.T) {
	t.Parallel()
	c := newTarget(t)
	before := c.state(t)
	inject := "  - inject:\n      target: " + c.name + "\n      action: "
	c.scenario(t, "s.yaml", "{name: delay, latency_ms: 100}",
		inject+"{name: limit_cpu, cpus: 0.1}\n"+inject+"{name: limit_memory, memory_mb: 32}\n"+inject+"{name: pause}\n")
	out, err := c.entropy("scenario", "run", "s.yaml").CombinedOutput()
	assertExit(t, err, 0, string(out))
	if after := c.state(t); after != before {
		t.Errorf("not reverted\nbefore: %+v\nafter:  %+v", before, after)
	}
	c.assertNoOpenFaults(t)
}

// Cleanup must only touch what Entropy changed.
func TestCleanup_LeavesOtherContainersAlone(t *testing.T) {
	t.Parallel()
	c := newTarget(t)
	docker(t, "pause", c.name)
	out, err := c.entropy("cleanup").CombinedOutput()
	assertExit(t, err, 0, string(out))
	if s := c.state(t); s.Status != "paused" {
		t.Errorf("cleanup changed a container that Entropy never touched, it is now %s", s.Status)
	}
}

// With max_down 1 the engine used to stall after the first stop.
func TestDaemon_KeepsInjectingAtMaxDown(t *testing.T) {
	t.Parallel()
	c := newTarget(t)
	c.write(t, "chaos.yaml", fmt.Sprintf(
		"interval: 1\ntargets: [%s]\nactions: [{name: pause}]\nsafety: {max_down: 1, cooldown: 1, dry_run: false}\n", c.name))
	if out, err := c.entropy("start", "--detach").CombinedOutput(); err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	for i := 0; i < 2; i++ {
		c.waitFor(t, "the target is paused", 30*time.Second, func(s state) bool { return s.Status == "paused" })
		c.waitFor(t, "the target is back", 30*time.Second, func(s state) bool { return s.Status == "running" })
	}
	out, err := c.entropy("stop").CombinedOutput()
	assertExit(t, err, 0, string(out))
	if s := c.state(t); s.Status != "running" {
		t.Errorf("the target is %s after the daemon stopped", s.Status)
	}
}
