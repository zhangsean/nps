//go:build !windows
// +build !windows

package nps_mux

import (
	"net"
	"syscall"
	"testing"
)

func tcpConnNonblocking(t *testing.T, c net.Conn) bool {
	t.Helper()
	sc, ok := c.(syscall.Conn)
	if !ok {
		t.Fatalf("conn %T does not implement syscall.Conn", c)
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn error: %v", err)
	}
	var nonblocking bool
	if err := raw.Control(func(fd uintptr) {
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFL, 0)
		if errno != 0 {
			t.Fatalf("fcntl F_GETFL error: %v", errno)
		}
		nonblocking = flags&syscall.O_NONBLOCK != 0
	}); err != nil {
		t.Fatalf("RawConn Control error: %v", err)
	}
	return nonblocking
}

func TestNewMuxKeepsTCPConnNonblocking(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	clientConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()
	serverConn := <-accepted
	if serverConn == nil {
		t.Fatal("failed to accept connection")
	}
	if !tcpConnNonblocking(t, serverConn) {
		t.Fatal("accepted TCP connection should be nonblocking before NewMux")
	}

	mux := NewMux(serverConn, "tcp", 60)
	defer func() { _ = mux.Close() }()

	if !tcpConnNonblocking(t, serverConn) {
		t.Fatal("NewMux switched the original TCP connection to blocking mode; Close/SetDeadline can no longer interrupt mux reads")
	}
	if _, err := sysGetSock(serverConn); err != nil {
		t.Fatalf("sysGetSock error: %v", err)
	}
	if !tcpConnNonblocking(t, serverConn) {
		t.Fatal("sysGetSock switched the original TCP connection to blocking mode")
	}
}
