package engine

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/config"
)

// DefaultStepTimeout is the maximum time a single inject or probe step can take
// before being cancelled. This prevents indefinite hangs from stuck API calls.
const DefaultStepTimeout = 60 * time.Second

// rollbackTimeout bounds a whole rollback, so that an unresponsive container
// runtime cannot keep the process alive forever.
const rollbackTimeout = 2 * time.Minute

type ScenarioResult struct {
	Success           bool
	ProbesPassed      int
	ProbesTotal       int
	SteadyStatePassed int
	SteadyStateTotal  int
	ExecutedSteps     int
	TotalSteps        int
	Error             string
	SteadyStateError  string
}

type ScenarioRunner struct {
	config      *config.ScenarioConfig
	logCb       func(string)
	runtime     ContainerRuntime
	runtimeType string
	ctx         context.Context
	cancel      context.CancelFunc
}

func NewScenarioRunner(cfg *config.ScenarioConfig, runtimeType string, logCb func(string)) *ScenarioRunner {
	if logCb == nil {
		logCb = func(string) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &ScenarioRunner{
		config:      cfg,
		logCb:       logCb,
		runtimeType: runtimeType,
		ctx:         ctx,
		cancel:      cancel,
	}
}

// Cancel makes Run return as soon as possible. The caller still has to call
// RevertAll once Run has returned.
func (r *ScenarioRunner) Cancel() {
	r.cancel()
}

// injectTargets lists the targets that the scenario injects faults into.
func (r *ScenarioRunner) injectTargets() []string {
	var targets []string
	for _, step := range r.config.Steps {
		if step.Type == "inject" {
			targets = append(targets, step.Target)
		}
	}
	return targets
}

// Run executes the scenario. Injected faults stay in place when it returns;
// the caller must call RevertAll afterwards, whatever the result is.
func (r *ScenarioRunner) Run() ScenarioResult {
	res := ScenarioResult{
		TotalSteps: len(r.config.Steps),
		Success:    true,
	}

	r.logCb(fmt.Sprintf("Running Scenario: %s", r.config.Name))
	if r.config.Hypothesis != "" {
		r.logCb(fmt.Sprintf("Hypothesis: %s", r.config.Hypothesis))
	}

	if r.runtime == nil {
		dc, err := GetRuntime(r.runtimeType, nil)
		if err != nil {
			res.Success = false
			res.Error = fmt.Sprintf("failed to connect to %s: %v", r.runtimeType, err)
			return res
		}
		r.runtime = dc

		reg, err := AttachRegistry(dc)
		if err != nil {
			r.logCb(fmt.Sprintf("[Warning] Fault registry unavailable, faults will not survive a crash: %v", err))
		} else {
			// An earlier run may have been killed before it could roll back.
			for _, rec := range reg.RecoverOrphans(r.ctx, RuntimeName(r.runtimeType), r.injectTargets(), false, dc, os.Getenv("ENTROPY_NET_INTERFACE")) {
				if rec.Err != nil {
					res.Success = false
					res.Error = fmt.Sprintf("a fault from an earlier run is still active on '%s' (%s): %v", rec.Target, rec.FaultType, rec.Err)
					return res
				}
				r.logCb(fmt.Sprintf("[System] Reverted leftover %s on %s from an earlier run", rec.FaultType, rec.Target))
			}
		}
	}

	// 2A: Pre-scenario steady-state check
	if len(r.config.SteadyState) > 0 {
		r.logCb("\nVerifying Pre-scenario Steady-State...")
		res.SteadyStateTotal = len(r.config.SteadyState)
		if err := EvaluateSteadyState(r.config.SteadyState); err != nil {
			res.Success = false
			res.SteadyStateError = err.Error()
			r.logCb(fmt.Sprintf("❌ Pre-scenario Steady-State check failed: %v", err))
			return res
		}
		r.logCb("✅ Pre-scenario Steady-State verified.")
	}

	for i, step := range r.config.Steps {
		// Check if the scenario has been cancelled (e.g. via Ctrl+C)
		select {
		case <-r.ctx.Done():
			res.Success = false
			res.Error = "scenario cancelled"
			return res
		default:
		}

		res.ExecutedSteps++
		r.logCb(fmt.Sprintf("\nStep %d/%d: %s", i+1, res.TotalSteps, step.Type))

		if step.Type == "wait" {
			r.logCb(fmt.Sprintf("Waiting for %ds...", step.DurationS))
			// Use a select so that wait steps can be cancelled
			select {
			case <-time.After(time.Duration(step.DurationS) * time.Second):
			case <-r.ctx.Done():
				res.Success = false
				res.Error = "scenario cancelled during wait"
				return res
			}
		} else if step.Type == "inject" {
			actionName := step.Action.Name
			r.logCb(fmt.Sprintf("Injecting %s into %s", actionName, step.Target))

			// Create a per-step context with timeout to prevent indefinite hangs
			stepCtx, stepCancel := context.WithTimeout(r.ctx, DefaultStepTimeout)
			info, err := Dispatch(stepCtx, *step.Action, r.runtime, step.Target)
			stepCancel()

			if err != nil {
				res.Success = false
				res.Error = fmt.Sprintf("injection failed: %v", err)
				r.logCb(fmt.Sprintf("❌ %s", res.Error))
				return res
			}
			r.logCb(fmt.Sprintf("✅ Container status: %s", info.Status))
		} else if step.Type == "probe" {
			res.ProbesTotal++

			probeTarget := step.Probe.URL
			if step.Probe.Type == "tcp" {
				probeTarget = step.Probe.HostPort
			} else if step.Probe.Type == "exec" {
				probeTarget = fmt.Sprintf("exec '%s' on %s", step.Probe.Command, step.Probe.Target)
			}
			r.logCb(fmt.Sprintf("Probing %s", probeTarget))

			probeRes := RunProbeWithContext(r.ctx, step.Probe, r.runtime)
			if probeRes.Success {
				res.ProbesPassed++
				r.logCb(fmt.Sprintf("✅ %s", probeRes.Message))
			} else {
				res.Success = false
				res.Error = fmt.Sprintf("probe failed: %s", probeRes.Message)
				r.logCb(fmt.Sprintf("❌ %s", res.Error))
				return res
			}
		}
	}

	// 2A: Post-scenario steady-state check
	if len(r.config.SteadyState) > 0 {
		r.logCb("\nVerifying Post-scenario Steady-State...")
		if err := EvaluateSteadyState(r.config.SteadyState); err != nil {
			res.Success = false
			res.SteadyStateError = err.Error()
			r.logCb(fmt.Sprintf("❌ Post-scenario Steady-State check failed: %v", err))
			return res
		}
		res.SteadyStatePassed = len(r.config.SteadyState)
		r.logCb("✅ Post-scenario Steady-State verified. System recovered.")
	}

	return res
}

// RevertAll reverts every fault the scenario injected and closes the runtime.
// It must not be called while Run is still executing. Faults that could not
// be reverted are reported in the error and stay in the fault registry.
func (r *ScenarioRunner) RevertAll() error {
	r.cancel()
	if r.runtime == nil {
		return nil // never got as far as injecting anything
	}
	defer r.runtime.Close()

	r.logCb("\n[System] Rolling back injected faults...")
	ctx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
	defer cancel()

	if err := r.runtime.CleanupAll(ctx); err != nil {
		r.logCb(fmt.Sprintf("[Error] Rollback incomplete: %v", err))
		return err
	}
	r.logCb("[System] Rollback complete.")
	return nil
}
