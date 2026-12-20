package proxy

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestDefaultHTTPUpstreamPoolDoesNotUseHeadProbe(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	if cfg.ProbeMethod != HTTPUpstreamProbeMethodNone {
		t.Fatalf("default probe method = %q, want NONE", cfg.ProbeMethod)
	}
	if method, ok := NormalizeHTTPUpstreamProbeMethod(""); !ok || method != HTTPUpstreamProbeMethodNone {
		t.Fatalf("empty probe method = %q ok=%t, want NONE", method, ok)
	}
}

func TestHTTPProxyBuffersCompleteChunkedJSONResponse(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	withTestHTTPUpstreamPool(t, cfg)

	const wantBody = `{"items":[{"id":1},{"id":2},{"id":3}]}`
	var mu sync.Mutex
	var methods []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, part := range []string{`{"items":[`, `{"id":1},`, `{"id":2},`, `{"id":3}`, `]}`} {
			_, _ = w.Write([]byte(part))
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}))
	defer upstream.Close()

	bridge := &testProxyBridge{target: upstream.Listener.Addr().String()}
	server := &httpServer{BaseServer: BaseServer{bridge: bridge}}
	host := testPoolProxyHost("api.test", upstream.Listener.Addr().String())

	first := runTestHTTPProxyRequest(t, server, host, http.MethodGet, "/api/list", "")
	if !first.ok || first.statusCode != http.StatusOK || first.body != wantBody {
		t.Fatalf("first response = ok:%t status:%d body:%q, want complete json %q", first.ok, first.statusCode, first.body, wantBody)
	}
	second := runTestHTTPProxyRequest(t, server, host, http.MethodGet, "/api/list", "")
	if !second.ok || second.statusCode != http.StatusOK || second.body != wantBody {
		t.Fatalf("second response = ok:%t status:%d body:%q, want complete json %q", second.ok, second.statusCode, second.body, wantBody)
	}
	if second.accessLog.entry.UpstreamConn != "reused" {
		t.Fatalf("second request upstream_conn = %q, want reused", second.accessLog.entry.UpstreamConn)
	}
	if bridge.dials.Load() != 1 {
		t.Fatalf("dials = %d, want 1", bridge.dials.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 2 || methods[0] != http.MethodGet || methods[1] != http.MethodGet {
		t.Fatalf("upstream methods = %#v, want [GET GET] without probe requests", methods)
	}
}

func TestHTTPProxyRetriesReusedConnectionTruncatedBody(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	withTestHTTPUpstreamPool(t, cfg)

	const fullBody = `{"code":0,"data":{"rows":[1,2,3]}}`
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	requests := 0
	var connCount int
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connCount++
			n := connCount
			mu.Unlock()
			go func(c net.Conn, connNo int) {
				defer c.Close()
				reader := bufio.NewReader(c)
				if connNo == 1 {
					req, err := http.ReadRequest(reader)
					if err != nil {
						return
					}
					_ = req.Body.Close()
					_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\nok"))
					// Second request on the reused connection is truncated mid-body.
					if req2, err := http.ReadRequest(reader); err == nil {
						_ = req2.Body.Close()
					}
					_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n"))
					_, _ = c.Write([]byte("8\r\n{\"code\":"))
					return
				}
				req, err := http.ReadRequest(reader)
				if err != nil {
					return
				}
				_ = req.Body.Close()
				mu.Lock()
				requests++
				mu.Unlock()
				_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: " +
					strconv.Itoa(len(fullBody)) + "\r\nConnection: close\r\n\r\n" + fullBody))
			}(conn, n)
		}
	}()

	bridge := &testProxyBridge{target: ln.Addr().String(), retryCount: 1}
	server := &httpServer{BaseServer: BaseServer{bridge: bridge}}
	host := testPoolProxyHost("api.test", ln.Addr().String())

	first := runTestHTTPProxyRequest(t, server, host, http.MethodGet, "/api/first", "")
	if !first.ok || first.body != "ok" {
		t.Fatalf("first response = ok:%t body:%q", first.ok, first.body)
	}
	second := runTestHTTPProxyRequest(t, server, host, http.MethodGet, "/api/list", "")
	if !second.ok || second.statusCode != http.StatusOK || second.body != fullBody {
		t.Fatalf("second response should retry and return complete json: ok=%t status=%d body=%q", second.ok, second.statusCode, second.body)
	}
	if bridge.dials.Load() != 2 {
		t.Fatalf("truncated reused response should retry on a fresh connection, dials = %d", bridge.dials.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Fatalf("fresh connection request count = %d, want 1", requests)
	}
}

func TestHTTPProxyDoesNotReuseConnectionAfterHeadRequest(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	withTestHTTPUpstreamPool(t, cfg)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "2")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	bridge := &testProxyBridge{target: upstream.Listener.Addr().String()}
	server := &httpServer{BaseServer: BaseServer{bridge: bridge}}
	host := testPoolProxyHost("api.test", upstream.Listener.Addr().String())

	head := runTestHTTPProxyRequest(t, server, host, http.MethodHead, "/", "")
	if !head.ok || head.statusCode != http.StatusOK {
		t.Fatalf("HEAD response = ok:%t status:%d", head.ok, head.statusCode)
	}
	next := runTestHTTPProxyRequest(t, server, host, http.MethodGet, "/api/list", "")
	if !next.ok || next.body != "ok" {
		t.Fatalf("GET after HEAD = ok:%t body:%q", next.ok, next.body)
	}
	if bridge.dials.Load() != 2 {
		t.Fatalf("connection serving HEAD must not be pooled, dials = %d", bridge.dials.Load())
	}
	if next.accessLog.entry.UpstreamConn != "new" {
		t.Fatalf("GET after HEAD upstream_conn = %q, want new", next.accessLog.entry.UpstreamConn)
	}
}

func TestHTTPResponseBufferSpillsLargeBodyToTempFile(t *testing.T) {
	buf := &httpResponseBuffer{limit: 8}
	payload := bytes.Repeat([]byte("0123456789"), 4)
	if _, err := buf.Write(payload); err != nil {
		t.Fatal(err)
	}
	if buf.file == nil {
		t.Fatal("large response should spill to a temporary file")
	}
	fileName := buf.file.Name()
	reader, err := buf.Reader()
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("buffer content mismatch: got %q want %q", got, payload)
	}
	if err := buf.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fileName); !os.IsNotExist(err) {
		t.Fatalf("temporary response file was not removed: %v", err)
	}
}
