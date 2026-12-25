package config

import (
	"fmt"
	"os"

	"github.com/goccy/go-yaml"
)

// ResolveWebAllowPrivateNetwork reads web.allow_private_network from configPath:
// whether WebFetch may open addresses on this machine and in private networks.
// It is false if unset, and also, with a warning, if the file cannot be read.
func ResolveWebAllowPrivateNetwork(configPath string) (bool, string) {
	data, err := os.ReadFile(configPath)
	if os.IsNotExist(err) {
		return false, ""
	}
	if err != nil {
		return false, fmt.Sprintf("web: failed to read %s: %v", configPath, err)
	}
	var cfg struct {
		Web struct {
			AllowPrivateNetwork bool `yaml:"allow_private_network"`
		} `yaml:"web"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return false, fmt.Sprintf("web: failed to parse %s: %v", configPath, err)
	}
	return cfg.Web.AllowPrivateNetwork, ""
}
