package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
)

// lifecycleReverter brings the target of a stop or pause record back to running.
type lifecycleReverter func(ctx context.Context, rec registry.FaultRecord) error

// LifecycleChaosManager tracks targets that were stopped or paused, so that
// they can be brought back when a run ends or, through the registry, after a
// crash.
type LifecycleChaosManager struct {
	mu       sync.Mutex
	active   map[string]*registry.FaultRecord // target name → fault
	registry *registry.FaultRegistry
	revert   lifecycleReverter
}

func NewLifecycleChaosManager(revert lifecycleReverter) *LifecycleChaosManager {
	return &LifecycleChaosManager{
		active: make(map[string]*registry.FaultRecord),
		revert: revert,
	}
}

// SetRegistry attaches a FaultRegistry. Must be called before any injection.
func (m *LifecycleChaosManager) SetRegistry(r *registry.FaultRegistry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.registry = r
}

// Begin records the fault before it is applied. The caller applies it next.
// If that fails, the record is kept on purpose: a cancelled stop request may
// still take effect inside the daemon, and reverting a target that is already
// running is harmless.
func (m *LifecycleChaosManager) Begin(runtimeName, target string, faultType registry.FaultType) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	fault := &registry.FaultRecord{
		FaultType:  faultType,
		Target:     target,
		Runtime:    runtimeName,
		Params:     map[string]any{},
		InjectedAt: time.Now().UTC(),
	}
	if m.registry != nil {
		id, err := m.registry.Write(*fault)
		if err != nil {
			return fmt.Errorf("refusing to inject: the fault could not be recorded: %w", err)
		}
		fault.ID = id
	}

	if prev, ok := m.active[target]; ok {
		m.closeRecord(prev)
	}
	m.active[target] = fault
	return nil
}

// Resolve closes every open stop/pause record of a target that is running
// again, including records written by an earlier entropy process.
func (m *LifecycleChaosManager) Resolve(runtimeName, target string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if fault, ok := m.active[target]; ok {
		m.closeRecord(fault)
		delete(m.active, target)
	}
	if m.registry == nil {
		return
	}
	for _, rec := range m.registry.ListActive() {
		if rec.FaultType.IsLifecycle() && rec.Target == target && rec.Runtime == runtimeName {
			_ = m.registry.MarkReverted(rec.ID)
		}
	}
}

func (m *LifecycleChaosManager) closeRecord(f *registry.FaultRecord) {
	if m.registry != nil && f.ID != "" {
		_ = m.registry.MarkReverted(f.ID)
	}
}

// ClearAll brings back every tracked target. Targets that could not be
// reverted stay tracked and stay open in the registry.
func (m *LifecycleChaosManager) ClearAll(ctx context.Context) error {
	m.mu.Lock()
	faults := make(map[string]*registry.FaultRecord, len(m.active))
	for target, f := range m.active {
		faults[target] = f
	}
	m.mu.Unlock()

	return forEachConcurrently(faults, func(target string, f *registry.FaultRecord) error {
		err := m.revert(ctx, *f)
		if err != nil && !errors.Is(err, registry.ErrTargetGone) {
			return fmt.Errorf("could not bring back '%s': %w", target, err)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.closeRecord(f)
		if m.active[target] == f {
			delete(m.active, target)
		}
		return nil
	})
}

// forEachConcurrently runs fn for every entry in parallel, so that one slow
// target does not delay the others, and joins the errors.
func forEachConcurrently[V any](items map[string]V, fn func(string, V) error) error {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for name, item := range items {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(name, item); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}
