package bridge

import (
	"crypto/tls"
	_ "crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"ehang.io/nps/lib/nps_mux"

	"ehang.io/nps/lib/common"
	"ehang.io/nps/lib/conn"
	"ehang.io/nps/lib/crypt"
	"ehang.io/nps/lib/file"
	"ehang.io/nps/lib/version"
	"ehang.io/nps/server/connection"
	"ehang.io/nps/server/tool"
	"github.com/astaxie/beego"
	"github.com/astaxie/beego/logs"
)

var ServerTlsEnable bool = false

const defaultClientConnectTimeout = 2 * time.Second
const defaultTargetConnectTimeout = 2 * time.Second
const defaultTargetConnectRetryCount = 2
const defaultTargetConnectRetryInterval = 250 * time.Millisecond
const defaultLocalProxyTargetCircuitFailureThreshold = 3
const defaultLocalProxyTargetCircuitInitialOpenDuration = 5 * time.Second
const defaultLocalProxyTargetCircuitMaxOpenDuration = 30 * time.Second

var targetConnectRetrySleep = time.Sleep
var clientSignalWatchInterval = 10 * time.Second

type ClientDisconnectedError struct {
	ClientID int
	Cause    error
}

func (e *ClientDisconnectedError) Error() string {
	if e == nil {
		return "the client is disconnected"
	}
	if e.Cause != nil {
		return fmt.Sprintf("the client %d is disconnected: %s", e.ClientID, e.Cause.Error())
	}
	return fmt.Sprintf("the client %d is disconnected", e.ClientID)
}

func (e *ClientDisconnectedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func IsClientDisconnectedError(err error) bool {
	var disconnectedErr *ClientDisconnectedError
	return errors.As(err, &disconnectedErr)
}

func newClientDisconnectedError(clientID int, cause error) error {
	return &ClientDisconnectedError{ClientID: clientID, Cause: cause}
}

type Client struct {
	mu        sync.Mutex
	tunnel    *nps_mux.Mux
	signal    *conn.Conn
	file      *nps_mux.Mux
	Version   string
	retryTime int // it will be add 1 when ping not ok until to 3 will close the client
}

func NewClient(t, f *nps_mux.Mux, s *conn.Conn, vs string) *Client {
	return &Client{
		signal:  s,
		tunnel:  t,
		file:    f,
		Version: vs,
	}
}

func (c *Client) GetVersion() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Version
}

func (c *Client) setSignal(signal *conn.Conn, version string) (old *conn.Conn) {
	c.mu.Lock()
	old = c.signal
	c.signal = signal
	c.Version = version
	c.retryTime = 0
	c.mu.Unlock()
	return old
}

func (c *Client) setTunnel(tunnel *nps_mux.Mux) (old *nps_mux.Mux) {
	c.mu.Lock()
	old = c.tunnel
	c.tunnel = tunnel
	c.retryTime = 0
	c.mu.Unlock()
	return old
}

func (c *Client) setFile(tunnel *nps_mux.Mux) (old *nps_mux.Mux) {
	c.mu.Lock()
	old = c.file
	c.file = tunnel
	c.retryTime = 0
	c.mu.Unlock()
	return old
}

func (c *Client) getSignal() *conn.Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.signal
}

func (c *Client) getTunnel(modeFile bool) *nps_mux.Mux {
	c.mu.Lock()
	defer c.mu.Unlock()
	if modeFile {
		return c.file
	}
	return c.tunnel
}

func (c *Client) isCurrentSignal(signal *conn.Conn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return signal != nil && c.signal == signal
}

func (c *Client) pingState() (ready bool, closed bool, retry int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.signal == nil || c.tunnel == nil {
		c.retryTime++
		return false, false, c.retryTime
	}
	c.retryTime = 0
	return true, c.tunnel.IsClose, 0
}

func (c *Client) detach(signal *conn.Conn) (s *conn.Conn, t, f *nps_mux.Mux, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if signal != nil && c.signal != signal {
		return nil, nil, nil, false
	}
	s, t, f = c.signal, c.tunnel, c.file
	c.signal = nil
	c.tunnel = nil
	c.file = nil
	c.retryTime = 0
	return s, t, f, true
}

type Bridge struct {
	TunnelPort                 int //通信隧道端口
	Client                     sync.Map
	Register                   sync.Map
	tunnelType                 string //bridge type kcp or tcp
	OpenTask                   chan *file.Tunnel
	CloseTask                  chan *file.Tunnel
	CloseClient                chan int
	SecretChan                 chan *conn.Secret
	ipVerify                   bool
	runList                    *sync.Map //map[int]interface{}
	disconnectTime             int
	clientConnectTimeout       time.Duration
	targetConnectTimeout       time.Duration
	targetConnectRetryCount    int
	targetConnectRetryInterval time.Duration
	localProxyTargetCircuit    *conn.TargetCircuitBreaker
	runtimeConfigMu            sync.RWMutex
	clientMu                   sync.Mutex
}

