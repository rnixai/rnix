package llm

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/goccy/go-yaml"
)

const (
	DriverClaudeCLI = "claude-cli"
	DriverCursorCLI = "cursor-cli"
	DriverQwenCLI   = "qwen-cli"
	DriverCodexCLI  = "codex-cli"
	DriverOpenAI    = "openai"
	// DriverOpenAIResponses — Story 79.5a: OpenAI Responses API (POST /responses).
	DriverOpenAIResponses = "openai-responses"
	DriverGemini          = "gemini"
	DriverAnthropic       = "anthropic"
	DriverReplay          = "replay"
	ProvidersConfigFile   = "providers.yaml"
)

const (
	ModeStream = "stream"
	ModeCall   = "call"
)

var validDrivers = map[string]bool{
	DriverClaudeCLI:       true,
	DriverCursorCLI:       true,
	DriverQwenCLI:         true,
	DriverCodexCLI:        true,
	DriverOpenAI:          true,
	DriverOpenAIResponses: true,
	DriverGemini:          true,
	DriverAnthropic:       true,
	DriverReplay:          true,
}

var validModes = map[string]bool{
	"":         true, // default = stream
	ModeStream: true,
	ModeCall:   true,
}

var validMaxTokensFields = map[string]bool{
	"":                      true,
	"max_tokens":            true,
	"max_completion_tokens": true,
}

var validCodexSandboxModes = map[string]bool{
	"read-only":          true,
	"workspace-write":    true,
	"danger-full-access": true,
}

// cliDrivers is the set of driver types that shell out to a local CLI binary and
// run the entire agentic loop — including Task/Agent subagent dispatch — inside a
// single OS process (Story 56.6). API drivers take the kernel's real ActionSpawn
// path instead, so CLI-subagent synthesis must fire only for these.
var cliDrivers = map[string]bool{
	DriverClaudeCLI: true,
	DriverCursorCLI: true,
	DriverQwenCLI:   true,
	DriverCodexCLI:  true,
}

// IsCLIDriver reports whether driverType shells out to a local CLI binary.
// Story 56.6: the kernel gates CLI-subagent process-tree synthesis on driver
// TYPE (robust) rather than the provider-named device path (fragile). Mirrors the
// dashboard inspector / doctor helpers of the same name.
func IsCLIDriver(driverType string) bool {
	return cliDrivers[driverType]
}

var nameRegexp = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type ProvidersConfig struct {
	Version         string           `yaml:"version"`
	DefaultProvider string           `yaml:"default_provider,omitempty"`
	Providers       []ProviderConfig `yaml:"providers"`
}

type ModelConfig struct {
	ContextWindow int `yaml:"context_window"`
}

