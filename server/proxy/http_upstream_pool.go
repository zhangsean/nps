package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"ehang.io/nps/lib/common"
	"ehang.io/nps/lib/file"
)

const (
	HTTPUpstreamProbeMethodHead    = "HEAD"
	HTTPUpstreamProbeMethodOptions = "OPTIONS"
	HTTPUpstreamProbeMethodNone    = "NONE"

	defaultHTTPUpstreamPoolIdleTimeout    = 30 * time.Second
	defaultHTTPUpstreamPoolMaxTTL         = 300 * time.Second
	defaultHTTPUpstreamPoolMaxIdlePerHost = 32
	defaultHTTPUpstreamPoolProbeTimeout   = time.Second
	defaultHTTPUpstreamPoolProbePath      = "/"
)

// HTTPUpstreamPoolConfig controls reuse of upstream HTTP connections for the
// nps HTTP host proxy. Reused connections are probed before being handed to a
// new request so a connection silently dropped by NAT or the network can be
// detected before a POST is written to it.
type HTTPUpstreamPoolConfig struct {
	Enabled          bool
	IdleTimeout      time.Duration
	MaxTTL           time.Duration
	MaxIdlePerTarget int
	ProbeMethod      string
	ProbePath        string
	ProbeTimeout     time.Duration
}

func DefaultHTTPUpstreamPoolConfig() HTTPUpstreamPoolConfig {
	return HTTPUpstreamPoolConfig{
		Enabled:          true,
		IdleTimeout:      defaultHTTPUpstreamPoolIdleTimeout,
		MaxTTL:           defaultHTTPUpstreamPoolMaxTTL,
		MaxIdlePerTarget: defaultHTTPUpstreamPoolMaxIdlePerHost,
		ProbeMethod:      HTTPUpstreamProbeMethodNone,
		ProbePath:        defaultHTTPUpstreamPoolProbePath,
		ProbeTimeout:     defaultHTTPUpstreamPoolProbeTimeout,
	}
}

// NormalizeHTTPUpstreamProbeMethod validates and uppercases a configured probe
// method. An empty value defaults to NONE (no active probe request).
func NormalizeHTTPUpstreamProbeMethod(method string) (string, bool) {
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		return HTTPUpstreamProbeMethodNone, true
	}
	switch method {
	case HTTPUpstreamProbeMethodHead, HTTPUpstreamProbeMethodOptions, HTTPUpstreamProbeMethodNone:
		return method, true
	default:
		return "", false
	}
}

func normalizeHTTPUpstreamPoolConfig(cfg HTTPUpstreamPoolConfig) HTTPUpstreamPoolConfig {
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultHTTPUpstreamPoolIdleTimeout
	}
	if cfg.MaxTTL < 0 {
		cfg.MaxTTL = 0
	}
	if cfg.MaxIdlePerTarget <= 0 {
		cfg.MaxIdlePerTarget = defaultHTTPUpstreamPoolMaxIdlePerHost
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = defaultHTTPUpstreamPoolProbeTimeout
	}
	method, ok := NormalizeHTTPUpstreamProbeMethod(cfg.ProbeMethod)
	if !ok {
		method = HTTPUpstreamProbeMethodNone
	}
	cfg.ProbeMethod = method
	cfg.ProbePath = strings.TrimSpace(cfg.ProbePath)
	if cfg.ProbePath == "" {
		cfg.ProbePath = defaultHTTPUpstreamPoolProbePath
	}
	if !strings.HasPrefix(cfg.ProbePath, "/") {
		cfg.ProbePath = "/" + cfg.ProbePath
	}
	return cfg
}

var (
	httpUpstreamPoolConfigMu sync.RWMutex
	httpUpstreamPoolConfig   = DefaultHTTPUpstreamPoolConfig()
)

func SetHTTPUpstreamPoolConfig(cfg HTTPUpstreamPoolConfig) {
	cfg = normalizeHTTPUpstreamPoolConfig(cfg)
	httpUpstreamPoolConfigMu.Lock()
	httpUpstreamPoolConfig = cfg
	httpUpstreamPoolConfigMu.Unlock()
	if !cfg.Enabled {
		defaultHTTPUpstreamPool.closeAllIdle()
	}
	ensureHTTPUpstreamPoolJanitor()
}

func GetHTTPUpstreamPoolConfig() HTTPUpstreamPoolConfig {
	httpUpstreamPoolConfigMu.RLock()
	cfg := httpUpstreamPoolConfig
	httpUpstreamPoolConfigMu.RUnlock()
	return cfg
}

type httpUpstreamPoolKey struct {
	HostID     int
	ClientID   int
	LocalProxy bool
	Target     string
	ServerName string
	Crypt      bool
	Compress   bool
}

