package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
)

const dockerRuntimeName = "docker"

// DockerClient implements the ContainerRuntime interface for Docker.

type DockerClient struct {
	cli             *client.Client
	allowedTargets  map[string]bool
	networkManager  *NetworkChaosManager
	resourceManager *ResourceChaosManager
	lifecycle       *LifecycleChaosManager

	idCache   map[string]cachedEntry
	idCacheMu sync.RWMutex
}

type cachedEntry struct {
	id        string
	expiresAt time.Time
}

func tryConnectWithOpts(allowedTargets []string, opt client.Opt) (*DockerClient, error) {
	cli, err := client.NewClientWithOpts(opt, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	_, err = cli.Ping(context.Background())
	if err != nil {
		return nil, err
	}

	var allowed map[string]bool
	if allowedTargets != nil {
		allowed = make(map[string]bool)
		for _, t := range allowedTargets {
			allowed[t] = true
		}
	}

	d := &DockerClient{
		cli:            cli,
		allowedTargets: allowed,
		networkManager: NewNetworkChaosManager(),
		idCache:        make(map[string]cachedEntry),
	}
	d.resourceManager = NewResourceChaosManager(d, dockerRuntimeName)
	d.lifecycle = NewLifecycleChaosManager(d.bringBack)
	return d, nil
}

// SetRegistry wires the persistent fault registry into the chaos managers.
// Must be called before chaos injection begins.
func (d *DockerClient) SetRegistry(r *registry.FaultRegistry) {
	d.networkManager.SetRegistry(r)
	d.resourceManager.SetRegistry(r)
	d.lifecycle.SetRegistry(r)
}

func NewDockerClient(allowedTargets []string) (*DockerClient, error) {
	homeDir, _ := os.UserHomeDir()
	currentContext := ""

	// Read the active Docker context from ~/.docker/config.json up front —
	// it's used both for the production-safety check below and endpoint
	// resolution further down.
	if homeDir != "" {
		data, err := os.ReadFile(filepath.Join(homeDir, ".docker", "config.json"))
		if err == nil {
			var cfg struct {
				CurrentContext string `json:"currentContext"`
			}
			if json.Unmarshal(data, &cfg) == nil {
				currentContext = cfg.CurrentContext
			}
		}
	}

	// 0. Safety: prevent accidental use in production environments.
	// Note: if DOCKER_HOST is set, currentContext still reflects the local
	// ~/.docker/config.json context (which may be unrelated to the host
	// DOCKER_HOST actually points at) — this heuristic cannot see into a
	// remote DOCKER_HOST target, only ENTROPY_ENVIRONMENT covers that case.
	if err := checkProductionSafety(currentContext); err != nil {
		return nil, err
	}

	// 1. Explicit DOCKER_HOST bypasses everything
	if os.Getenv("DOCKER_HOST") != "" {
		return tryConnectWithOpts(allowedTargets, client.FromEnv)
	}

	var endpoints []string

	// 3. Build prioritized endpoint list
	if currentContext == "desktop-linux" && runtime.GOOS == "linux" && homeDir != "" {
		endpoints = append(endpoints, "unix://"+filepath.Join(homeDir, ".docker", "desktop", "docker.sock"))
	}

	if runtime.GOOS == "linux" {
		endpoints = append(endpoints, "unix:///var/run/docker.sock")
		if homeDir != "" {
			endpoints = append(endpoints, "unix://"+filepath.Join(homeDir, ".docker", "desktop", "docker.sock"))
		}
	} else if runtime.GOOS == "darwin" {
		if homeDir != "" {
			endpoints = append(endpoints, "unix://"+filepath.Join(homeDir, ".docker", "run", "docker.sock"))
		}
		endpoints = append(endpoints, "unix:///var/run/docker.sock")
	} else if runtime.GOOS == "windows" {
		endpoints = append(endpoints, "npipe:////./pipe/docker_engine")
	}

	// 4. Try endpoints sequentially
	var lastErr error
	for _, ep := range endpoints {
		dc, err := tryConnectWithOpts(allowedTargets, client.WithHost(ep))
		if err == nil {
			return dc, nil
		}
		lastErr = err
	}

	// 5. Final fallback to FromEnv (default docker behavior)
	dc, err := tryConnectWithOpts(allowedTargets, client.FromEnv)
	if err == nil {
		return dc, nil
	}

	return nil, fmt.Errorf("cannot connect to Docker daemon. Checked multiple endpoints. Last error: %w", lastErr)
}

func (d *DockerClient) assertAllowed(name string) error {
	if d.allowedTargets != nil && !d.allowedTargets[name] {
		return fmt.Errorf("'%s' is not in the configured chaos targets", name)
	}
	return nil
}

func (d *DockerClient) getContainerID(ctx context.Context, name string) (string, error) {
	d.idCacheMu.RLock()
	entry, ok := d.idCache[name]
	d.idCacheMu.RUnlock()
	if ok && time.Now().Before(entry.expiresAt) {
		return entry.id, nil
	}

	// Try finding by name filter first (O(1) on Docker daemon side vs O(N))
	args := filters.NewArgs()
	args.Add("name", "^/?"+name+"$")
	containers, err := d.cli.ContainerList(ctx, types.ContainerListOptions{
		All:     true,
		Filters: args,
	})
	if err != nil {
		return "", err
	}

	if len(containers) == 0 {
		// Fallback to compose service label filter
		args = filters.NewArgs()
		args.Add("label", "com.docker.compose.service="+name)
		containers, err = d.cli.ContainerList(ctx, types.ContainerListOptions{
			All:     true,
			Filters: args,
		})
		if err != nil {
			return "", err
		}
	}

	for _, c := range containers {
		for _, n := range c.Names {
			if strings.TrimPrefix(n, "/") == name {
				d.cacheID(name, c.ID)
				return c.ID, nil
			}
		}
		if c.Labels["com.docker.compose.service"] == name {
			d.cacheID(name, c.ID)
			return c.ID, nil
		}
	}
	return "", fmt.Errorf("container not found: %s: %w", name, registry.ErrTargetGone)
}

func (d *DockerClient) cacheID(name, id string) {
	d.idCacheMu.Lock()
	defer d.idCacheMu.Unlock()
	d.idCache[name] = cachedEntry{
		id:        id,
		expiresAt: time.Now().Add(30 * time.Second),
	}
}

func (d *DockerClient) getContainerInfo(ctx context.Context, id string) (*ContainerInfo, error) {
	c, err := d.cli.ContainerInspect(ctx, id)
	if err != nil {
		return nil, err
	}

	ports := make(map[string]string)
	for k, v := range c.NetworkSettings.Ports {
		if len(v) > 0 {
			ports[string(k)] = v[0].HostPort
		}
	}

	imageName := c.Config.Image

	return &ContainerInfo{
		ID:     c.ID[:12],
		Name:   strings.TrimPrefix(c.Name, "/"),
		Image:  imageName,
		Status: c.State.Status,
		Ports:  ports,
	}, nil
}

func (d *DockerClient) ListContainers(ctx context.Context, all bool) ([]ContainerInfo, error) {
	containers, err := d.cli.ContainerList(ctx, types.ContainerListOptions{All: all})
	if err != nil {
		return nil, err
	}

	var res []ContainerInfo
	for _, c := range containers {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}

		ports := make(map[string]string)
		for _, p := range c.Ports {
			if p.PublicPort != 0 {
				ports[fmt.Sprintf("%d/%s", p.PrivatePort, p.Type)] = fmt.Sprintf("%d", p.PublicPort)
			}
		}

		res = append(res, ContainerInfo{
			ID:     c.ID[:12],
			Name:   name,
			Image:  c.Image,
			Status: c.State,
			Ports:  ports,
		})
	}
	return res, nil
}

