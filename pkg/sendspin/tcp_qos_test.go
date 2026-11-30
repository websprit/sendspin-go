//go:build darwin || linux || freebsd || openbsd || netbsd

package sendspin

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSetTCPSocketTOSAppliesDSCPAF41(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()

	rawClient, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial tcp4: %v", err)
	}
	defer rawClient.Close()
	if srvConn := <-accepted; srvConn != nil {
		defer srvConn.Close()
	}

	tcpConn, ok := rawClient.(*net.TCPConn)
	if !ok {
		t.Fatalf("expected *net.TCPConn, got %T", rawClient)
	}
	if err := setTCPSocketTOS(tcpConn, AudioStreamDSCPAF41); err != nil {
		t.Fatalf("setTCPSocketTOS(0x%X): %v", AudioStreamDSCPAF41, err)
	}

	sc, err := tcpConn.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	var gotTOS int
	var getErr error
	if err := sc.Control(func(fd uintptr) {
		gotTOS, getErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TOS)
	}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	if getErr != nil {
		t.Fatalf("getsockopt IP_TOS: %v", getErr)
	}
	if gotTOS != AudioStreamDSCPAF41 {
		t.Fatalf("IP_TOS = 0x%02X, want 0x%02X (DSCP AF41)", gotTOS, AudioStreamDSCPAF41)
	}
}