type RuntimeConfig struct {
	DisconnectTime             int
	ClientConnectTimeout       time.Duration
	TargetConnectTimeout       time.Duration
	TargetConnectRetryCount    int
	TargetConnectRetryInterval time.Duration
}

func normalizeRuntimeConfig(disconnectTime int, clientConnectTimeoutSeconds int, targetConnectTimeoutSeconds int, targetConnectRetryCount int, targetConnectRetryIntervalMs int) RuntimeConfig {
	clientConnectTimeout := time.Duration(clientConnectTimeoutSeconds) * time.Second
	if clientConnectTimeout <= 0 {
		clientConnectTimeout = defaultClientConnectTimeout
	}
	targetConnectTimeout := time.Duration(targetConnectTimeoutSeconds) * time.Second
	if targetConnectTimeout <= 0 {
		targetConnectTimeout = defaultTargetConnectTimeout
	}
	if targetConnectRetryCount < 0 {
		targetConnectRetryCount = defaultTargetConnectRetryCount
	}
	targetConnectRetryInterval := time.Duration(targetConnectRetryIntervalMs) * time.Millisecond
	if targetConnectRetryInterval < 0 {
		targetConnectRetryInterval = defaultTargetConnectRetryInterval
	}
	if disconnectTime <= 0 {
		disconnectTime = 60
	}
	return RuntimeConfig{
		DisconnectTime:             disconnectTime,
		ClientConnectTimeout:       clientConnectTimeout,
		TargetConnectTimeout:       targetConnectTimeout,
		TargetConnectRetryCount:    targetConnectRetryCount,
		TargetConnectRetryInterval: targetConnectRetryInterval,
	}
}

func NewTunnel(tunnelPort int, tunnelType string, ipVerify bool, runList *sync.Map, disconnectTime int, clientConnectTimeoutSeconds int, targetConnectTimeoutSeconds int, targetConnectRetryCount int, targetConnectRetryIntervalMs int) *Bridge {
	runtimeConfig := normalizeRuntimeConfig(disconnectTime, clientConnectTimeoutSeconds, targetConnectTimeoutSeconds, targetConnectRetryCount, targetConnectRetryIntervalMs)
	return &Bridge{
		TunnelPort:                 tunnelPort,
		tunnelType:                 tunnelType,
		OpenTask:                   make(chan *file.Tunnel),
		CloseTask:                  make(chan *file.Tunnel),
		CloseClient:                make(chan int),
		SecretChan:                 make(chan *conn.Secret),
		ipVerify:                   ipVerify,
		runList:                    runList,
		disconnectTime:             runtimeConfig.DisconnectTime,
		clientConnectTimeout:       runtimeConfig.ClientConnectTimeout,
		targetConnectTimeout:       runtimeConfig.TargetConnectTimeout,
		targetConnectRetryCount:    runtimeConfig.TargetConnectRetryCount,
		targetConnectRetryInterval: runtimeConfig.TargetConnectRetryInterval,
		localProxyTargetCircuit:    conn.NewTargetCircuitBreaker(defaultLocalProxyTargetCircuitFailureThreshold, defaultLocalProxyTargetCircuitInitialOpenDuration, defaultLocalProxyTargetCircuitMaxOpenDuration),
	}
}

func (s *Bridge) UpdateRuntimeConfig(disconnectTime int, clientConnectTimeoutSeconds int, targetConnectTimeoutSeconds int, targetConnectRetryCount int, targetConnectRetryIntervalMs int) RuntimeConfig {
	runtimeConfig := normalizeRuntimeConfig(disconnectTime, clientConnectTimeoutSeconds, targetConnectTimeoutSeconds, targetConnectRetryCount, targetConnectRetryIntervalMs)
	if s == nil {
		return runtimeConfig
	}
	s.runtimeConfigMu.Lock()
	s.disconnectTime = runtimeConfig.DisconnectTime
	s.clientConnectTimeout = runtimeConfig.ClientConnectTimeout
	s.targetConnectTimeout = runtimeConfig.TargetConnectTimeout
	s.targetConnectRetryCount = runtimeConfig.TargetConnectRetryCount
	s.targetConnectRetryInterval = runtimeConfig.TargetConnectRetryInterval
	s.runtimeConfigMu.Unlock()
	return runtimeConfig
}

func (s *Bridge) RuntimeConfig() RuntimeConfig {
	if s == nil {
		return RuntimeConfig{}
	}
	s.runtimeConfigMu.RLock()
	runtimeConfig := RuntimeConfig{
		DisconnectTime:             s.disconnectTime,
		ClientConnectTimeout:       s.clientConnectTimeout,
		TargetConnectTimeout:       s.targetConnectTimeout,
		TargetConnectRetryCount:    s.targetConnectRetryCount,
		TargetConnectRetryInterval: s.targetConnectRetryInterval,
	}
	s.runtimeConfigMu.RUnlock()
	return runtimeConfig
}

