//go:build darwin || linux || freebsd || openbsd || netbsd

// ABOUTME: Sets IP_TOS / IPV6_TCLASS DSCP markings on UDP and TCP sockets on Unix platforms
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

// setTCPSocketTOS applies a DSCP/TOS marking (e.g. AudioStreamDSCPAF41 = 0x88 -> WMM AC_VI)
// to an active TCP speaker stream socket. Supports both IPv4 and IPv6 sockets best-effort.
func setTCPSocketTOS(conn *net.TCPConn, tos int) error {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	isIPv4 := false
	if addr, ok := conn.RemoteAddr().(*net.TCPAddr); ok && addr.IP != nil && addr.IP.To4() != nil {
		isIPv4 = true
	}
	var sockErr error
	if err := rawConn.Control(func(fd uintptr) {
		if isIPv4 {
			sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TOS, tos)
		} else {
			sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_TCLASS, tos)
			if sockErr != nil {
				// Dual-stack IPv4-mapped IPv6 sockets on some kernels accept IP_TOS instead.
				sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TOS, tos)
			}
		}
	}); err != nil {
		return err
	}
	return sockErr
}