type ProviderConfig struct {
	Name            string   `yaml:"name"`
	Driver          string   `yaml:"driver"`
	Command         string   `yaml:"command"` // CLI binary name override (e.g., "agent" for cursor-cli)
	DefaultModel    string   `yaml:"default_model"`
	BaseURL         string   `yaml:"base_url"`
	APIKeyEnv       string   `yaml:"api_key_env"`
	Mode            string   `yaml:"mode"`             // "stream" (default) or "call"
	MaxTokens       int      `yaml:"max_tokens"`       // default max output tokens; 0 = use API default
	CostPerToken    float64  `yaml:"cost_per_token"`   // cost per token in USD; 0 = cost tracking disabled
	ThinkingBudget  int      `yaml:"thinking_budget"`  // thinking budget tokens (anthropic/gemini; 0 = disabled); legacy — newest models prefer reasoning_effort
	ThinkingMode    string   `yaml:"thinking_mode"`    // anthropic only: thinking.type passed through verbatim, NO validation (adaptive/enabled/disabled/between_tools/...); "" = derive from effort/budget; reserved "omit" = send no thinking field (Story 79.1)
	ThinkingDisplay string   `yaml:"thinking_display"` // anthropic only: thinking.display passed through verbatim for adaptive/enabled; "" = summarized (Story 79.1)
	ReasoningEffort string   `yaml:"reasoning_effort"` // discrete reasoning effort/level; passed through verbatim to each driver, NO validation/mapping; "" = unset. See CLAUDE.md "Reasoning Effort"
	ExtraArgs       []string `yaml:"extra_args"`       // additional CLI arguments (claude-cli/codex-cli/qwen-cli)
	TimeoutSec      int      `yaml:"timeout_sec"`      // HTTP stream and CLI: how long the provider may send nothing; HTTP mode "call": the whole request. 0 = driver default (HTTP 5 min, CLI 15 min)
	GraceSec        int      `yaml:"grace_sec"`        // CLI grace period between SIGTERM and SIGKILL; 0 = driver default (20s)
	// MaxConcurrency caps concurrent in-flight LLM requests to THIS provider
	// across all processes (Story 73.5 / FR7 — the per-provider concurrency
	// gate). 0 = unset → kernel default defaultMaxConcurrency (4), or no cap
	// for CLI drivers, whose requests are whole agent sessions; negative
	// values are rejected by Validate (a negative cap is meaningless).
	MaxConcurrency int    `yaml:"max_concurrency,omitempty"`
	PermissionMode string `yaml:"permission_mode"` // claude-cli only: --permission-mode value (bypassPermissions/acceptEdits/plan/default); empty = driver default (bypassPermissions)
	SandboxMode    string `yaml:"sandbox_mode"`    // codex-cli only: --sandbox value (read-only/workspace-write/danger-full-access); empty = workspace-write
	// MaxTokensField selects which request field the openai driver writes the
	// output-token cap into (Story 79.4): "max_tokens" (default, empty) or
	// "max_completion_tokens" (OpenAI deprecated max_tokens; o-series rejects
	// it). Validated, NOT passed through: it picks rnix's own wire behaviour,
	// like sandbox_mode. openai driver only; others warn and ignore.
	MaxTokensField string `yaml:"max_tokens_field,omitempty"`
	// ThinkingBinding opts the anthropic driver into the strict preserved-
	// thinking prefix check (Story 79.3): "error" sends the
	// thinking-binding-controls beta header + prefix_mismatch_behavior "error"
	// on every adaptive request. "" (default) sends nothing; the kernel still
	// recovers reactively from the 400. Validated, not passed through — it
	// selects rnix's own behaviour; a global "drop_block" is deliberately not
	// offered (the official docs advise against hiding errors that way).
	ThinkingBinding string `yaml:"thinking_binding,omitempty"`
	// ReasoningSummary sets reasoning.summary for the openai-responses driver
	// (Story 79.5a): "" = auto (default — Responses reasoning is otherwise
	// invisible); reserved "off" = send no summary field; any other value
	// (concise / detailed / future values) is passed through verbatim.
	// openai-responses only; others warn and ignore.
	ReasoningSummary string                 `yaml:"reasoning_summary,omitempty"`
	Models           map[string]ModelConfig `yaml:"models,omitempty"`
}

// FindProvidersConfigPath searches for providers.yaml in CWD then
// $XDG_CONFIG_HOME/rnix/. Falls back to legacy rnix-providers.yaml for
// backward compatibility. Returns the first path found, or "" if none exist.
//
// Deprecated: Use config.ResolvePath("providers.yaml") from internal/config
// for proper global/project resolution. This function does not support
// project-level configuration (Story 25.3).
func FindProvidersConfigPath() string {
	// Search order: CWD → $XDG_CONFIG_HOME/rnix/
	// For each location, try new name first, then legacy name.
	locations := func(dir string) string {
		// New name: providers.yaml
		newPath := filepath.Join(dir, ProvidersConfigFile)
		if _, err := os.Stat(newPath); err == nil {
			return newPath
		}
		// Legacy name: rnix-providers.yaml
		legacyPath := filepath.Join(dir, "rnix-providers.yaml")
		if _, err := os.Stat(legacyPath); err == nil {
			return legacyPath
		}
		return ""
	}

	// 1. Check CWD
	if p := locations("."); p != "" {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}

	// 2. Check $XDG_CONFIG_HOME/rnix/
	xdgConfig := os.Getenv("XDG_CONFIG_HOME")
	if xdgConfig == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		xdgConfig = filepath.Join(home, ".config")
	}
	return locations(filepath.Join(xdgConfig, "rnix"))
}