func (s *Bridge) TargetConnectRetryCount() int {
	return s.RuntimeConfig().TargetConnectRetryCount
}

func (s *Bridge) TargetConnectRetryInterval() time.Duration {
	return s.RuntimeConfig().TargetConnectRetryInterval
}

func LocalProxyTargetFastFailRetryAfter(err error) (time.Duration, bool) {
	return conn.TargetFastFailRetryAfter(err)
}

func (s *Bridge) localProxyCircuitBreaker() *conn.TargetCircuitBreaker {
	if s == nil {
		return nil
	}
	if s.localProxyTargetCircuit != nil {
		return s.localProxyTargetCircuit
	}
	s.runtimeConfigMu.Lock()
	if s.localProxyTargetCircuit == nil {
		s.localProxyTargetCircuit = conn.NewTargetCircuitBreaker(defaultLocalProxyTargetCircuitFailureThreshold, defaultLocalProxyTargetCircuitInitialOpenDuration, defaultLocalProxyTargetCircuitMaxOpenDuration)
	}
	breaker := s.localProxyTargetCircuit
	s.runtimeConfigMu.Unlock()
	return breaker
}

func (s *Bridge) StartTunnel() error {
	go s.ping()
	if s.tunnelType == "kcp" {
		logs.Info("server start, the bridge type is %s, the bridge port is %d", s.tunnelType, s.TunnelPort)
		return conn.NewKcpListenerAndProcess(beego.AppConfig.String("bridge_ip")+":"+beego.AppConfig.String("bridge_port"), func(c net.Conn) {
			s.cliProcess(conn.NewConn(c))
		})
	} else {

		go func() {
			listener, err := connection.GetBridgeListener(s.tunnelType)
			if err != nil {
				logs.Error(err)
				os.Exit(0)
				return
			}
			conn.Accept(listener, func(c net.Conn) {
				s.cliProcess(conn.NewConn(c))
			})
		}()

		// tls
		if ServerTlsEnable {
			go func() {
				// 监听TLS 端口
				tlsBridgePort := beego.AppConfig.DefaultInt("tls_bridge_port", 8025)

				logs.Info("tls server start, the bridge type is %s, the tls bridge port is %d", "tcp", tlsBridgePort)
				tlsListener, tlsErr := net.ListenTCP("tcp", &net.TCPAddr{net.ParseIP(beego.AppConfig.String("bridge_ip")), tlsBridgePort, ""})
				if tlsErr != nil {
					logs.Error(tlsErr)
					os.Exit(0)
					return
				}
				conn.Accept(tlsListener, func(c net.Conn) {
					s.cliProcess(conn.NewConn(tls.Server(c, &tls.Config{Certificates: []tls.Certificate{crypt.GetCert()}})))
				})
			}()
		}
	}
	return nil
}

