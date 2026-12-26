package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
)

// TargetLimits are the CPU and memory limits of a target. Zero means
// "no limit" for every field.
type TargetLimits struct {
	NanoCPUs   int64
	CPUQuota   int64
	CPUPeriod  int64
	Memory     int64
	MemorySwap int64
}

// params returns the limits in the form stored in a registry record.
func (l TargetLimits) params() map[string]any {
	return map[string]any{
		"orig_nano_cpus":   l.NanoCPUs,
		"orig_cpu_quota":   l.CPUQuota,
		"orig_cpu_period":  l.CPUPeriod,
		"orig_memory":      l.Memory,
		"orig_memory_swap": l.MemorySwap,
	}
}

// limitsFromParams is the inverse of params. Missing values are read as "no
// limit", which is what records written before v3.1 meant.
func limitsFromParams(p map[string]any) TargetLimits {
	get := func(key string) int64 {
		switch v := p[key].(type) {
		case int64:
			return v
		case float64: // JSON numbers
			return int64(v)
		default:
			return 0
		}
	}
	return TargetLimits{
		NanoCPUs:   get("orig_nano_cpus"),
		CPUQuota:   get("orig_cpu_quota"),
		CPUPeriod:  get("orig_cpu_period"),
		Memory:     get("orig_memory"),
		MemorySwap: get("orig_memory_swap"),
	}
}

// resourceBackend reads and writes the limits of one runtime.
type resourceBackend interface {
	readLimits(ctx context.Context, target string) (TargetLimits, error)
	// restoreLimits puts back the CPU or the memory part of orig, depending
	// on faultType, and leaves the other part alone.
	restoreLimits(ctx context.Context, target string, faultType registry.FaultType, orig TargetLimits) error
}

type resourceKey struct {
	target    string
	faultType registry.FaultType
}

func (k resourceKey) String() string { return k.target + "/" + string(k.faultType) }

type resourceFault struct {
	key      resourceKey
	orig     TargetLimits
	recordID string
	timer    *time.Timer
}

// ResourceChaosManager applies CPU and memory limits and puts the original
// ones back.
type ResourceChaosManager struct {
	// mu protects the maps and the registry field. It is never held across
	// an I/O call.
	mu       sync.Mutex
	active   map[string]*resourceFault // resourceKey.String() → fault
	registry *registry.FaultRegistry

	// targetLocks holds one mutex per target. Holding it serializes changes
	// to THAT target only, so slow I/O never blocks the other targets.
	targetLocks map[string]*sync.Mutex

	backend     resourceBackend
	runtimeName string
}

func NewResourceChaosManager(backend resourceBackend, runtimeName string) *ResourceChaosManager {
	return &ResourceChaosManager{
		active:      make(map[string]*resourceFault),
		targetLocks: make(map[string]*sync.Mutex),
		backend:     backend,
		runtimeName: runtimeName,
	}
}

// SetRegistry attaches a FaultRegistry. Must be called before any injection.
func (m *ResourceChaosManager) SetRegistry(r *registry.FaultRegistry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.registry = r
}

func (m *ResourceChaosManager) lockFor(target string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.targetLocks[target]
	if !ok {
		l = &sync.Mutex{}
		m.targetLocks[target] = l
	}
	return l
}

