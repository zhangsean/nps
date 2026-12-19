package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolveRequestSchemeWithForwardedProto(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")

	setProxyTestConfig(t, "http_trust_forwarded_proto", "false")
	if got := resolveRequestScheme(req, "http"); got != "http" {
		t.Fatalf("trust disabled: got %q, want http", got)
	}

	setProxyTestConfig(t, "http_trust_forwarded_proto", "true")
	if got := resolveRequestScheme(req, "http"); got != "https" {
		t.Fatalf("trust enabled: got %q, want https", got)
	}

	req.Header.Set("X-Forwarded-Proto", "https, http")
	if got := resolveRequestScheme(req, "http"); got != "https" {
		t.Fatalf("multi-value header: got %q, want https", got)
	}

	req.Header.Set("X-Forwarded-Proto", "http")
	if got := resolveRequestScheme(req, "http"); got != "http" {
		t.Fatalf("forwarded http: got %q, want http", got)
	}

	// A real TLS transport is always https regardless of forwarded headers.
	req.Header.Set("X-Forwarded-Proto", "http")
	if got := resolveRequestScheme(req, "https"); got != "https" {
		t.Fatalf("tls transport: got %q, want https", got)
	}
}
