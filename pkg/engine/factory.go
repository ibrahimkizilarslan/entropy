package engine

import (
	"os"

	"github.com/ibrahimkizilarslan/entropy/v3/pkg/registry"
)

// RuntimeName maps the accepted spellings of a runtime to the name that is
// stored in fault records.
func RuntimeName(runtimeType string) string {
	if runtimeType == "kubernetes" || runtimeType == "k8s" {
		return kubernetesRuntimeName
	}
	return dockerRuntimeName
}

// GetRuntime creates and returns a ContainerRuntime instance based on the provided string.
func GetRuntime(runtimeType string, allowedTargets []string) (ContainerRuntime, error) {
	if RuntimeName(runtimeType) == kubernetesRuntimeName {
		return NewKubernetesClient(allowedTargets)
	}
	return NewDockerClient(allowedTargets)
}

// AttachRegistry opens the persistent fault registry and connects it to the
// runtime, so that every fault injected from now on survives a crash of this
// process.
func AttachRegistry(runtime ContainerRuntime) (*registry.FaultRegistry, error) {
	reg, err := registry.Open(os.Getenv("ENTROPY_REGISTRY_PATH"))
	if err != nil {
		return nil, err
	}
	if ra, ok := runtime.(interface {
		SetRegistry(r *registry.FaultRegistry)
	}); ok {
		ra.SetRegistry(reg)
	}
	return reg, nil
}
