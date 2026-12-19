package bridge

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestDialLocalProxyTargetHTTPS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend-ok"))
	}))
	defer server.Close()

	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 1, 0)
	target, err := tunnel.dialLocalProxyTargetsWithRetry("http", []string{server.URL}, nil, true, "front.example.com")
	if err != nil {
		t.Fatalf("dialLocalProxyTargetsWithRetry(https) failed: %v", err)
	}
	defer target.Close()

	_, _ = target.Write([]byte("GET / HTTP/1.1\r\nHost: front.example.com\r\nConnection: close\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(target), nil)
	if err != nil {
		t.Fatalf("ReadResponse failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestDialLocalProxyTargetHTTPSDisabledFallsBackToPlainTCP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("plain-ok"))
	}))
	defer server.Close()

	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 1, 0)
	// http:// targets remain plain even when TLS dialing is enabled.
	target, err := tunnel.dialLocalProxyTargetsWithRetry("http", []string{server.URL}, nil, true, "")
	if err != nil {
		t.Fatalf("dialLocalProxyTargetsWithRetry(http) failed: %v", err)
	}
	defer target.Close()
	_ = target.SetDeadline(time.Now().Add(2 * time.Second))
}
