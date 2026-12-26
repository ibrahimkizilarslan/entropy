package engine

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
)

// MockRuntime is a test double implementing ContainerRuntime.
// It tracks all calls made to it, allowing assertions on behavior.
type MockRuntime struct {
	mu sync.Mutex

	// Containers is the initial set of containers the mock knows about.
	Containers map[string]*ContainerInfo

	// Call tracking
	Calls []MockCall

	// Configurable behavior
	StopErr    error
	RestartErr error
	PauseErr   error
	UnpauseErr error
	ExecErr    error
	ExecExit   int
	// ExecDelay, if set, makes ExecCommand block for this long (or until ctx
	// is cancelled) before returning. Used to simulate slow I/O (e.g. a real
	// Docker exec or Kubernetes SPDY stream) in concurrency tests.
	ExecDelay time.Duration
	// StopDelay, if set, makes StopContainer block for this long (or until
	// ctx is cancelled) before returning. Used to simulate a slow chaos
	// injection cycle in engine-level concurrency tests.
	StopDelay time.Duration
	// StopPanic, if set, makes StopContainer panic instead of returning
	// normally. Used to test that a panic during an async chaos cycle is
	// recovered rather than crashing the process.
	StopPanic bool
	DelayErr  error
	LossErr   error
	UpdateErr error
	ListErr   error
	// RevertErr and CleanupErr make RevertLifecycle and CleanupAll fail.
	RevertErr  error
	CleanupErr error
}

type MockCall struct {
	Method string
	Args   []interface{}
}

func NewMockRuntime() *MockRuntime {
	return &MockRuntime{
		Containers: map[string]*ContainerInfo{
			"service-a": {ID: "abc123", Name: "service-a", Image: "nginx:latest", Status: "running"},
			"service-b": {ID: "def456", Name: "service-b", Image: "redis:alpine", Status: "running"},
			"service-c": {ID: "ghi789", Name: "service-c", Image: "postgres:15", Status: "running"},
		},
		Calls: []MockCall{},
	}
}

func (m *MockRuntime) record(method string, args ...interface{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Calls = append(m.Calls, MockCall{Method: method, Args: args})
}

func (m *MockRuntime) CallCount(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, c := range m.Calls {
		if c.Method == method {
			count++
		}
	}
	return count
}

func (m *MockRuntime) getContainer(name string) (*ContainerInfo, error) {
	info, ok := m.Containers[name]
	if !ok {
		return nil, fmt.Errorf("container '%s' not found", name)
	}
	return info, nil
}

func (m *MockRuntime) StopContainer(ctx context.Context, name string, timeout int) (*ContainerInfo, error) {
	m.record("StopContainer", name, timeout)
	if m.StopPanic {
		panic("simulated panic in StopContainer")
	}
	if m.StopDelay > 0 {
		select {
		case <-time.After(m.StopDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if m.StopErr != nil {
		return nil, m.StopErr
	}
	info, err := m.getContainer(name)
	if err != nil {
		return nil, err
	}
	info.Status = "exited"
	return info, nil
}

func (m *MockRuntime) RestartContainer(ctx context.Context, name string, timeout int) (*ContainerInfo, error) {
	m.record("RestartContainer", name, timeout)
	if m.RestartErr != nil {
		return nil, m.RestartErr
	}
	info, err := m.getContainer(name)
	if err != nil {
		return nil, err
	}
	info.Status = "running"
	return info, nil
}

func (m *MockRuntime) PauseContainer(ctx context.Context, name string) (*ContainerInfo, error) {
	m.record("PauseContainer", name)
	if m.PauseErr != nil {
		return nil, m.PauseErr
	}
	info, err := m.getContainer(name)
	if err != nil {
		return nil, err
	}
	info.Status = "paused"
	return info, nil
}

func (m *MockRuntime) UnpauseContainer(ctx context.Context, name string) (*ContainerInfo, error) {
	m.record("UnpauseContainer", name)
	if m.UnpauseErr != nil {
		return nil, m.UnpauseErr
	}
	info, err := m.getContainer(name)
	if err != nil {
		return nil, err
	}
	info.Status = "running"
	return info, nil
}

func (m *MockRuntime) GetContainerPID(ctx context.Context, name string) (int, error) {
	m.record("GetContainerPID", name)
	return 12345, nil
}

func (m *MockRuntime) LimitCPU(ctx context.Context, name string, cpus float64, duration *int) (*ContainerInfo, error) {
	m.record("LimitCPU", name, cpus, duration)
	if m.UpdateErr != nil {
		return nil, m.UpdateErr
	}
	return m.getContainer(name)
}

func (m *MockRuntime) LimitMemory(ctx context.Context, name string, bytes int64, duration *int) (*ContainerInfo, error) {
	m.record("LimitMemory", name, bytes, duration)
	if m.UpdateErr != nil {
		return nil, m.UpdateErr
	}
	return m.getContainer(name)
}

func (m *MockRuntime) RevertResources(ctx context.Context, rec registry.FaultRecord) error {
	m.record("RevertResources", rec.Target)
	return nil
}

func (m *MockRuntime) RevertLifecycle(ctx context.Context, rec registry.FaultRecord) error {
	m.record("RevertLifecycle", rec.Target, rec.FaultType)
	if m.RevertErr != nil {
		return m.RevertErr
	}
	info, err := m.getContainer(rec.Target)
	if err != nil {
		return err
	}
	info.Status = "running"
	return nil
}

func (m *MockRuntime) CleanupAll(ctx context.Context) error {
	m.record("CleanupAll")
	return m.CleanupErr
}

func (m *MockRuntime) InjectNetworkDelay(ctx context.Context, target string, latencyMs int, jitterMs int, duration *int) error {
	m.record("InjectNetworkDelay", target, latencyMs, jitterMs, duration)
	return m.DelayErr
}

func (m *MockRuntime) InjectNetworkLoss(ctx context.Context, target string, lossPercent int, duration *int) error {
	m.record("InjectNetworkLoss", target, lossPercent, duration)
	return m.LossErr
}

func (m *MockRuntime) ExecCommand(ctx context.Context, name string, cmd []string) (int, error) {
	m.record("ExecCommand", name, cmd)
	if m.ExecDelay > 0 {
		select {
		case <-time.After(m.ExecDelay):
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
	if m.ExecErr != nil {
		return -1, m.ExecErr
	}
	return m.ExecExit, nil
}

func (m *MockRuntime) ListContainers(ctx context.Context, all bool) ([]ContainerInfo, error) {
	m.record("ListContainers", all)
	if m.ListErr != nil {
		return nil, m.ListErr
	}
	var result []ContainerInfo
	for _, c := range m.Containers {
		result = append(result, *c)
	}
	return result, nil
}

func (m *MockRuntime) Close() {
	m.record("Close")
}