func (d *DockerClient) StopContainer(ctx context.Context, name string, timeout int) (*ContainerInfo, error) {
	if err := d.assertAllowed(name); err != nil {
		return nil, err
	}
	id, err := d.getContainerID(ctx, name)
	if err != nil {
		return nil, err
	}

	// Stopping a container that is already down would prove nothing, and the
	// rollback would start something that was not running before the run.
	if err := d.requireRunning(ctx, id, name); err != nil {
		return nil, err
	}
	if err := d.lifecycle.Begin(dockerRuntimeName, name, registry.FaultTypeStop); err != nil {
		return nil, err
	}

	t := timeout
	err = d.cli.ContainerStop(ctx, id, container.StopOptions{Timeout: &t})
	if err != nil {
		return nil, fmt.Errorf("failed to stop container %s: %w", name, err)
	}

	return d.getContainerInfo(ctx, id)
}

func (d *DockerClient) RestartContainer(ctx context.Context, name string, timeout int) (*ContainerInfo, error) {
	if err := d.assertAllowed(name); err != nil {
		return nil, err
	}
	id, err := d.getContainerID(ctx, name)
	if err != nil {
		return nil, err
	}

	t := timeout
	err = d.cli.ContainerRestart(ctx, id, container.StopOptions{Timeout: &t})
	if err != nil {
		return nil, fmt.Errorf("failed to restart container %s: %w", name, err)
	}
	d.lifecycle.Resolve(dockerRuntimeName, name)

	return d.getContainerInfo(ctx, id)
}

