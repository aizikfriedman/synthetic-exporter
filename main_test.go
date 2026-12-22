package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestResolveSecret(t *testing.T) {
	t.Setenv("TEST_SECRET_ENV", "my_super_secret_value")

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Plain string, no template",
			input:    "hello_world",
			expected: "hello_world",
		},
		{
			name:     "Valid environment variable template",
			input:    "${TEST_SECRET_ENV}",
			expected: "my_super_secret_value",
		},
		{
			name:     "Non-existent environment variable template",
			input:    "${DOES_NOT_EXIST}",
			expected: "",
		},
		{
			name:     "Invalid template format",
			input:    "$TEST_SECRET_ENV",
			expected: "$TEST_SECRET_ENV",
		},
		{
			name:     "Invalid template format with braces but no dollar",
			input:    "{TEST_SECRET_ENV}",
			expected: "{TEST_SECRET_ENV}",
		},
		{
			name:     "Template embedded in string (not supported by exact match)",
			input:    "prefix_${TEST_SECRET_ENV}_suffix",
			expected: "prefix_${TEST_SECRET_ENV}_suffix",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := resolveSecret(tt.input)
			if result != tt.expected {
				t.Errorf("resolveSecret(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestLoadConfig_MissingFile(t *testing.T) {
	_, err := loadConfig("non_existent_config.yaml")
	if err == nil {
		t.Error("Expected error when loading non-existent file, got nil")
	}
}

func TestLoadConfig_Validation(t *testing.T) {
	tests := []struct {
		name      string
		yaml      string
		wantError bool
	}{
		{
			name: "Valid configuration",
			yaml: `
service: "demo-svc"
api_endpoints:
  - url: "https://example.com/health"
scenarios:
  - name: "home"
    steps:
      - name: "open"
        action: "goto"
        target: "https://example.com"
`,
			wantError: false,
		},
		{
			name:      "Invalid YAML syntax",
			yaml:      "service: [unclosed",
			wantError: true,
		},
		{
			name: "Missing service name",
			yaml: `
api_endpoints:
  - url: "https://example.com"
`,
			wantError: true,
		},
		{
			name: "Empty API endpoint URL",
			yaml: `
service: "demo-svc"
api_endpoints:
  - url: "   "
`,
			wantError: true,
		},
		{
			name: "Duplicate scenario names",
			yaml: `
service: "demo-svc"
scenarios:
  - name: "login"
    steps: []
  - name: "login"
    steps: []
`,
			wantError: true,
		},
		{
			name: "Unsupported step action",
			yaml: `
service: "demo-svc"
scenarios:
  - name: "login"
    steps:
      - name: "bad_step"
        action: "hover"
        target: "#btn"
`,
			wantError: true,
		},
	}

	dir := t.TempDir()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tt.name, " ", "_")+".yaml")
			if err := os.WriteFile(path, []byte(tt.yaml), 0o600); err != nil {
				t.Fatalf("failed to write temp config: %v", err)
			}

			cfg, err := loadConfig(path)
			if tt.wantError && err == nil {
				t.Fatalf("expected error, got nil (cfg=%+v)", cfg)
			}
			if !tt.wantError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestCheckAPIEndpoints(t *testing.T) {
	t.Setenv("TEST_API_TOKEN", "Bearer secret-123")

	var receivedAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			receivedAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("healthy"))
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/fail":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &Config{
		Service: "test-service",
		APIEndpoints: []APIEndpoint{
			{
				URL:     srv.URL + "/ok",
				Headers: map[string]string{"Authorization": "${TEST_API_TOKEN}"},
			},
			{URL: srv.URL + "/redirect"},
			{URL: srv.URL + "/fail"},
			{URL: "http://127.0.0.1:1/unreachable"},
		},
	}

	reg := prometheus.NewRegistry()
	m := newMetrics(reg)
	client := newHTTPClient()
	defer client.CloseIdleConnections()

	checkAPIEndpoints(context.Background(), client, cfg, m)

	if receivedAuth != "Bearer secret-123" {
		t.Errorf("Authorization header = %q, want %q", receivedAuth, "Bearer secret-123")
	}

	wantStatuses := map[string]float64{
		srv.URL + "/ok":                  200,
		srv.URL + "/redirect":            302,
		srv.URL + "/fail":                500,
		"http://127.0.0.1:1/unreachable": -1,
	}

	for url, want := range wantStatuses {
		got := testutil.ToFloat64(m.httpStatusCode.WithLabelValues(cfg.Service, url))
		if got != want {
			t.Errorf("httpStatusCode[%s] = %v, want %v", url, got, want)
		}
		gotSSL := testutil.ToFloat64(m.sslCertExpiryTimestamp.WithLabelValues(cfg.Service, url))
		if gotSSL != -1 {
			t.Errorf("sslCertExpiryTimestamp[%s] = %v, want -1 for plain HTTP", url, gotSSL)
		}
	}
}

func TestHTTPHandlers(t *testing.T) {
	cfg := &Config{Service: "handler-test"}
	reg := prometheus.NewRegistry()
	m := newMetrics(reg)
	m.httpStatusCode.WithLabelValues(cfg.Service, "https://example.com").Set(200)

	mux := newMux(cfg, reg)

	t.Run("GET /healthz", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if rec.Body.String() != "ok" {
			t.Fatalf("body = %q, want %q", rec.Body.String(), "ok")
		}
	})

	t.Run("GET /", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if !strings.Contains(rec.Body.String(), cfg.Service) {
			t.Fatalf("expected body to contain service %q", cfg.Service)
		}
	})

	t.Run("GET /metrics", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if !strings.Contains(rec.Body.String(), "synthetic_http_status_code") {
			t.Fatalf("expected metrics output to contain synthetic_http_status_code")
		}
	})
}
