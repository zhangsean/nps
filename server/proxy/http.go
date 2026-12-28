package proxy

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ehang.io/nps/bridge"
	"ehang.io/nps/lib/cache"
	"ehang.io/nps/lib/common"
	"ehang.io/nps/lib/conn"
	"ehang.io/nps/lib/file"
	"ehang.io/nps/server/connection"
	"github.com/astaxie/beego"
	"github.com/astaxie/beego/logs"
)

type httpServer struct {
	BaseServer
	httpPort                int
	httpsPort               int
	httpServer              *http.Server
	httpsServer             *http.Server
	httpsListener           net.Listener
	useCache                bool
	addOrigin               bool
	cache                   *cache.Cache
	cacheLen                int
	upstreamResponseTimeout time.Duration
}

var runtimeUpstreamResponseTimeoutNanos atomic.Int64

// DefaultHTTPClientIdleTimeout is the default maximum idle time for a
// keep-alive connection between the downstream client and nps.
const DefaultHTTPClientIdleTimeout = 120 * time.Second

var runtimeHTTPClientIdleTimeoutNanos atomic.Int64

var errHTTPClientIdleTimeout = errors.New("http client idle timeout")

func init() {
	runtimeHTTPClientIdleTimeoutNanos.Store(int64(DefaultHTTPClientIdleTimeout))
}

func SetUpstreamResponseTimeout(timeout time.Duration) {
	if timeout < 0 {
		timeout = 0
	}
	runtimeUpstreamResponseTimeoutNanos.Store(int64(timeout))
}

func UpstreamResponseTimeout() time.Duration {
	return time.Duration(runtimeUpstreamResponseTimeoutNanos.Load())
}

// SetHTTPClientIdleTimeout sets how long an idle downstream keep-alive
// connection is kept open before nps closes it. Zero disables the timeout.
func SetHTTPClientIdleTimeout(timeout time.Duration) {
	if timeout < 0 {
		timeout = 0
	}
	runtimeHTTPClientIdleTimeoutNanos.Store(int64(timeout))
}

func HTTPClientIdleTimeout() time.Duration {
	return time.Duration(runtimeHTTPClientIdleTimeoutNanos.Load())
}

func readNextHTTPRequest(c *conn.Conn, idleTimeout time.Duration) (*http.Request, error) {
	if idleTimeout > 0 {
		_ = c.SetReadDeadline(time.Now().Add(idleTimeout))
	}
	r, err := http.ReadRequest(bufio.NewReader(c))
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			return nil, errHTTPClientIdleTimeout
		}
		return nil, err
	}
	return r, nil
}

func NewHttp(bridge *bridge.Bridge, c *file.Tunnel, httpPort, httpsPort int, useCache bool, cacheLen int, addOrigin bool, upstreamResponseTimeout time.Duration) *httpServer {
	SetUpstreamResponseTimeout(upstreamResponseTimeout)
	httpServer := &httpServer{
		BaseServer: BaseServer{
			task:   c,
			bridge: bridge,
			Mutex:  sync.Mutex{},
		},
		httpPort:                httpPort,
		httpsPort:               httpsPort,
		useCache:                useCache,
		cacheLen:                cacheLen,
		addOrigin:               addOrigin,
		upstreamResponseTimeout: upstreamResponseTimeout,
	}
	if useCache {
		httpServer.cache = cache.New(cacheLen)
	}
	return httpServer
}

func (s *httpServer) Start() error {
	var err error
	if s.errorContent, err = common.ReadAllFromFile(filepath.Join(common.GetRunPath(), "web", "static", "page", "error.html")); err != nil {
		s.errorContent = []byte("nps 404")
	}
	if s.httpPort > 0 {
		s.httpServer = s.NewServer(s.httpPort, "http")
		go func() {
			l, err := connection.GetHttpListener()
			if err != nil {
				logs.Error(err)
				os.Exit(0)
			}
			err = s.httpServer.Serve(l)
			if err != nil {
				logs.Error(err)
				os.Exit(0)
			}
		}()
	}
	if s.httpsPort > 0 {
		s.httpsServer = s.NewServer(s.httpsPort, "https")
		go func() {
			s.httpsListener, err = connection.GetHttpsListener()
			if err != nil {
				logs.Error(err)
				os.Exit(0)
			}
			logs.Error(NewHttpsServer(s.httpsListener, s.bridge, s.useCache, s.cacheLen, UpstreamResponseTimeout()).Start())
		}()
	}
	return nil
}

func (s *httpServer) Close() error {
	if s.httpsListener != nil {
		s.httpsListener.Close()
	}
	if s.httpsServer != nil {
		s.httpsServer.Close()
	}
	if s.httpServer != nil {
		s.httpServer.Close()
	}
	return nil
}

