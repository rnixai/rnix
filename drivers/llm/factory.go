package llm

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/rnixai/rnix/internal/childenv"
	"github.com/rnixai/rnix/vfs"
)

// DeviceRegisterer abstracts VFS device registration for testability.
// vfs.DeviceRegistry naturally satisfies this interface.
type DeviceRegisterer interface {
	Register(path string, factory vfs.VFSFileFactory) error
}

// CreateDriver creates an LLMDriver instance from a ProviderConfig.
// It uses os.Getenv to resolve API key environment variables.
func CreateDriver(cfg ProviderConfig) (LLMDriver, error) {
	return CreateDriverWithEnv(cfg, os.Getenv)
}

// CreateDriverWithEnv creates an LLMDriver instance from a ProviderConfig,
// using the provided envLookup function to resolve environment variables.
// This allows project-level .env overrides without polluting os.Environ.
func CreateDriverWithEnv(cfg ProviderConfig, envLookup func(string) string) (LLMDriver, error) {
	childenv.Hide(cfg.keyEnv()) // programs started by agents do not get the key
	if cfg.SandboxMode != "" && cfg.Driver != DriverCodexCLI {
		log.Printf("[llm] warning: provider %q (%s): sandbox_mode=%q ignored — "+
			"sandbox_mode applies only to codex-cli",
			cfg.Name, cfg.Driver, cfg.SandboxMode)
	}
	if cfg.ReasoningSummary != "" && cfg.Driver != DriverOpenAIResponses {
		log.Printf("[llm] warning: provider %q (%s): reasoning_summary=%q ignored — "+
			"reasoning_summary applies only to the openai-responses driver",
			cfg.Name, cfg.Driver, cfg.ReasoningSummary)
	}
	if cfg.MaxTokensField != "" && cfg.Driver == DriverOpenAIResponses {
		log.Printf("[llm] warning: provider %q (%s): max_tokens_field=%q ignored — "+
			"the Responses API has only max_output_tokens (max_tokens maps to it)",
			cfg.Name, cfg.Driver, cfg.MaxTokensField)
	} else if cfg.MaxTokensField != "" && cfg.Driver != DriverOpenAI {
		log.Printf("[llm] warning: provider %q (%s): max_tokens_field=%q ignored — "+
			"max_tokens_field applies only to the openai driver",
			cfg.Name, cfg.Driver, cfg.MaxTokensField)
	}
	if cfg.ThinkingBinding != "" && cfg.Driver != DriverAnthropic {
		log.Printf("[llm] warning: provider %q (%s): thinking_binding=%q ignored — "+
			"thinking_binding applies only to the anthropic driver",
			cfg.Name, cfg.Driver, cfg.ThinkingBinding)
	}
	if (cfg.ThinkingMode != "" || cfg.ThinkingDisplay != "") && cfg.Driver != DriverAnthropic {
		log.Printf("[llm] warning: provider %q (%s): thinking_mode=%q / thinking_display=%q ignored — "+
			"they apply only to the anthropic driver",
			cfg.Name, cfg.Driver, cfg.ThinkingMode, cfg.ThinkingDisplay)
	}

	switch cfg.Driver {
	case DriverClaudeCLI:
		var opts []ClaudeCliOption
		if cfg.Command != "" {
			opts = append(opts, WithCommand(cfg.Command))
		}
		if cfg.DefaultModel != "" {
			opts = append(opts, WithModel(cfg.DefaultModel))
		}
		if len(cfg.ExtraArgs) > 0 {
			opts = append(opts, WithExtraArgs(cfg.ExtraArgs))
		}
		if cfg.TimeoutSec > 0 {
			opts = append(opts, WithTimeout(time.Duration(cfg.TimeoutSec)*time.Second))
		}
		if cfg.GraceSec > 0 {
			opts = append(opts, WithGrace(cfg.GraceSec))
		}
		if cfg.PermissionMode != "" {
			opts = append(opts, WithPermissionMode(cfg.PermissionMode))
		}
		if cfg.ReasoningEffort != "" {
			opts = append(opts, WithClaudeEffort(cfg.ReasoningEffort))
		}
		return NewClaudeCliDriver(opts...), nil

	case DriverCursorCLI:
		var opts []CursorCliOption
		if cfg.Command != "" {
			opts = append(opts, CursorWithCommand(cfg.Command))
		}
		if cfg.DefaultModel != "" {
			opts = append(opts, CursorWithModel(cfg.DefaultModel))
		}
		if cfg.TimeoutSec > 0 {
			opts = append(opts, CursorWithTimeout(time.Duration(cfg.TimeoutSec)*time.Second))
		}
		if cfg.GraceSec > 0 {
			opts = append(opts, CursorWithGrace(cfg.GraceSec))
		}
		// Cursor CLI has no standalone effort parameter — the thinking level is
		// bound to the model-name suffix (e.g. "sonnet-4.5-thinking-high"). We do
		// NOT fake support: reasoning_effort is a no-op here, with a warning so
		// the user knows to express it via the model name instead.
		if cfg.ReasoningEffort != "" {
			log.Printf("[llm] warning: provider %q (cursor-cli): reasoning_effort=%q ignored — "+
				"Cursor CLI expresses thinking level via the model-name suffix "+
				"(e.g. default_model: sonnet-4.5-thinking-high), not a separate effort flag",
				cfg.Name, cfg.ReasoningEffort)
		}
		return NewCursorCliDriver(opts...), nil

	case DriverQwenCLI:
		var opts []QwenCliOption
		if cfg.Command != "" {
			opts = append(opts, QwenWithCommand(cfg.Command))
		}
		if cfg.DefaultModel != "" {
			opts = append(opts, QwenWithModel(cfg.DefaultModel))
		}
		if len(cfg.ExtraArgs) > 0 {
			opts = append(opts, QwenWithExtraArgs(cfg.ExtraArgs))
		}
		if cfg.TimeoutSec > 0 {
			opts = append(opts, QwenWithTimeout(time.Duration(cfg.TimeoutSec)*time.Second))
		}
		if cfg.GraceSec > 0 {
			opts = append(opts, QwenWithGrace(cfg.GraceSec))
		}
		// Qwen3-Coder has no reasoning-effort concept (non-thinking only). We do
		// NOT fake support: reasoning_effort is a no-op here, with a warning.
		if cfg.ReasoningEffort != "" {
			log.Printf("[llm] warning: provider %q (qwen-cli): reasoning_effort=%q ignored — "+
				"Qwen3-Coder has no reasoning-effort concept (non-thinking only)",
				cfg.Name, cfg.ReasoningEffort)
		}
		return NewQwenCliDriver(opts...), nil

	case DriverCodexCLI:
		var opts []CodexCliOption
		if cfg.Command != "" {
			opts = append(opts, CodexWithCommand(cfg.Command))
		}
		if cfg.DefaultModel != "" {
			opts = append(opts, CodexWithModel(cfg.DefaultModel))
		}
		if len(cfg.ExtraArgs) > 0 {
			opts = append(opts, CodexWithExtraArgs(cfg.ExtraArgs))
		}
		if cfg.TimeoutSec > 0 {
			opts = append(opts, CodexWithTimeout(time.Duration(cfg.TimeoutSec)*time.Second))
		}
		if cfg.GraceSec > 0 {
			opts = append(opts, CodexWithGrace(cfg.GraceSec))
		}
		if cfg.ReasoningEffort != "" {
			opts = append(opts, CodexWithReasoningEffort(cfg.ReasoningEffort))
		}
		if cfg.SandboxMode != "" {
			opts = append(opts, CodexWithSandboxMode(cfg.SandboxMode))
			if cfg.SandboxMode == "danger-full-access" {
				log.Printf("[llm] warning: provider %q (codex-cli): sandbox_mode=danger-full-access disables Codex sandboxing; use only for trusted projects/worktrees",
					cfg.Name)
			}
		}
		return NewCodexCliDriver(opts...), nil

	case DriverOpenAI:
		var opts []OpenAIOption
		if cfg.DefaultModel != "" {
			opts = append(opts, WithOpenAIModel(cfg.DefaultModel))
		}
		if cfg.MaxTokens > 0 {
			opts = append(opts, WithOpenAIMaxTokens(cfg.MaxTokens))
		}
		if cfg.MaxTokensField != "" {
			opts = append(opts, WithOpenAIMaxTokensField(cfg.MaxTokensField))
		}
		if cfg.BaseURL != "" {
			opts = append(opts, WithOpenAIBaseURL(cfg.BaseURL))
		}
		if cfg.APIKeyEnv != "" {
			if key := envLookup(cfg.APIKeyEnv); key != "" {
				opts = append(opts, WithOpenAIKey(key))
			} else {
				log.Printf("[llm] warning: provider %q: API key env var %s not set", cfg.Name, cfg.APIKeyEnv)
				opts = append(opts, WithOpenAIMissingKeyEnv(cfg.APIKeyEnv))
			}
		}
		if cfg.TimeoutSec > 0 {
			opts = append(opts, WithOpenAITimeout(time.Duration(cfg.TimeoutSec)*time.Second))
		}
		if cfg.ReasoningEffort != "" {
			opts = append(opts, WithOpenAIReasoningEffort(cfg.ReasoningEffort))
		}
		return NewOpenAIDriver(cfg.Name, opts...), nil

	case DriverOpenAIResponses:
		var opts []OpenAIOption
		if cfg.DefaultModel != "" {
			opts = append(opts, WithOpenAIModel(cfg.DefaultModel))
		}
		if cfg.MaxTokens > 0 {
			opts = append(opts, WithOpenAIMaxTokens(cfg.MaxTokens))
		}
		if cfg.BaseURL != "" {
			opts = append(opts, WithOpenAIBaseURL(cfg.BaseURL))
		}
		if cfg.APIKeyEnv != "" {
			if key := envLookup(cfg.APIKeyEnv); key != "" {
				opts = append(opts, WithOpenAIKey(key))
			} else {
				log.Printf("[llm] warning: provider %q: API key env var %s not set", cfg.Name, cfg.APIKeyEnv)
				opts = append(opts, WithOpenAIMissingKeyEnv(cfg.APIKeyEnv))
			}
		}
		if cfg.TimeoutSec > 0 {
			opts = append(opts, WithOpenAITimeout(time.Duration(cfg.TimeoutSec)*time.Second))
		}
		if cfg.ReasoningEffort != "" {
			opts = append(opts, WithOpenAIReasoningEffort(cfg.ReasoningEffort))
		}
		if cfg.ReasoningSummary != "" {
			opts = append(opts, WithOpenAIReasoningSummary(cfg.ReasoningSummary))
		}
		return NewOpenAIResponsesDriver(cfg.Name, opts...), nil

	case DriverGemini:
		var opts []GeminiOption
		if cfg.DefaultModel != "" {
			opts = append(opts, WithGeminiModel(cfg.DefaultModel))
		}
		if cfg.ThinkingBudget > 0 {
			opts = append(opts, WithGeminiThinkingBudget(cfg.ThinkingBudget))
		}
		if cfg.ReasoningEffort != "" {
			opts = append(opts, WithGeminiThinkingLevel(cfg.ReasoningEffort))
		}
		if cfg.APIKeyEnv != "" {
			if key := envLookup(cfg.APIKeyEnv); key != "" {
				opts = append(opts, WithGeminiAPIKey(key))
			} else {
				log.Printf("[llm] warning: provider %q: API key env var %s not set", cfg.Name, cfg.APIKeyEnv)
				opts = append(opts, WithGeminiMissingKeyEnv(cfg.APIKeyEnv))
			}
		}
		if cfg.TimeoutSec > 0 {
			opts = append(opts, WithGeminiTimeout(time.Duration(cfg.TimeoutSec)*time.Second))
		}
		return NewGeminiDriver(cfg.Name, opts...), nil

	case DriverAnthropic:
		var opts []AnthropicOption
		if cfg.DefaultModel != "" {
			opts = append(opts, WithAnthropicModel(cfg.DefaultModel))
		}
		if cfg.MaxTokens > 0 {
			opts = append(opts, WithAnthropicMaxTokens(cfg.MaxTokens))
		}
		if cfg.ThinkingBudget > 0 {
			opts = append(opts, WithAnthropicThinkingBudget(cfg.ThinkingBudget))
		}
		if cfg.ReasoningEffort != "" {
			opts = append(opts, WithAnthropicEffort(cfg.ReasoningEffort))
		}
		if cfg.ThinkingMode != "" {
			opts = append(opts, WithAnthropicThinkingMode(cfg.ThinkingMode))
		}
		if cfg.ThinkingDisplay != "" {
			opts = append(opts, WithAnthropicThinkingDisplay(cfg.ThinkingDisplay))
		}
		if cfg.ThinkingBinding != "" {
			opts = append(opts, WithAnthropicThinkingBinding(cfg.ThinkingBinding))
			switch cfg.ThinkingMode {
			case "", "adaptive":
			default:
				// Story 79.3 AC4: block_binding is a 400 with thinking off or
				// non-adaptive, so strict mode is skipped for this provider.
				log.Printf("[llm] warning: provider %q: thinking_binding=%q has no effect with thinking_mode=%q "+
					"(prefix_mismatch_behavior requires adaptive thinking)", cfg.Name, cfg.ThinkingBinding, cfg.ThinkingMode)
			}
		}
		if cfg.ThinkingMode == "enabled" && cfg.ThinkingBudget <= 0 {
			// Story 79.1 AC3: the API requires budget_tokens >= 1024 for type
			// "enabled". Sent as-is (passthrough); the API reports the error.
			log.Printf("[llm] warning: provider %q: thinking_mode=enabled without thinking_budget — "+
				"the API requires budget_tokens >= 1024", cfg.Name)
		}
		if cfg.BaseURL != "" {
			opts = append(opts, WithAnthropicBaseURL(cfg.BaseURL))
		}
		if cfg.APIKeyEnv != "" {
			if key := envLookup(cfg.APIKeyEnv); key != "" {
				opts = append(opts, WithAnthropicKey(key))
			} else {
				log.Printf("[llm] warning: provider %q: API key env var %s not set", cfg.Name, cfg.APIKeyEnv)
				opts = append(opts, WithAnthropicMissingKeyEnv(cfg.APIKeyEnv))
			}
		}
		if cfg.TimeoutSec > 0 {
			opts = append(opts, WithAnthropicTimeout(time.Duration(cfg.TimeoutSec)*time.Second))
		}
		return NewAnthropicDriver(cfg.Name, opts...), nil

	case DriverReplay:
		var opts []ReplayOption
		if cfg.DefaultModel != "" {
			opts = append(opts, WithReplayDefaultScript(cfg.DefaultModel))
		}
		// Replay has no reasoning-effort concept (deterministic scripted
		// responses) — no-op with a warning, mirroring the cursor-cli/qwen-cli
		// pattern above.
		if cfg.ReasoningEffort != "" {
			log.Printf("[llm] warning: provider %q (replay): reasoning_effort=%q ignored — "+
				"replay has no reasoning-effort concept (deterministic scripted responses)",
				cfg.Name, cfg.ReasoningEffort)
		}
		return NewReplayDriver(cfg.Name, opts...), nil

	default:
		return nil, fmt.Errorf("unsupported driver type: %q", cfg.Driver)
	}
}

