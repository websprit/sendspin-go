//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd

// ABOUTME: No-op IP_TOS fallback for non-Unix targets
package sendspin

import "net"

func setUDPSocketTOS(_ *net.UDPConn, _ int) error {
	return nil
}

func setTCPSocketTOS(_ *net.TCPConn, _ int) error {
	return nil
}
