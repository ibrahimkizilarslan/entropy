package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/config"
	"github.com/ibrahimkizilarslan/entropy/v3/pkg/engine"
	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
	"github.com/ibrahimkizilarslan/entropy/v3/pkg/utils"
	"github.com/ibrahimkizilarslan/entropy/v3/pkg/worker"
	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
)

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the chaos engine. Use --detach / -d to run in the background.",
	Run: func(cmd *cobra.Command, args []string) {
		configPath, _ := cmd.Flags().GetString("config")
		detach, _ := cmd.Flags().GetBool("detach")

		cfg, err := config.LoadConfig(configPath)
		if err != nil {
			pterm.Error.Println(err)
			os.Exit(1)
		}

		if cmd.Flags().Changed("dry-run") {
			dryRun, _ := cmd.Flags().GetBool("dry-run")
			cfg.Safety.DryRun = dryRun
		}
		if cmd.Flags().Changed("max-down") {
			maxDown, _ := cmd.Flags().GetInt("max-down")
			cfg.Safety.MaxDown = maxDown
		}
		if cmd.Flags().Changed("cooldown") {
			cooldown, _ := cmd.Flags().GetInt("cooldown")
			cfg.Safety.Cooldown = cooldown
		}

		state := utils.NewStateManager("")
		if pid := state.RunningPID(); pid != nil {
			pterm.Error.Printf("Chaos engine is already running (PID %d).\nRun 'entropy stop' first.\n", *pid)
			os.Exit(1)
		}

		if detach {
			_ = state.EnsureDir()

			logFormat, _ := cmd.Flags().GetString("log-format")
			cmdArgs := []string{"run-worker", "--config", configPath, "--log-format", logFormat, "--max-down", fmt.Sprintf("%d", cfg.Safety.MaxDown), "--cooldown", fmt.Sprintf("%d", cfg.Safety.Cooldown), "--runtime", runtimeType}
			if cfg.Safety.DryRun {
				cmdArgs = append(cmdArgs, "--dry-run")
			}

			daemonCmd := exec.Command(os.Args[0], cmdArgs...)
			logFile, err := os.OpenFile(state.LogFile(), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0640)
			if err != nil {
				pterm.Error.Println(err)
				os.Exit(1)
			}
			daemonCmd.Stdout = logFile
			daemonCmd.Stderr = logFile
			setupDaemon(daemonCmd)

			if err := daemonCmd.Start(); err != nil {
				logFile.Close()
				pterm.Error.Println(err)
				os.Exit(1)
			}
			logFile.Close()
			pterm.Success.Printf("Chaos Engine Started (background) PID: %d\n", daemonCmd.Process.Pid)
		} else {
			dryRunOpt := cfg.Safety.DryRun
			maxDownOpt := cfg.Safety.MaxDown
			cooldownOpt := cfg.Safety.Cooldown
			logFormat, _ := cmd.Flags().GetString("log-format")
			opts := worker.DaemonOptions{
				ConfigPath:  configPath,
				RuntimeType: runtimeType,
				LogFormat:   logFormat,
				Overrides: worker.SafetyOverrides{
					DryRun:   &dryRunOpt,
					MaxDown:  &maxDownOpt,
					Cooldown: &cooldownOpt,
				},
			}
			if err := worker.RunDaemon(opts); err != nil {
				pterm.Error.Println(err)
				os.Exit(1)
			}
		}
	},
}

// stopTimeout is how long `entropy stop` waits for the daemon to revert its
// faults and exit.
const stopTimeout = 2 * time.Minute

var stopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop a running background chaos engine",
	Run: func(cmd *cobra.Command, args []string) {
		state := utils.NewStateManager("")
		pid := state.RunningPID()

		if pid == nil {
			_ = state.Clear()
			pterm.Error.Println("No chaos engine is running.")
			os.Exit(1)
		}

		pterm.Info.Printf("Stopping the chaos engine (PID %d) and reverting its faults...\n", *pid)
		proc, err := os.FindProcess(*pid)
		if err == nil {
			err = proc.Signal(getTerminateSignal())
		}
		if err != nil {
			// Always the case on Windows, which cannot signal another process.
			err = state.RequestStop(*pid)
		}
		if err != nil {
			pterm.Error.Printf("Could not reach PID %d: %v\n", *pid, err)
			os.Exit(1)
		}

		deadline := time.Now().Add(stopTimeout)
		for state.IsAlive(*pid) {
			if time.Now().After(deadline) {
				pterm.Error.Printf("PID %d is still running after %s. See %s.\n", *pid, stopTimeout, state.LogFile())
				os.Exit(1)
			}
			time.Sleep(200 * time.Millisecond)
		}

		_ = state.Clear()
		pterm.Success.Printf("Chaos engine (PID %d) has been stopped.\n", *pid)

		if n := countOwnedBy(*pid); n > 0 {
			pterm.Error.Printf("%d fault(s) could not be reverted. Run 'entropy cleanup' to try again.\n", n)
			os.Exit(1)
		}
	},
}

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the status of the chaos engine",
	Run: func(cmd *cobra.Command, args []string) {
		state := utils.NewStateManager("")
		data, err := state.Read()
		if err != nil || data == nil {
			pterm.Info.Println("No chaos engine is currently running.")
			return
		}

		pterm.DefaultBasicText.Printf("PID: %d\nConfig: %s\nMode: %v\nCycles: %d\nDown: %v\nCooldown Remaining: %.1f\n",
			data.PID, data.ConfigPath, data.DryRun, data.CycleCount, data.DownContainers, data.CooldownRemaining)
	},
}

// resolveInjectAllowedTargets determines the allow-list of targets for a manual
// `inject` invocation.
//
// Security invariant: unless the caller explicitly opts out via skipValidation,
// a missing or unreadable config file must NOT silently disable the allow-list.
// Silently falling back to "allow everything" would let `entropy inject` target
// any container on the host from a directory with no chaos.yaml. Instead, we
// fail closed and return an error.
func resolveInjectAllowedTargets(configPath, target string, skipValidation bool) ([]string, error) {
	if skipValidation {
		return nil, nil
	}

	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("refusing to inject without an allow-list: %w\n  → Pass --skip-validation to bypass this check (targets ANY container)", err)
	}

	for _, t := range cfg.Targets {
		if t == target {
			return cfg.Targets, nil
		}
	}
	return nil, fmt.Errorf("'%s' is not in the targets list of %s", target, configPath)
}

var injectCmd = &cobra.Command{
	Use:   "inject [action] [target]",
	Short: "Manually inject a single chaos action into a target container",
	Args:  cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		action := args[0]
		target := args[1]

		skipVal, _ := cmd.Flags().GetBool("skip-validation")
		configPath, _ := cmd.Flags().GetString("config")
		latency, _ := cmd.Flags().GetInt("latency")
		jitter, _ := cmd.Flags().GetInt("jitter")
		loss, _ := cmd.Flags().GetInt("loss")
		cpu, _ := cmd.Flags().GetFloat64("cpu")
		memory, _ := cmd.Flags().GetInt("memory")
		duration, _ := cmd.Flags().GetInt("duration")

		spec := config.ActionSpec{
			Name:        action,
			LatencyMs:   latency,
			JitterMs:    jitter,
			LossPercent: loss,
			CPUs:        cpu,
			MemoryMB:    memory,
		}
		if duration < 0 {
			pterm.Error.Println("--duration must not be negative")
			os.Exit(1)
		}
		if duration > 0 {
			spec.Duration = &duration
		}

		if skipVal {
			pterm.Warning.Println("--skip-validation set: bypassing the allow-list. This target will be trusted without checking chaos.yaml.")
		}

		allowedTargets, err := resolveInjectAllowedTargets(configPath, target, skipVal)
		if err != nil {
			pterm.Error.Println(err)
			os.Exit(1)
		}

		dc, err := engine.GetRuntime(runtimeType, allowedTargets)
		if err != nil {
			pterm.Error.Println(err)
			os.Exit(1)
		}
		defer dc.Close()

		if _, err := engine.AttachRegistry(dc); err != nil {
			pterm.Error.Printf("Refusing to inject: the fault registry is not available: %v\n", err)
			os.Exit(1)
		}

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		info, err := engine.Dispatch(ctx, spec, dc, target)
		if err != nil {
			pterm.Error.Println(err)
			revertInjected(dc) // the action may have been applied in part
			os.Exit(1)
		}
		pterm.Success.Printf("Injected %s into %s (Status: %s)\n", action, target, info.Status)

		if action == "restart" {
			return // nothing to revert
		}
		if duration == 0 {
			pterm.Info.Println("The fault stays active. Run 'entropy cleanup' to revert it.")
			return
		}

		pterm.Info.Printf("Reverting in %ds. Press Ctrl+C to revert now.\n", duration)
		select {
		case <-time.After(time.Duration(duration) * time.Second):
		case <-ctx.Done():
		}
		if !revertInjected(dc) {
			os.Exit(1)
		}
		pterm.Success.Printf("Reverted %s on %s\n", action, target)
	},
}

