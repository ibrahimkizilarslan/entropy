package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	yaml "gopkg.in/yaml.v3"
)

var (
	ValidActions    = []string{"stop", "restart", "pause", "delay", "loss", "limit_cpu", "limit_memory"}
	NetworkActions  = []string{"delay", "loss"}
	ResourceActions = []string{"limit_cpu", "limit_memory"}
)

type ActionSpec struct {
	Name        string  `yaml:"name"`
	LatencyMs   int     `yaml:"latency_ms,omitempty"`
	JitterMs    int     `yaml:"jitter_ms,omitempty"`
	LossPercent int     `yaml:"loss_percent,omitempty"`
	CPUs        float64 `yaml:"cpus,omitempty"`
	MemoryMB    int     `yaml:"memory_mb,omitempty"`
	Duration    *int    `yaml:"duration,omitempty"`
}

func (a *ActionSpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		a.Name = value.Value
		return nil
	}
	type plain ActionSpec
	if err := value.Decode((*plain)(a)); err != nil {
		return err
	}
	for i := 0; i < len(value.Content); i += 2 {
		if value.Content[i].Value == "percent" && a.LossPercent == 0 {
			_ = value.Content[i+1].Decode(&a.LossPercent)
		}
	}
	return nil
}

func (a *ActionSpec) IsNetwork() bool {
	for _, na := range NetworkActions {
		if a.Name == na {
			return true
		}
	}
	return false
}

func (a *ActionSpec) IsResource() bool {
	for _, ra := range ResourceActions {
		if a.Name == ra {
			return true
		}
	}
	return false
}

type SafetyConfig struct {
	MaxDown  int  `yaml:"max_down"`
	Cooldown int  `yaml:"cooldown"`
	DryRun   bool `yaml:"dry_run"`
}

type ChaosConfig struct {
	Interval int          `yaml:"interval"`
	Targets  []string     `yaml:"targets"`
	Actions  []ActionSpec `yaml:"actions"`
	Safety   SafetyConfig `yaml:"safety"`
}

