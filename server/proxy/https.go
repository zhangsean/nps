package proxy

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"ehang.io/nps/lib/cache"
	"ehang.io/nps/lib/common"
	"ehang.io/nps/lib/conn"
	"ehang.io/nps/lib/crypt"
	"ehang.io/nps/lib/file"
	"github.com/astaxie/beego/logs"
	"github.com/pkg/errors"
)

type HttpsServer struct {
	httpServer
	listener         net.Listener
	httpsListenerMap sync.Map
	hostIdCertMap    sync.Map

	defaultCertOnce     sync.Once
	defaultCertListener *HttpsListener
}

func NewHttpsServer(l net.Listener, bridge NetBridge, useCache bool, cacheLen int, upstreamResponseTimeout time.Duration) *HttpsServer {
	https := &HttpsServer{listener: l}
	https.bridge = bridge
	https.useCache = useCache
	https.cacheLen = cacheLen
	https.upstreamResponseTimeout = upstreamResponseTimeout
	if useCache {
		https.cache = cache.New(cacheLen)
	}
	return https
}

// start https server
func (https *HttpsServer) Start() error {

	conn.Accept(https.listener, func(c net.Conn) {
		serverName, rb := GetServerNameFromClientHello(c)
		r := buildHttpsRequest(serverName)
		if host, err := file.GetDb().GetInfoByHost(serverName, r); err != nil {
			https.finishHTTPNotFoundAccessLogWithBytes(r, c.RemoteAddr().String(), int64(len(rb)), 0, err.Error())
			c.Close()
			if isEmptyHostName(serverName) {
				return
			}
			logs.Debug("the url %s can't be parsed!,remote addr %s", serverName, c.RemoteAddr().String())
			return
		} else {
			if host.CertFilePath != "" && host.KeyFilePath != "" {
				logs.Debug("使用上传证书")
				https.cert(host, c, rb, host.CertFilePath, host.KeyFilePath)
			} else if shouldTerminateDefaultHTTPS() {
				if _, ok := defaultCertificates.certificate(); ok {
					https.certWithDefault(c, rb)
				} else {
					// 未配置或默认证书不可用时回退到 TLS 透传，避免现有站点中断
					https.handleHttps2(c, serverName, rb, r)
				}
			} else {
				https.handleHttps2(c, serverName, rb, r)
			}
		}
	})
	return nil
}

func (https *HttpsServer) cert(host *file.Host, c net.Conn, rb []byte, certFileUrl string, keyFileUrl string) {
	var l *HttpsListener
	i := 0
	https.hostIdCertMap.Range(func(key, value interface{}) bool {
		i++
		// 如果host Id 不存在，则删除map
		if id, ok := key.(int); ok {
			var err error
			_, err = file.GetDb().GetHostById(id)
			if err != nil {
				// 说明这个host已经不存了，需要释放Listener
				logs.Error(err)
				if oldL, ok := https.httpsListenerMap.Load(value); ok {
					err := oldL.(*HttpsListener).Close()
					if err != nil {
						logs.Error(err)
					}
					https.httpsListenerMap.Delete(value)
					https.hostIdCertMap.Delete(key)
					logs.Info("Listener 已释放")
				}
			}
		}
		return true
	})

	logs.Info("当前 Listener 连接数量", i)

	if cert, ok := https.hostIdCertMap.Load(host.Id); ok {
		if cert == certFileUrl {
			// 证书已经存在，直接加载
			if v, ok := https.httpsListenerMap.Load(certFileUrl); ok {
				l = v.(*HttpsListener)
			}
		} else {
			// 证书修改过，重新加载证书
			l = NewHttpsListener(https.listener)
			https.NewHttps(l, certFileUrl, keyFileUrl)
			if oldL, ok := https.httpsListenerMap.Load(cert); ok {
				err := oldL.(*HttpsListener).Close()
				if err != nil {
					logs.Error(err)
				}
				https.httpsListenerMap.Delete(cert)
			}
			https.httpsListenerMap.Store(certFileUrl, l)
			https.hostIdCertMap.Store(host.Id, certFileUrl)
		}
	} else {
		// 第一次加载证书
		l = NewHttpsListener(https.listener)
		https.NewHttps(l, certFileUrl, keyFileUrl)
		https.httpsListenerMap.Store(certFileUrl, l)
		https.hostIdCertMap.Store(host.Id, certFileUrl)
	}

	acceptConn := conn.NewConn(c)
	acceptConn.Rb = rb
	l.acceptConn <- acceptConn
}

