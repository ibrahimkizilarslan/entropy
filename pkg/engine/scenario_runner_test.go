package engine

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/config"
)

func TestScenarioRunner_Run_Success(t *testing.T) {
	mock := NewMockRuntime()

	// Create a simple scenario config
	cfg := &config.ScenarioConfig{
		Name:       "Test Scenario",
		Hypothesis: "System survives stop action",
		Steps: []config.ScenarioStep{
			{
				Type:   "inject",
				Target: "service-a",
				Action: &config.ActionSpec{Name: "stop"},
			},
		},
	}

	logs := []string{}
	logCb := func(msg string) {
		logs = append(logs, msg)
	}

	runner := NewScenarioRunner(cfg, "docker", logCb)
	runner.runtime = mock // Inject mock runtime

	result := runner.Run()

	if !result.Success {
		t.Errorf("Expected scenario to succeed, got error: %s", result.Error)
	}
	if result.ExecutedSteps != 1 {
		t.Errorf("Expected 1 executed step, got %d", result.ExecutedSteps)
	}

	// Check if mock was called correctly
	if mock.CallCount("StopContainer") != 1 {
		t.Errorf("Expected 1 StopContainer call, got %d", mock.CallCount("StopContainer"))
	}

	// Check logs
	logStr := strings.Join(logs, "\n")
	if !strings.Contains(logStr, "Running Scenario: Test Scenario") {
		t.Error("Expected log output to contain scenario name")
	}
}

func TestScenarioRunner_RevertAll(t *testing.T) {
	mock := NewMockRuntime()
	runner := NewScenarioRunner(&config.ScenarioConfig{Name: "Test Revert"}, "docker", nil)
	runner.runtime = mock

	if err := runner.RevertAll(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if mock.CallCount("CleanupAll") != 1 || mock.CallCount("Close") != 1 {
		t.Errorf("expected one CleanupAll and one Close call, got %v", mock.Calls)
	}

	mock.CleanupErr = errors.New("daemon unavailable")
	if err := runner.RevertAll(); err == nil {
		t.Error("a failed rollback must be reported")
	}
}

// The runtime must still be open when the rollback runs.
func TestScenarioRunner_RunLeavesRuntimeOpen(t *testing.T) {
	mock := NewMockRuntime()
	runner := NewScenarioRunner(&config.ScenarioConfig{Name: "Open"}, "docker", nil)
	runner.runtime = mock
	runner.Run()
	if mock.CallCount("Close") != 0 {
		t.Error("Run closed the runtime before the rollback")
	}
}

func TestScenarioRunner_CancelInterruptsWait(t *testing.T) {
	runner := NewScenarioRunner(&config.ScenarioConfig{
		Name:  "Cancel",
		Steps: []config.ScenarioStep{{Type: "wait", DurationS: 60}},
	}, "docker", nil)
	runner.runtime = NewMockRuntime()

	done := make(chan ScenarioResult, 1)
	go func() { done <- runner.Run() }()
	runner.Cancel()
	select {
	case res := <-done:
		if res.Success {
			t.Error("a cancelled scenario must not succeed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after Cancel")
	}
}

func TestScenarioRunner_Run_ProbeFailure(t *testing.T) {
	mock := NewMockRuntime()

	cfg := &config.ScenarioConfig{
		Name: "Probe Failure Test",
		Steps: []config.ScenarioStep{
			{
				Type: "probe",
				Probe: &config.ProbeSpec{
					Type:    "exec",
					Target:  "service-a",
					Command: "ls -la",
				},
			},
		},
	}

	// Configure mock to fail the exec command
	mock.ExecExit = 1

	runner := NewScenarioRunner(cfg, "docker", nil)
	runner.runtime = mock

	result := runner.Run()

	if result.Success {
		t.Error("Expected scenario to fail due to probe failure")
	}
	if result.ProbesTotal != 1 {
		t.Errorf("Expected 1 probe total, got %d", result.ProbesTotal)
	}
	if result.ProbesPassed != 0 {
		t.Errorf("Expected 0 probes passed, got %d", result.ProbesPassed)
	}
}