func (c *ChaosConfig) Validate() error {
	if c.Interval < 1 {
		return fmt.Errorf("interval must be >= 1 second")
	}
	if len(c.Targets) == 0 {
		return fmt.Errorf("targets must contain at least one container name")
	}
	if len(c.Actions) == 0 {
		return fmt.Errorf("actions must contain at least one action")
	}
	for _, a := range c.Actions {
		valid := false
		for _, va := range ValidActions {
			if a.Name == va {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf("unknown action: %s", a.Name)
		}
	}
	if c.Safety.MaxDown < 1 {
		return fmt.Errorf("safety.max_down must be >= 1")
	}
	if c.Safety.Cooldown < 0 {
		return fmt.Errorf("safety.cooldown must be >= 0")
	}
	return nil
}

type ProbeSpec struct {
	Type            string `yaml:"type"`
	URL             string `yaml:"url,omitempty"`               // For HTTP
	ExpectStatus    *int   `yaml:"expect_status,omitempty"`     // For HTTP
	ExpectNotStatus *int   `yaml:"expect_not_status,omitempty"` // For HTTP
	Timeout         int    `yaml:"timeout,omitempty"`           // Global
	HostPort        string `yaml:"host_port,omitempty"`         // For TCP
	Target          string `yaml:"target,omitempty"`            // For Exec
	Command         string `yaml:"command,omitempty"`           // For Exec
}

type SteadyStateProbe struct {
	Metric    string `yaml:"metric"`
	Source    string `yaml:"source"` // e.g., "prometheus"
	Query     string `yaml:"query"`
	Threshold string `yaml:"threshold"` // e.g., "< 250"
}

type ScenarioStep struct {
	Type      string      `yaml:"-"`
	DurationS int         `yaml:"-"`
	Action    *ActionSpec `yaml:"-"`
	Target    string      `yaml:"-"`
	Probe     *ProbeSpec  `yaml:"-"`
}

type waitStep struct {
	Wait string `yaml:"wait"`
}
type injectStep struct {
	Inject struct {
		Action ActionSpec `yaml:"action"`
		Target string     `yaml:"target"`
	} `yaml:"inject"`
}
type probeStep struct {
	Probe ProbeSpec `yaml:"probe"`
}

// parseWait reads a wait duration such as "5", "5s", "1m" or "1m30s" and
// returns it in seconds.
func parseWait(value string) (int, error) {
	raw := strings.ReplaceAll(strings.ToLower(value), " ", "")
	if _, err := strconv.Atoi(raw); err == nil {
		raw += "s"
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid wait duration: '%s' (expected format: '5s', '1m30s' or '5')", value)
	}
	if d < 0 {
		return 0, fmt.Errorf("wait duration must be non-negative, got '%s'", value)
	}
	if d%time.Second != 0 {
		return 0, fmt.Errorf("wait duration must be a whole number of seconds, got '%s'", value)
	}
	return int(d / time.Second), nil
}

// UnmarshalYAML dispatches on which top-level key (wait/inject/probe) is
// present in the step mapping, rather than guessing the step type from
// which fields happen to be non-empty. The old field-sniffing approach
// silently misclassified malformed steps: e.g. an `inject:` block missing
// `target:` never matched the inject shape (since the check required
// Target != ""), fell through to the probe check, failed that too, and
// surfaced as a generic "unknown scenario step format" — no mention of the
// `inject:` key the author actually wrote or what was missing from it.
// Dispatching on the key first means a recognized-but-incomplete step now
// gets a specific, actionable error instead.
func (s *ScenarioStep) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("scenario step must be a mapping with one of 'wait', 'inject', or 'probe' as the top-level key")
	}

	var stepKeys []string
	for i := 0; i < len(value.Content)-1; i += 2 {
		switch value.Content[i].Value {
		case "wait", "inject", "probe":
			stepKeys = append(stepKeys, value.Content[i].Value)
		}
	}
	if len(stepKeys) > 1 {
		return fmt.Errorf("scenario step has multiple step types (%s); each step must have exactly one of 'wait', 'inject', or 'probe'",
			strings.Join(stepKeys, ", "))
	}
	if len(stepKeys) == 0 {
		return fmt.Errorf("unknown scenario step: expected one of 'wait', 'inject', or 'probe' as the top-level key")
	}

	switch stepKeys[0] {
	case "wait":
		var w waitStep
		if err := value.Decode(&w); err != nil {
			return fmt.Errorf("invalid wait step: %w", err)
		}
		if w.Wait == "" {
			return fmt.Errorf("wait step must specify a non-empty duration, e.g. 'wait: 5s'")
		}
		s.Type = "wait"
		seconds, err := parseWait(w.Wait)
		if err != nil {
			return err
		}
		s.DurationS = seconds
		return nil

	case "inject":
		var i injectStep
		if err := value.Decode(&i); err != nil {
			return fmt.Errorf("invalid inject step: %w", err)
		}
		if i.Inject.Target == "" {
			return fmt.Errorf("inject step must specify a non-empty 'target'")
		}
		if i.Inject.Action.Name == "" {
			return fmt.Errorf("inject step must specify an 'action'")
		}
		s.Type = "inject"
		s.Action = &i.Inject.Action
		s.Target = i.Inject.Target
		return nil

	default: // "probe"
		var p probeStep
		if err := value.Decode(&p); err != nil {
			return fmt.Errorf("invalid probe step: %w", err)
		}
		if p.Probe.URL == "" && p.Probe.HostPort == "" && p.Probe.Command == "" {
			return fmt.Errorf("probe step must specify one of 'url' (http probe), 'host_port' (tcp probe), or 'command' (exec probe)")
		}
		s.Type = "probe"
		s.Probe = &p.Probe
		if s.Probe.Type == "" {
			s.Probe.Type = "http"
		}
		if s.Probe.Timeout == 0 {
			s.Probe.Timeout = 5
		}
		return nil
	}
}

type ScenarioConfig struct {
	Name        string             `yaml:"name"`
	Description string             `yaml:"description"`
	Hypothesis  string             `yaml:"hypothesis"`
	SteadyState []SteadyStateProbe `yaml:"steady_state,omitempty"`
	Steps       []ScenarioStep     `yaml:"steps"`
}
