package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
)

const kubernetesRuntimeName = "kubernetes"

// KubernetesClient implements the ContainerRuntime interface for Kubernetes clusters.
//
// Supported actions:
//   - stop      → deletes the pod (ReplicaSet/Deployment recreates it)
//   - restart   → same as stop (delete + recreate by controller)
//   - delay     → injects tc/netem via an ephemeral netshoot sidecar
//   - loss      → injects tc/netem via an ephemeral netshoot sidecar
//   - exec      → runs a command in the first container of the pod
//   - limit_cpu → patches the pod's container resource limits via JSON patch
//
// Unsupported actions (return clear errors):
//   - pause     → requires CRI-level SIGSTOP, not available via K8s API
//   - unpause   → same as pause
//   - GetContainerPID → not available via standard K8s API
type KubernetesClient struct {
	clientset       *kubernetes.Clientset
	config          *rest.Config
	namespace       string
	allowedTargets  map[string]bool
	resourceManager *ResourceChaosManager
	networkManager  *NetworkChaosManager
}

func NewKubernetesClient(allowedTargets []string) (*KubernetesClient, error) {
	// Build config and clientset from a single source of truth.
	// Previously, buildK8sConfig() and newK8sClientSet() were called separately,
	// creating two independent configs that could theoretically diverge.
	config, contextName, err := buildK8sConfig()
	if err != nil {
		return nil, err
	}

	// 0. Safety: prevent accidental use in production environments
	if err := checkProductionSafety(contextName); err != nil {
		return nil, err
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	ns := resolveNamespace("")

	var allowed map[string]bool
	if allowedTargets != nil {
		allowed = make(map[string]bool)
		for _, t := range allowedTargets {
			allowed[t] = true
		}
	}

	k := &KubernetesClient{
		clientset:      clientset,
		config:         config,
		namespace:      ns,
		allowedTargets: allowed,
		networkManager: NewNetworkChaosManager(),
	}
	k.resourceManager = NewResourceChaosManager(k, kubernetesRuntimeName)
	return k, nil
}

// SetRegistry wires the persistent fault registry into the chaos managers.
// Must be called before chaos injection begins.
func (k *KubernetesClient) SetRegistry(r *registry.FaultRegistry) {
	k.networkManager.SetRegistry(r)
	k.resourceManager.SetRegistry(r)
}

func (k *KubernetesClient) assertAllowed(name string) error {
	if k.allowedTargets != nil && !k.allowedTargets[name] {
		return fmt.Errorf("'%s' is not in the configured chaos targets", name)
	}
	return nil
}

func (k *KubernetesClient) findPod(ctx context.Context, name string) (*corev1.Pod, error) {
	// Try exact pod name match first (O(1) API call)
	p, err := k.clientset.CoreV1().Pods(k.namespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil && p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning {
		return p, nil
	}

	// Try common label selectors (Server-side filtering, much faster than listing all)
	selectors := []string{
		fmt.Sprintf("app=%s", name),
		fmt.Sprintf("app.kubernetes.io/name=%s", name),
	}

	for _, selector := range selectors {
		pods, err := k.clientset.CoreV1().Pods(k.namespace).List(ctx, metav1.ListOptions{
			LabelSelector: selector,
		})
		if err == nil && len(pods.Items) > 0 {
			// Prefer Running pods
			for _, p := range pods.Items {
				if p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
					return &p, nil
				}
			}
			return &pods.Items[0], nil
		}
	}

	// Fallback: find by name prefix (expensive in large namespaces)
	pods, err := k.clientset.CoreV1().Pods(k.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list pods in namespace '%s': %w", k.namespace, err)
	}
	for i, p := range pods.Items {
		if strings.HasPrefix(p.Name, name) && p.DeletionTimestamp == nil {
			return &pods.Items[i], nil
		}
	}

	return nil, fmt.Errorf("no running pod found for target '%s' in namespace '%s'", name, k.namespace)
}

func (k *KubernetesClient) mapPodToContainerInfo(p *corev1.Pod) *ContainerInfo {
	status := string(p.Status.Phase)
	if p.DeletionTimestamp != nil {
		status = "terminating"
	}

	image := ""
	if len(p.Spec.Containers) > 0 {
		image = p.Spec.Containers[0].Image
	}

	ports := make(map[string]string)
	for _, c := range p.Spec.Containers {
		for _, port := range c.Ports {
			ports[fmt.Sprintf("%d/%s", port.ContainerPort, port.Protocol)] = fmt.Sprintf("%d", port.HostPort)
		}
	}

	return &ContainerInfo{
		ID:     string(p.UID)[:12],
		Name:   p.Name,
		Image:  image,
		Status: status,
		Ports:  ports,
	}
}

func (k *KubernetesClient) ListContainers(ctx context.Context, all bool) ([]ContainerInfo, error) {
	pods, err := k.clientset.CoreV1().Pods(k.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list pods in namespace '%s': %w", k.namespace, err)
	}

	var res []ContainerInfo
	for _, p := range pods.Items {
		if !all && p.Status.Phase != corev1.PodRunning {
			continue
		}
		res = append(res, *k.mapPodToContainerInfo(&p))
	}
	return res, nil
}

func (k *KubernetesClient) StopContainer(ctx context.Context, name string, timeout int) (*ContainerInfo, error) {
	if err := k.assertAllowed(name); err != nil {
		return nil, err
	}
	p, err := k.findPod(ctx, name)
	if err != nil {
		return nil, err
	}

	var gracePeriodSeconds int64 = int64(timeout)
	err = k.clientset.CoreV1().Pods(k.namespace).Delete(ctx, p.Name, metav1.DeleteOptions{
		GracePeriodSeconds: &gracePeriodSeconds,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to delete pod %s: %w", p.Name, err)
	}

	info := k.mapPodToContainerInfo(p)
	info.Status = "terminating"
	return info, nil
}

func (k *KubernetesClient) RestartContainer(ctx context.Context, name string, timeout int) (*ContainerInfo, error) {
	// In K8s, "restarting" a pod means deleting it. The owning controller (Deployment/ReplicaSet)
	// automatically creates a new replacement pod.
	return k.StopContainer(ctx, name, timeout)
}

// PauseContainer is not supported in Kubernetes via the standard API.
// Pausing a container requires sending SIGSTOP to the container process via the CRI (containerd/cri-o),
// which is not exposed through the Kubernetes API server.
func (k *KubernetesClient) PauseContainer(ctx context.Context, name string) (*ContainerInfo, error) {
	return nil, fmt.Errorf(
		"pause is not supported in Kubernetes runtime\n" +
			"  → Reason: pausing requires CRI-level SIGSTOP which is not available via the Kubernetes API\n" +
			"  → Alternative: use 'stop' action to delete the pod (controller will recreate it)",
	)
}

// UnpauseContainer is not supported in Kubernetes via the standard API.
func (k *KubernetesClient) UnpauseContainer(ctx context.Context, name string) (*ContainerInfo, error) {
	return nil, fmt.Errorf(
		"unpause is not supported in Kubernetes runtime\n" +
			"  → Reason: pausing requires CRI-level SIGSTOP which is not available via the Kubernetes API",
	)
}

// GetContainerPID is not supported in Kubernetes via the standard API.
func (k *KubernetesClient) GetContainerPID(ctx context.Context, name string) (int, error) {
	return 0, fmt.Errorf(
		"GetContainerPID is not supported in Kubernetes via the standard API\n" +
			"  → Use ExecCommand to run 'sh -c echo $$ ' inside the container if needed",
	)
}

// injectEphemeralNetshoot adds a netshoot ephemeral container to the pod for network chaos injection.
// It waits up to 30 seconds for the container to become Running before returning.
func (k *KubernetesClient) injectEphemeralNetshoot(ctx context.Context, pod *corev1.Pod) error {
	// Check if already injected
	for _, ec := range pod.Spec.EphemeralContainers {
		if ec.Name == "chaos-netshoot" {
			// Verify it's actually running
			for _, ecStatus := range pod.Status.EphemeralContainerStatuses {
				if ecStatus.Name == "chaos-netshoot" && ecStatus.State.Running != nil {
					return nil
				}
			}
			// It exists but isn't Running yet — fall through to wait logic below
		}
	}

	// Make the netshoot image configurable for air-gapped environments.
	// SECURITY: Default is pinned to a specific version tag instead of :latest
	// to prevent supply chain attacks via mutable image tags.
	// For maximum security, use a digest: ENTROPY_NETSHOOT_IMAGE=nicolaka/netshoot@sha256:<hash>
	netshootImage := os.Getenv("ENTROPY_NETSHOOT_IMAGE")
	if netshootImage == "" {
		netshootImage = "nicolaka/netshoot:v0.13"
	}

	// SECURITY: Hardened security context for the ephemeral container.
	// NET_ADMIN is the only capability granted (required for tc/netem).
	// All other capabilities are explicitly dropped to minimize the attack surface.
	allowPrivEsc := false
	readOnlyFS := true
	runAsNonRoot := true
	var runAsUser int64 = 1000

	// Build the ephemeral container spec with hardened security
	ec := corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name:            "chaos-netshoot",
			Image:           netshootImage,
			ImagePullPolicy: corev1.PullIfNotPresent,
			SecurityContext: &corev1.SecurityContext{
				Capabilities: &corev1.Capabilities{
					Add:  []corev1.Capability{"NET_ADMIN"},
					Drop: []corev1.Capability{"ALL"},
				},
				AllowPrivilegeEscalation: &allowPrivEsc,
				ReadOnlyRootFilesystem:   &readOnlyFS,
				RunAsNonRoot:             &runAsNonRoot,
				RunAsUser:                &runAsUser,
			},
			TTY:     false,
			Stdin:   false,
			Command: []string{"sh", "-c", "sleep 3600"}, // Keep alive for chaos window
		},
	}

	pod.Spec.EphemeralContainers = append(pod.Spec.EphemeralContainers, ec)
	_, err := k.clientset.CoreV1().Pods(k.namespace).UpdateEphemeralContainers(ctx, pod.Name, pod, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to inject ephemeral netshoot container into pod '%s': %w", pod.Name, err)
	}

	// Wait for the ephemeral container to become Running (up to 30 seconds)
	// using exponential backoff to reduce API server load
	deadline := time.Now().Add(30 * time.Second)
	delay := 100 * time.Millisecond
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("context cancelled while waiting for chaos-netshoot to start: %w", ctx.Err())
		default:
		}

		updated, err := k.clientset.CoreV1().Pods(k.namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to poll ephemeral container status for pod '%s': %w", pod.Name, err)
		}

		for _, ecStatus := range updated.Status.EphemeralContainerStatuses {
			if ecStatus.Name == "chaos-netshoot" && ecStatus.State.Running != nil {
				return nil // Ready!
			}
			if ecStatus.State.Waiting != nil && ecStatus.State.Waiting.Reason == "ErrImagePull" {
				return fmt.Errorf("failed to pull chaos-netshoot image: %s", ecStatus.State.Waiting.Message)
			}
		}

		time.Sleep(delay)
		if delay < 2*time.Second {
			delay *= 2
		}
	}

	return fmt.Errorf("timeout: chaos-netshoot container in pod '%s' did not become Running within 30s", pod.Name)
}