// LoadProvidersConfig reads and validates a providers YAML file at the given path.
func LoadProvidersConfig(path string) (*ProvidersConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading providers config: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("providers config file is empty: %s", path)
	}

	return ParseProvidersConfig(data)
}

// ParseProvidersConfig parses and validates providers config from raw YAML bytes.
func ParseProvidersConfig(data []byte) (*ProvidersConfig, error) {
	var cfg ProvidersConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing providers config: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	warnUnknownSettings(data)
	return &cfg, nil
}

// warnUnknownSettings reports misspelled or unsupported keys, which YAML parsing
// ignores. Values are never logged: a wrong key may hold a secret.
func warnUnknownSettings(data []byte) {
	var raw map[string]any
	if yaml.Unmarshal(data, &raw) != nil {
		return
	}
	check := func(where string, m map[string]any, known map[string]bool) {
		for key := range m {
			if !known[key] {
				warnConfig("providers.yaml: %s%q is not a known setting and is ignored", where, key)
			}
		}
	}
	check("", raw, yamlKeys(ProvidersConfig{}))
	list, _ := raw["providers"].([]any)
	for i, p := range list {
		m, _ := p.(map[string]any)
		name, _ := m["name"].(string)
		check(fmt.Sprintf("provider[%d] %q: ", i, name), m, yamlKeys(ProviderConfig{}))
		models, _ := m["models"].(map[string]any)
		for model, v := range models {
			settings, _ := v.(map[string]any)
			check(fmt.Sprintf("provider[%d] %q, model %q: ", i, name, model), settings, yamlKeys(ModelConfig{}))
		}
	}
}

func yamlKeys(v any) map[string]bool {
	t := reflect.TypeOf(v)
	keys := make(map[string]bool, t.NumField())
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		keys[name] = true
	}
	return keys
}

// Validate checks that the ProvidersConfig is well-formed. All validation
// errors are collected and returned together via errors.Join.
func (c *ProvidersConfig) Validate() error {
	var errs []error

	if len(c.Providers) == 0 {
		return errors.New("providers list is empty: at least one provider is required")
	}

	seen := make(map[string]bool)
	for i, p := range c.Providers {
		if p.Name == "" {
			errs = append(errs, fmt.Errorf("provider[%d]: name is required", i))
		} else {
			if !nameRegexp.MatchString(p.Name) {
				errs = append(errs, fmt.Errorf("provider[%d]: name %q contains invalid characters (must match %s)", i, p.Name, nameRegexp.String()))
			}
			if seen[p.Name] {
				errs = append(errs, fmt.Errorf("provider[%d]: duplicate provider name %q", i, p.Name))
			}
			seen[p.Name] = true
		}

		if !validDrivers[p.Driver] {
			errs = append(errs, fmt.Errorf("provider[%d] %q: invalid driver %q (valid: %s, %s, %s, %s, %s, %s, %s, %s, %s)", i, p.Name, p.Driver, DriverClaudeCLI, DriverCursorCLI, DriverQwenCLI, DriverCodexCLI, DriverOpenAI, DriverOpenAIResponses, DriverGemini, DriverAnthropic, DriverReplay))
		}

		if !validModes[p.Mode] {
			errs = append(errs, fmt.Errorf("provider[%d] %q: invalid mode %q (valid: stream, call)", i, p.Name, p.Mode))
		}

		if p.Driver == DriverClaudeCLI && p.PermissionMode != "" && !validPermissionModes[p.PermissionMode] {
			errs = append(errs, fmt.Errorf("provider[%d] %q: invalid permission_mode %q (valid: bypassPermissions, acceptEdits, plan, default)", i, p.Name, p.PermissionMode))
		}

		if p.ThinkingBinding != "" && p.ThinkingBinding != "error" {
			errs = append(errs, fmt.Errorf("provider[%d] %q: invalid thinking_binding %q (valid: error)", i, p.Name, p.ThinkingBinding))
		}
		if !validMaxTokensFields[p.MaxTokensField] {
			errs = append(errs, fmt.Errorf("provider[%d] %q: invalid max_tokens_field %q (valid: max_tokens, max_completion_tokens)", i, p.Name, p.MaxTokensField))
		}
		if p.Driver == DriverCodexCLI && p.SandboxMode != "" && !validCodexSandboxModes[p.SandboxMode] {
			errs = append(errs, fmt.Errorf("provider[%d] %q: invalid sandbox_mode %q (valid: read-only, workspace-write, danger-full-access)", i, p.Name, p.SandboxMode))
		}

		// Story 73.5 / AC3: negative max_concurrency is meaningless (a cap
		// below zero can never admit a request); zero is legal and means
		// "unset → kernel default" (same omitempty semantics as TimeoutSec).
		if p.MaxConcurrency < 0 {
			errs = append(errs, fmt.Errorf("provider[%d] %q: max_concurrency must not be negative (got %d)", i, p.Name, p.MaxConcurrency))
		}
	}

	// Validate default_provider references an existing provider name.
	if c.DefaultProvider != "" && !seen[c.DefaultProvider] {
		errs = append(errs, fmt.Errorf("default_provider %q not found in providers list", c.DefaultProvider))
	}

	return errors.Join(errs...)
}