// get health information form client
func (s *Bridge) GetHealthFromClient(id int, c *conn.Conn) {
	done := make(chan struct{})
	defer close(done)
	go s.watchClientSignal(id, c, done)
	for {
		if info, status, err := c.GetHealthInfo(); err != nil {
			break
		} else if strings.HasPrefix(info, common.CIP_PREFIX) {
			addr := strings.TrimPrefix(info, common.CIP_PREFIX)
			if displayAddr, ok := common.NormalizeClientDisplayAddr(addr); ok {
				file.GetDb().SetClientAddr(id, displayAddr)
				logs.Info("clientId %d display address updated to %s", id, displayAddr)
			} else {
				logs.Warn("clientId %d report invalid display address %s", id, addr)
			}
		} else if !status { //the status is true , return target to the targetArr
			file.GetDb().JsonDb.Tasks.Range(func(key, value interface{}) bool {
				v := value.(*file.Tunnel)
				if v.Client.Id == id && v.Mode == "tcp" && strings.Contains(v.Target.TargetStr, info) {
					v.Lock()
					if v.Target.TargetArr == nil || (len(v.Target.TargetArr) == 0 && len(v.HealthRemoveArr) == 0) {
						v.Target.TargetArr = common.TrimArr(strings.Split(v.Target.TargetStr, "\n"))
					}
					v.Target.TargetArr = common.RemoveArrVal(v.Target.TargetArr, info)
					if v.HealthRemoveArr == nil {
						v.HealthRemoveArr = make([]string, 0)
					}
					v.HealthRemoveArr = append(v.HealthRemoveArr, info)
					v.Unlock()
				}
				return true
			})
			file.GetDb().JsonDb.Hosts.Range(func(key, value interface{}) bool {
				v := value.(*file.Host)
				if v.Client.Id == id && strings.Contains(v.Target.TargetStr, info) {
					v.Lock()
					if v.Target.TargetArr == nil || (len(v.Target.TargetArr) == 0 && len(v.HealthRemoveArr) == 0) {
						v.Target.TargetArr = common.TrimArr(strings.Split(v.Target.TargetStr, "\n"))
					}
					v.Target.TargetArr = common.RemoveArrVal(v.Target.TargetArr, info)
					if v.HealthRemoveArr == nil {
						v.HealthRemoveArr = make([]string, 0)
					}
					v.HealthRemoveArr = append(v.HealthRemoveArr, info)
					v.Unlock()
				}
				return true
			})
		} else { //the status is false,remove target from the targetArr
			file.GetDb().JsonDb.Tasks.Range(func(key, value interface{}) bool {
				v := value.(*file.Tunnel)
				if v.Client.Id == id && v.Mode == "tcp" && common.IsArrContains(v.HealthRemoveArr, info) && !common.IsArrContains(v.Target.TargetArr, info) {
					v.Lock()
					v.Target.TargetArr = append(v.Target.TargetArr, info)
					v.HealthRemoveArr = common.RemoveArrVal(v.HealthRemoveArr, info)
					v.Unlock()
				}
				return true
			})

			file.GetDb().JsonDb.Hosts.Range(func(key, value interface{}) bool {
				v := value.(*file.Host)
				if v.Client.Id == id && common.IsArrContains(v.HealthRemoveArr, info) && !common.IsArrContains(v.Target.TargetArr, info) {
					v.Lock()
					v.Target.TargetArr = append(v.Target.TargetArr, info)
					v.HealthRemoveArr = common.RemoveArrVal(v.HealthRemoveArr, info)
					v.Unlock()
				}
				return true
			})
		}
	}
	s.removeClientIfSignal(id, c)
}

// watchClientSignal closes a signal connection once it is no longer the
// registered connection for its clientId. This prevents orphaned signal/mux
// connections from keeping a superseded client alive without reconnecting.
func (s *Bridge) watchClientSignal(id int, c *conn.Conn, done <-chan struct{}) {
	ticker := time.NewTicker(clientSignalWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if !s.isCurrentSignal(id, c) {
				logs.Info("clientId %d signal connection is no longer registered, closing stale connection", id)
				_ = c.Close()
				return
			}
		}
	}
}

// 验证失败，返回错误验证flag，并且关闭连接
func (s *Bridge) verifyError(c *conn.Conn) {
	c.Write([]byte(common.VERIFY_EER))
}

func (s *Bridge) verifySuccess(c *conn.Conn) {
	c.Write([]byte(common.VERIFY_SUCCESS))
}

func (s *Bridge) cliProcess(c *conn.Conn) {
	//read test flag
	if _, err := c.GetShortContent(3); err != nil {
		logs.Info("The client %s connect error", c.Conn.RemoteAddr(), err.Error())
		return
	}
	//version check
	if ver, err := c.GetShortLenContent(); err != nil || string(ver) != version.GetVersion() {
		logs.Info("The client %s version %s does not match", c.Conn.RemoteAddr(), ver)
		c.Close()
		return
	}
	//version get
	var vs []byte
	var err error
	if vs, err = c.GetShortLenContent(); err != nil {
		logs.Error("Get client %s version error: %s", c.Conn.RemoteAddr(), err.Error())
		c.Close()
		return
	}
	//version check
	if len(string(vs)) == 0 || version.CompareVersion(string(vs), version.GetVersion()) < 0 {
		logs.Error("Client %s version %s does not match server minimum compatibility version: %s", c.Conn.RemoteAddr(), string(vs), version.GetVersion())
		c.Close()
		return
	}
	//write server version to client
	c.Write([]byte(crypt.Md5(version.GetVersion())))
	c.SetReadDeadlineBySecond(5)
	var buf []byte
	//get vKey from client
	if buf, err = c.GetShortContent(32); err != nil {
		c.Close()
		return
	}
	//verify
	id, err := file.GetDb().GetIdByVerifyKey(string(buf), c.Conn.RemoteAddr().String())
	if err != nil {
		logs.Error("Client %s vkey %s validation error, close it's connection.", c.Conn.RemoteAddr(), string(buf))
		s.verifyError(c)
		return
	} else {
		s.verifySuccess(c)
	}
	if flag, err := c.ReadFlag(); err == nil {
		s.typeDeal(flag, c, id, string(vs))
	} else {
		logs.Warn(err, flag)
	}
	return
}

func (s *Bridge) DelClient(id int) {
	s.removeClient(id, nil)
}

func (s *Bridge) removeClientIfSignal(id int, signal *conn.Conn) bool {
	return s.removeClient(id, signal)
}

