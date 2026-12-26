package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"time"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/utils"
)

// Reverter is the minimal interface the recovery engine needs to revert chaos.
// Both DockerClient and KubernetesClient satisfy this interface.
// It is intentionally narrow to avoid an import cycle between pkg/registry and pkg/engine.
type Reverter interface {
	// ExecCommand runs a command inside the target container/pod.
	// Used to issue `tc qdisc del` for network chaos revert.
	ExecCommand(ctx context.Context, target string, cmd []string) (int, error)

	// RevertResources puts back the CPU or memory limits stored in the record.
	RevertResources(ctx context.Context, rec FaultRecord) error

	// RevertLifecycle brings a stopped or paused target back to running.
	RevertLifecycle(ctx context.Context, rec FaultRecord) error
}

// RecoveryResult holds the outcome of a single orphan revert attempt.
type RecoveryResult struct {
	RecordID  string
	Target    string
	FaultType FaultType
	Reverted  bool
	Err       error
}

// RecoverOrphans scans the registry for active (non-reverted) faults whose targets
// are present in the allowedTargets list (unless recoverAll is true), and attempts to revert each one.
//
// Scope rule: if recoverAll is false, only targets in allowedTargets are recovered. This prevents
// accidental revert of chaos injected by a different session or different config.
// If recoverAll is true, all active faults are recovered regardless of allowedTargets.
//
// It is designed to be called once at engine boot, before the main chaos loop begins.
// It logs all outcomes via slog and returns a summary of results.
func (r *FaultRegistry) RecoverOrphans(ctx context.Context, currentRuntime string, allowedTargets []string, recoverAll bool, reverter Reverter, netIface string) []RecoveryResult {
	allowed := make(map[string]bool, len(allowedTargets))
	for _, t := range allowedTargets {
		allowed[t] = true
	}

	active := r.ListActive()
	if len(active) == 0 {
		slog.Debug("registry: no orphaned faults detected, proceeding normally")
		// Closed records of earlier runs are not needed any more.
		if _, err := r.GarbageCollect(); err != nil {
			slog.Warn("registry: GC failed", slog.String("error", err.Error()))
		}
		return nil
	}

	slog.Warn("registry: ORPHANED FAULTS DETECTED — beginning crash-recovery",
		slog.Int("total_active", len(active)),
	)

	sortForRevert(active)

	var results []RecoveryResult

	for _, rec := range active {
		// Only attempt to recover records matching the current runtime
		if rec.Runtime != currentRuntime {
			continue
		}

		// A live entropy process still manages this fault: not an orphan.
		if !recoverAll && ownedByOtherProcess(rec) {
			continue
		}

		// Scope filter: only recover targets that are in the current config (unless recoverAll is true)
		if !recoverAll && !allowed[rec.Target] {
			slog.Warn("registry: skipping orphan (target not in current config)",
				slog.String("id", rec.ID),
				slog.String("target", rec.Target),
				slog.String("fault_type", string(rec.FaultType)),
			)
			continue
		}

		result := RecoveryResult{
			RecordID:  rec.ID,
			Target:    rec.Target,
			FaultType: rec.FaultType,
		}

		slog.Warn("registry: reverting orphaned fault",
			slog.String("id", rec.ID),
			slog.String("target", rec.Target),
			slog.String("fault_type", string(rec.FaultType)),
			slog.Time("injected_at", rec.InjectedAt),
		)

		err := revertFault(ctx, rec, reverter, netIface)
		if err != nil {
			slog.Error("registry: failed to revert orphaned fault",
				slog.String("id", rec.ID),
				slog.String("target", rec.Target),
				slog.String("error", err.Error()),
			)
			result.Err = err
			results = append(results, result)
			continue
		}

		// Mark as reverted in registry
		if markErr := r.MarkReverted(rec.ID); markErr != nil {
			slog.Error("registry: fault reverted but MarkReverted failed",
				slog.String("id", rec.ID),
				slog.String("error", markErr.Error()),
			)
			result.Err = markErr
		} else {
			result.Reverted = true
			slog.Info("registry: orphaned fault successfully reverted",
				slog.String("id", rec.ID),
				slog.String("target", rec.Target),
			)
		}

		results = append(results, result)
	}

	// Garbage collect successfully reverted records
	if n, err := r.GarbageCollect(); err != nil {
		slog.Warn("registry: post-recovery GC failed", slog.String("error", err.Error()))
	} else if n > 0 {
		slog.Info("registry: GC complete", slog.Int("records_removed", n))
	}

	return results
}

// ownedByOtherProcess reports whether another, still running entropy process
// injected the fault and is therefore going to revert it itself.
func ownedByOtherProcess(rec FaultRecord) bool {
	if rec.OwnerPID == 0 || rec.OwnerPID == os.Getpid() {
		return false
	}
	return utils.IsProcessAlive(rec.OwnerPID)
}

// sortForRevert orders records so that stopped and paused targets come back
// first: commands cannot be executed inside a container that is down.
func sortForRevert(records []FaultRecord) {
	sort.SliceStable(records, func(i, j int) bool {
		li, lj := records[i].FaultType.IsLifecycle(), records[j].FaultType.IsLifecycle()
		if li != lj {
			return li
		}
		return records[i].InjectedAt.Before(records[j].InjectedAt)
	})
}

// revertFault dispatches the correct revert operation for a given FaultRecord.
// It uses the network interface from the record params if available, falling back
// to the provided netIface default.
func revertFault(ctx context.Context, rec FaultRecord, reverter Reverter, defaultIface string) error {
	// Use a short timeout for revert operations to avoid blocking boot
	revertCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var err error
	switch rec.FaultType {
	case FaultTypeNetworkDelay, FaultTypeNetworkLoss:
		err = revertNetworkFault(revertCtx, rec, reverter, defaultIface)
		if errors.Is(err, ErrTargetNotRunning) {
			return nil // the rule disappeared together with the network namespace
		}
	case FaultTypeCPULimit, FaultTypeMemoryLimit:
		err = reverter.RevertResources(revertCtx, rec)
	case FaultTypeStop, FaultTypePause:
		err = reverter.RevertLifecycle(revertCtx, rec)
	default:
		return fmt.Errorf("unknown fault type %q — cannot revert", rec.FaultType)
	}
	if errors.Is(err, ErrTargetGone) {
		return nil
	}
	return err
}

func revertNetworkFault(ctx context.Context, rec FaultRecord, reverter Reverter, defaultIface string) error {
	iface := defaultIface
	if v, ok := rec.Params["iface"].(string); ok && v != "" {
		iface = v
	}
	if iface == "" {
		iface = "eth0"
	}

	// Remove the tc qdisc rule entirely — idempotent even if already removed
	cmd := []string{"tc", "qdisc", "del", "dev", iface, "root"}
	exitCode, err := reverter.ExecCommand(ctx, rec.Target, cmd)
	if err != nil {
		return fmt.Errorf("tc revert exec failed: %w", err)
	}
	// Exit code 2 means "no such qdisc" — treat as success (already clean)
	if exitCode != 0 && exitCode != 2 {
		return fmt.Errorf("tc revert returned unexpected exit code %d", exitCode)
	}
	return nil
}
