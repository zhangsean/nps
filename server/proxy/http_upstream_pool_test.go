package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ehang.io/nps/lib/conn"
	"ehang.io/nps/lib/file"
)

type failingWriteClient struct {
	writes atomic.Int64
	closed atomic.Bool
}

func (c *failingWriteClient) Read(p []byte) (int, error) { return 0, io.EOF }

func (c *failingWriteClient) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return 0, errors.New("io: write on closed conn")
}

func (c *failingWriteClient) Close() error {
	c.closed.Store(true)
	return nil
}

type testProxyBridge struct {
	target     string
	dials      atomic.Int64
	retryCount int
}

func (b *testProxyBridge) SendLinkInfo(clientId int, link *conn.Link, t *file.Tunnel) (net.Conn, error) {
	b.dials.Add(1)
	return net.DialTimeout("tcp", b.target, 2*time.Second)
}

func (b *testProxyBridge) TargetConnectRetryCount() int {
	return b.retryCount
}

func (b *testProxyBridge) TargetConnectRetryInterval() time.Duration {
	return 0
}

func testPoolProxyHost(hostName, target string) *file.Host {
	return &file.Host{
		Id:   1,
		Host: hostName,
		Target: &file.Target{
			TargetStr:  target,
			LocalProxy: true,
		},
		Client: &file.Client{
			Id:   1,
			Cnf:  &file.Config{},
			Flow: &file.Flow{},
		},
	}
}

func withTestHTTPUpstreamPool(t *testing.T, cfg HTTPUpstreamPoolConfig) {
	t.Helper()
	oldCfg := GetHTTPUpstreamPoolConfig()
	oldDisabled := httpAccessLog.disabled
	httpAccessLog.disabled = true
	defaultHTTPUpstreamPool.closeAllIdle()
	SetHTTPUpstreamPoolConfig(cfg)
	t.Cleanup(func() {
		defaultHTTPUpstreamPool.closeAllIdle()
		SetHTTPUpstreamPoolConfig(oldCfg)
		httpAccessLog.disabled = oldDisabled
	})
}

func newTestHTTPAccessLogRecord(r *http.Request, host *file.Host) *httpAccessLogRecord {
	urlText := "/"
	if r.URL != nil {
		urlText = r.URL.RequestURI()
	}
	return &httpAccessLogRecord{
		entry: httpAccessLogEntry{
			Timestamp: time.Now().Format("2006-01-02 15:04:05.000"),
			Method:    r.Method,
			Host:      r.Host,
			URL:       urlText,
			HostID:    host.Id,
			ClientID:  host.Client.Id,
		},
		start: time.Now(),
		path:  "/",
	}
}

type testProxyRequestResult struct {
	statusCode int
	body       string
	ok         bool
	accessLog  *httpAccessLogRecord
}

func runTestHTTPProxyRequest(t *testing.T, server *httpServer, host *file.Host, method, path, body string) testProxyRequestResult {
	t.Helper()
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://"+host.Host+path, bodyReader)
	req.RequestURI = path
	req.RemoteAddr = "127.0.0.1:12345"
	requestBytes, err := buildProxyHTTPRequestBytes(req)
	if err != nil {
		t.Fatalf("build proxy request error: %v", err)
	}
	accessLog := newTestHTTPAccessLogRecord(req, host)
	clientConn, serverConn := net.Pipe()
	done := make(chan bool, 1)
	go func() {
		ok := server.proxyHTTPRequestWithRetry(conn.NewConn(serverConn), host, req, requestBytes, accessLog)
		_ = serverConn.Close()
		done <- ok
	}()
	_ = clientConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), req)
	if err != nil {
		_ = clientConn.Close()
		t.Fatalf("read downstream response error: %v", err)
	}
	responseBody, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		_ = clientConn.Close()
		t.Fatalf("read downstream response body error: %v", err)
	}
	_ = clientConn.Close()
	ok := <-done
	return testProxyRequestResult{
		statusCode: resp.StatusCode,
		body:       string(responseBody),
		ok:         ok,
		accessLog:  accessLog,
	}
}