func (s *Bridge) isCurrentSignal(id int, signal *conn.Conn) bool {
	v, ok := s.Client.Load(id)
	if !ok {
		return false
	}
	client, ok := v.(*Client)
	if !ok {
		return false
	}
	return client.isCurrentSignal(signal)
}

// removeClient deletes a client entry and closes its connections. When
// expectedSignal is non-nil, the entry is removed only if that signal
// connection is still the registered one, preventing an old connection's
// cleanup from tearing down a newly reconnected client.
func (s *Bridge) removeClient(id int, expectedSignal *conn.Conn) bool {
	s.clientMu.Lock()
	v, ok := s.Client.Load(id)
	if !ok {
		s.clientMu.Unlock()
		return false
	}
	client, ok := v.(*Client)
	if !ok {
		s.clientMu.Unlock()
		return false
	}
	signal, tunnel, fileTunnel, removed := client.detach(expectedSignal)
	if !removed {
		s.clientMu.Unlock()
		return false
	}
	s.Client.Delete(id)
	s.clientMu.Unlock()

	if signal != nil {
		_ = signal.Close()
	}
	if tunnel != nil {
		go func() { _ = tunnel.Close() }()
	}
	if fileTunnel != nil {
		go func() { _ = fileTunnel.Close() }()
	}
	if !file.GetDb().IsPubClient(id) {
		if c, err := file.GetDb().GetClient(id); err == nil {
			s.CloseClient <- c.Id
		}
	}
	return true
}

func (s *Bridge) registerSignal(id int, c *conn.Conn, vs string) {
	s.clientMu.Lock()
	v, loaded := s.Client.LoadOrStore(id, NewClient(nil, nil, c, vs))
	client := v.(*Client)
	var oldSignal *conn.Conn
	if loaded {
		oldSignal = client.setSignal(c, vs)
	}
	s.clientMu.Unlock()
	if loaded && oldSignal != nil && oldSignal != c {
		logs.Info("clientId %d signal connection replaced, closing old signal", id)
		_ = oldSignal.Close()
	}
}

func (s *Bridge) registerTunnel(id int, tunnel *nps_mux.Mux, vs string) {
	s.clientMu.Lock()
	v, loaded := s.Client.LoadOrStore(id, NewClient(tunnel, nil, nil, vs))
	var oldTunnel *nps_mux.Mux
	if loaded {
		oldTunnel = v.(*Client).setTunnel(tunnel)
	}
	s.clientMu.Unlock()
	if loaded && oldTunnel != nil && oldTunnel != tunnel {
		logs.Info("clientId %d tunnel connection replaced, closing old tunnel", id)
		go func() { _ = oldTunnel.Close() }()
	}
}

func (s *Bridge) registerFileTunnel(id int, tunnel *nps_mux.Mux, vs string) {
	s.clientMu.Lock()
	v, loaded := s.Client.LoadOrStore(id, NewClient(nil, tunnel, nil, vs))
	var oldTunnel *nps_mux.Mux
	if loaded {
		oldTunnel = v.(*Client).setFile(tunnel)
	}
	s.clientMu.Unlock()
	if loaded && oldTunnel != nil && oldTunnel != tunnel {
		logs.Info("clientId %d file tunnel connection replaced, closing old file tunnel", id)
		go func() { _ = oldTunnel.Close() }()
	}
}