func (s *httpServer) handleTunneling(w http.ResponseWriter, r *http.Request) {

	var host *file.Host
	var err error
	if isHealthCheckRequest(r) {
		writeHealthCheck(w, r)
		return
	}
	host, err = file.GetDb().GetInfoByHost(r.Host, r)
	if err != nil {
		s.finishHTTPNotFoundAccessLog(r, getRequestRemoteAddr(r, ""), err.Error())
		if isEmptyRequestHost(r) {
			s.writeHttpNotFound(w, r)
			return
		}
		logs.Debug("the url %s %s %s can't be parsed!", r.URL.Scheme, r.Host, r.RequestURI)
		s.writeHttpNotFound(w, r)
		return
	}

	// 自动 http 301 https
	if host.AutoHttps && r.URL.Scheme != "https" {
		http.Redirect(w, r, "https://"+r.Host+r.RequestURI, http.StatusMovedPermanently)
		return
	}

	if r.Header.Get("Upgrade") != "" {
		rProxy := WebSocketHttpReverseProxy(s)
		rProxy.ServeHTTP(w, r)
	} else {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
			return
		}
		c, _, err := hijacker.Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		}

		s.handleHttp(conn.NewConn(c), r)
	}

}

func (s *httpServer) handleHttp(c *conn.Conn, r *http.Request) {
	transportScheme := "http"
	if r.TLS != nil {
		transportScheme = "https"
	}
	var (
		host         *file.Host
		err          error
		isReset      bool
		remoteAddr   string
		accessLog    *httpAccessLogRecord
		hostTmp      *file.Host
		hostErr      error
		requestBytes []byte
	)
	defer func() {
		c.Close()
	}()
reset:
	if isReset {
		host.Client.AddConn()
	}

	remoteAddr = strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
	if len(remoteAddr) == 0 {
		remoteAddr = c.RemoteAddr().String()
	}

	// 判断访问地址是否在全局黑名单内
	if IsGlobalBlackIp(c.RemoteAddr().String()) {
		accessLog = newHTTPAccessLogRecord(r, remoteAddr, nil, "", false)
		accessLog.SetStatusCode(http.StatusNotFound)
		accessLog.SetRequestBytes(estimateHTTPAccessLogRequestBytes(r))
		accessLog.SetResponseBytes(s.connectionFailResponseBytes())
		accessLog.FinishWithPhase(httpAccessLogPhaseAccessControl, "global black ip")
		c.Close()
		return
	}

	if host, err = file.GetDb().GetInfoByHost(r.Host, r); err != nil {
		accessLog = newHTTPAccessLogRecord(r, remoteAddr, nil, "", false)
		accessLog.SetStatusCode(http.StatusNotFound)
		accessLog.SetRequestBytes(estimateHTTPAccessLogRequestBytes(r))
		accessLog.SetResponseBytes(s.connectionFailResponseBytes())
		accessLog.FinishWithPhase(httpAccessLogPhaseHostMatch, err.Error())
		if isEmptyRequestHost(r) {
			c.Close()
			return
		}
		logs.Notice("the url %s %s %s can't be parsed!, host %s, url %s, remote address %s", r.URL.Scheme, r.Host, r.RequestURI, r.Host, r.URL.Path, remoteAddr)
		s.writeConnFail(c.Conn)
		c.Close()
		return
	}
	accessLog = newHTTPAccessLogRecord(r, remoteAddr, host, "", false)
	accessLog.SetRequestBytes(estimateHTTPAccessLogRequestBytes(r))

	if err := s.CheckFlowAndConnNum(host.Client); err != nil {
		accessLog.SetStatusCode(http.StatusNotFound)
		accessLog.SetResponseBytes(s.connectionFailResponseBytes())
		accessLog.FinishWithPhase(httpAccessLogPhaseAccessControl, err.Error())
		logs.Warn("client id %d, host id %d, error %s, when https connection", host.Client.Id, host.Id, err.Error())
		s.writeConnFail(c.Conn)
		c.Close()
		return
	}
	if !isReset {
		defer host.Client.AddConn()
	}
	if err = s.auth(r, c, host.Client.Cnf.U, host.Client.Cnf.P); err != nil {
		accessLog.SetStatusCode(http.StatusUnauthorized)
		accessLog.SetResponseBytes(int64(len(common.UnauthorizedBytes)))
		accessLog.FinishWithPhase(httpAccessLogPhaseAuth, err.Error())
		logs.Warn("auth error", err, r.RemoteAddr)
		return
	}

	// 判断访问地址是否在黑名单内
	if common.IsBlackIp(c.RemoteAddr().String(), host.Client.VerifyKey, host.Client.BlackIpList) {
		accessLog.SetStatusCode(http.StatusNotFound)
		accessLog.SetResponseBytes(s.connectionFailResponseBytes())
		accessLog.FinishWithPhase(httpAccessLogPhaseAccessControl, "black ip")
		c.Close()
		return
	}

	for {
		currentAccessLog := accessLog
		if currentAccessLog == nil {
			currentAccessLog = newHTTPAccessLogRecord(r, remoteAddr, host, "", false)
			currentAccessLog.SetRequestBytes(estimateHTTPAccessLogRequestBytes(r))
		}
		accessLog = nil
		downstreamWantsClose := r.Close
		//if the cache start and the request is in the cache list, return the cache
		if s.useCache {
			if v, ok := s.cache.Get(filepath.Join(host.Host, r.URL.Path)); ok {
				n, err := c.Write(v.([]byte))
				if err != nil {
					currentAccessLog.SetResponseBytes(int64(n))
					currentAccessLog.FinishWithPhase(httpAccessLogPhaseResponseWrite, "downstream response write failed while returning cache: "+err.Error())
					break
				}
				currentAccessLog.SetStatusCode(http.StatusOK)
				currentAccessLog.SetResponseBytes(int64(n))
				currentAccessLog.Finish("")
				logs.Trace("%s request, method %s, host %s, url %s, remote address %s, return cache", r.URL.Scheme, r.Method, r.Host, r.URL.Path, c.RemoteAddr().String())
				host.Client.Flow.Add(int64(n), int64(n))
				//if return cache and does not create a new conn with client and Connection is not set or close, close the connection.
				if strings.ToLower(r.Header.Get("Connection")) == "close" || strings.ToLower(r.Header.Get("Connection")) == "" {
					break
				}
				goto readReq
			}
		}

		//change the host and header and set proxy setting
		common.ChangeHostAndHeader(r, host.HostChange, host.HeaderChange, c.Conn.RemoteAddr().String())
		requestBytes, err = buildProxyHTTPRequestBytes(r)
		if err != nil {
			statusCode := http.StatusBadGateway
			currentAccessLog.SetPhase(httpAccessLogPhaseRequestBuild)
			currentAccessLog.SetStatusCode(statusCode)
			currentAccessLog.SetResponseBytes(s.httpErrorResponseBytes(statusCode))
			currentAccessLog.Finish("build upstream request failed: " + err.Error())
			s.writeHTTPError(c.Conn, statusCode)
			logs.Error("Build proxy request error:", err)
			break
		}
		currentAccessLog.SetRequestBytes(int64(len(requestBytes)))
		if !s.proxyHTTPRequestWithRetry(c, host, r, requestBytes, currentAccessLog) {
			break
		}
		host.Client.Flow.Add(int64(len(requestBytes)), int64(len(requestBytes)))
		if downstreamWantsClose {
			break
		}

	readReq:
		//read req from connection
		r, err = readNextHTTPRequest(c, HTTPClientIdleTimeout())
		if err != nil {
			if errors.Is(err, errHTTPClientIdleTimeout) {
				logs.Debug("http client idle timeout, closing connection, remote address %s", remoteAddr)
			}
			break
		}
		r.URL.Scheme = resolveRequestScheme(r, transportScheme)
		//What happened ，Why one character less???
		r.Method = resetReqMethod(r.Method)
		hostTmp, hostErr = file.GetDb().GetInfoByHost(r.Host, r)
		if hostErr != nil {
			s.finishHTTPNotFoundAccessLogWithBytes(r, remoteAddr, estimateHTTPAccessLogRequestBytes(r), 0, hostErr.Error())
			if isEmptyRequestHost(r) {
				break
			}
			logs.Notice("The url %s://%s%s can't be parsed!", r.URL.Scheme, r.Host, r.RequestURI)
			break
		}
		host = hostTmp
		isReset = true
		goto reset
	}
}