func (k *KubernetesClient) InjectNetworkDelay(ctx context.Context, target string, latencyMs int, jitterMs int, duration *int) error {
	if err := k.assertAllowed(target); err != nil {
		return err
	}

	// Ensure the ephemeral netshoot sidecar is injected before delegating to the manager
	p, err := k.findPod(ctx, target)
	if err != nil {
		return err
	}
	if err := k.injectEphemeralNetshoot(ctx, p); err != nil {
		return fmt.Errorf("failed to inject ephemeral container: %w", err)
	}

	// Delegate to NetworkChaosManager which handles duration-based auto-revert.
	// The manager uses ExecCommand (via ContainerRuntime interface) to run tc inside
	// the chaos-netshoot ephemeral container, matching Docker client behavior.
	return k.networkManager.InjectDelay(ctx, k, target, latencyMs, jitterMs, duration)
}

func (k *KubernetesClient) InjectNetworkLoss(ctx context.Context, target string, lossPercent int, duration *int) error {
	if err := k.assertAllowed(target); err != nil {
		return err
	}

	p, err := k.findPod(ctx, target)
	if err != nil {
		return err
	}
	if err := k.injectEphemeralNetshoot(ctx, p); err != nil {
		return fmt.Errorf("failed to inject ephemeral container: %w", err)
	}

	return k.networkManager.InjectLoss(ctx, k, target, lossPercent, duration)
}