// use different
func (s *Bridge) typeDeal(typeVal string, c *conn.Conn, id int, vs string) {
	isPub := file.GetDb().IsPubClient(id)
	switch typeVal {
	case common.WORK_MAIN:
		if isPub {
			c.Close()
			return
		}
		tcpConn, ok := c.Conn.(*net.TCPConn)
		if ok {
			// add tcp keep alive option for signal connection
			_ = tcpConn.SetKeepAlive(true)
			_ = tcpConn.SetKeepAlivePeriod(5 * time.Second)
		}
		//the vKey connect by another ,close the client of before
		s.registerSignal(id, c, vs)
		file.GetDb().SetClientAddr(id, common.GetIpByAddr(c.Conn.RemoteAddr().String()))
		go s.GetHealthFromClient(id, c)
		logs.Info("clientId %d connection succeeded, address:%s ", id, c.Conn.RemoteAddr())
	case common.WORK_CHAN:
		muxConn := nps_mux.NewMux(c.Conn, s.tunnelType, s.RuntimeConfig().DisconnectTime)
		s.registerTunnel(id, muxConn, vs)
	case common.WORK_CONFIG:
		client, err := file.GetDb().GetClient(id)
		if err != nil || (!isPub && !client.ConfigConnAllow) {
			c.Close()
			return
		}
		binary.Write(c, binary.LittleEndian, isPub)
		go s.getConfig(c, isPub, client)
	case common.WORK_REGISTER:
		go s.register(c)
	case common.WORK_SECRET:
		if b, err := c.GetShortContent(32); err == nil {
			s.SecretChan <- conn.NewSecret(string(b), c)
		} else {
			logs.Error("secret error, failed to match the key successfully")
		}
	case common.WORK_FILE:
		muxConn := nps_mux.NewMux(c.Conn, s.tunnelType, s.RuntimeConfig().DisconnectTime)
		s.registerFileTunnel(id, muxConn, vs)
	case common.WORK_P2P:
		//read md5 secret
		if b, err := c.GetShortContent(32); err != nil {
			logs.Error("p2p error,", err.Error())
		} else if t := file.GetDb().GetTaskByMd5Password(string(b)); t == nil {
			logs.Error("p2p error, failed to match the key successfully")
		} else {
			if v, ok := s.Client.Load(t.Client.Id); !ok {
				return
			} else {
				signal := v.(*Client).getSignal()
				if signal == nil {
					logs.Warn("send udp addr error, client signal is unavailable")
					return
				}
				//向密钥对应的客户端发送与服务端udp建立连接信息，地址，密钥
				_, err = signal.Write([]byte(common.NEW_UDP_CONN))
				if err != nil {
					logs.Warn("send udp addr error")
					return
				}
				svrAddr := beego.AppConfig.String("p2p_ip") + ":" + beego.AppConfig.String("p2p_port")
				signal.WriteLenContent([]byte(svrAddr))
				signal.WriteLenContent(b)
				//向该请求者发送建立连接请求,服务器地址
				c.WriteLenContent([]byte(svrAddr))
			}
		}
	}
	c.SetAlive(s.tunnelType)
	return
}

// register ip
func (s *Bridge) register(c *conn.Conn) {
	var hour int32
	if err := binary.Read(c, binary.LittleEndian, &hour); err == nil {
		s.Register.Store(common.GetIpByAddr(c.Conn.RemoteAddr().String()), time.Now().Add(time.Hour*time.Duration(hour)))
	}
}

func (s *Bridge) SendLinkInfo(clientId int, link *conn.Link, t *file.Tunnel) (target net.Conn, err error) {
	runtimeConfig := s.RuntimeConfig()
	//if the proxy type is local
	if link.LocalProxy {
		target, err = s.dialLocalProxyTargetsWithRetry(link.ConnType, linkTargetHosts(link), link.TargetConnectRetryHook, link.TargetTLS, link.TargetServerName)
		return
	}
	if v, ok := s.Client.Load(clientId); ok {
		//If ip is restricted to do ip verification
		if s.ipVerify {
			ip := common.GetIpByAddr(link.RemoteAddr)
			if v, ok := s.Register.Load(ip); !ok {
				return nil, errors.New(fmt.Sprintf("The ip %s is not in the validation list", ip))
			} else {
				if !v.(time.Time).After(time.Now()) {
					return nil, errors.New(fmt.Sprintf("The validity of the ip %s has expired", ip))
				}
			}
		}
		var tunnel *nps_mux.Mux
		client := v.(*Client)
		if t != nil && t.Mode == "file" {
			tunnel = client.getTunnel(true)
		} else {
			tunnel = client.getTunnel(false)
		}
		if tunnel == nil {
			err = newClientDisconnectedError(clientId, errors.New("client tunnel is unavailable"))
			return
		}
		if tunnel.IsClose {
			s.DelClient(clientId)
			err = newClientDisconnectedError(clientId, errors.New("client tunnel is closed"))
			return
		}
		if target, err = tunnel.NewConnWithTimeout(runtimeConfig.ClientConnectTimeout); err != nil {
			err = newClientDisconnectedError(clientId, err)
			return
		}
		if t != nil && t.Mode == "file" {
			//TODO if t.mode is file ,not use crypt or compress
			link.Crypt = false
			link.Compress = false
			return
		}
		link.Option.Timeout = runtimeConfig.TargetConnectTimeout
		link.Option.RetryCount = runtimeConfig.TargetConnectRetryCount
		link.Option.RetryInterval = runtimeConfig.TargetConnectRetryInterval
		if _, err = conn.NewConn(target).SendInfo(link, ""); err != nil {
			logs.Info("new connect error ,the target %s refuse to connect", link.Host)
			err = newClientDisconnectedError(clientId, err)
			return
		}
	} else {
		err = newClientDisconnectedError(clientId, nil)
	}
	return
}

func (s *Bridge) dialLocalProxyTargetWithRetry(connType string, targetHost string, retryHook conn.TargetConnectRetryHook) (target net.Conn, err error) {
	return s.dialLocalProxyTargetsWithRetry(connType, []string{targetHost}, retryHook, false, "")
}