type httpProxyAttemptResult struct {
	ok         bool
	retryable  bool
	phase      string
	targetAddr string
	err        error
	reused     bool
}

func (s *httpServer) proxyHTTPRequestWithRetry(c *conn.Conn, host *file.Host, r *http.Request, requestBytes []byte, accessLog *httpAccessLogRecord) bool {
	attempts := s.upstreamDisconnectRetryAttempts()
	if attempts < 1 {
		attempts = 1
	}
	retryInterval := s.upstreamDisconnectRetryInterval()
	forceFresh := false
	for attempt := 1; attempt <= attempts; attempt++ {
		result := s.proxyHTTPRequestOnce(c, host, r, requestBytes, accessLog, forceFresh)
		if result.ok {
			return true
		}
		if result.reused {
			// A failed pooled connection must not be followed by another idle
			// candidate: retry with a freshly dialed connection instead.
			forceFresh = true
		}
		if !result.retryable || attempt == attempts {
			if result.reused {
				accessLog.SetUpstreamPoolEvent("reuse_failed")
			}
			finishedAttempts := attempt
			if result.phase == httpAccessLogPhaseTargetConnect {
				finishedAttempts = attempts
			}
			s.finishHTTPUpstreamError(c, accessLog, result.phase, result.targetAddr, result.err, finishedAttempts)
			return false
		}
		if result.reused {
			accessLog.SetUpstreamPoolEvent("reuse_failed_retry")
			errText := ""
			if result.err != nil {
				errText = result.err.Error()
			}
			logs.Info("http upstream reused connection failed, host=%q client_id=%d target=%q phase=%q attempt=%d/%d error=%q, retrying with new connection", accessLog.entry.Host, accessLog.entry.ClientID, result.targetAddr, result.phase, attempt, attempts, errText)
		}
		delay := randomHTTPUpstreamRetryDelay(retryInterval)
		accessLog.WriteUpstreamRetry(conn.RetryInfo{
			Source:   "local_proxy",
			ConnType: common.CONN_TCP,
			Target:   result.targetAddr,
			Attempt:  attempt,
			Attempts: attempts,
			Delay:    delay,
			Error:    upstreamDisconnectedErrorText(result.phase, result.err),
		}, result.phase)
		if delay > 0 {
			time.Sleep(delay)
		}
	}
	return false
}

