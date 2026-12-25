package ipc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rnixai/rnix/internal/config"
)

func TestOpenAIServer_AccessChecks(t *testing.T) {
	srv := NewOpenAIServer(newTestRegistry(t), "127.0.0.1:8080")
	srv.SetAuthToken("secret")
	h := srv.handler()

	for _, tt := range []struct {
		name, path, host, origin, auth string
		want                           int
	}{
		{"valid", "/v1/models", "127.0.0.1:8080", "", "Bearer secret", 200},
		{"scheme in lower case", "/v1/models", "localhost:8080", "", "bearer secret", 200},
		{"ipv6", "/v1/models", "[::1]:8080", "", "Bearer secret", 200},
		{"local page", "/v1/models", "localhost:8080", "http://localhost:3000", "Bearer secret", 200},
		{"no token", "/v1/models", "127.0.0.1:8080", "", "", 401},
		{"wrong token", "/v1/models", "127.0.0.1:8080", "", "Bearer other", 401},
		{"token without scheme", "/v1/models", "127.0.0.1:8080", "", "secret", 401},
		{"health needs no token", "/health", "127.0.0.1:8080", "", "", 200},
		{"rebound host", "/v1/models", "evil.example:8080", "", "Bearer secret", 403},
		{"rebound host, health", "/health", "evil.example", "", "", 403},
		{"no host", "/v1/models", "", "", "Bearer secret", 403},
		{"other site", "/v1/models", "127.0.0.1:8080", "https://evil.example", "Bearer secret", 403},
		{"opaque origin", "/v1/models", "127.0.0.1:8080", "null", "Bearer secret", 403},
		{"lookalike origin", "/v1/models", "127.0.0.1:8080", "https://localhost.evil.example", "Bearer secret", 403},
	} {
		req := httptest.NewRequest(http.MethodGet, tt.path, nil)
		req.Host = tt.host
		if tt.origin != "" {
			req.Header.Set("Origin", tt.origin)
		}
		if tt.auth != "" {
			req.Header.Set("Authorization", tt.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tt.want {
			t.Errorf("%s: status %d, want %d: %s", tt.name, w.Code, tt.want, w.Body)
		}
	}

	lan := NewOpenAIServer(newTestRegistry(t), "192.168.1.5:8080")
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Host = "192.168.1.5:8080"
	w := httptest.NewRecorder()
	lan.handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("the address it listens on: status %d", w.Code)
	}
}

func TestResolveProjectContext_PlainDirectory(t *testing.T) {
	srv := NewServer(nil, nil, "test", "", "")
	srv.SetGlobalConfig(&config.GlobalConfig{Dir: t.TempDir()})
	dir := t.TempDir()
	cfg, _, err := srv.resolveProjectContext(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil || cfg.ProjectDir != dir || cfg.Providers != nil {
		t.Errorf("config = %+v, want only the directory", cfg)
	}
	if cfg, _, err := srv.resolveProjectContext(dir+"/missing", ""); err != nil || cfg != nil {
		t.Errorf("missing directory: %+v, %v", cfg, err)
	}
}