func makeHTTPUpstreamPoolKey(host *file.Host, r *http.Request, targetAddr string) httpUpstreamPoolKey {
	key := httpUpstreamPoolKey{Target: targetAddr}
	if host != nil {
		key.HostID = host.Id
		if host.Target != nil {
			key.LocalProxy = host.Target.LocalProxy
		}
		if host.Client != nil {
			key.ClientID = host.Client.Id
			if host.Client.Cnf != nil {
				key.Crypt = host.Client.Cnf.Crypt
				key.Compress = host.Client.Cnf.Compress
			}
		}
	}
	if r != nil {
		if name := strings.TrimSpace(r.Host); name != "" {
			key.ServerName = common.HostWithoutPort(name)
		}
	}
	return key
}

type pooledHTTPUpstream struct {
	key          httpUpstreamPoolKey
	target       net.Conn
	client       io.ReadWriteCloser
	reader       *bufio.Reader
	targetAddr   string
	createdAt    time.Time
	lastUsed     time.Time
	requestCount int
}

func (p *pooledHTTPUpstream) close() {
	if p == nil {
		return
	}
	if p.client != nil {
		_ = p.client.Close()
		return
	}
	if p.target != nil {
		_ = p.target.Close()
	}
}

func pooledHTTPUpstreamExpired(item *pooledHTTPUpstream, cfg HTTPUpstreamPoolConfig, now time.Time) bool {
	if item == nil || !cfg.Enabled {
		return true
	}
	if now.Sub(item.lastUsed) > cfg.IdleTimeout {
		return true
	}
	if cfg.MaxTTL > 0 && now.Sub(item.createdAt) > cfg.MaxTTL {
		return true
	}
	return false
}

type httpUpstreamPool struct {
	mu        sync.Mutex
	idle      map[httpUpstreamPoolKey][]*pooledHTTPUpstream
	idleCount int
}

func newHTTPUpstreamPool() *httpUpstreamPool {
	return &httpUpstreamPool{idle: make(map[httpUpstreamPoolKey][]*pooledHTTPUpstream)}
}

var defaultHTTPUpstreamPool = newHTTPUpstreamPool()

var httpUpstreamPoolJanitorOnce sync.Once

func ensureHTTPUpstreamPoolJanitor() {
	httpUpstreamPoolJanitorOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for range ticker.C {
				defaultHTTPUpstreamPool.evictExpired(GetHTTPUpstreamPoolConfig(), time.Now())
			}
		}()
	})
}

func (p *httpUpstreamPool) take(key httpUpstreamPoolKey, cfg HTTPUpstreamPoolConfig) *pooledHTTPUpstream {
	if p == nil {
		return nil
	}
	if !cfg.Enabled {
		p.closeAllIdle()
		return nil
	}
	now := time.Now()
	var expired []*pooledHTTPUpstream
	var chosen *pooledHTTPUpstream
	p.mu.Lock()
	list := p.idle[key]
	for len(list) > 0 {
		lastIndex := len(list) - 1
		item := list[lastIndex]
		list[lastIndex] = nil
		list = list[:lastIndex]
		p.idleCount--
		if pooledHTTPUpstreamExpired(item, cfg, now) {
			expired = append(expired, item)
			continue
		}
		chosen = item
		break
	}
	if len(list) == 0 {
		delete(p.idle, key)
	} else {
		p.idle[key] = list
	}
	p.mu.Unlock()
	for _, item := range expired {
		item.close()
	}
	return chosen
}

func (p *httpUpstreamPool) put(item *pooledHTTPUpstream, cfg HTTPUpstreamPoolConfig) bool {
	if p == nil || item == nil {
		if item != nil {
			item.close()
		}
		return false
	}
	now := time.Now()
	if pooledHTTPUpstreamExpired(item, cfg, now) {
		item.close()
		return false
	}
	item.lastUsed = now
	item.requestCount++
	p.mu.Lock()
	list := p.idle[item.key]
	if len(list) >= cfg.MaxIdlePerTarget {
		p.mu.Unlock()
		item.close()
		return false
	}
	p.idle[item.key] = append(list, item)
	p.idleCount++
	p.mu.Unlock()
	return true
}

func (p *httpUpstreamPool) evictExpired(cfg HTTPUpstreamPoolConfig, now time.Time) {
	if p == nil {
		return
	}
	var expired []*pooledHTTPUpstream
	p.mu.Lock()
	for key, list := range p.idle {
		kept := list[:0]
		for _, item := range list {
			if pooledHTTPUpstreamExpired(item, cfg, now) {
				expired = append(expired, item)
				p.idleCount--
				continue
			}
			kept = append(kept, item)
		}
		for i := len(kept); i < len(list); i++ {
			list[i] = nil
		}
		if len(kept) == 0 {
			delete(p.idle, key)
		} else {
			p.idle[key] = kept
		}
	}
	p.mu.Unlock()
	for _, item := range expired {
		item.close()
	}
}

