package memory

import (
	"fmt"

	"github.com/goccy/go-yaml"
)

// MemoryConfig holds all memory subsystem configuration.
type MemoryConfig struct {
	Enabled     bool            `yaml:"enabled"`
	Store       StoreConfig     `yaml:"store"`
	Writeback   WritebackConfig `yaml:"writeback"`
	Recall      RecallConfig    `yaml:"recall"`
	UserProfile ProfileConfig   `yaml:"user_profile"`
	Inject      InjectConfig    `yaml:"inject"`
	Skills      SkillsConfig    `yaml:"skills"`
}

// SkillsConfig controls runtime skill management.
type SkillsConfig struct {
	DynamicManage bool `yaml:"dynamic_manage"`
}

// StoreConfig controls the bounded file storage engine.
type StoreConfig struct {
	MemoryCharLimit int `yaml:"memory_char_limit"`
	UserCharLimit   int `yaml:"user_char_limit"`
}

// WritebackConfig controls async knowledge extraction after process completion.
type WritebackConfig struct {
	Enabled          bool   `yaml:"enabled"`
	Model            string `yaml:"model"`
	TriggerThreshold int    `yaml:"trigger_threshold"`
	RequireSuccess   bool   `yaml:"require_success"`
}

// RecallConfig controls cross-process search.
type RecallConfig struct {
	Enabled    bool `yaml:"enabled"`
	MaxResults int  `yaml:"max_results"`
}

// ProfileConfig controls user profile management.
type ProfileConfig struct {
	Enabled bool `yaml:"enabled"`
}

// InjectConfig controls memory injection into system prompts.
type InjectConfig struct {
	// Order is "global_first" (default) or "project_first".
	Order string `yaml:"order"`
}

// DefaultMemoryConfig returns the default configuration with all subsystems enabled.
func DefaultMemoryConfig() MemoryConfig {
	return MemoryConfig{
		Enabled: true,
		Store: StoreConfig{
			MemoryCharLimit: 4096,
			UserCharLimit:   2048,
		},
		Writeback: WritebackConfig{
			Enabled:          true,
			Model:            "",
			TriggerThreshold: 5,
			RequireSuccess:   true,
		},
		Recall: RecallConfig{
			Enabled:    true,
			MaxResults: 20,
		},
		UserProfile: ProfileConfig{
			Enabled: true,
		},
		Inject: InjectConfig{
			Order: "global_first",
		},
	}
}

// ParseMemorySection applies the memory section of config.yaml to the defaults.
// Fields that are absent keep their default. A section that cannot be read is
// reported and leaves all defaults in place.
func ParseMemorySection(section any) (MemoryConfig, error) {
	cfg := DefaultMemoryConfig()
	data, err := yaml.Marshal(section)
	if err != nil {
		return cfg, err
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return DefaultMemoryConfig(), err
	}
	def := DefaultMemoryConfig()
	if cfg.Store.MemoryCharLimit <= 0 {
		cfg.Store.MemoryCharLimit = def.Store.MemoryCharLimit
	}
	if cfg.Store.UserCharLimit <= 0 {
		cfg.Store.UserCharLimit = def.Store.UserCharLimit
	}
	if cfg.Inject.Order != "global_first" && cfg.Inject.Order != "project_first" {
		return DefaultMemoryConfig(), fmt.Errorf("memory.inject.order: unknown value %q (valid: global_first, project_first)", cfg.Inject.Order)
	}
	return cfg, nil
}

// ParseMemoryConfig parses YAML bytes into a MemoryConfig.
// Missing fields retain their zero values; callers should merge with DefaultMemoryConfig
// if they want defaults for unset fields.
func ParseMemoryConfig(data []byte) (MemoryConfig, error) {
	var cfg MemoryConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return MemoryConfig{}, err
	}
	return cfg, nil
}
