package bridge

import (
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"ehang.io/nps/lib/conn"
	"ehang.io/nps/lib/nps_mux"
)

func TestSendLinkInfoReportsDisconnectedClient(t *testing.T) {
	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 0, 0)
	link := conn.NewLink("http", "127.0.0.1:8080", false, false, "127.0.0.1:12345", false)

	_, err := tunnel.SendLinkInfo(42, link, nil)
	if !IsClientDisconnectedError(err) {
		t.Fatalf("expected disconnected client error, got %T: %v", err, err)
	}
	var disconnectedErr *ClientDisconnectedError
	if !errors.As(err, &disconnectedErr) || disconnectedErr.ClientID != 42 {
		t.Fatalf("unexpected disconnected client error: %#v", disconnectedErr)
	}
	if !strings.Contains(err.Error(), "client 42 is disconnected") {
		t.Fatalf("disconnected client error missing client id: %v", err)
	}
	if IsClientDisconnectedError(errors.New("target connection refused")) {
		t.Fatal("target error must not be classified as a disconnected client")
	}
}

func TestNewTunnelTargetConnectRetryConfig(t *testing.T) {
	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 3, 4, 0, 250)
	if tunnel.clientConnectTimeout != 3*time.Second {
		t.Fatalf("unexpected client connect timeout %s", tunnel.clientConnectTimeout)
	}
	if tunnel.targetConnectTimeout != 4*time.Second {
		t.Fatalf("unexpected target connect timeout %s", tunnel.targetConnectTimeout)
	}
	if tunnel.targetConnectRetryCount != 0 {
		t.Fatalf("unexpected target connect retry count %d", tunnel.targetConnectRetryCount)
	}
	if tunnel.targetConnectRetryInterval != 250*time.Millisecond {
		t.Fatalf("unexpected target connect retry interval %s", tunnel.targetConnectRetryInterval)
	}
}

func TestNewTunnelTargetConnectRetryDefault(t *testing.T) {
	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 0, 0, -1, -1)
	if tunnel.clientConnectTimeout != defaultClientConnectTimeout {
		t.Fatalf("unexpected default client connect timeout %s", tunnel.clientConnectTimeout)
	}
	if tunnel.targetConnectTimeout != defaultTargetConnectTimeout {
		t.Fatalf("unexpected default target connect timeout %s", tunnel.targetConnectTimeout)
	}
	if tunnel.targetConnectRetryCount != defaultTargetConnectRetryCount {
		t.Fatalf("unexpected default target connect retry count %d", tunnel.targetConnectRetryCount)
	}
	if tunnel.targetConnectRetryInterval != defaultTargetConnectRetryInterval {
		t.Fatalf("unexpected default target connect retry interval %s", tunnel.targetConnectRetryInterval)
	}
}

func TestNewTunnelTargetConnectRetryCanBeDisabled(t *testing.T) {
	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 0, 0, 0, 0)
	if tunnel.targetConnectRetryInterval != 0 {
		t.Fatalf("explicit zero should disable retry backoff, got %s", tunnel.targetConnectRetryInterval)
	}
}

func TestUpdateRuntimeConfig(t *testing.T) {
	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 2, 2, 2, 0)
	updated := tunnel.UpdateRuntimeConfig(90, 4, 6, 3, 750)
	if updated.DisconnectTime != 90 || updated.ClientConnectTimeout != 4*time.Second || updated.TargetConnectTimeout != 6*time.Second {
		t.Fatalf("unexpected runtime timeouts: %#v", updated)
	}
	if updated.TargetConnectRetryCount != 3 || updated.TargetConnectRetryInterval != 750*time.Millisecond {
		t.Fatalf("unexpected runtime retry config: %#v", updated)
	}
	if got := tunnel.RuntimeConfig(); got != updated {
		t.Fatalf("RuntimeConfig() = %#v, want %#v", got, updated)
	}
}

func TestDialLocalProxyTargetWithRetrySuccess(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen error: %v", err)
	}
	defer listener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err == nil {
			_ = conn.Close()
		}
	}()

	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 1, 0)
	conn, err := tunnel.dialLocalProxyTargetWithRetry("tcp", listener.Addr().String(), nil)
	if err != nil {
		t.Fatalf("dialLocalProxyTargetWithRetry returned error: %v", err)
	}
	_ = conn.Close()
	<-done
}

