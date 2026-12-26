package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	yaml "gopkg.in/yaml.v3"
)

// MaxConfigFileSize is the maximum allowed size for YAML config and scenario files (1 MB).
// This prevents denial-of-service via oversized or malicious YAML files (e.g., YAML bombs).
const MaxConfigFileSize = 1 * 1024 * 1024

// validateFileSize checks that the file at the given path does not exceed MaxConfigFileSize.
func validateFileSize(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() > MaxConfigFileSize {
		return fmt.Errorf("file '%s' is too large (%d bytes, max %d bytes). This limit prevents DoS via oversized YAML",
			path, info.Size(), MaxConfigFileSize)
	}
	return nil
}

func setDefaults(cfg *ChaosConfig) {
	if cfg.Safety.MaxDown == 0 {
		cfg.Safety.MaxDown = 1
	}
	if cfg.Safety.Cooldown == 0 {
		cfg.Safety.Cooldown = 30
	}
	if len(cfg.Actions) == 0 {
		cfg.Actions = []ActionSpec{{Name: "stop"}}
	}

	for i := range cfg.Actions {
		cfg.Actions[i].setDefaults()
	}
}

// setDefaults fills in the parameters the action needs but the author left out.
func (a *ActionSpec) setDefaults() {
	switch a.Name {
	case "delay":
		if a.LatencyMs == 0 {
			a.LatencyMs = 300
		}
	case "loss":
		if a.LossPercent == 0 {
			a.LossPercent = 20
		}
	case "limit_cpu":
		if a.CPUs == 0 {
			a.CPUs = 0.25
		}
	case "limit_memory":
		if a.MemoryMB == 0 {
			a.MemoryMB = 128
		}
	}
}

func LoadConfig(path string) (*ChaosConfig, error) {
	if path == "" {
		path = "chaos.yaml"
	}
	if err := validateFileSize(path); err != nil {
		return nil, fmt.Errorf("config file validation failed: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config file not found: '%s'\n  → Copy chaos.example.yaml to chaos.yaml and edit it", path)
	}
	var cfg ChaosConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config: %v", err)
	}

	setDefaults(&cfg)

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config in '%s': %v", path, err)
	}

	return &cfg, nil
}

func LoadScenario(path string) (*ScenarioConfig, error) {
	if err := validateFileSize(path); err != nil {
		return nil, fmt.Errorf("scenario file validation failed: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("scenario file not found: '%s'", path)
	}
	var cfg ScenarioConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse scenario: %v", err)
	}
	if cfg.Name == "" {
		cfg.Name = filepath.Base(path)
	}
	for i := range cfg.Steps {
		if action := cfg.Steps[i].Action; action != nil {
			if !slices.Contains(ValidActions, action.Name) {
				return nil, fmt.Errorf("step %d: unknown action '%s' (valid actions: %s)", i+1, action.Name, strings.Join(ValidActions, ", "))
			}
			action.setDefaults()
		}
	}
	return &cfg, nil
}