func (s *httpServer) proxyHTTPRequestOnce(c *conn.Conn, host *file.Host, r *http.Request, requestBytes []byte, accessLog *httpAccessLogRecord, skipPool bool) httpProxyAttemptResult {
	targetHosts, err := host.Target.GetRoundRobinTargets()
	if err != nil {
		return httpProxyAttemptResult{phase: httpAccessLogPhaseTargetConnect, err: err}
	}
	targetAddr := targetHosts[0]
	accessLog.SetTarget(targetAddr)
	logs.Trace("Request: %s %s://%s%s, remote addr %s, remote target %s", r.Method, r.URL.Scheme, r.Host, r.URL.Path, c.RemoteAddr().String(), targetAddr)

	if common.TargetStripsLocationPrefix(targetAddr) && host.Location != "" && host.Location != "/" {
		rewritten, buildErr := buildProxyHTTPRequestBytesWithLocationStrip(r, host.Location)
		if buildErr != nil {
			return httpProxyAttemptResult{phase: httpAccessLogPhaseRequestBuild, targetAddr: targetAddr, err: buildErr}
		}
		requestBytes = rewritten
		accessLog.SetRequestBytes(int64(len(requestBytes)))
	}

	poolCfg := GetHTTPUpstreamPoolConfig()
	poolKey := makeHTTPUpstreamPoolKey(host, r, targetAddr)
	var upstream *pooledHTTPUpstream
	reused := false
	defer func() {
		if upstream != nil {
			upstream.close()
		}
	}()

	if poolCfg.Enabled && !skipPool {
		ensureHTTPUpstreamPoolJanitor()
		if candidate := defaultHTTPUpstreamPool.take(poolKey, poolCfg); candidate != nil {
			if poolCfg.ProbeMethod == HTTPUpstreamProbeMethodNone {
				upstream = candidate
				reused = true
				accessLog.SetUpstreamConn(true)
			} else {
				probeHost := strings.TrimSpace(r.Host)
				if probeHost == "" && host != nil {
					probeHost = host.Host
				}
				probeStart := time.Now()
				probeResult := probeHTTPUpstream(candidate, poolCfg, probeHost)
				probeDuration := time.Since(probeStart)
				accessLog.SetUpstreamProbe(probeResult.Method, probeResult.StatusCode, probeDuration, probeResult.Err)
				if probeResult.Reusable {
					upstream = candidate
					reused = true
					accessLog.SetUpstreamConn(true)
					logs.Trace("http upstream pool probe succeeded, host=%q target=%q method=%s status=%d probe_ms=%d", accessLog.entry.Host, targetAddr, probeResult.Method, probeResult.StatusCode, probeDuration.Milliseconds())
				} else {
					probeErr := probeResult.Err
					if probeErr == nil {
						probeErr = errors.New("upstream probe failed")
					}
					accessLog.SetUpstreamPoolEvent("probe_failed_reconnect")
					logs.Info("http upstream pool probe failed, host=%q client_id=%d target=%q method=%s status=%d probe_ms=%d error=%q, reconnecting", accessLog.entry.Host, accessLog.entry.ClientID, targetAddr, probeResult.Method, probeResult.StatusCode, probeDuration.Milliseconds(), probeErr.Error())
					candidate.close()
				}
			}
		}
	}

	if upstream == nil {
		lk := conn.NewLink("http", targetAddr, host.Client.Cnf.Crypt, host.Client.Cnf.Compress, r.RemoteAddr, host.Target.LocalProxy)
		lk.TargetTLS = true
		lk.TargetServerName = common.HostWithoutPort(r.Host)
		lk.SetTargetHosts(targetHosts)
		lk.SetTargetConnectRetryHook(accessLog.TargetConnectRetryHook("local_proxy"))
		targetConnectStart := time.Now()
		target, err := s.bridge.SendLinkInfo(host.Client.Id, lk, nil)
		accessLog.AddPhaseDuration(httpAccessLogPhaseTargetConnect, time.Since(targetConnectStart))
		if err != nil {
			return httpProxyAttemptResult{phase: httpAccessLogPhaseTargetConnect, targetAddr: targetAddr, err: err}
		}
		connClient := conn.GetConn(target, lk.Crypt, lk.Compress, host.Client.Rate, true)
		upstream = &pooledHTTPUpstream{
			key:        poolKey,
			target:     target,
			client:     connClient,
			reader:     bufio.NewReader(connClient),
			targetAddr: targetAddr,
			createdAt:  time.Now(),
			lastUsed:   time.Now(),
		}
		accessLog.SetUpstreamConn(false)
	}

	requestWriteStart := time.Now()
	lenConn := conn.NewLenConn(upstream.client)
	written, writeErr := lenConn.Write(requestBytes)
	if writeErr != nil {
		accessLog.SetPhase(httpAccessLogPhaseRequestWrite)
		accessLog.AddPhaseDuration(httpAccessLogPhaseRequestWrite, time.Since(requestWriteStart))
		logs.Error("Request write error:", writeErr)
		retryable := isRetryableUpstreamDisconnect(writeErr)
		if reused {
			defaultHTTPUpstreamPool.dropIdle(poolKey)
			if written == 0 || isResponseHeaderDisconnectRetryAllowed(host, r.Method) {
				retryable = true
			}
		}
		return httpProxyAttemptResult{retryable: retryable, phase: httpAccessLogPhaseRequestWrite, targetAddr: targetAddr, err: writeErr, reused: reused}
	}
	accessLog.AddPhaseDuration(httpAccessLogPhaseRequestWrite, time.Since(requestWriteStart))

	responseHeaderStart := time.Now()
	upstreamResponseTimeout := UpstreamResponseTimeout()
	if upstreamResponseTimeout > 0 {
		_ = upstream.target.SetReadDeadline(time.Now().Add(upstreamResponseTimeout))
	}
	resp, err := readHTTPResponse(upstream.reader, r)
	if upstreamResponseTimeout > 0 {
		_ = upstream.target.SetReadDeadline(time.Time{})
	}
	accessLog.AddPhaseDuration(httpAccessLogPhaseResponseHeader, time.Since(responseHeaderStart))
	if err != nil || resp == nil {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		accessLog.SetPhase(httpAccessLogPhaseResponseHeader)
		if reused {
			defaultHTTPUpstreamPool.dropIdle(poolKey)
		}
		retryable := isRetryableUpstreamDisconnect(err) && isResponseHeaderDisconnectRetryAllowed(host, r.Method)
		if reused && isHTTPTimeoutError(err) && isResponseHeaderDisconnectRetryAllowed(host, r.Method) {
			retryable = true
		}
		return httpProxyAttemptResult{retryable: retryable, phase: httpAccessLogPhaseResponseHeader, targetAddr: targetAddr, err: err, reused: reused}
	}
	accessLog.SetStatusCode(resp.StatusCode)
	responseWriteStart := time.Now()
	streamResponse := !shouldBufferHTTPResponse(resp) || r.Method == http.MethodHead
	if streamResponse {
		defer func() {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
		}()
	} else {
		respBuf, bodyErr := bufferHTTPResponseBody(resp)
		if bodyErr != nil {
			accessLog.SetPhase(httpAccessLogPhaseResponseBody)
			accessLog.AddPhaseDuration(httpAccessLogPhaseResponseWrite, time.Since(responseWriteStart))
			accessLog.Finish("upstream response body read failed after upstream status " + strconv.Itoa(resp.StatusCode) + ": " + bodyErr.Error())
			logs.Error(bodyErr)
			if reused {
				defaultHTTPUpstreamPool.dropIdle(poolKey)
			}
			retryable := isRetryableUpstreamDisconnect(bodyErr) && isResponseHeaderDisconnectRetryAllowed(host, r.Method)
			return httpProxyAttemptResult{retryable: retryable, phase: httpAccessLogPhaseResponseBody, targetAddr: targetAddr, err: bodyErr, reused: reused}
		}
		defer func() {
			_ = respBuf.Close()
		}()
		if respBuf.size == 0 {
			resp.Body = http.NoBody
		} else {
			reader, readerErr := respBuf.Reader()
			if readerErr != nil {
				accessLog.SetPhase(httpAccessLogPhaseResponseBody)
				accessLog.AddPhaseDuration(httpAccessLogPhaseResponseWrite, time.Since(responseWriteStart))
				accessLog.Finish("upstream response body reader failed after upstream status " + strconv.Itoa(resp.StatusCode) + ": " + readerErr.Error())
				logs.Error(readerErr)
				if reused {
					defaultHTTPUpstreamPool.dropIdle(poolKey)
				}
				retryable := isRetryableUpstreamDisconnect(readerErr) && isResponseHeaderDisconnectRetryAllowed(host, r.Method)
				return httpProxyAttemptResult{retryable: retryable, phase: httpAccessLogPhaseResponseBody, targetAddr: targetAddr, err: readerErr, reused: reused}
			}
			resp.Body = reader
		}
		if resp.ContentLength >= 0 {
			resp.ContentLength = respBuf.size
		}
	}
	responseConn := conn.NewLenConn(c)
	if err = resp.Write(responseConn); err != nil {
		accessLog.SetPhase(httpAccessLogPhaseResponseWrite)
		accessLog.AddPhaseDuration(httpAccessLogPhaseResponseWrite, time.Since(responseWriteStart))
		accessLog.SetResponseBytes(int64(responseConn.Len))
		accessLog.Finish("downstream response write failed after upstream status " + strconv.Itoa(resp.StatusCode) + ": " + err.Error())
		logs.Error(err)
		return httpProxyAttemptResult{retryable: false, phase: httpAccessLogPhaseResponseWrite, targetAddr: targetAddr, err: err, reused: reused}
	}
	accessLog.SetPhase(httpAccessLogPhaseComplete)
	accessLog.AddPhaseDuration(httpAccessLogPhaseResponseWrite, time.Since(responseWriteStart))
	accessLog.SetResponseBytes(int64(responseConn.Len))
	bodyCloseErr := error(nil)
	if streamResponse && resp.Body != nil {
		bodyCloseErr = resp.Body.Close()
	}
	// HEAD responses must not be reused: some upstream servers (including older
	// nps versions) mishandle a follow-up request on a connection that served HEAD.
	if poolCfg.Enabled && bodyCloseErr == nil && r.Method != http.MethodHead && httpResponseAllowsReuse(resp) {
		upstream.lastUsed = time.Now()
		defaultHTTPUpstreamPool.put(upstream, poolCfg)
		upstream = nil
	} else if poolCfg.Enabled {
		accessLog.SetUpstreamPoolEvent("upstream_close")
	}
	accessLog.Finish("")
	return httpProxyAttemptResult{ok: true, phase: httpAccessLogPhaseComplete, targetAddr: targetAddr, reused: reused}
}

