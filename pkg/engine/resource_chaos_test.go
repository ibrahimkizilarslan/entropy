package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
)

// fakeLimits is a resourceBackend that keeps the limits in memory.
type fakeLimits struct {
	mu         sync.Mutex
	limits     map[string]TargetLimits
	restoreErr error
}

func (f *fakeLimits) readLimits(_ context.Context, target string) (TargetLimits, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.limits[target], nil
}

func (f *fakeLimits) restoreLimits(_ context.Context, target string, faultType registry.FaultType, orig TargetLimits) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.restoreErr != nil {
		return f.restoreErr
	}
	l := f.limits[target]
	if faultType == registry.FaultTypeCPULimit {
		l.CPUQuota = orig.CPUQuota
	} else {
		l.Memory = orig.Memory
	}
	f.limits[target] = l
	return nil
}

func (f *fakeLimits) setQuota(target string, quota int64) func(TargetLimits) error {
	return func(TargetLimits) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		l := f.limits[target]
		l.CPUQuota = quota
		f.limits[target] = l
		return nil
	}
}

func (f *fakeLimits) quota(target string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.limits[target].CPUQuota
}

func newFakeLimits() *fakeLimits {
	return &fakeLimits{limits: map[string]TargetLimits{"svc": {CPUQuota: 80000}}}
}

func TestResourceChaos_RestoresOriginalLimit(t *testing.T) {
	ctx := context.Background()
	f := newFakeLimits()
	reg := openTestRegistry(t)
	m := NewResourceChaosManager(f, "docker")
	m.SetRegistry(reg)

	// Two limits in a row: the original is the value before the first one.
	for _, q := range []int64{20000, 10000} {
		if err := m.Apply(ctx, "svc", registry.FaultTypeCPULimit, nil, f.setQuota("svc", q)); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(reg.ListActive()); n != 1 {
		t.Errorf("expected 1 open record, got %d", n)
	}
	if err := m.ClearAll(ctx); err != nil {
		t.Fatal(err)
	}
	if q := f.quota("svc"); q != 80000 {
		t.Errorf("expected the original quota 80000, got %d", q)
	}
	if n := len(reg.ListActive()); n != 0 {
		t.Errorf("expected no open records, got %d", n)
	}
}

func TestResourceChaos_DurationRestoresAutomatically(t *testing.T) {
	f := newFakeLimits()
	m := NewResourceChaosManager(f, "docker")
	seconds := 1
	if err := m.Apply(context.Background(), "svc", registry.FaultTypeCPULimit, &seconds, f.setQuota("svc", 10000)); err != nil {
		t.Fatal(err)
	}
	if q := f.quota("svc"); q != 10000 {
		t.Fatalf("limit was not applied, quota is %d", q)
	}
	deadline := time.Now().Add(5 * time.Second)
	for f.quota("svc") != 80000 {
		if time.Now().After(deadline) {
			t.Fatal("the limit was not restored after its duration")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestResourceChaos_FailedRestoreKeepsRecord(t *testing.T) {
	ctx := context.Background()
	f := newFakeLimits()
	reg := openTestRegistry(t)
	m := NewResourceChaosManager(f, "docker")
	m.SetRegistry(reg)
	if err := m.Apply(ctx, "svc", registry.FaultTypeCPULimit, nil, f.setQuota("svc", 10000)); err != nil {
		t.Fatal(err)
	}

	f.restoreErr = errors.New("daemon unavailable")
	if err := m.ClearAll(ctx); err == nil {
		t.Error("expected ClearAll to report the failure")
	}
	if n := len(reg.ListActive()); n != 1 {
		t.Fatalf("expected the record to stay open, got %d", n)
	}

	f.restoreErr = nil
	if err := m.ClearAll(ctx); err != nil {
		t.Errorf("retry failed: %v", err)
	}
	if q := f.quota("svc"); q != 80000 {
		t.Errorf("expected 80000 after the retry, got %d", q)
	}
}

func TestResourceChaos_RejectedLimitLeavesNoRecord(t *testing.T) {
	reg := openTestRegistry(t)
	m := NewResourceChaosManager(newFakeLimits(), "docker")
	m.SetRegistry(reg)
	err := m.Apply(context.Background(), "svc", registry.FaultTypeMemoryLimit, nil, func(TargetLimits) error {
		return errors.New("rejected")
	})
	if err == nil {
		t.Fatal("expected the error of the runtime")
	}
	if n := len(reg.ListActive()); n != 0 {
		t.Errorf("expected no open records, got %d", n)
	}
}

// A second entropy process must not mistake the limit set by the first one for
// the original limit.
func TestResourceChaos_UsesOriginalFromOtherProcess(t *testing.T) {
	ctx := context.Background()
	f := newFakeLimits()
	reg := openTestRegistry(t)

	for _, q := range []int64{20000, 10000} {
		m := NewResourceChaosManager(f, "docker") // one manager per process
		m.SetRegistry(reg)
		if err := m.Apply(ctx, "svc", registry.FaultTypeCPULimit, nil, f.setQuota("svc", q)); err != nil {
			t.Fatal(err)
		}
	}
	active := reg.ListActive()
	if len(active) != 2 {
		t.Fatalf("expected 2 open records, got %d", len(active))
	}
	for _, rec := range active {
		if orig := limitsFromParams(rec.Params); orig.CPUQuota != 80000 {
			t.Errorf("record %s stores %d as the original quota, want 80000", rec.ID, orig.CPUQuota)
		}
	}
}

func TestResourceChaos_ConcurrentTargets(t *testing.T) {
	f := newFakeLimits()
	reg := openTestRegistry(t)
	m := NewResourceChaosManager(f, "docker")
	m.SetRegistry(reg)

	targets := []string{"a", "b", "c"}
	var wg sync.WaitGroup
	for _, target := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.Apply(context.Background(), target, registry.FaultTypeCPULimit, nil, f.setQuota(target, 5000)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := len(reg.ListActive()); n != len(targets) {
		t.Errorf("expected %d open records, got %d", len(targets), n)
	}
}
