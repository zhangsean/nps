package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildProxyHTTPRequestBytesWithLocationStrip(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/app/foo/bar?x=1", nil)
	req.RequestURI = "/app/foo/bar?x=1"

	requestBytes, err := buildProxyHTTPRequestBytesWithLocationStrip(req, "/app/")
	if err != nil {
		t.Fatalf("build request failed: %v", err)
	}
	text := string(requestBytes)
	if !strings.HasPrefix(text, "GET /foo/bar?x=1 HTTP/1.1\r\n") {
		t.Fatalf("unexpected request line: %q", strings.SplitN(text, "\r\n", 2)[0])
	}
	if !strings.Contains(text, "Host: app.example.com\r\n") {
		t.Fatalf("Host header was not preserved: %q", text)
	}
	// The original request must not be mutated.
	if req.URL.Path != "/app/foo/bar" {
		t.Fatalf("original request path mutated to %q", req.URL.Path)
	}
}

func TestBuildProxyHTTPRequestBytesWithoutStripKeepsPath(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/app/foo/bar?x=1", nil)
	req.RequestURI = "/app/foo/bar?x=1"

	requestBytes, err := buildProxyHTTPRequestBytes(req)
	if err != nil {
		t.Fatalf("build request failed: %v", err)
	}
	if !strings.HasPrefix(string(requestBytes), "GET /app/foo/bar?x=1 HTTP/1.1\r\n") {
		t.Fatalf("unexpected request line: %q", strings.SplitN(string(requestBytes), "\r\n", 2)[0])
	}
}