func TestDialLocalProxyTargetWithRetrySleepsBeforeRetry(t *testing.T) {
	oldSleep := targetConnectRetrySleep
	var delays []time.Duration
	targetConnectRetrySleep = func(delay time.Duration) {
		delays = append(delays, delay)
	}
	t.Cleanup(func() {
		targetConnectRetrySleep = oldSleep
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen error: %v", err)
	}
	target := listener.Addr().String()
	_ = listener.Close()

	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 1, 500)
	var retries []conn.RetryInfo
	if conn, err := tunnel.dialLocalProxyTargetWithRetry("tcp", target, func(info conn.RetryInfo) {
		retries = append(retries, info)
	}); err == nil {
		_ = conn.Close()
		t.Fatalf("expected dial error")
	}
	if len(delays) != 1 {
		t.Fatalf("expected one retry sleep, got %d", len(delays))
	}
	if delays[0] < time.Millisecond || delays[0] > 500*time.Millisecond {
		t.Fatalf("retry delay %s out of range", delays[0])
	}
	if len(retries) != 1 {
		t.Fatalf("expected one retry hook, got %d", len(retries))
	}
	if retries[0].Source != "local_proxy" || retries[0].ConnType != "tcp" || retries[0].Target != target || retries[0].Attempt != 1 || retries[0].Attempts != 2 {
		t.Fatalf("unexpected retry info: %+v", retries[0])
	}
}

func TestDialLocalProxyTargetsWithRetryPollsTargets(t *testing.T) {
	badListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen bad target error: %v", err)
	}
	badTarget := badListener.Addr().String()
	_ = badListener.Close()

	goodListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen good target error: %v", err)
	}
	defer goodListener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := goodListener.Accept()
		if err == nil {
			_ = conn.Close()
		}
	}()

	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 1, 0)
	conn, err := tunnel.dialLocalProxyTargetsWithRetry("tcp", []string{badTarget, goodListener.Addr().String()}, nil, false, "")
	if err != nil {
		t.Fatalf("dialLocalProxyTargetsWithRetry returned error: %v", err)
	}
	_ = conn.Close()
	<-done
}

func TestLocalProxyTargetCircuitIsolatesFailingTarget(t *testing.T) {
	badListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen bad target error: %v", err)
	}
	badTarget := badListener.Addr().String()
	_ = badListener.Close()

	tunnel := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 0, 0)
	tunnel.localProxyTargetCircuit = conn.NewTargetCircuitBreaker(2, time.Minute)
	for i := 0; i < 2; i++ {
		dialedConn, err := tunnel.dialLocalProxyTargetWithRetry("tcp", badTarget, nil)
		if err == nil {
			_ = dialedConn.Close()
			t.Fatalf("expected bad target dial %d to fail", i+1)
		}
	}
	if dialedConn, err := tunnel.dialLocalProxyTargetWithRetry("tcp", badTarget, nil); err == nil {
		_ = dialedConn.Close()
		t.Fatal("expected isolated bad target to fail")
	} else if _, ok := err.(*conn.TargetCircuitOpenError); !ok {
		t.Fatalf("expected circuit open error, got %T: %v", err, err)
	}
	metrics := tunnel.TargetCircuitMetrics()
	if len(metrics) != 1 || metrics[0].Target != badTarget || metrics[0].State != "open" || metrics[0].DialFailureTotal != 2 || metrics[0].FastFailTotal != 1 {
		t.Fatalf("unexpected local proxy target metrics: %+v", metrics)
	}

	goodListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen good target error: %v", err)
	}
	defer goodListener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := goodListener.Accept()
		if err == nil {
			_ = conn.Close()
		}
	}()

	dialedConn, err := tunnel.dialLocalProxyTargetWithRetry("tcp", goodListener.Addr().String(), nil)
	if err != nil {
		t.Fatalf("healthy target should not be affected by isolated target: %v", err)
	}
	_ = dialedConn.Close()
	<-done
}

func TestLocalProxyTargetFastFailRetryAfter(t *testing.T) {
	retryAfter := 1500 * time.Millisecond
	got, ok := LocalProxyTargetFastFailRetryAfter(&conn.TargetCircuitOpenError{
		Target:     "127.0.0.1:8080",
		RetryAfter: retryAfter,
	})
	if !ok {
		t.Fatal("expected local proxy target fast-fail error")
	}
	if got != retryAfter {
		t.Fatalf("unexpected retry-after %s, want %s", got, retryAfter)
	}
	if _, ok := LocalProxyTargetFastFailRetryAfter(nil); ok {
		t.Fatal("nil error should not be reported as fast-fail")
	}
}