// handle the https which is just proxy to other client
func (https *HttpsServer) handleHttps2(c net.Conn, hostName string, rb []byte, r *http.Request) {
	var targetAddr string
	var host *file.Host
	var err error
	if host, err = file.GetDb().GetInfoByHost(hostName, r); err != nil {
		https.finishHTTPNotFoundAccessLogWithBytes(r, c.RemoteAddr().String(), int64(len(rb)), 0, err.Error())
		c.Close()
		if isEmptyHostName(hostName) {
			return
		}
		logs.Debug("the url %s can't be parsed!", hostName)
		return
	}
	if err := https.CheckFlowAndConnNum(host.Client); err != nil {
		logs.Debug("client id %d, host id %d, error %s, when https connection", host.Client.Id, host.Id, err.Error())
		c.Close()
		return
	}
	defer host.Client.AddConn()
	if err = https.auth(r, conn.NewConn(c), host.Client.Cnf.U, host.Client.Cnf.P); err != nil {
		logs.Warn("auth error", err, r.RemoteAddr)
		return
	}
	errText := ""
	targetHosts, err := host.Target.GetRoundRobinTargets()
	if err != nil {
		errText = err.Error()
		logs.Warn(err.Error())
	} else {
		targetAddr = targetHosts[0]
	}
	logs.Trace("new https connection,clientId %d,host %s,remote address %s", host.Client.Id, r.Host, c.RemoteAddr().String())
	accessLog := newHTTPAccessLogRecord(r, c.RemoteAddr().String(), host, targetAddr, true)
	counterConn := newHTTPAccessLogReadCounterConn(c, int64(len(rb)))
	if err = https.DealClient(conn.NewConn(counterConn), host.Client, targetAddr, rb, common.CONN_TCP, nil, host.Client.Flow, host.Target.LocalProxy, nil, targetHosts, accessLog.TargetConnectRetryHook("local_proxy")); err != nil {
		errText = err.Error()
		accessLog.SetStatusCode(http.StatusBadGateway)
		accessLog.SetResponseBytes(https.httpErrorResponseBytes(http.StatusBadGateway))
	}
	accessLog.SetRequestBytes(counterConn.Bytes())
	accessLog.Finish(errText)
}

// close
func (https *HttpsServer) Close() error {
	return https.listener.Close()
}

// new https server by cert and key file
func (https *HttpsServer) NewHttps(l net.Listener, certFile string, keyFile string) {
	go func() {
		//logs.Error(https.NewServer(0, "https").ServeTLS(l, certFile, keyFile))
		logs.Error(https.NewServerWithTls(0, "https", l, certFile, keyFile))

	}()
}

// certWithDefault terminates TLS with the global wildcard certificate
// configured through https_default_cert_file / https_default_key_file.
func (https *HttpsServer) certWithDefault(c net.Conn, rb []byte) {
	l := https.getDefaultCertListener()
	if l == nil {
		_ = c.Close()
		return
	}
	acceptConn := conn.NewConn(c)
	acceptConn.Rb = rb
	l.acceptConn <- acceptConn
}

func (https *HttpsServer) getDefaultCertListener() *HttpsListener {
	https.defaultCertOnce.Do(func() {
		l := NewHttpsListener(https.listener)
		config := &tls.Config{
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				cert, ok := defaultCertificates.certificate()
				if !ok || cert == nil {
					return nil, errors.New("https default certificate is not available")
				}
				return cert, nil
			},
		}
		https.defaultCertListener = l
		go func() {
			logs.Error(https.NewServerWithTLSConfig("https", l, config))
		}()
	})
	return https.defaultCertListener
}

// handle the https which is just proxy to other client
func (https *HttpsServer) handleHttps(c net.Conn) {
	hostName, rb := GetServerNameFromClientHello(c)
	var targetAddr string
	r := buildHttpsRequest(hostName)
	var host *file.Host
	var err error
	if host, err = file.GetDb().GetInfoByHost(hostName, r); err != nil {
		https.finishHTTPNotFoundAccessLogWithBytes(r, c.RemoteAddr().String(), int64(len(rb)), 0, err.Error())
		c.Close()
		if isEmptyHostName(hostName) {
			return
		}
		logs.Notice("the url %s can't be parsed!", hostName)
		return
	}
	if err := https.CheckFlowAndConnNum(host.Client); err != nil {
		logs.Warn("client id %d, host id %d, error %s, when https connection", host.Client.Id, host.Id, err.Error())
		c.Close()
		return
	}
	defer host.Client.AddConn()
	if err = https.auth(r, conn.NewConn(c), host.Client.Cnf.U, host.Client.Cnf.P); err != nil {
		logs.Warn("auth error", err, r.RemoteAddr)
		return
	}
	errText := ""
	targetHosts, err := host.Target.GetRoundRobinTargets()
	if err != nil {
		errText = err.Error()
		logs.Warn(err.Error())
	} else {
		targetAddr = targetHosts[0]
	}
	logs.Trace("new https connection,clientId %d,host %s,remote address %s", host.Client.Id, r.Host, c.RemoteAddr().String())
	accessLog := newHTTPAccessLogRecord(r, c.RemoteAddr().String(), host, targetAddr, true)
	counterConn := newHTTPAccessLogReadCounterConn(c, int64(len(rb)))
	if err = https.DealClient(conn.NewConn(counterConn), host.Client, targetAddr, rb, common.CONN_TCP, nil, host.Client.Flow, host.Target.LocalProxy, nil, targetHosts, accessLog.TargetConnectRetryHook("local_proxy")); err != nil {
		errText = err.Error()
		accessLog.SetStatusCode(http.StatusBadGateway)
		accessLog.SetResponseBytes(https.httpErrorResponseBytes(http.StatusBadGateway))
	}
	accessLog.SetRequestBytes(counterConn.Bytes())
	accessLog.Finish(errText)
}