// revertInjected reverts what this process injected and reports whether that
// worked.
func revertInjected(rt engine.ContainerRuntime) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := rt.CleanupAll(ctx); err != nil {
		pterm.Error.Printf("Could not revert: %v\n", err)
		pterm.Info.Println("The fault is still recorded. Run 'entropy cleanup' to try again.")
		return false
	}
	return true
}

func init() {
	rootCmd.AddCommand(startCmd)
	startCmd.Flags().StringP("config", "c", "chaos.yaml", "Path to chaos config file")
	startCmd.Flags().BoolP("detach", "d", false, "Run engine in background")
	startCmd.Flags().Bool("dry-run", false, "Override config: log actions without executing them")
	startCmd.Flags().Int("max-down", 1, "Override config: max containers stopped simultaneously")
	startCmd.Flags().Int("cooldown", 0, "Override config: min seconds between injections")
	startCmd.Flags().String("log-format", "text", "Log format: text or json")

	rootCmd.AddCommand(stopCmd)
	rootCmd.AddCommand(statusCmd)
	rootCmd.AddCommand(cleanupCmd)

	rootCmd.AddCommand(injectCmd)
	injectCmd.Flags().StringP("config", "c", "chaos.yaml", "Path to chaos config file")
	injectCmd.Flags().Bool("skip-validation", false, "Bypass allow-list check")
	injectCmd.Flags().Int("latency", 300, "Latency in ms")
	injectCmd.Flags().Int("jitter", 0, "Jitter in ms")
	injectCmd.Flags().Int("loss", 20, "Packet loss %")
	injectCmd.Flags().Float64("cpu", 0.25, "CPU quota")
	injectCmd.Flags().Int("memory", 128, "Memory limit MB")
	injectCmd.Flags().Int("duration", 0, "Revert after N seconds; the command keeps running until then (0: leave the fault active)")
}

var cleanupCmd = &cobra.Command{
	Use:   "cleanup",
	Short: "Emergency cleanup: revert all active faults",
	Long: `Reverts every fault that is still open in the fault registry for the selected
runtime: starts stopped containers, unpauses paused ones, removes tc rules and
restores the original CPU and memory limits.

Use this command after an unexpected exit or crash. Containers that Entropy did
not touch are left alone.`,
	Run: func(cmd *cobra.Command, args []string) {
		if pid := utils.NewStateManager("").RunningPID(); pid != nil {
			pterm.Warning.Printf("A chaos engine is running (PID %d) and will keep injecting faults. Run 'entropy stop' to stop it.\n", *pid)
		}

		reg, err := registry.Open(os.Getenv("ENTROPY_REGISTRY_PATH"))
		if err != nil {
			pterm.Error.Printf("Failed to open registry: %v\n", err)
			os.Exit(1)
		}
		if !revertRecorded(reg, engine.RuntimeName(runtimeType)) {
			os.Exit(1)
		}
	},
}