func TestRandomTargetConnectRetryDelayRange(t *testing.T) {
	for i := 0; i < 100; i++ {
		delay := randomTargetConnectRetryDelay(500 * time.Millisecond)
		if delay < time.Millisecond || delay > 500*time.Millisecond {
			t.Fatalf("retry delay %s out of range", delay)
		}
	}
	if delay := randomTargetConnectRetryDelay(0); delay != 0 {
		t.Fatalf("expected zero retry delay when interval disabled, got %s", delay)
	}
}

func TestLocalProxyTargetConnType(t *testing.T) {
	tests := []struct {
		name     string
		connType string
		want     string
	}{
		{name: "http", connType: "http", want: "tcp"},
		{name: "tcp", connType: "tcp", want: "tcp"},
		{name: "udp", connType: "udp", want: "udp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := localProxyTargetConnType(tt.connType); got != tt.want {
				t.Fatalf("unexpected conn type %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRegisterSignalClosesOldSignal(t *testing.T) {
	b := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 0, 0)

	oldServer, oldPeer := net.Pipe()
	defer oldPeer.Close()
	oldSignal := conn.NewConn(oldServer)
	b.registerSignal(7, oldSignal, "old")

	newServer, newPeer := net.Pipe()
	defer newPeer.Close()
	newSignal := conn.NewConn(newServer)
	b.registerSignal(7, newSignal, "new")

	if !b.isCurrentSignal(7, newSignal) {
		t.Fatal("expected new signal to be current")
	}
	if b.isCurrentSignal(7, oldSignal) {
		t.Fatal("old signal must not be current after replacement")
	}
	v, ok := b.Client.Load(7)
	if !ok {
		t.Fatal("client entry missing after signal replacement")
	}
	if got := v.(*Client).GetVersion(); got != "new" {
		t.Fatalf("version = %q, want new", got)
	}

	_ = oldPeer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := oldPeer.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected old signal connection to be closed")
	}
}

func TestOldHealthCleanupDoesNotRemoveReplacedClient(t *testing.T) {
	b := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 0, 0)

	oldServer, oldPeer := net.Pipe()
	defer oldPeer.Close()
	oldSignal := conn.NewConn(oldServer)
	b.registerSignal(9, oldSignal, "v1")
	oldDone := make(chan struct{})
	go func() {
		b.GetHealthFromClient(9, oldSignal)
		close(oldDone)
	}()
	time.Sleep(10 * time.Millisecond)

	newServer, newPeer := net.Pipe()
	defer newPeer.Close()
	newSignal := conn.NewConn(newServer)
	b.registerSignal(9, newSignal, "v2")

	select {
	case <-oldDone:
	case <-time.After(time.Second):
		t.Fatal("old health loop did not exit after signal replacement")
	}
	if _, ok := b.Client.Load(9); !ok {
		t.Fatal("old signal cleanup removed the new client entry")
	}
	if !b.isCurrentSignal(9, newSignal) {
		t.Fatal("new signal is no longer registered")
	}
}

func TestWatchClientSignalClosesUnregisteredSignal(t *testing.T) {
	oldInterval := clientSignalWatchInterval
	clientSignalWatchInterval = 10 * time.Millisecond
	defer func() { clientSignalWatchInterval = oldInterval }()

	b := NewTunnel(0, "tcp", false, &sync.Map{}, 60, 1, 1, 0, 0)
	server, peer := net.Pipe()
	defer peer.Close()
	signal := conn.NewConn(server)
	b.registerSignal(11, signal, "v1")

	done := make(chan struct{})
	go func() {
		b.GetHealthFromClient(11, signal)
		close(done)
	}()

	// Simulate the client entry being lost while the signal TCP connection
	// still appears alive.
	b.Client.Delete(11)

	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected stale signal connection to be closed")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("health loop did not exit after stale signal was closed")
	}
}

func TestClientPingStateResetsRetryTime(t *testing.T) {
	c := NewClient(nil, nil, conn.NewConn(nil), "v")
	for i := 1; i <= 2; i++ {
		ready, closed, retry := c.pingState()
		if ready || closed || retry != i {
			t.Fatalf("pingState() = ready:%v closed:%v retry:%d, want false,false,%d", ready, closed, retry, i)
		}
	}
	c.setTunnel(&nps_mux.Mux{})
	ready, closed, retry := c.pingState()
	if !ready || closed || retry != 0 {
		t.Fatalf("pingState() after tunnel restored = ready:%v closed:%v retry:%d, want true,false,0", ready, closed, retry)
	}
}