func (s *httpServer) finishHTTPUpstreamError(c *conn.Conn, accessLog *httpAccessLogRecord, phase string, targetAddr string, err error, attempts int) {
	statusCode := upstreamHTTPErrorStatusCode(err)
	if phase == httpAccessLogPhaseTargetConnect {
		statusCode = http.StatusBadGateway
	}
	accessLog.SetPhase(phase)
	accessLog.SetStatusCode(statusCode)
	fastFailText := upstreamFastFailText(err)
	detailLines := httpUpstreamErrorDetailLines(err, fastFailText)
	accessLog.SetErrorDetails(err)
	accessLog.SetResponseBytes(s.httpUpstreamErrorResponseBytes(statusCode, targetAddr, detailLines...))
	if phase == httpAccessLogPhaseTargetConnect {
		accessLog.Finish(upstreamUnavailableAccessLogErrorText(err, attempts))
	} else if isRetryableUpstreamDisconnect(err) {
		accessLog.Finish(upstreamDisconnectedFinalErrorText(phase, err, attempts))
	} else if err != nil {
		accessLog.Finish(err.Error())
	} else {
		accessLog.Finish(upstreamUnavailableErrorText(err, attempts))
	}
	logs.Notice("%s", formatHTTPUpstreamErrorLog(accessLog, statusCode, phase, targetAddr, err))
	s.writeHTTPUpstreamError(c.Conn, statusCode, targetAddr, detailLines...)
}