// ResolveDefaultProvider returns the effective default provider name.
// Priority: explicit DefaultProvider > first provider in list > "claude" (ultimate fallback).
func (c *ProvidersConfig) ResolveDefaultProvider() string {
	if c.DefaultProvider != "" {
		return c.DefaultProvider
	}
	if len(c.Providers) > 0 {
		return c.Providers[0].Name
	}
	return "claude"
}

// DefaultProvidersConfig returns a built-in config with deepseek (default),
// claude-cli, and cursor-cli providers. DeepSeek is the default provider so the
// built-in agents reason on deepseek-flash out of the box; it requires the
// DEEPSEEK_API_KEY environment variable at call time.
//
// Model/URL follow api-docs.deepseek.com (2026-12): `deepseek-flash` is the
// current name (V4.1 Flash); `deepseek-v4-flash` was retired 2026-09-10 and is
// only temporarily routed, so it stays in Models solely so configs still naming
// it keep a context window. The documented OpenAI-format base URL has no /v1.
func DefaultProvidersConfig() *ProvidersConfig {
	return &ProvidersConfig{
		Version:         "1",
		DefaultProvider: "deepseek",
		Providers: []ProviderConfig{
			{Name: "claude", Driver: DriverClaudeCLI, DefaultModel: "haiku"},
			{Name: "cursor", Driver: DriverCursorCLI},
			{
				Name:         "deepseek",
				Driver:       DriverOpenAI,
				BaseURL:      "https://api.deepseek.com",
				APIKeyEnv:    "DEEPSEEK_API_KEY",
				DefaultModel: "deepseek-flash",
				Models: map[string]ModelConfig{
					"deepseek-flash":    {ContextWindow: 1_000_000},
					"deepseek-v4-flash": {ContextWindow: 1_000_000}, // retired alias, temporarily routed
					"deepseek-v4-pro":   {ContextWindow: 1_000_000},
				},
			},
		},
	}
}

// LoadOrDefaultProvidersConfig loads the providers config from disk if found,
// otherwise returns the built-in default configuration.
func LoadOrDefaultProvidersConfig() (*ProvidersConfig, error) {
	path := FindProvidersConfigPath()
	if path == "" {
		log.Println("no providers.yaml found, using default provider configuration")
		return DefaultProvidersConfig(), nil
	}
	return LoadProvidersConfig(path)
}
