package cli

import (
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/config"
	"github.com/ibrahimkizilarslan/entropy/v3/pkg/engine"
	"github.com/ibrahimkizilarslan/entropy/v3/pkg/reporter"
	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
)

// Version can be set at build time via ldflags:
//
//	go build -ldflags "-X github.com/ibrahimkizilarslan/entropy/v3/pkg/cli.Version=v1.0.0"
var Version = "dev"

var (
	reportFormat string
	reportOutput string
)

var scenarioCmd = &cobra.Command{
	Use:   "scenario",
	Short: "Run deterministic chaos scenarios",
}

var scenarioRunCmd = &cobra.Command{
	Use:   "run [file]",
	Short: "Run a deterministic chaos scenario and verify hypotheses",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		scenarioPath := args[0]
		cfg, err := config.LoadScenario(scenarioPath)
		if err != nil {
			pterm.Error.Println(err)
			os.Exit(1)
		}

		pterm.Println()
		runner := engine.NewScenarioRunner(cfg, runtimeType, func(msg string) {
			pterm.Printf("  %s\n", msg)
		})

		// The first Ctrl+C stops the scenario and lets the rollback below run.
		// The second one gives up; the faults then stay in the registry.
		var interrupted atomic.Bool
		sigChan := make(chan os.Signal, 2)
		signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sigChan
			interrupted.Store(true)
			pterm.Warning.Println("Interrupted. Stopping the scenario and rolling back... (press Ctrl+C again to skip the rollback)")
			runner.Cancel()
			<-sigChan
			pterm.Error.Println("Rollback skipped. Run 'entropy cleanup' to revert the remaining faults.")
			os.Exit(130)
		}()

		result := runner.Run()

		// Roll back before anything else, whatever the result is. Below this
		// point the process may exit at any time.
		rollbackErr := runner.RevertAll()

		pterm.Println()
		if result.Success {
			pterm.Success.Println("Hypothesis Confirmed")
		} else {
			pterm.Error.Println("Hypothesis Failed")
		}

		pterm.Printf("Probes passed: %d / %d\n", result.ProbesPassed, result.ProbesTotal)
		pterm.Printf("Steps run:     %d / %d\n", result.ExecutedSteps, result.TotalSteps)

		if result.Error != "" {
			pterm.Error.Printf("Error: %s\n", result.Error)
		}

		if reportOutput != "" {
			reportData := reporter.ReportData{
				ScenarioName:   cfg.Name,
				Hypothesis:     cfg.Hypothesis,
				Result:         result,
				Timestamp:      time.Now().Format(time.RFC1123),
				EntropyVersion: Version,
			}

			var err error
			if reportFormat == "html" {
				err = reporter.GenerateHTMLReport(reportData, reportOutput)
			} else if reportFormat == "json" {
				err = reporter.GenerateJSONReport(reportData, reportOutput)
			}

			if err != nil {
				pterm.Error.Printf("Failed to generate report: %v\n", err)
			} else {
				pterm.Success.Printf("Report generated: %s\n", reportOutput)
			}
		}

		pterm.Println()

		if rollbackErr != nil {
			pterm.Error.Printf("Some faults could not be reverted: %v\n", rollbackErr)
			pterm.Info.Println("They are still recorded. Run 'entropy cleanup' to try again.")
		}
		if interrupted.Load() {
			os.Exit(130)
		}
		if !result.Success || rollbackErr != nil {
			os.Exit(1)
		}
	},
}

func init() {
	rootCmd.AddCommand(scenarioCmd)
	scenarioCmd.AddCommand(scenarioRunCmd)

	scenarioRunCmd.Flags().StringVar(&reportFormat, "report", "html", "Report format (html, json)")
	scenarioRunCmd.Flags().StringVar(&reportOutput, "output", "", "Output path for the report")
}