func (d *DockerClient) PauseContainer(ctx context.Context, name string) (*ContainerInfo, error) {
	if err := d.assertAllowed(name); err != nil {
		return nil, err
	}
	id, err := d.getContainerID(ctx, name)
	if err != nil {
		return nil, err
	}

	if err := d.requireRunning(ctx, id, name); err != nil {
		return nil, err
	}
	if err := d.lifecycle.Begin(dockerRuntimeName, name, registry.FaultTypePause); err != nil {
		return nil, err
	}

	err = d.cli.ContainerPause(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to pause container %s: %w", name, err)
	}

	return d.getContainerInfo(ctx, id)
}

func (d *DockerClient) UnpauseContainer(ctx context.Context, name string) (*ContainerInfo, error) {
	if err := d.assertAllowed(name); err != nil {
		return nil, err
	}
	id, err := d.getContainerID(ctx, name)
	if err != nil {
		return nil, err
	}

	err = d.cli.ContainerUnpause(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to unpause container %s: %w", name, err)
	}
	d.lifecycle.Resolve(dockerRuntimeName, name)

	return d.getContainerInfo(ctx, id)
}

func (d *DockerClient) GetContainerPID(ctx context.Context, name string) (int, error) {
	if err := d.assertAllowed(name); err != nil {
		return 0, err
	}
	id, err := d.getContainerID(ctx, name)
	if err != nil {
		return 0, err
	}

	c, err := d.cli.ContainerInspect(ctx, id)
	if err != nil {
		return 0, err
	}

	if !c.State.Running {
		return 0, fmt.Errorf("container is %s, not running", c.State.Status)
	}

	if c.State.Pid == 0 {
		return 0, fmt.Errorf("PID is 0 or missing")
	}

	return c.State.Pid, nil
}

// requireRunning returns an error unless the container is running and not paused.
func (d *DockerClient) requireRunning(ctx context.Context, id, name string) error {
	c, err := d.cli.ContainerInspect(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to inspect container %s: %w", name, err)
	}
	if !c.State.Running || c.State.Paused {
		return fmt.Errorf("container %s is %s, not running", name, c.State.Status)
	}
	return nil
}

// describeState adds registry.ErrTargetGone or registry.ErrTargetNotRunning to
// err when the container was removed or has no running process.
func (d *DockerClient) describeState(ctx context.Context, id string, err error) error {
	c, inspectErr := d.cli.ContainerInspect(ctx, id)
	switch {
	case client.IsErrNotFound(inspectErr):
		return errors.Join(err, registry.ErrTargetGone)
	case inspectErr == nil && !c.State.Running:
		return errors.Join(err, registry.ErrTargetNotRunning)
	default:
		return err
	}
}

// bringBack returns a container that was stopped or paused to the running state.
func (d *DockerClient) bringBack(ctx context.Context, rec registry.FaultRecord) error {
	id, err := d.getContainerID(ctx, rec.Target)
	if err != nil {
		return err
	}
	c, err := d.cli.ContainerInspect(ctx, id)
	if err != nil {
		return d.describeState(ctx, id, err)
	}

	if rec.FaultType == registry.FaultTypePause {
		if !c.State.Paused {
			return nil
		}
		return d.cli.ContainerUnpause(ctx, id)
	}

	// Somebody already started it again after the fault.
	startedAt, err := time.Parse(time.RFC3339Nano, c.State.StartedAt)
	if err == nil && c.State.Running && startedAt.After(rec.InjectedAt) {
		return nil
	}

	// Restart rather than start: if the stop request was interrupted, the
	// container can still be on its way down, and a start would do nothing.
	t := 10
	return d.cli.ContainerRestart(ctx, id, container.StopOptions{Timeout: &t})
}