func TestHTTPUpstreamPoolReusesConnectionWithHeadProbe(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	cfg.ProbeMethod = HTTPUpstreamProbeMethodHead
	cfg.ProbeTimeout = 500 * time.Millisecond
	withTestHTTPUpstreamPool(t, cfg)

	var mu sync.Mutex
	var methods []string
	var remoteAddrs []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		remoteAddrs = append(remoteAddrs, r.RemoteAddr)
		mu.Unlock()
		if r.Method == http.MethodHead {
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

	first := runTestHTTPProxyRequest(t, server, host, http.MethodPost, "/api/save", "payload")
	if !first.ok || first.statusCode != http.StatusOK || first.body != "ok" {
		t.Fatalf("first request failed: ok=%t status=%d body=%q", first.ok, first.statusCode, first.body)
	}
	if bridge.dials.Load() != 1 {
		t.Fatalf("first request dials = %d, want 1", bridge.dials.Load())
	}
	if first.accessLog.entry.UpstreamConn != "new" {
		t.Fatalf("first request upstream_conn = %q, want new", first.accessLog.entry.UpstreamConn)
	}

	second := runTestHTTPProxyRequest(t, server, host, http.MethodPost, "/api/save", "payload")
	if !second.ok || second.statusCode != http.StatusOK || second.body != "ok" {
		t.Fatalf("second request failed: ok=%t status=%d body=%q", second.ok, second.statusCode, second.body)
	}
	if bridge.dials.Load() != 1 {
		t.Fatalf("second request should reuse connection, dials = %d", bridge.dials.Load())
	}
	if second.accessLog.entry.UpstreamConn != "reused" {
		t.Fatalf("second request upstream_conn = %q, want reused", second.accessLog.entry.UpstreamConn)
	}
	if second.accessLog.entry.UpstreamProbe != "ok" || second.accessLog.entry.UpstreamProbeMethod != HTTPUpstreamProbeMethodHead {
		t.Fatalf("unexpected probe fields: %+v", second.accessLog.entry)
	}
	if second.accessLog.entry.UpstreamProbeStatus != http.StatusOK {
		t.Fatalf("probe status = %d, want 200", second.accessLog.entry.UpstreamProbeStatus)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 3 || methods[0] != http.MethodPost || methods[1] != http.MethodHead || methods[2] != http.MethodPost {
		t.Fatalf("upstream methods = %#v, want [POST HEAD POST]", methods)
	}
	if remoteAddrs[0] != remoteAddrs[1] || remoteAddrs[1] != remoteAddrs[2] {
		t.Fatalf("upstream connection was not reused, remote addrs = %#v", remoteAddrs)
	}
}

func TestHTTPUpstreamPoolProbeFailureReconnects(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	cfg.ProbeMethod = HTTPUpstreamProbeMethodHead
	cfg.ProbeTimeout = 500 * time.Millisecond
	withTestHTTPUpstreamPool(t, cfg)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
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

	first := runTestHTTPProxyRequest(t, server, host, http.MethodPost, "/api/save", "payload")
	if !first.ok {
		t.Fatal("first request should succeed")
	}
	upstream.CloseClientConnections()
	time.Sleep(20 * time.Millisecond)

	second := runTestHTTPProxyRequest(t, server, host, http.MethodPost, "/api/save", "payload")
	if !second.ok || second.statusCode != http.StatusOK || second.body != "ok" {
		t.Fatalf("second request failed: ok=%t status=%d body=%q", second.ok, second.statusCode, second.body)
	}
	if bridge.dials.Load() != 2 {
		t.Fatalf("probe failure should dial a fresh connection, dials = %d", bridge.dials.Load())
	}
	if second.accessLog.entry.UpstreamConn != "new" {
		t.Fatalf("second request upstream_conn = %q, want new", second.accessLog.entry.UpstreamConn)
	}
	if second.accessLog.entry.UpstreamProbe != "failed" {
		t.Fatalf("second request upstream_probe = %q, want failed", second.accessLog.entry.UpstreamProbe)
	}
	if second.accessLog.entry.UpstreamProbeError == "" {
		t.Fatal("probe failure should be recorded in access log")
	}
	if second.accessLog.entry.UpstreamPoolEvent != "probe_failed_reconnect" {
		t.Fatalf("second request upstream_pool_event = %q, want probe_failed_reconnect", second.accessLog.entry.UpstreamPoolEvent)
	}
}

func TestHTTPUpstreamPoolOptionsProbeDrainsBody(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	cfg.ProbeMethod = HTTPUpstreamProbeMethodOptions
	cfg.ProbePath = "/health"
	cfg.ProbeTimeout = 500 * time.Millisecond
	withTestHTTPUpstreamPool(t, cfg)

	var mu sync.Mutex
	var methods []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("probe-body"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	bridge := &testProxyBridge{target: upstream.Listener.Addr().String()}
	server := &httpServer{BaseServer: BaseServer{bridge: bridge}}
	host := testPoolProxyHost("api.test", upstream.Listener.Addr().String())

	if res := runTestHTTPProxyRequest(t, server, host, http.MethodPost, "/api/save", "payload"); !res.ok {
		t.Fatal("first request should succeed")
	}
	second := runTestHTTPProxyRequest(t, server, host, http.MethodPost, "/api/save", "payload")
	if !second.ok || second.statusCode != http.StatusOK || second.body != "ok" {
		t.Fatalf("second request failed: ok=%t status=%d body=%q", second.ok, second.statusCode, second.body)
	}
	if second.accessLog.entry.UpstreamConn != "reused" || second.accessLog.entry.UpstreamProbe != "ok" {
		t.Fatalf("unexpected pool fields: %+v", second.accessLog.entry)
	}
	if second.accessLog.entry.UpstreamProbeMethod != HTTPUpstreamProbeMethodOptions {
		t.Fatalf("probe method = %q, want OPTIONS", second.accessLog.entry.UpstreamProbeMethod)
	}
	if bridge.dials.Load() != 1 {
		t.Fatalf("dials = %d, want 1", bridge.dials.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 3 || methods[1] != http.MethodOptions {
		t.Fatalf("upstream methods = %#v, want [POST OPTIONS POST]", methods)
	}
}

func TestHTTPUpstreamPoolDoesNotReuseConnectionClosedByUpstream(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	withTestHTTPUpstreamPool(t, cfg)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	bridge := &testProxyBridge{target: upstream.Listener.Addr().String()}
	server := &httpServer{BaseServer: BaseServer{bridge: bridge}}
	host := testPoolProxyHost("api.test", upstream.Listener.Addr().String())

	first := runTestHTTPProxyRequest(t, server, host, http.MethodPost, "/api/save", "payload")
	if !first.ok {
		t.Fatal("first request should succeed")
	}
	if first.accessLog.entry.UpstreamPoolEvent != "upstream_close" {
		t.Fatalf("upstream_pool_event = %q, want upstream_close", first.accessLog.entry.UpstreamPoolEvent)
	}
	second := runTestHTTPProxyRequest(t, server, host, http.MethodPost, "/api/save", "payload")
	if !second.ok {
		t.Fatal("second request should succeed")
	}
	if bridge.dials.Load() != 2 {
		t.Fatalf("connection with Connection: close must not be pooled, dials = %d", bridge.dials.Load())
	}
	if second.accessLog.entry.UpstreamConn != "new" {
		t.Fatalf("second upstream_conn = %q, want new", second.accessLog.entry.UpstreamConn)
	}
}

func TestHTTPUpstreamPoolReuseFailureRetriesWithFreshConnection(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	cfg.ProbeMethod = HTTPUpstreamProbeMethodNone
	withTestHTTPUpstreamPool(t, cfg)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	bridge := &testProxyBridge{target: upstream.Listener.Addr().String(), retryCount: 1}
	server := &httpServer{BaseServer: BaseServer{bridge: bridge}}
	host := testPoolProxyHost("api.test", upstream.Listener.Addr().String())

	if first := runTestHTTPProxyRequest(t, server, host, http.MethodGet, "/api/list", ""); !first.ok {
		t.Fatal("first request should succeed")
	}
	upstream.CloseClientConnections()
	time.Sleep(20 * time.Millisecond)

	second := runTestHTTPProxyRequest(t, server, host, http.MethodGet, "/api/list", "")
	if !second.ok || second.statusCode != http.StatusOK || second.body != "ok" {
		t.Fatalf("second request should recover via retry: ok=%t status=%d body=%q", second.ok, second.statusCode, second.body)
	}
	if bridge.dials.Load() != 2 {
		t.Fatalf("reuse failure retry should dial fresh connection, dials = %d", bridge.dials.Load())
	}
	if second.accessLog.entry.UpstreamConn != "new" {
		t.Fatalf("final upstream_conn = %q, want new", second.accessLog.entry.UpstreamConn)
	}
	if second.accessLog.entry.UpstreamPoolEvent != "reuse_failed_retry" {
		t.Fatalf("upstream_pool_event = %q, want reuse_failed_retry", second.accessLog.entry.UpstreamPoolEvent)
	}
}

func TestHTTPUpstreamPoolReuseWriteFailureRetriesFreshConnection(t *testing.T) {
	cfg := DefaultHTTPUpstreamPoolConfig()
	cfg.ProbeMethod = HTTPUpstreamProbeMethodNone
	withTestHTTPUpstreamPool(t, cfg)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fresh-ok"))
	}))
	defer upstream.Close()

	bridge := &testProxyBridge{target: upstream.Listener.Addr().String(), retryCount: 1}
	server := &httpServer{BaseServer: BaseServer{bridge: bridge}}
	host := testPoolProxyHost("api.test", upstream.Listener.Addr().String())

	req := httptest.NewRequest(http.MethodPost, "http://api.test/api/save", strings.NewReader("payload"))
	req.RequestURI = "/api/save"
	key := makeHTTPUpstreamPoolKey(host, req, upstream.Listener.Addr().String())
	stale1 := &failingWriteClient{}
	stale2 := &failingWriteClient{}
	for _, client := range []*failingWriteClient{stale1, stale2} {
		item := &pooledHTTPUpstream{
			key:        key,
			client:     client,
			reader:     bufio.NewReader(client),
			targetAddr: upstream.Listener.Addr().String(),
			createdAt:  time.Now(),
			lastUsed:   time.Now(),
		}
		if !defaultHTTPUpstreamPool.put(item, cfg) {
			t.Fatal("failed to seed stale pooled connection")
		}
	}

	result := runTestHTTPProxyRequest(t, server, host, http.MethodPost, "/api/save", "payload")
	if !result.ok || result.statusCode != http.StatusOK || result.body != "fresh-ok" {
		t.Fatalf("reused write failure should retry fresh connection: ok=%t status=%d body=%q", result.ok, result.statusCode, result.body)
	}
	if bridge.dials.Load() != 1 {
		t.Fatalf("expected exactly one fresh dial after stale reuse, dials = %d", bridge.dials.Load())
	}
	if stale1.writes.Load()+stale2.writes.Load() != 1 {
		t.Fatalf("expected only one stale connection to be tried, writes = %d", stale1.writes.Load()+stale2.writes.Load())
	}
	if !stale1.closed.Load() || !stale2.closed.Load() {
		t.Fatalf("stale pool entries must be closed/dropped: stale1=%v stale2=%v", stale1.closed.Load(), stale2.closed.Load())
	}
	if result.accessLog.entry.UpstreamConn != "new" {
		t.Fatalf("final upstream_conn = %q, want new", result.accessLog.entry.UpstreamConn)
	}
	if result.accessLog.entry.UpstreamPoolEvent != "reuse_failed_retry" {
		t.Fatalf("upstream_pool_event = %q, want reuse_failed_retry", result.accessLog.entry.UpstreamPoolEvent)
	}
}

func TestProbeHTTPUpstreamTimeout(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	go func() {
		_, _ = io.Copy(io.Discard, serverConn)
	}()

	item := &pooledHTTPUpstream{
		target:    clientConn,
		client:    clientConn,
		reader:    bufio.NewReader(clientConn),
		createdAt: time.Now(),
		lastUsed:  time.Now(),
	}
	cfg := DefaultHTTPUpstreamPoolConfig()
	cfg.ProbeMethod = HTTPUpstreamProbeMethodHead
	cfg.ProbePath = "/"
	cfg.ProbeTimeout = 80 * time.Millisecond
	start := time.Now()
	result := probeHTTPUpstream(item, cfg, "api.test")
	elapsed := time.Since(start)
	if result.Reusable {
		t.Fatal("silent connection should not be reusable")
	}
	if !isHTTPTimeoutError(result.Err) {
		t.Fatalf("expected probe timeout error, got %v", result.Err)
	}
	if elapsed < 40*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("unexpected probe timeout duration %s", elapsed)
	}
}

func TestHTTPUpstreamPoolEvictsExpiredIdleConnections(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	cfg := DefaultHTTPUpstreamPoolConfig()
	cfg.IdleTimeout = time.Second
	pool := newHTTPUpstreamPool()
	key := httpUpstreamPoolKey{HostID: 1, ClientID: 1, Target: "api.test:80"}
	now := time.Now()
	item := &pooledHTTPUpstream{
		key:       key,
		target:    clientConn,
		client:    clientConn,
		reader:    bufio.NewReader(clientConn),
		createdAt: now,
		lastUsed:  now,
	}
	if !pool.put(item, cfg) {
		t.Fatal("put should keep fresh connection")
	}
	if pool.idleCount != 1 {
		t.Fatalf("idleCount = %d, want 1", pool.idleCount)
	}
	pool.evictExpired(cfg, now.Add(2*time.Second))
	if pool.idleCount != 0 {
		t.Fatalf("expired connection was not evicted, idleCount = %d", pool.idleCount)
	}
	if taken := pool.take(key, cfg); taken != nil {
		t.Fatalf("pool should be empty after eviction, got %+v", taken)
	}
}

func TestBuildHTTPAccessLogLineWithUpstreamPoolFields(t *testing.T) {
	entry := httpAccessLogEntry{
		Timestamp:           "2026-12-19 12:00:00.000",
		Method:              http.MethodPost,
		Host:                "api.example.com",
		URL:                 "/api/save",
		StatusCode:          http.StatusOK,
		DurationMS:          12,
		UpstreamConn:        "reused",
		UpstreamPoolEvent:   "probe_failed_reconnect",
		UpstreamProbe:       "failed",
		UpstreamProbeMethod: HTTPUpstreamProbeMethodHead,
		UpstreamProbeStatus: http.StatusOK,
		UpstreamProbeMS:     7,
		UpstreamProbeError:  "read tcp: i/o timeout",
	}
	line, err := buildHTTPAccessLogLine(entry)
	if err != nil {
		t.Fatalf("build log line error: %v", err)
	}
	var got map[string]interface{}
	if err := json.Unmarshal(line, &got); err != nil {
		t.Fatalf("log line is not json: %v", err)
	}
	if got["upstream_conn"] != "reused" || got["upstream_pool_event"] != "probe_failed_reconnect" || got["upstream_probe"] != "failed" {
		t.Fatalf("unexpected pool log fields: %s", string(line))
	}
	if got["upstream_probe_method"] != "HEAD" || got["upstream_probe_status"] != float64(http.StatusOK) || got["upstream_probe_ms"] != float64(7) {
		t.Fatalf("unexpected probe log fields: %s", string(line))
	}
	if got["upstream_probe_error"] != "read tcp: i/o timeout" {
		t.Fatalf("unexpected probe error field: %s", string(line))
	}
	if !strings.Contains(string(line), `"upstream_conn":"reused"`) {
		t.Fatalf("missing upstream_conn in log line: %s", string(line))
	}
}

func TestBuildHTTPUpstreamProbeRequestUsesConfiguredPathAndMethod(t *testing.T) {
	req, raw, err := buildHTTPUpstreamProbeRequest(HTTPUpstreamProbeMethodOptions, "/health?full=1", "api.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != http.MethodOptions || req.Host != "api.example.com" {
		t.Fatalf("unexpected probe request: %+v", req)
	}
	if !bytes.HasPrefix(raw, []byte("OPTIONS /health?full=1 HTTP/1.1\r\n")) {
		t.Fatalf("unexpected probe request bytes: %q", string(raw))
	}
	if !strings.Contains(string(raw), "Host: api.example.com\r\n") {
		t.Fatalf("probe request missing Host header: %q", string(raw))
	}
	if _, _, err := buildHTTPUpstreamProbeRequest(HTTPUpstreamProbeMethodNone, "/", "api.example.com"); err == nil {
		t.Fatal("NONE probe method should not build a probe request")
	}
}
