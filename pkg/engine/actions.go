package engine

import (
	"context"
	"fmt"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/config"
)

// runtimeTypeName returns a stable string identifier for a ContainerRuntime instance.
// Used when persisting FaultRecords to the registry.
func runtimeTypeName(rt ContainerRuntime) string {
	switch rt.(type) {
	case *KubernetesClient:
		return "kubernetes"
	default:
		return "docker"
	}
}

type ActionHandler func(ctx context.Context, client ContainerRuntime, target string, spec config.ActionSpec) (*ContainerInfo, error)

var actionHandlers = map[string]ActionHandler{
	"stop":         actionStop,
	"restart":      actionRestart,
	"pause":        actionPause,
	"delay":        actionDelay,
	"loss":         actionLoss,
	"limit_cpu":    actionLimitCPU,
	"limit_memory": actionLimitMemory,
}

// GetSupportedActions returns a list of all action names supported by the engine.
func GetSupportedActions() []string {
	actions := make([]string, 0, len(actionHandlers))
	for k := range actionHandlers {
		actions = append(actions, k)
	}
	return actions
}

// GetActionHandler returns the handler for a given action name.
func GetActionHandler(name string) (ActionHandler, bool) {
	handler, ok := actionHandlers[name]
	return handler, ok
}

func actionStop(ctx context.Context, client ContainerRuntime, target string, spec config.ActionSpec) (*ContainerInfo, error) {
	return client.StopContainer(ctx, target, 10)
}

func actionRestart(ctx context.Context, client ContainerRuntime, target string, spec config.ActionSpec) (*ContainerInfo, error) {
	return client.RestartContainer(ctx, target, 10)
}

func actionPause(ctx context.Context, client ContainerRuntime, target string, spec config.ActionSpec) (*ContainerInfo, error) {
	return client.PauseContainer(ctx, target)
}

func actionDelay(ctx context.Context, client ContainerRuntime, target string, spec config.ActionSpec) (*ContainerInfo, error) {
	if err := client.InjectNetworkDelay(ctx, target, spec.LatencyMs, spec.JitterMs, spec.Duration); err != nil {
		return nil, err
	}
	return &ContainerInfo{Name: target, Status: "running (delayed)"}, nil
}

func actionLoss(ctx context.Context, client ContainerRuntime, target string, spec config.ActionSpec) (*ContainerInfo, error) {
	if err := client.InjectNetworkLoss(ctx, target, spec.LossPercent, spec.Duration); err != nil {
		return nil, err
	}
	return &ContainerInfo{Name: target, Status: "running (lossy)"}, nil
}

func actionLimitCPU(ctx context.Context, client ContainerRuntime, target string, spec config.ActionSpec) (*ContainerInfo, error) {
	if spec.CPUs <= 0 {
		return nil, fmt.Errorf("limit_cpu needs a positive 'cpus' value, got %g", spec.CPUs)
	}
	return client.LimitCPU(ctx, target, spec.CPUs, spec.Duration)
}

func actionLimitMemory(ctx context.Context, client ContainerRuntime, target string, spec config.ActionSpec) (*ContainerInfo, error) {
	if spec.MemoryMB <= 0 {
		return nil, fmt.Errorf("limit_memory needs a positive 'memory_mb' value, got %d", spec.MemoryMB)
	}
	return client.LimitMemory(ctx, target, int64(spec.MemoryMB)*1024*1024, spec.Duration)
}

func Dispatch(ctx context.Context, action config.ActionSpec, client ContainerRuntime, target string) (*ContainerInfo, error) {
	handler, ok := actionHandlers[action.Name]
	if !ok {
		return nil, fmt.Errorf("unknown action '%s'", action.Name)
	}
	return handler(ctx, client, target, action)
}
