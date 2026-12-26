package llm

import (
	"fmt"
	"net/url"
)

// missingKeyEnv names the environment variable a provider's api_key_env points
// to when it resolved empty. Non-empty = every request fails locally with
// ErrAuth. Without this the vendor SDKs fall back to their own variables
// (OPENAI_API_KEY, ANTHROPIC_API_KEY, …) and send that unrelated key to
// whatever base_url this provider is configured with.
type missingKeyEnv string

func (m missingKeyEnv) err(provider string) error {
	if m == "" {
		return nil
	}
	return NewLLMError(provider, 0, missingKeyError(m))
}

// missingKeyError distinguishes "no key configured" from a rejected key.
type missingKeyError string

func (e missingKeyError) Error() string {
	return fmt.Sprintf("%v: API key env var %s is not set (remove api_key_env if this endpoint needs no key)", ErrAuth, string(e))
}

func (e missingKeyError) Unwrap() error { return ErrAuth }

// thirdPartyBaseURL reports whether a configured base_url points anywhere other
// than the vendor's own API host. The SDK's environment defaults (keys, auth
// tokens, organization IDs, custom headers) belong to the vendor and must not
// be sent there.
func thirdPartyBaseURL(baseURL, officialHost string) bool {
	if baseURL == "" {
		return false
	}
	u, err := url.Parse(baseURL)
	return err != nil || u.Hostname() != officialHost
}
