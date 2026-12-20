//go:build !windows
// +build !windows

package nps_mux

import (
	"net"
	"syscall"
)

// sysGetSock queries SO_RCVBUF through syscall.RawConn without duplicating the
// descriptor or switching it to blocking mode. Calling (*net.TCPConn).File()
// here would leave the original socket in blocking mode, making Close unable
// to interrupt mux readSession and leaking one OS thread and one dup fd per mux.
func sysGetSock(c net.Conn) (bufferSize int, err error) {
	bufferSize = 5 * 1024 * 1024
	if c == nil {
		return
	}
	sc, ok := c.(syscall.Conn)
	if !ok {
		return
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return bufferSize, nil
	}
	var sockErr error
	controlErr := raw.Control(func(fd uintptr) {
		size, queryErr := syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
		if queryErr != nil {
			sockErr = queryErr
			return
		}
		if size > 0 {
			bufferSize = size
		}
	})
	if controlErr != nil {
		return bufferSize, controlErr
	}
	return bufferSize, sockErr
}
