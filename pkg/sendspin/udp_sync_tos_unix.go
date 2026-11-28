//go:build darwin || linux || freebsd || openbsd || netbsd

// ABOUTME: Sets IP_TOS (DSCP EF 0xB8) on UDP sockets on Unix platforms
package sendspin

import (
	"net"

	"golang.org/x/sys/unix"
)

func setUDPSocketTOS(conn *net.UDPConn, tos int) error {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	if err := rawConn.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TOS, tos)
	}); err != nil {
		return err
	}
	return sockErr
}