func (k *KubernetesClient) execInContainer(ctx context.Context, podName string, containerName string, cmd []string) (int, error) {
	req := k.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(k.namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: containerName,
			Command:   cmd,
			Stdout:    true,
			Stderr:    true,
			TTY:       false,
		}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(k.config, "POST", req.URL())
	if err != nil {
		return -1, fmt.Errorf("failed to create spdy executor for pod '%s': %w", podName, err)
	}

	var stdout, stderr bytes.Buffer
	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
		Tty:    false,
	})

	if err != nil {
		// tc returns "RTNETLINK answers: File exists" when rule is already set — treat as idempotent success
		if strings.Contains(stderr.String(), "File exists") {
			return 0, nil
		}
		return 1, fmt.Errorf("exec failed in pod '%s' container '%s': %w. Stderr: %s", podName, containerName, err, stderr.String())
	}

	return 0, nil
}

// readLimits returns the limits of the first container of the pod. CPU is
// reported in NanoCPUs.
func (k *KubernetesClient) readLimits(ctx context.Context, name string) (TargetLimits, error) {
	p, err := k.findPod(ctx, name)
	if err != nil {
		return TargetLimits{}, err
	}
	if len(p.Spec.Containers) == 0 {
		return TargetLimits{}, fmt.Errorf("pod '%s' has no containers", p.Name)
	}
	limits := p.Spec.Containers[0].Resources.Limits
	return TargetLimits{
		NanoCPUs: limits.Cpu().MilliValue() * 1e6,
		Memory:   limits.Memory().Value(),
	}, nil
}

