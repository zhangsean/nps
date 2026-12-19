package common

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestChangeHostAndHeaderSetsForwardedProto(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://app.example.com/", nil)
	ChangeHostAndHeader(req, "", "", "192.0.2.10:12345")
	if got := req.Header.Get("X-Forwarded-Proto"); got != "https" {
		t.Fatalf("https request: X-Forwarded-Proto = %q, want https", got)
	}

	req = httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	ChangeHostAndHeader(req, "", "", "192.0.2.10:12345")
	if got := req.Header.Get("X-Forwarded-Proto"); got != "http" {
		t.Fatalf("http request: X-Forwarded-Proto = %q, want http", got)
	}
}

func TestChangeHostAndHeaderPreservesProxyForwardedProto(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	ChangeHostAndHeader(req, "", "", "192.0.2.10:12345")
	if got := req.Header.Get("X-Forwarded-Proto"); got != "https" {
		t.Fatalf("forwarded proxy value must be preserved, got %q", got)
	}
}

func TestChangeHostAndHeaderOverwritesSpoofedProtoOnTLS(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://app.example.com/", nil)
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("X-Forwarded-Proto", "http")
	ChangeHostAndHeader(req, "", "", "192.0.2.10:12345")
	if got := req.Header.Get("X-Forwarded-Proto"); got != "https" {
		t.Fatalf("TLS request must force X-Forwarded-Proto=https, got %q", got)
	}
}

func TestChangeHostAndHeaderAllowsHeaderOverride(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	ChangeHostAndHeader(req, "", "X-Forwarded-Proto:https", "192.0.2.10:12345")
	if got := req.Header.Get("X-Forwarded-Proto"); got != "https" {
		t.Fatalf("configured header change should override default, got %q", got)
	}
}