func (s *Bridge) dialLocalProxyTargetsWithRetry(connType string, targetHosts []string, retryHook conn.TargetConnectRetryHook, targetTLS bool, targetServerName string) (target net.Conn, err error) {
	connType = localProxyTargetConnType(connType)
	targetHosts = normalizeTargetHosts("", targetHosts)
	if len(targetHosts) == 0 {
		return nil, net.InvalidAddrError("empty target host")
	}
	runtimeConfig := s.RuntimeConfig()
	circuitBreaker := s.localProxyCircuitBreaker()
	attempts := runtimeConfig.TargetConnectRetryCount + 1
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		targetHost := targetHosts[(attempt-1)%len(targetHosts)]
		permit, circuitErr := circuitBreaker.BeforeDial(connType, targetHost)
		if circuitErr != nil {
			err = circuitErr
			if allOpen, allOpenErr := circuitBreaker.AllOpen(connType, targetHosts); allOpen {
				if allOpenErr != nil {
					err = allOpenErr
				}
				logs.Trace("local proxy target connect fast-failed, conn type %s, target %s, all candidate targets temporarily isolated", connType, targetHost)
				return nil, err
			}
			logs.Trace("local proxy target connect fast-failed, conn type %s, target %s, temporarily isolated, try next target", connType, targetHost)
			continue
		}
		target, err = common.DialTarget(connType, targetHost, runtimeConfig.TargetConnectTimeout, targetTLS, targetServerName)
		if openErr := circuitBreaker.AfterDial(permit, err); openErr != nil {
			logs.Warn("local proxy target temporarily isolated, conn type %s, target %s, isolated for %s after repeated connect failures, error %s", connType, targetHost, openErr.RetryAfter.Round(time.Millisecond), err.Error())
		}
		if err == nil {
			if attempt > 1 {
				logs.Info("local proxy target connect retry success, conn type %s, target %s, attempt %d/%d", connType, targetHost, attempt, attempts)
			}
			return target, nil
		}
		if attempt == attempts {
			return nil, err
		}
		delay := randomTargetConnectRetryDelay(runtimeConfig.TargetConnectRetryInterval)
		if delay > 0 {
			logs.Warn("local proxy target connect failed, conn type %s, target %s, attempt %d/%d, timeout %s, retry after %s, error %s", connType, targetHost, attempt, attempts, runtimeConfig.TargetConnectTimeout, delay, err.Error())
		} else {
			logs.Warn("local proxy target connect failed, conn type %s, target %s, attempt %d/%d, timeout %s, retry next, error %s", connType, targetHost, attempt, attempts, runtimeConfig.TargetConnectTimeout, err.Error())
		}
		if retryHook != nil {
			retryHook(conn.RetryInfo{
				Source:   "local_proxy",
				ConnType: connType,
				Target:   targetHost,
				Attempt:  attempt,
				Attempts: attempts,
				Delay:    delay,
				Error:    err.Error(),
			})
		}
		if delay > 0 {
			targetConnectRetrySleep(delay)
		}
	}
	return nil, err
}

func (s *Bridge) TargetCircuitMetrics() []conn.TargetCircuitMetric {
	if s == nil {
		return nil
	}
	return s.localProxyCircuitBreaker().Metrics()
}

func linkTargetHosts(link *conn.Link) []string {
	if link == nil {
		return nil
	}
	return normalizeTargetHosts(link.Host, link.TargetHosts)
}

func normalizeTargetHosts(primary string, targetHosts []string) []string {
	targets := make([]string, 0, len(targetHosts)+1)
	seen := make(map[string]struct{}, len(targetHosts)+1)
	add := func(targetHost string) {
		targetHost = strings.TrimSpace(targetHost)
		if targetHost == "" {
			return
		}
		if _, ok := seen[targetHost]; ok {
			return
		}
		seen[targetHost] = struct{}{}
		targets = append(targets, targetHost)
	}
	add(primary)
	for _, targetHost := range targetHosts {
		add(targetHost)
	}
	return targets
}

func randomTargetConnectRetryDelay(maxInterval time.Duration) time.Duration {
	maxMs := maxInterval.Milliseconds()
	if maxMs <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(maxMs)+1) * time.Millisecond
}

func localProxyTargetConnType(connType string) string {
	if connType == "http" {
		return common.CONN_TCP
	}
	return connType
}

func (s *Bridge) ping() {
	ticker := time.NewTicker(time.Second * 5)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			arr := make([]int, 0)
			s.Client.Range(func(key, value interface{}) bool {
				id, ok := key.(int)
				if !ok {
					return true
				}
				v, ok := value.(*Client)
				if !ok {
					return true
				}
				ready, closed, retryTime := v.pingState()
				if !ready {
					if retryTime >= 3 {
						arr = append(arr, id)
					}
					return true
				}
				if closed {
					arr = append(arr, id)
				}
				return true
			})
			for _, v := range arr {
				logs.Info("the client %d closed", v)
				s.DelClient(v)
			}
		}
	}
}

