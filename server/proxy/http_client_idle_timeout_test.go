package proxy

import (
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"ehang.io/nps/lib/conn"
)

func TestReadNextHTTPRequestClosesIdleConnectionAfterTimeout(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	c := conn.NewConn(server)

	const idleTimeout = 80 * time.Millisecond
	start := time.Now()
	r, err := readNextHTTPRequest(c, idleTimeout)
	elapsed := time.Since(start)
	if r != nil || !errors.Is(err, errHTTPClientIdleTimeout) {
		t.Fatalf("readNextHTTPRequest() = (%v, %v), want idle timeout", r, err)
	}
	if elapsed < idleTimeout/2 || elapsed > 2*time.Second {
		t.Fatalf("idle timeout elapsed = %s, want around %s", elapsed, idleTimeout)
	}
}

func TestReadNextHTTPRequestReadsKeepAliveRequest(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	c := conn.NewConn(server)

	raw := "GET /second HTTP/1.1\r\nHost: keepalive.test\r\nConnection: keep-alive\r\n\r\n"
	go func() {
		_, _ = io.WriteString(client, raw)
	}()

	r, err := readNextHTTPRequest(c, time.Second)
	if err != nil {
		t.Fatalf("readNextHTTPRequest() error = %v", err)
	}
	if r.Method != "GET" || r.URL.Path != "/second" || r.Host != "keepalive.test" {
		t.Fatalf("unexpected request: method=%s path=%s host=%s", r.Method, r.URL.Path, r.Host)
	}
	_ = r.Body.Close()

	go func() {
		_, _ = io.WriteString(client, strings.Replace(raw, "/second", "/third", 1))
	}()
	r, err = readNextHTTPRequest(c, time.Second)
	if err != nil {
		t.Fatalf("second readNextHTTPRequest() error = %v", err)
	}
	if r.URL.Path != "/third" {
		t.Fatalf("second request path = %q, want /third", r.URL.Path)
	}
	_ = r.Body.Close()
}

func TestHTTPServersUseClientIdleTimeoutByDefault(t *testing.T) {
	previous := HTTPClientIdleTimeout()
	t.Cleanup(func() { SetHTTPClientIdleTimeout(previous) })
	if previous != DefaultHTTPClientIdleTimeout {
		t.Fatalf("default HTTPClientIdleTimeout = %s, want %s", previous, DefaultHTTPClientIdleTimeout)
	}
	if DefaultHTTPClientIdleTimeout != 120*time.Second {
		t.Fatalf("DefaultHTTPClientIdleTimeout = %s, want 120s", DefaultHTTPClientIdleTimeout)
	}
	server := &httpServer{}
	srv := server.NewServer(0, "http")
	if srv.IdleTimeout != DefaultHTTPClientIdleTimeout || srv.ReadHeaderTimeout != DefaultHTTPClientIdleTimeout {
		t.Fatalf("http server timeouts = idle:%s header:%s, want %s", srv.IdleTimeout, srv.ReadHeaderTimeout, DefaultHTTPClientIdleTimeout)
	}
}
