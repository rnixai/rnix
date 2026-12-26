package compose

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
)

// ParseFile reads and parses a .rnix/compose.yaml file from the given path.
func ParseFile(path string) (*ComposeSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read compose file: %w", err)
	}
	return ParseBytes(data)
}

// ParseBytes parses .rnix/compose.yaml content from bytes.
func ParseBytes(data []byte) (*ComposeSpec, error) {
	var spec ComposeSpec
	// A field that is misspelled or does not exist would otherwise do nothing
	// without anybody noticing. Fields starting with "x-" are free to use.
	dec := yaml.NewDecoder(bytes.NewReader(data), yaml.DisallowUnknownField(), yaml.AllowFieldPrefixes("x-"))
	if err := dec.Decode(&spec); err != nil {
		if strings.Contains(err.Error(), `unknown field "context_budget"`) {
			return nil, fmt.Errorf("parse compose yaml: context_budget has no effect here, use max_tokens to limit an agent: %w", err)
		}
		return nil, fmt.Errorf("parse compose yaml: %w", err)
	}
	if err := validate(&spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

// validate checks the parsed ComposeSpec for required fields and constraints.
func validate(spec *ComposeSpec) error {
	if spec.Version == "" {
		return fmt.Errorf("compose validation: version is required")
	}
	if spec.Version != "1.0" {
		return fmt.Errorf("compose validation: unsupported version %q, only \"1.0\" is supported", spec.Version)
	}
	if spec.Intent == "" {
		return fmt.Errorf("compose validation: intent is required")
	}
	if len(spec.Agents) == 0 {
		return fmt.Errorf("compose validation: agents must not be empty")
	}
	if spec.Tools != nil && len(spec.Tools) == 0 {
		return fmt.Errorf("compose validation: tools must name at least one tool")
	}
	if spec.MaxParallel < 0 {
		return fmt.Errorf("compose validation: max_parallel must not be negative")
	}
	for name, agent := range spec.Agents {
		if agent == nil {
			return fmt.Errorf("compose validation: agent %q must have an intent", name)
		}
		if agent.TimeoutMs < 0 || agent.TimeoutMs > math.MaxInt64/int64(time.Millisecond) {
			return fmt.Errorf("compose validation: agent %q: timeout_ms %d is out of range", name, agent.TimeoutMs)
		}
		if slices.Contains(agent.Skills, "") {
			return fmt.Errorf("compose validation: agent %q: skills must not contain an empty name", name)
		}
		if agent.Tools != nil && len(agent.Tools) == 0 {
			return fmt.Errorf("compose validation: agent %q: tools must name at least one tool", name)
		}
		if agent.Intent == "" {
			return fmt.Errorf("compose validation: agent %q must have an intent", name)
		}
		for dep, condition := range agent.DependsOn {
			if _, ok := spec.Agents[dep]; !ok {
				return fmt.Errorf("compose validation: agent %q depends_on %q which does not exist", name, dep)
			}
			if condition != "completed" {
				return fmt.Errorf("compose validation: agent %q depends_on %q has unsupported condition %q, only \"completed\" is supported", name, dep, condition)
			}
		}
	}
	return nil
}