// patchLimit sets one limit on the first container of the pod. value is a JSON
// value; null removes the limit. Requests are left unchanged.
func (k *KubernetesClient) patchLimit(ctx context.Context, name, resource, value string) (*ContainerInfo, error) {
	p, err := k.findPod(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(p.Spec.Containers) == 0 {
		return nil, fmt.Errorf("pod '%s' has no containers to patch", p.Name)
	}

	patch := fmt.Sprintf(`{"spec":{"containers":[{"name":"%s","resources":{"limits":{"%s":%s}}}]}}`,
		p.Spec.Containers[0].Name, resource, value)
	_, err = k.clientset.CoreV1().Pods(k.namespace).Patch(
		ctx, p.Name, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to patch resources for pod '%s': %w\n  → Note: in-place resource updates require 'InPlacePodVerticalScaling' feature gate enabled on the cluster", p.Name, err)
	}
	return k.mapPodToContainerInfo(p), nil
}

func (k *KubernetesClient) restoreLimits(ctx context.Context, name string, faultType registry.FaultType, orig TargetLimits) error {
	resource, value := "cpu", "null"
	if faultType == registry.FaultTypeMemoryLimit {
		resource = "memory"
		if orig.Memory > 0 {
			value = fmt.Sprintf(`"%d"`, orig.Memory)
		}
	} else if orig.NanoCPUs > 0 {
		value = fmt.Sprintf(`"%dm"`, orig.NanoCPUs/1e6)
	}
	_, err := k.patchLimit(ctx, name, resource, value)
	return err
}

func (k *KubernetesClient) limit(ctx context.Context, name string, faultType registry.FaultType, duration *int, resource, value string) (*ContainerInfo, error) {
	if err := k.assertAllowed(name); err != nil {
		return nil, err
	}
	var info *ContainerInfo
	err := k.resourceManager.Apply(ctx, name, faultType, duration, func(TargetLimits) error {
		var err error
		info, err = k.patchLimit(ctx, name, resource, value)
		return err
	})
	return info, err
}

// LimitCPU restricts the first container of the pod to the given number of CPUs.
func (k *KubernetesClient) LimitCPU(ctx context.Context, name string, cpus float64, duration *int) (*ContainerInfo, error) {
	return k.limit(ctx, name, registry.FaultTypeCPULimit, duration, "cpu", fmt.Sprintf(`"%dm"`, int64(cpus*1000)))
}

// LimitMemory restricts the memory of the first container of the pod.
func (k *KubernetesClient) LimitMemory(ctx context.Context, name string, bytes int64, duration *int) (*ContainerInfo, error) {
	return k.limit(ctx, name, registry.FaultTypeMemoryLimit, duration, "memory", fmt.Sprintf(`"%d"`, bytes))
}

func (k *KubernetesClient) ExecCommand(ctx context.Context, name string, cmd []string) (int, error) {
	if err := k.assertAllowed(name); err != nil {
		return -1, err
	}
	p, err := k.findPod(ctx, name)
	if err != nil {
		return -1, err
	}

	if len(p.Spec.Containers) == 0 {
		return -1, fmt.Errorf("pod '%s' has no containers", p.Name)
	}

	containerName := p.Spec.Containers[0].Name
	return k.execInContainer(ctx, p.Name, containerName, cmd)
}

// RevertResources restores the limits stored in the record. Satisfies registry.Reverter.
func (k *KubernetesClient) RevertResources(ctx context.Context, rec registry.FaultRecord) error {
	return k.restoreLimits(ctx, rec.Target, rec.FaultType, limitsFromParams(rec.Params))
}

// RevertLifecycle has nothing to do: the controller that owns a deleted pod
// recreates it, and pausing is not supported.
func (k *KubernetesClient) RevertLifecycle(ctx context.Context, rec registry.FaultRecord) error {
	return nil
}

func (k *KubernetesClient) CleanupAll(ctx context.Context) error {
	return errors.Join(k.networkManager.ClearAll(ctx), k.resourceManager.ClearAll(ctx))
}

func (k *KubernetesClient) Close() {
	// client-go doesn't require explicit closing like docker client
}