// RegisterProviders creates driver instances from config and registers them
// in both the DriverRegistry and VFS DeviceRegistry.
// It uses fail-fast: any error stops registration immediately.
func RegisterProviders(cfg *ProvidersConfig, driverReg *DriverRegistry, devReg DeviceRegisterer) error {
	for _, pc := range cfg.Providers {
		driver, err := CreateDriver(pc)
		if err != nil {
			return fmt.Errorf("provider %q: %w", pc.Name, err)
		}

		if err := driverReg.Register(pc.Name, driver); err != nil {
			return fmt.Errorf("provider %q: driver registry: %w", pc.Name, err)
		}

		vfsPath := "/dev/llm/" + pc.Name
		if err := devReg.Register(vfsPath, FileFactory(driver, vfsPath, pc.Mode)); err != nil {
			return fmt.Errorf("provider %q: device registry: %w", pc.Name, err)
		}
	}

	names := driverReg.Names()
	var parts []string
	for _, n := range names {
		parts = append(parts, n+" → /dev/llm/"+n)
	}
	log.Printf("[llm] registered %d providers: %s", len(names), strings.Join(parts, ", "))

	return nil
}

// RunHealthChecks performs async health checks on all registered providers
// that implement the HealthChecker interface. CLI-based drivers are marked unchecked.
// The function returns immediately; health checks run in background goroutines.
// timeout is the per-provider health check deadline.
func RunHealthChecks(cfg *ProvidersConfig, reg *DriverRegistry, timeout time.Duration) {
	for _, pc := range cfg.Providers {
		drv, ok := reg.Get(pc.Name)
		if !ok {
			continue
		}
		hc, ok := drv.(HealthChecker)
		if !ok {
			// CLI drivers (claude-cli, cursor-cli) don't support health check
			continue
		}
		go func(name string, checker HealthChecker) {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			if err := checker.HealthCheck(ctx); err != nil {
				reg.SetHealth(name, HealthStatusUnhealthy)
				log.Printf("[llm] provider %q: health check failed: %v", name, err)
			} else {
				reg.SetHealth(name, HealthStatusHealthy)
				log.Printf("[llm] provider %q: healthy", name)
			}
		}(pc.Name, hc)
	}
}