func httpUpstreamErrorDetailLines(err error, fastFailText string) []string {
	details := make([]string, 0, 2)
	if bridge.IsClientDisconnectedError(err) {
		details = append(details, "Client is disconnected")
	}
	if fastFailText != "" {
		details = append(details, fastFailText)
	}
	return details
}

func formatHTTPUpstreamErrorLog(accessLog *httpAccessLogRecord, statusCode int, phase string, targetAddr string, err error) string {
	host := ""
	remoteAddr := ""
	clientID := 0
	errorText := ""
	if err != nil {
		errorText = err.Error()
	}
	if accessLog != nil {
		host = accessLog.entry.Host
		remoteAddr = accessLog.entry.RemoteAddr
		clientID = accessLog.entry.ClientID
		if accessLog.entry.Target != "" {
			targetAddr = accessLog.entry.Target
		}
		if accessLog.entry.Error != "" {
			errorText = accessLog.entry.Error
		}
	}
	return fmt.Sprintf("http upstream error status_code=%d host=%q client_id=%d target=%q phase=%q remote_addr=%q error=%q", statusCode, host, clientID, targetAddr, phase, remoteAddr, errorText)
}

func upstreamFastFailText(err error) string {
	retryAfter, ok := bridge.LocalProxyTargetFastFailRetryAfter(err)
	if !ok {
		return ""
	}
	if retryAfter < 0 {
		retryAfter = 0
	}
	return fmt.Sprintf("Fast fail: retry in %.1f seconds", retryAfter.Seconds())
}

type upstreamRetryConfigProvider interface {
	TargetConnectRetryCount() int
	TargetConnectRetryInterval() time.Duration
}

func (s *httpServer) upstreamDisconnectRetryAttempts() int {
	provider, ok := s.bridge.(upstreamRetryConfigProvider)
	if !ok {
		return 1
	}
	retryCount := provider.TargetConnectRetryCount()
	if retryCount < 0 {
		return 1
	}
	return retryCount + 1
}