// Apply records the current limits of the target and then calls set, which
// must apply the new limit. If duration is positive, the original limits are
// restored after that many seconds; otherwise they are restored by ClearAll.
func (m *ResourceChaosManager) Apply(ctx context.Context, target string, faultType registry.FaultType, duration *int, set func(orig TargetLimits) error) error {
	lock := m.lockFor(target)
	lock.Lock()
	defer lock.Unlock()

	key := resourceKey{target, faultType}

	m.mu.Lock()
	prev := m.active[key.String()]
	reg := m.registry
	if prev != nil && prev.timer != nil {
		prev.timer.Stop()
	}
	m.mu.Unlock()

	fault := &resourceFault{key: key}
	if prev != nil {
		// Already limited by us: the original limits are the ones seen first.
		fault.orig = prev.orig
	} else if rec := m.findActiveRecord(reg, key); rec != nil {
		// Limited by another entropy process. Reading the limits now would
		// return that limit instead of the original one.
		fault.orig = limitsFromParams(rec.Params)
	} else {
		orig, err := m.backend.readLimits(ctx, target)
		if err != nil {
			return err
		}
		fault.orig = orig
	}

	if reg != nil {
		rec := registry.FaultRecord{
			FaultType: faultType,
			Target:    target,
			Runtime:   m.runtimeName,
			Params:    fault.orig.params(),
		}
		if duration != nil && *duration > 0 {
			expiresAt := time.Now().UTC().Add(time.Duration(*duration) * time.Second)
			rec.ExpiresAt = &expiresAt
		}
		id, err := reg.Write(rec)
		if err != nil {
			return fmt.Errorf("refusing to inject: the fault could not be recorded: %w", err)
		}
		fault.recordID = id
		if prev != nil && prev.recordID != "" {
			_ = reg.MarkReverted(prev.recordID)
		}
	}

	// Track the fault before applying it: even a failed or cancelled update
	// may have reached the runtime, and restoring unchanged limits is harmless.
	m.mu.Lock()
	m.active[key.String()] = fault
	m.mu.Unlock()

	if err := set(fault.orig); err != nil {
		if ctx.Err() == nil && prev == nil {
			// The runtime rejected the request, so nothing was changed.
			m.forget(fault)
		}
		return err
	}

	if duration != nil && *duration > 0 {
		timer := time.AfterFunc(time.Duration(*duration)*time.Second, func() {
			if err := m.clear(context.Background(), fault); err != nil {
				slog.Error("could not restore resource limits; run 'entropy cleanup'",
					slog.String("target", target), slog.String("error", err.Error()))
			}
		})
		m.mu.Lock()
		fault.timer = timer
		m.mu.Unlock()
	}
	return nil
}

// findActiveRecord returns the open registry record for key, if there is one.
func (m *ResourceChaosManager) findActiveRecord(reg *registry.FaultRegistry, key resourceKey) *registry.FaultRecord {
	if reg == nil {
		return nil
	}
	for _, rec := range reg.ListActive() {
		if rec.Runtime == m.runtimeName && rec.Target == key.target && rec.FaultType == key.faultType {
			return &rec
		}
	}
	return nil
}

// forget drops a fault that needs no (further) revert.
func (m *ResourceChaosManager) forget(f *resourceFault) {
	m.mu.Lock()
	if m.active[f.key.String()] == f {
		delete(m.active, f.key.String())
	}
	if f.timer != nil {
		f.timer.Stop()
	}
	reg := m.registry
	m.mu.Unlock()

	if reg != nil && f.recordID != "" {
		_ = reg.MarkReverted(f.recordID)
	}
}

// clear restores the original limits. On failure the fault stays tracked and
// stays open in the registry.
func (m *ResourceChaosManager) clear(ctx context.Context, f *resourceFault) error {
	lock := m.lockFor(f.key.target)
	lock.Lock()
	defer lock.Unlock()

	m.mu.Lock()
	current := m.active[f.key.String()] == f
	m.mu.Unlock()
	if !current {
		return nil // already restored, or replaced by a newer fault
	}

	err := m.backend.restoreLimits(ctx, f.key.target, f.key.faultType, f.orig)
	if err != nil && !errors.Is(err, registry.ErrTargetGone) {
		return fmt.Errorf("could not restore %s of '%s': %w", f.key.faultType, f.key.target, err)
	}
	m.forget(f)
	return nil
}

// ClearAll restores the original limits of every tracked target.
func (m *ResourceChaosManager) ClearAll(ctx context.Context) error {
	m.mu.Lock()
	faults := make(map[string]*resourceFault, len(m.active))
	for key, f := range m.active {
		faults[key] = f
	}
	m.mu.Unlock()

	return forEachConcurrently(faults, func(_ string, f *resourceFault) error {
		return m.clear(ctx, f)
	})
}