func (p *httpUpstreamPool) closeAllIdle() {
	if p == nil {
		return
	}
	var items []*pooledHTTPUpstream
	p.mu.Lock()
	for key, list := range p.idle {
		items = append(items, list...)
		delete(p.idle, key)
	}
	p.idleCount = 0
	p.mu.Unlock()
	for _, item := range items {
		item.close()
	}
}

// dropIdle closes all idle connections for one pool key. It is called when a
// reused connection fails before the request completes, since the upstream
// likely closed the other idle keep-alive connections at the same time.
func (p *httpUpstreamPool) dropIdle(key httpUpstreamPoolKey) {
	if p == nil {
		return
	}
	p.mu.Lock()
	items := p.idle[key]
	if len(items) == 0 {
		p.mu.Unlock()
		return
	}
	delete(p.idle, key)
	p.idleCount -= len(items)
	if p.idleCount < 0 {
		p.idleCount = 0
	}
	p.mu.Unlock()
	for _, item := range items {
		item.close()
	}
}

type httpUpstreamProbeResult struct {
	Method     string
	StatusCode int
	Reusable   bool
	Err        error
}

func buildHTTPUpstreamProbeRequest(method, path, hostHeader string) (*http.Request, []byte, error) {
	method, ok := NormalizeHTTPUpstreamProbeMethod(method)
	if !ok || method == HTTPUpstreamProbeMethodNone {
		return nil, nil, errors.New("invalid upstream probe method")
	}
	if strings.TrimSpace(path) == "" {
		path = "/"
	}
	probeURL, err := url.ParseRequestURI(path)
	if err != nil || probeURL == nil {
		probeURL = &url.URL{Path: "/"}
	}
	if probeURL.Path == "" {
		probeURL.Path = "/"
	}
	req := &http.Request{
		Method:     method,
		URL:        probeURL,
		Host:       hostHeader,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
		Close:      false,
	}
	req.Header.Set("User-Agent", "nps-upstream-probe")
	req.Header.Set("Accept", "*/*")
	var buf bytes.Buffer
	if err := req.Write(&buf); err != nil {
		return nil, nil, err
	}
	return req, buf.Bytes(), nil
}

func probeHTTPUpstream(item *pooledHTTPUpstream, cfg HTTPUpstreamPoolConfig, hostHeader string) httpUpstreamProbeResult {
	result := httpUpstreamProbeResult{Method: cfg.ProbeMethod}
	if item == nil || item.target == nil || item.client == nil {
		result.Err = errors.New("upstream connection is nil")
		return result
	}
	probeReq, probeBytes, err := buildHTTPUpstreamProbeRequest(cfg.ProbeMethod, cfg.ProbePath, hostHeader)
	if err != nil {
		result.Err = err
		return result
	}
	if item.reader == nil {
		item.reader = bufio.NewReader(item.client)
	}
	timeout := cfg.ProbeTimeout
	if timeout <= 0 {
		timeout = defaultHTTPUpstreamPoolProbeTimeout
	}
	if err := item.target.SetDeadline(time.Now().Add(timeout)); err == nil {
		defer func() { _ = item.target.SetDeadline(time.Time{}) }()
	}
	if _, err := item.client.Write(probeBytes); err != nil {
		result.Err = err
		return result
	}
	resp, err := readHTTPResponse(item.reader, probeReq)
	if err != nil {
		result.Err = err
		return result
	}
	result.StatusCode = resp.StatusCode
	if resp.Body != nil {
		if _, drainErr := io.Copy(io.Discard, resp.Body); drainErr != nil {
			result.Err = drainErr
			_ = resp.Body.Close()
			return result
		}
		if closeErr := resp.Body.Close(); closeErr != nil {
			result.Err = closeErr
			return result
		}
	}
	if !httpResponseAllowsReuse(resp) {
		result.Err = errors.New("upstream probe response requested connection close")
		return result
	}
	result.Reusable = true
	return result
}

func readHTTPResponse(reader *bufio.Reader, req *http.Request) (*http.Response, error) {
	if reader == nil {
		return nil, errors.New("nil HTTP response reader")
	}
	for i := 0; i < 8; i++ {
		resp, err := http.ReadResponse(reader, req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 100 && resp.StatusCode <= 199 && resp.StatusCode != http.StatusSwitchingProtocols {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			continue
		}
		return resp, nil
	}
	return nil, errors.New("too many informational HTTP responses")
}

func httpResponseAllowsReuse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if resp.Close || resp.StatusCode == http.StatusSwitchingProtocols {
		return false
	}
	if resp.ProtoMajor < 1 {
		return false
	}
	if resp.ProtoMajor == 1 && resp.ProtoMinor == 0 {
		return headerValuesContainToken(resp.Header.Values("Connection"), "keep-alive")
	}
	return true
}

func isHTTPTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "timeout")
}