func (s *httpServer) upstreamDisconnectRetryInterval() time.Duration {
	provider, ok := s.bridge.(upstreamRetryConfigProvider)
	if !ok {
		return 0
	}
	interval := provider.TargetConnectRetryInterval()
	if interval < 0 {
		return 0
	}
	return interval
}

func buildProxyHTTPRequestBytes(r *http.Request) ([]byte, error) {
	return writeProxyHTTPRequestBytes(cloneProxyHTTPRequest(r))
}

// buildProxyHTTPRequestBytesWithLocationStrip forwards the request after
// removing the matched Location prefix, mirroring nginx proxy_pass with a
// trailing slash in the upstream URL.
func buildProxyHTTPRequestBytesWithLocationStrip(r *http.Request, location string) ([]byte, error) {
	upstreamRequest := cloneProxyHTTPRequest(r)
	if upstreamRequest.URL != nil {
		if rewritten, ok := common.StripLocationPrefix(upstreamRequest.URL.Path, location); ok {
			upstreamRequest.URL.Path = rewritten
			upstreamRequest.URL.RawPath = ""
		}
	}
	return writeProxyHTTPRequestBytes(upstreamRequest)
}

func writeProxyHTTPRequestBytes(upstreamRequest *http.Request) ([]byte, error) {
	var buf bytes.Buffer
	if err := upstreamRequest.Write(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var hopByHopRequestHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func cloneProxyHTTPRequest(r *http.Request) *http.Request {
	upstreamRequest := new(http.Request)
	*upstreamRequest = *r
	if r.URL != nil {
		urlCopy := *r.URL
		upstreamRequest.URL = &urlCopy
	}
	upstreamRequest.Header = r.Header.Clone()
	forwardTrailers := headerValuesContainToken(upstreamRequest.Header.Values("Te"), "trailers")
	removeHopByHopRequestHeaders(upstreamRequest.Header)
	if forwardTrailers {
		upstreamRequest.Header.Set("Te", "trailers")
	}
	upstreamRequest.Close = false
	return upstreamRequest
}

func removeHopByHopRequestHeaders(header http.Header) {
	for _, value := range header.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				header.Del(name)
			}
		}
	}
	for _, name := range hopByHopRequestHeaders {
		header.Del(name)
	}
}

func headerValuesContainToken(values []string, token string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func isRetryableUpstreamDisconnect(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return lower == "eof" ||
		strings.Contains(lower, "unexpected eof") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "connection aborted") ||
		strings.Contains(lower, "connection was aborted") ||
		strings.Contains(lower, "forcibly closed") ||
		strings.Contains(lower, "write on closed conn") ||
		strings.Contains(lower, "use of closed network connection")
}

func isHTTPMethodRetryableAfterResponseHeaderDisconnect(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

func isResponseHeaderDisconnectRetryAllowed(host *file.Host, method string) bool {
	if isHTTPMethodRetryableAfterResponseHeaderDisconnect(method) {
		return true
	}
	return host != nil && host.ResponseHeaderRetryNonIdempotent
}

func randomHTTPUpstreamRetryDelay(maxInterval time.Duration) time.Duration {
	maxMs := maxInterval.Milliseconds()
	if maxMs <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(maxMs)+1) * time.Millisecond
}

func upstreamDisconnectedErrorText(phase string, err error) string {
	if err == nil {
		return "upstream disconnected during " + phase
	}
	return "upstream disconnected during " + phase + ": " + err.Error()
}

func upstreamDisconnectedAfterRetriesErrorText(phase string, err error, attempts int) string {
	return upstreamDisconnectedErrorText(phase, err) + " after " + strconv.Itoa(attempts) + " attempts"
}

func upstreamDisconnectedFinalErrorText(phase string, err error, attempts int) string {
	if attempts <= 1 {
		return upstreamDisconnectedErrorText(phase, err)
	}
	return upstreamDisconnectedAfterRetriesErrorText(phase, err, attempts)
}

func upstreamUnavailableErrorText(err error, attempts int) string {
	if err == nil {
		return "upstream unavailable after " + strconv.Itoa(attempts) + " attempts"
	}
	return "upstream unavailable after " + strconv.Itoa(attempts) + " attempts: " + err.Error()
}

func upstreamUnavailableAccessLogErrorText(err error, attempts int) string {
	if errText, ok := targetFastFailAccessLogErrorText(err); ok {
		return "upstream unavailable after " + strconv.Itoa(attempts) + " attempts: " + errText
	}
	return upstreamUnavailableErrorText(err, attempts)
}

func resetReqMethod(method string) string {
	if method == "ET" {
		return "GET"
	}
	if method == "OST" {
		return "POST"
	}
	return method
}

func isEmptyRequestHost(r *http.Request) bool {
	return r == nil || isEmptyHostName(r.Host)
}

func isEmptyHostName(host string) bool {
	return strings.TrimSpace(host) == ""
}