// RevertLifecycle brings back a target that was stopped or paused, possibly
// by an earlier entropy process. Satisfies registry.Reverter.
func (d *DockerClient) RevertLifecycle(ctx context.Context, rec registry.FaultRecord) error {
	if err := d.assertAllowed(rec.Target); err != nil {
		return err
	}
	if err := d.bringBack(ctx, rec); err != nil {
		return err
	}
	d.lifecycle.Resolve(dockerRuntimeName, rec.Target)
	return nil
}

func (d *DockerClient) readLimits(ctx context.Context, name string) (TargetLimits, error) {
	id, err := d.getContainerID(ctx, name)
	if err != nil {
		return TargetLimits{}, err
	}
	c, err := d.cli.ContainerInspect(ctx, id)
	if err != nil {
		return TargetLimits{}, fmt.Errorf("failed to inspect container %s: %w", name, err)
	}
	r := c.HostConfig.Resources
	return TargetLimits{
		NanoCPUs:   r.NanoCPUs,
		CPUQuota:   r.CPUQuota,
		CPUPeriod:  r.CPUPeriod,
		Memory:     r.Memory,
		MemorySwap: r.MemorySwap,
	}, nil
}

func (d *DockerClient) updateLimits(ctx context.Context, name string, res container.Resources) error {
	id, err := d.getContainerID(ctx, name)
	if err != nil {
		return err
	}
	if _, err := d.cli.ContainerUpdate(ctx, id, container.UpdateConfig{Resources: res}); err != nil {
		return fmt.Errorf("failed to update resources for container %s: %w", name, d.describeState(ctx, id, err))
	}
	return nil
}

const defaultCPUPeriod = 100000 // µs, the kernel default

// restoreLimits puts the original limits back.
//
// In Docker's update API zero means "leave this field alone", not "no limit",
// so an unlimited CPU quota has to be requested explicitly as -1. For memory
// Docker offers no such value: a limit that was added later cannot be removed
// again. An originally unlimited container therefore gets the total memory of
// the host as its limit, which has the same effect.
func (d *DockerClient) restoreLimits(ctx context.Context, name string, faultType registry.FaultType, orig TargetLimits) error {
	var res container.Resources
	if faultType == registry.FaultTypeCPULimit {
		switch {
		case orig.NanoCPUs > 0:
			res.NanoCPUs = orig.NanoCPUs
		case orig.CPUQuota > 0:
			res.CPUQuota = orig.CPUQuota
			res.CPUPeriod = orig.CPUPeriod
			if res.CPUPeriod == 0 {
				res.CPUPeriod = defaultCPUPeriod
			}
		default:
			res.CPUQuota = -1
		}
		return d.updateLimits(ctx, name, res)
	}

	res.Memory, res.MemorySwap = orig.Memory, orig.MemorySwap
	if res.Memory <= 0 || res.MemorySwap <= 0 {
		info, err := d.cli.Info(ctx)
		if err != nil {
			return fmt.Errorf("failed to read the memory size of the Docker host: %w", err)
		}
		if res.Memory <= 0 {
			res.Memory = info.MemTotal
		}
		res.MemorySwap = res.Memory + info.MemTotal
	}
	return d.updateLimits(ctx, name, res)
}

// LimitCPU restricts the container to the given number of CPUs.
func (d *DockerClient) LimitCPU(ctx context.Context, name string, cpus float64, duration *int) (*ContainerInfo, error) {
	return d.limit(ctx, name, registry.FaultTypeCPULimit, duration, func(orig TargetLimits) container.Resources {
		// Docker refuses a CPU quota on a container that was created with
		// --cpus (`cpus:` in Compose), so use the same field as the container.
		if orig.NanoCPUs > 0 {
			return container.Resources{NanoCPUs: int64(cpus * 1e9)}
		}
		return container.Resources{CPUQuota: int64(cpus * defaultCPUPeriod), CPUPeriod: defaultCPUPeriod}
	})
}