type HttpsListener struct {
	acceptConn     chan *conn.Conn
	parentListener net.Listener
}

// https listener
func NewHttpsListener(l net.Listener) *HttpsListener {
	return &HttpsListener{parentListener: l, acceptConn: make(chan *conn.Conn)}
}

// accept
func (httpsListener *HttpsListener) Accept() (net.Conn, error) {
	httpsConn := <-httpsListener.acceptConn
	if httpsConn == nil {
		return nil, errors.New("get connection error")
	}
	return httpsConn, nil
}

// close
func (httpsListener *HttpsListener) Close() error {
	return nil
}

// addr
func (httpsListener *HttpsListener) Addr() net.Addr {
	return httpsListener.parentListener.Addr()
}

const (
	tlsRecordTypeHandshake      = 22
	tlsHandshakeTypeClientHello = 1
	// maxTLSRecordPayload is the largest payload a single TLS record may carry.
	maxTLSRecordPayload = 16384
	// maxClientHelloBytes caps how much data is read while waiting for a
	// ClientHello, so a malicious or broken client cannot make the server
	// buffer an unbounded amount of data.
	maxClientHelloBytes = 64 * 1024
	// clientHelloReadTimeout bounds the wait for the ClientHello so a client
	// that connects and stalls cannot hold a server goroutine forever.
	clientHelloReadTimeout = 10 * time.Second
)

// get server name from connection by read client hello bytes
func GetServerNameFromClientHello(c net.Conn) (string, []byte) {
	if c == nil {
		return "", nil
	}
	// The ClientHello must be read completely before it can be parsed. A
	// ClientHello regularly spans several TCP segments (modern browsers send
	// TLS 1.3 hellos with large post-quantum key shares), so a single Read is
	// not enough: a short read used to leave the SNI unparsed and the server
	// closed the connection without any response.
	_ = c.SetReadDeadline(time.Now().Add(clientHelloReadTimeout))
	raw, handshake, ok := readClientHelloFromConn(c)
	_ = c.SetReadDeadline(time.Time{})
	if !ok {
		return "", raw
	}
	clientHello := new(crypt.ClientHelloMsg)
	clientHello.Unmarshal(handshake)
	return clientHello.GetServerName(), raw
}

// readClientHelloFromConn reads TLS records until the full ClientHello
// handshake message is available. It returns the raw bytes consumed from the
// connection (replayed to the upstream) and the reassembled handshake message
// (without the TLS record headers).
func readClientHelloFromConn(c net.Conn) (raw []byte, handshake []byte, ok bool) {
	header := make([]byte, 5)
	for {
		if _, err := io.ReadFull(c, header); err != nil {
			return raw, handshake, false
		}
		raw = append(raw, header...)
		if header[0] != tlsRecordTypeHandshake {
			return raw, handshake, false
		}
		recordLen := int(header[3])<<8 | int(header[4])
		if recordLen <= 0 || recordLen > maxTLSRecordPayload || len(raw)+recordLen > maxClientHelloBytes {
			return raw, handshake, false
		}
		payload := make([]byte, recordLen)
		if _, err := io.ReadFull(c, payload); err != nil {
			return raw, handshake, false
		}
		raw = append(raw, payload...)
		handshake = append(handshake, payload...)

		if len(handshake) < 4 {
			continue
		}
		if handshake[0] != tlsHandshakeTypeClientHello {
			return raw, handshake, false
		}
		handshakeLen := int(handshake[1])<<16 | int(handshake[2])<<8 | int(handshake[3])
		if handshakeLen <= 0 || handshakeLen > maxClientHelloBytes {
			return raw, handshake, false
		}
		if len(handshake) >= 4+handshakeLen {
			return raw, handshake[:4+handshakeLen], true
		}
	}
}

// build https request
func buildHttpsRequest(hostName string) *http.Request {
	r := new(http.Request)
	r.Method = http.MethodConnect
	r.RequestURI = "/"
	r.URL = new(url.URL)
	r.URL.Scheme = "https"
	r.URL.Path = "/"
	r.Host = hostName
	return r
}
