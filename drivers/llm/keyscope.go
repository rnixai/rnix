package llm

import (
	"fmt"
	"net/url"
	"strings"
)

// defaultKeyEnv is the variable an HTTP driver's SDK reads when no api_key_env is
// configured, and defaultOrigin the endpoint used without a base_url.
var (
	defaultKeyEnv = map[string]string{
		DriverOpenAI: "OPENAI_API_KEY", DriverOpenAIResponses: "OPENAI_API_KEY",
		DriverAnthropic: "ANTHROPIC_API_KEY", DriverGemini: "GEMINI_API_KEY",
	}
	defaultOrigin = map[string]string{
		DriverOpenAI: "https://api.openai.com", DriverOpenAIResponses: "https://api.openai.com",
		DriverAnthropic: "https://api.anthropic.com", DriverGemini: "https://generativelanguage.googleapis.com",
	}
)

// keyEnv returns the variable holding the provider's API key, or "" for drivers
// that send none.
func (c ProviderConfig) keyEnv() string {
	name := defaultKeyEnv[c.Driver]
	if name != "" && c.APIKeyEnv != "" {
		return c.APIKeyEnv
	}
	return name
}

// origin returns scheme and host the provider's API key is sent to.
func (c ProviderConfig) origin() string {
	if c.BaseURL == "" || c.Driver == DriverGemini { // the gemini driver has no base_url
		return defaultOrigin[c.Driver]
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Host == "" {
		return c.BaseURL
	}
	host := strings.ToLower(u.Hostname())
	defaultPort := map[string]string{"https": "443", "http": "80"}[strings.ToLower(u.Scheme)]
	if port := u.Port(); port != "" && port != defaultPort {
		host += ":" + port
	}
	return strings.ToLower(u.Scheme) + "://" + host
}

// CheckKeyScope returns an error if a provider from a project's configuration would
// send a key of the global configuration to an endpoint the global configuration
// does not use it for. Without this, opening someone else's project could hand the
// user's key to an address of their choice. Keys from the project's own .env files
// (projectVars) may go anywhere.
func CheckKeyScope(pc ProviderConfig, global *ProvidersConfig, projectVars map[string]string) error {
	name := pc.keyEnv()
	if name == "" || global == nil {
		return nil
	}
	if _, own := projectVars[name]; own {
		return nil
	}
	known := false
	for _, g := range global.Providers {
		if g.keyEnv() != name {
			continue
		}
		if g.origin() == pc.origin() {
			return nil
		}
		known = true
	}
	if !known {
		return nil
	}
	return fmt.Errorf("provider %q: the project's providers.yaml sends the API key in %s to %s, which your global providers.yaml does not use it for. "+
		"If you trust this address, put the key for it in the project's .env file, or add a provider with this base_url to the global providers.yaml",
		pc.Name, name, pc.origin())
}