// LimitMemory restricts the memory of the container. The swap limit is set to
// the same value, so the container cannot escape the limit by swapping.
func (d *DockerClient) LimitMemory(ctx context.Context, name string, bytes int64, duration *int) (*ContainerInfo, error) {
	return d.limit(ctx, name, registry.FaultTypeMemoryLimit, duration, func(TargetLimits) container.Resources {
		return container.Resources{Memory: bytes, MemorySwap: bytes}
	})
}

func (d *DockerClient) limit(ctx context.Context, name string, faultType registry.FaultType, duration *int, resources func(orig TargetLimits) container.Resources) (*ContainerInfo, error) {
	if err := d.assertAllowed(name); err != nil {
		return nil, err
	}
	err := d.resourceManager.Apply(ctx, name, faultType, duration, func(orig TargetLimits) error {
		return d.updateLimits(ctx, name, resources(orig))
	})
	if err != nil {
		return nil, err
	}
	id, err := d.getContainerID(ctx, name)
	if err != nil {
		return nil, err
	}
	return d.getContainerInfo(ctx, id)
}

func (d *DockerClient) ExecCommand(ctx context.Context, name string, cmd []string) (int, error) {
	if err := d.assertAllowed(name); err != nil {
		return -1, err
	}
	id, err := d.getContainerID(ctx, name)
	if err != nil {
		return -1, err
	}

	execConfig := types.ExecConfig{
		Cmd:          cmd,
		AttachStdout: false,
		AttachStderr: false,
	}

	resp, err := d.cli.ContainerExecCreate(ctx, id, execConfig)
	if err != nil {
		return -1, fmt.Errorf("failed to create exec in container %s: %w", name, d.describeState(ctx, id, err))
	}

	err = d.cli.ContainerExecStart(ctx, resp.ID, types.ExecStartCheck{})
	if err != nil {
		return -1, fmt.Errorf("failed to start exec in container %s: %w", name, err)
	}

	// Poll until the exec command finishes, respecting context cancellation
	// using exponential backoff to reduce CPU usage
	delay := 50 * time.Millisecond
	for i := 0; i < 50; i++ {
		select {
		case <-ctx.Done():
			return -1, fmt.Errorf("exec cancelled in container %s: %w", name, ctx.Err())
		default:
		}
		inspectResp, err := d.cli.ContainerExecInspect(ctx, resp.ID)
		if err != nil {
			return -1, fmt.Errorf("failed to inspect exec in container %s: %w", name, err)
		}
		if !inspectResp.Running {
			return inspectResp.ExitCode, nil
		}
		time.Sleep(delay)
		if delay < 500*time.Millisecond {
			delay *= 2
		}
	}

	return -1, fmt.Errorf("timeout waiting for exec command to complete in container %s", name)
}

func (d *DockerClient) InjectNetworkDelay(ctx context.Context, target string, latencyMs int, jitterMs int, duration *int) error {
	if err := d.assertAllowed(target); err != nil {
		return err
	}
	return d.networkManager.InjectDelay(ctx, d, target, latencyMs, jitterMs, duration)
}

func (d *DockerClient) InjectNetworkLoss(ctx context.Context, target string, lossPercent int, duration *int) error {
	if err := d.assertAllowed(target); err != nil {
		return err
	}
	return d.networkManager.InjectLoss(ctx, d, target, lossPercent, duration)
}

// RevertResources restores the limits stored in the record. Satisfies registry.Reverter.
func (d *DockerClient) RevertResources(ctx context.Context, rec registry.FaultRecord) error {
	if err := d.assertAllowed(rec.Target); err != nil {
		return err
	}
	return d.restoreLimits(ctx, rec.Target, rec.FaultType, limitsFromParams(rec.Params))
}

func (d *DockerClient) CleanupAll(ctx context.Context) error {
	// Containers have to be running again before tc can be executed in them.
	return errors.Join(
		d.lifecycle.ClearAll(ctx),
		d.networkManager.ClearAll(ctx),
		d.resourceManager.ClearAll(ctx),
	)
}

func (d *DockerClient) Close() {
	if d.cli != nil {
		_ = d.cli.Close()
	}
}