func getRequestRemoteAddr(r *http.Request, fallback string) string {
	if r != nil {
		if remoteAddr := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); remoteAddr != "" {
			return remoteAddr
		}
		if remoteAddr := strings.TrimSpace(r.RemoteAddr); remoteAddr != "" {
			return remoteAddr
		}
	}
	return fallback
}

func isHealthCheckRequest(r *http.Request) bool {
	return r != nil && r.URL != nil && r.URL.Path == "/health"
}

func writeHealthCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte("ok"))
	}
}

func (s *httpServer) writeHttpNotFound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		_, _ = w.Write(s.errorContent)
	}
}

func (s *httpServer) finishHTTPNotFoundAccessLog(r *http.Request, remoteAddr string, errText string) {
	responseBytes := int64(0)
	if r == nil || r.Method != http.MethodHead {
		responseBytes = int64(len(s.errorContent))
	}
	s.finishHTTPNotFoundAccessLogWithBytes(r, remoteAddr, estimateHTTPAccessLogRequestBytes(r), responseBytes, errText)
}

func (s *httpServer) finishHTTPNotFoundAccessLogWithBytes(r *http.Request, remoteAddr string, requestBytes int64, responseBytes int64, errText string) {
	if errText == "" {
		errText = "host not matched"
	}
	accessLog := newHTTPAccessLogRecord(r, remoteAddr, nil, "", false)
	accessLog.SetPhase(httpAccessLogPhaseHostMatch)
	accessLog.SetStatusCode(http.StatusNotFound)
	accessLog.SetRequestBytes(requestBytes)
	accessLog.SetResponseBytes(responseBytes)
	accessLog.Finish(errText)
}

func (s *httpServer) connectionFailResponseBytes() int64 {
	return s.httpErrorResponseBytes(http.StatusNotFound)
}

func upstreamHTTPErrorStatusCode(err error) int {
	if err == nil {
		return http.StatusBadGateway
	}
	if strings.Contains(strings.ToLower(err.Error()), "timeout") {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

func trustForwardedProto() bool {
	enabled, err := beego.AppConfig.Bool("http_trust_forwarded_proto")
	return err == nil && enabled
}

// resolveRequestScheme returns the effective external scheme for a request.
// TLS connections are always https; for a plain HTTP listener behind an SLB
// or nginx that terminates TLS, enable http_trust_forwarded_proto so the
// X-Forwarded-Proto header is honored for host scheme matching, access logs
// and AutoHttps redirect decisions.
func resolveRequestScheme(r *http.Request, transportScheme string) string {
	if transportScheme == "https" {
		return "https"
	}
	if r == nil || !trustForwardedProto() {
		return transportScheme
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if i := strings.IndexByte(proto, ','); i >= 0 {
		proto = proto[:i]
	}
	if strings.EqualFold(strings.TrimSpace(proto), "https") {
		return "https"
	}
	return transportScheme
}

func (s *httpServer) NewServer(port int, scheme string) *http.Server {
	idleTimeout := HTTPClientIdleTimeout()
	return &http.Server{
		Addr: ":" + strconv.Itoa(port),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.URL.Scheme = resolveRequestScheme(r, scheme)
			s.handleTunneling(w, r)
		}),
		ReadHeaderTimeout: idleTimeout,
		IdleTimeout:       idleTimeout,
		// Disable HTTP/2.
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
	}
}

func (s *httpServer) NewServerWithTls(port int, scheme string, l net.Listener, certFile string, keyFile string) error {

	if certFile == "" || keyFile == "" {
		logs.Error("证书文件为空")
		return nil
	}
	var certFileByte = []byte(certFile)
	var keyFileByte = []byte(keyFile)

	config := &tls.Config{}
	config.Certificates = make([]tls.Certificate, 1)

	var err error
	config.Certificates[0], err = tls.X509KeyPair(certFileByte, keyFileByte)
	if err != nil {
		return err
	}

	idleTimeout := HTTPClientIdleTimeout()
	s2 := &http.Server{
		Addr: ":" + strconv.Itoa(port),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.URL.Scheme = resolveRequestScheme(r, scheme)
			s.handleTunneling(w, r)
		}),
		ReadHeaderTimeout: idleTimeout,
		IdleTimeout:       idleTimeout,
		// Disable HTTP/2.
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
		TLSConfig:    config,
	}

	return s2.ServeTLS(l, "", "")
}

// NewServerWithTLSConfig starts an HTTPS listener with a caller supplied TLS
// configuration (for example a certificate provider that reloads on renewal).
func (s *httpServer) NewServerWithTLSConfig(scheme string, l net.Listener, config *tls.Config) error {
	idleTimeout := HTTPClientIdleTimeout()
	s2 := &http.Server{
		Addr: ":0",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.URL.Scheme = resolveRequestScheme(r, scheme)
			s.handleTunneling(w, r)
		}),
		ReadHeaderTimeout: idleTimeout,
		IdleTimeout:       idleTimeout,
		// Disable HTTP/2.
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
		TLSConfig:    config,
	}
	return s2.ServeTLS(l, "", "")
}