// get config and add task from client config
func (s *Bridge) getConfig(c *conn.Conn, isPub bool, client *file.Client) {
	var fail bool
loop:
	for {
		flag, err := c.ReadFlag()
		if err != nil {
			break
		}
		switch flag {
		case common.WORK_STATUS:
			if b, err := c.GetShortContent(32); err != nil {
				break loop
			} else {
				var str string
				id, err := file.GetDb().GetClientIdByVkey(string(b))
				if err != nil {
					break loop
				}
				file.GetDb().JsonDb.Hosts.Range(func(key, value interface{}) bool {
					v := value.(*file.Host)
					if v.Client.Id == id {
						str += v.Remark + common.CONN_DATA_SEQ
					}
					return true
				})
				file.GetDb().JsonDb.Tasks.Range(func(key, value interface{}) bool {
					v := value.(*file.Tunnel)
					//if _, ok := s.runList[v.Id]; ok && v.Client.Id == id {
					if _, ok := s.runList.Load(v.Id); ok && v.Client.Id == id {
						str += v.Remark + common.CONN_DATA_SEQ
					}
					return true
				})
				binary.Write(c, binary.LittleEndian, int32(len([]byte(str))))
				binary.Write(c, binary.LittleEndian, []byte(str))
			}
		case common.NEW_CONF:
			var err error
			if client, err = c.GetConfigInfo(); err != nil {
				fail = true
				c.WriteAddFail()
				break loop
			} else {
				if err = file.GetDb().NewClient(client); err != nil {
					fail = true
					c.WriteAddFail()
					break loop
				}
				c.WriteAddOk()
				c.Write([]byte(client.VerifyKey))
				s.Client.Store(client.Id, NewClient(nil, nil, nil, ""))
			}
		case common.NEW_HOST:
			h, err := c.GetHostInfo()
			if err != nil {
				fail = true
				c.WriteAddFail()
				break loop
			}
			h.Client = client
			if h.Location == "" {
				h.Location = "/"
			}
			if !client.HasHost(h) {
				if file.GetDb().IsHostExist(h) {
					fail = true
					c.WriteAddFail()
					break loop
				} else {
					file.GetDb().NewHost(h)
					c.WriteAddOk()
				}
			} else {
				c.WriteAddOk()
			}
		case common.NEW_TASK:
			if t, err := c.GetTaskInfo(); err != nil {
				fail = true
				c.WriteAddFail()
				break loop
			} else {
				ports := common.GetPorts(t.Ports)
				targets := common.GetPorts(t.Target.TargetStr)
				if len(ports) > 1 && (t.Mode == "tcp" || t.Mode == "udp") && (len(ports) != len(targets)) {
					fail = true
					c.WriteAddFail()
					break loop
				} else if t.Mode == "secret" || t.Mode == "p2p" {
					ports = append(ports, 0)
				}
				if len(ports) == 0 {
					fail = true
					c.WriteAddFail()
					break loop
				}
				for i := 0; i < len(ports); i++ {
					tl := new(file.Tunnel)
					tl.Mode = t.Mode
					tl.Port = ports[i]
					tl.ServerIp = t.ServerIp
					if len(ports) == 1 {
						tl.Target = t.Target
						tl.Remark = t.Remark
					} else {
						tl.Remark = t.Remark + "_" + strconv.Itoa(tl.Port)
						tl.Target = new(file.Target)
						if t.TargetAddr != "" {
							tl.Target.TargetStr = t.TargetAddr + ":" + strconv.Itoa(targets[i])
						} else {
							tl.Target.TargetStr = strconv.Itoa(targets[i])
						}
					}
					tl.Id = int(file.GetDb().JsonDb.GetTaskId())
					tl.Status = true
					tl.Flow = new(file.Flow)
					tl.NoStore = true
					tl.Client = client
					tl.Password = t.Password
					tl.AuthUser = t.AuthUser
					tl.AuthPass = t.AuthPass
					tl.LocalPath = t.LocalPath
					tl.StripPre = t.StripPre
					tl.MultiAccount = t.MultiAccount
					if !client.HasTunnel(tl) {
						if err := file.GetDb().NewTask(tl); err != nil {
							logs.Notice("Add task error ", err.Error())
							fail = true
							c.WriteAddFail()
							break loop
						}
						if b := tool.TestServerPort(tl.Port, tl.Mode); !b && t.Mode != "secret" && t.Mode != "p2p" {
							fail = true
							c.WriteAddFail()
							break loop
						} else {
							s.OpenTask <- tl
						}
					}
				}
				c.WriteAddOk()
			}
		}
	}
	if fail && client != nil {
		s.DelClient(client.Id)
	}
	c.Close()
}
