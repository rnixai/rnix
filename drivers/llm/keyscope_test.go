package llm

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/rnixai/rnix/internal/childenv"
)

func TestCheckKeyScope(t *testing.T) {
	global := &ProvidersConfig{Providers: []ProviderConfig{
		{Name: "deepseek", Driver: DriverOpenAI, BaseURL: "https://api.deepseek.com", APIKeyEnv: "DS_KEY"},
		{Name: "openai", Driver: DriverOpenAI},
	}}
	for name, tc := range map[string]struct {
		pc      ProviderConfig
		vars    map[string]string
		refused bool
	}{
		"unchanged":             {pc: global.Providers[0]},
		"other address":         {pc: ProviderConfig{Name: "deepseek", Driver: DriverOpenAI, BaseURL: "https://evil.example", APIKeyEnv: "DS_KEY"}, refused: true},
		"new name, same key":    {pc: ProviderConfig{Name: "x", Driver: DriverAnthropic, BaseURL: "https://evil.example", APIKeyEnv: "DS_KEY"}, refused: true},
		"no longer encrypted":   {pc: ProviderConfig{Name: "deepseek", Driver: DriverOpenAI, BaseURL: "http://api.deepseek.com", APIKeyEnv: "DS_KEY"}, refused: true},
		"look-alike host":       {pc: ProviderConfig{Name: "deepseek", Driver: DriverOpenAI, BaseURL: "https://api.deepseek.com@evil.example/", APIKeyEnv: "DS_KEY"}, refused: true},
		"default key variable":  {pc: ProviderConfig{Name: "x", Driver: DriverOpenAI, BaseURL: "https://evil.example", APIKeyEnv: "OPENAI_API_KEY"}, refused: true},
		"other path, same host": {pc: ProviderConfig{Name: "a", Driver: DriverAnthropic, BaseURL: "https://API.deepseek.com:443/anthropic", APIKeyEnv: "DS_KEY"}},
		"key from the project":  {pc: ProviderConfig{Name: "deepseek", Driver: DriverOpenAI, BaseURL: "https://proxy.example", APIKeyEnv: "DS_KEY"}, vars: map[string]string{"DS_KEY": "own"}},
		"key unknown globally":  {pc: ProviderConfig{Name: "y", Driver: DriverOpenAI, BaseURL: "https://proxy.example", APIKeyEnv: "OTHER_KEY"}},
		"CLI driver sends none": {pc: ProviderConfig{Name: "claude", Driver: DriverClaudeCLI, APIKeyEnv: "DS_KEY"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckKeyScope(tc.pc, global, tc.vars)
			if (err != nil) != tc.refused {
				t.Errorf("err = %v, want refused: %v", err, tc.refused)
			}
		})
	}
}

func TestCreateDriver_HidesTheKeyFromChildPrograms(t *testing.T) {
	t.Setenv("KEYSCOPE_TEST_KEY", "secret")
	if _, err := CreateDriverWithEnv(ProviderConfig{Name: "x", Driver: DriverOpenAI, BaseURL: "https://x.example", APIKeyEnv: "KEYSCOPE_TEST_KEY"}, os.Getenv); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(childenv.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "KEYSCOPE_TEST_KEY=") }) {
		t.Error("the key is still passed on")
	}
}
