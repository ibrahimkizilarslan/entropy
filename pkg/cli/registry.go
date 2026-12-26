package cli

import (
	"context"
	"os"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/engine"
	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
)

var registryCmd = &cobra.Command{
	Use:   "registry",
	Short: "Manage the persistent fault registry",
	Long:  `The registry tracks all active chaos injections to ensure they are properly cleaned up even if the engine crashes.`,
}

var registryListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all active (orphaned) chaos injections",
	Run: func(cmd *cobra.Command, args []string) {
		regPath := os.Getenv("ENTROPY_REGISTRY_PATH")
		reg, err := registry.Open(regPath)
		if err != nil {
			pterm.Error.Printf("Failed to open registry: %v\n", err)
			return
		}

		active := reg.ListActive()
		if len(active) == 0 {
			pterm.Success.Println("No active chaos injections found in registry.")
			return
		}

		tableData := pterm.TableData{
			{"ID", "Target", "Runtime", "Type", "Injected At"},
		}

		for _, rec := range active {
			tableData = append(tableData, []string{
				rec.ID, rec.Target, rec.Runtime, string(rec.FaultType), rec.InjectedAt.Format("2006-01-02 15:04:05"),
			})
		}

		_ = pterm.DefaultTable.WithHasHeader().WithData(tableData).Render()
	},
}

var registryClearCmd = &cobra.Command{
	Use:   "clear",
	Short: "Manually revert all active chaos injections across all runtimes",
	Run: func(cmd *cobra.Command, args []string) {
		regPath := os.Getenv("ENTROPY_REGISTRY_PATH")
		reg, err := registry.Open(regPath)
		if err != nil {
			pterm.Error.Printf("Failed to open registry: %v\n", err)
			return
		}

		if !revertRecorded(reg, "docker", "kubernetes") {
			os.Exit(1)
		}
	},
}

// revertRecorded reverts every open fault of the given runtimes, prints the
// outcome of each and reports whether all of them were reverted.
func revertRecorded(reg *registry.FaultRegistry, runtimes ...string) bool {
	open := make(map[string]int)
	for _, rec := range reg.ListActive() {
		open[rec.Runtime]++
	}

	total, failed := 0, 0
	for _, name := range runtimes {
		if open[name] == 0 {
			continue
		}
		rt, err := engine.GetRuntime(name, nil)
		if err != nil {
			pterm.Error.Printf("Failed to connect to %s: %v\n", name, err)
			total += open[name]
			failed += open[name]
			continue
		}
		results := reg.RecoverOrphans(context.Background(), name, nil, true, rt, os.Getenv("ENTROPY_NET_INTERFACE"))
		rt.Close()
		for _, r := range results {
			total++
			if r.Err != nil {
				failed++
				pterm.Error.Printf("[%s] Failed to revert %s: %v\n", r.Target, r.FaultType, r.Err)
			} else {
				pterm.Success.Printf("[%s] Reverted %s\n", r.Target, r.FaultType)
			}
		}
	}

	switch {
	case total == 0:
		pterm.Success.Println("No active faults are recorded.")
	case failed > 0:
		pterm.Error.Printf("%d of %d fault(s) could not be reverted. They are still recorded, so the command can be run again.\n", failed, total)
	default:
		pterm.Success.Printf("All %d recorded fault(s) were reverted.\n", total)
	}
	return failed == 0
}

// countOwnedBy counts the open faults that the given entropy process injected.
func countOwnedBy(pid int) int {
	reg, err := registry.Open(os.Getenv("ENTROPY_REGISTRY_PATH"))
	if err != nil {
		return 0
	}
	n := 0
	for _, rec := range reg.ListActive() {
		if rec.OwnerPID == pid {
			n++
		}
	}
	return n
}

func init() {
	rootCmd.AddCommand(registryCmd)
	registryCmd.AddCommand(registryListCmd)
	registryCmd.AddCommand(registryClearCmd)
}
