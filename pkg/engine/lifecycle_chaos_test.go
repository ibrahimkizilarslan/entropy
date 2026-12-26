package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
)

func TestLifecycleChaos_RecordsBeforeAndClearsAfter(t *testing.T) {
	ctx := context.Background()
	reg := openTestRegistry(t)
	var reverted []registry.FaultType
	fail := errors.New("daemon unavailable")
	m := NewLifecycleChaosManager(func(_ context.Context, rec registry.FaultRecord) error {
		if fail != nil {
			return fail
		}
		reverted = append(reverted, rec.FaultType)
		return nil
	})
	m.SetRegistry(reg)

	if err := m.Begin("docker", "db", registry.FaultTypePause); err != nil {
		t.Fatal(err)
	}
	if active := reg.ListActive(); len(active) != 1 || active[0].FaultType != registry.FaultTypePause {
		t.Fatalf("expected one open pause record, got %+v", active)
	}

	if err := m.ClearAll(ctx); err == nil {
		t.Error("expected ClearAll to report the failure")
	}
	if n := len(reg.ListActive()); n != 1 {
		t.Fatalf("a failed revert must keep the record, got %d", n)
	}

	fail = nil
	if err := m.ClearAll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(reverted) != 1 || reverted[0] != registry.FaultTypePause {
		t.Errorf("expected one pause revert, got %v", reverted)
	}
	if n := len(reg.ListActive()); n != 0 {
		t.Errorf("expected no open records, got %d", n)
	}
}

func TestLifecycleChaos_ResolveSkipsRevert(t *testing.T) {
	reg := openTestRegistry(t)
	m := NewLifecycleChaosManager(func(context.Context, registry.FaultRecord) error {
		t.Error("a target that is running again must not be reverted")
		return nil
	})
	m.SetRegistry(reg)
	if err := m.Begin("docker", "db", registry.FaultTypeStop); err != nil {
		t.Fatal(err)
	}
	m.Resolve("docker", "db")
	if err := m.ClearAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(reg.ListActive()); n != 0 {
		t.Errorf("expected no open records, got %d", n)
	}
}

func TestLifecycleChaos_RemovedTargetCountsAsReverted(t *testing.T) {
	m := NewLifecycleChaosManager(func(context.Context, registry.FaultRecord) error {
		return registry.ErrTargetGone
	})
	if err := m.Begin("docker", "db", registry.FaultTypeStop); err != nil {
		t.Fatal(err)
	}
	if err := m.ClearAll(context.Background()); err != nil {
		t.Errorf("expected success, got %v", err)
	}
}
