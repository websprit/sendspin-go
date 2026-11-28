// ABOUTME: Tests for 40-byte UDP 4-timestamp sync wire format, loopback exchange, and fast heartbeat timeout
package sendspin

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
	"github.com/gorilla/websocket"
)

func TestUDPSyncPacket_GoldenWireVector(t *testing.T) {
	// Shared cross-language golden vector verified identically in sendspin-cpp test_udp_time_sync.cpp.
	pkt := UDPSyncPacket{
		Version:    1,
		Flags:      UDPSyncFlagResponse | UDPSyncFlagHeartbeat,
		DeviceHash: 0x12345678,
		Seq:        42,
		T1Us:       1_000_000,
		T2Us:       5_000_100,
		T3Us:       5_000_150,
	}
	wire := EncodeUDPSyncPacket(pkt)

	const wantHex = "55475359" + // magic "UGSY"
		"0001" + // version 1
		"0003" + // flags Response|Heartbeat
		"12345678" + // device_hash
		"0000002a" + // seq 42
		"00000000000f4240" + // t1_us = 1000000
		"00000000004c4ba4" + // t2_us = 5000100
		"00000000004c4bd6" // t3_us = 5000150
	wantBytes, err := hex.DecodeString(wantHex)
	if err != nil {
		t.Fatalf("decode wantHex: %v", err)
	}
	if !bytes.Equal(wire[:], wantBytes) {
		t.Fatalf("encoded wire = %x, want %x", wire[:], wantBytes)
	}

	decoded, err := DecodeUDPSyncPacket(wire[:])
	if err != nil {
		t.Fatalf("DecodeUDPSyncPacket failed: %v", err)
	}
	if decoded != pkt {
		t.Fatalf("decoded = %+v, want %+v", decoded, pkt)
	}

	// Verify FNV-1a 32-bit matches standard vector ("foobar" -> 0xbf9cf968).
	if got := FNV1a32("foobar"); got != 0xbf9cf968 {
		t.Fatalf("FNV1a32(\"foobar\") = 0x%08x, want 0xbf9cf968", got)
	}
	if got := FNV1a32(""); got != 0x811c9dc5 {
		t.Fatalf("FNV1a32(\"\") = 0x%08x, want 0x811c9dc5", got)
	}

	// Reject malformed packets.
	if _, err := DecodeUDPSyncPacket(wire[:39]); err == nil {
		t.Fatal("short packet unexpectedly decoded")
	}
	badMagic := wire
	badMagic[0] = 0x00
	if _, err := DecodeUDPSyncPacket(badMagic[:]); err == nil {
		t.Fatal("bad magic packet unexpectedly decoded")
	}
}

func TestUDPSyncServer_LoopbackExchangeAndHeartbeatTimeout(t *testing.T) {
	origin := monotonicRawNowUs()
	clockFn := func() int64 { return monotonicRawNowUs() - origin }

	timedOut := make(chan uint32, 4)
	srv, err := startUDPSyncServer(udpSyncServerConfig{
		BindIP:           "127.0.0.1",
		Port:             0,
		ClockMicros:      clockFn,
		HeartbeatTimeout: 120 * time.Millisecond,
		SweepInterval:    25 * time.Millisecond,
		OnTimeout: func(hash uint32) {
			timedOut <- hash
		},
	})
	if err != nil {
		t.Fatalf("startUDPSyncServer failed: %v", err)
	}
	defer srv.Stop()

	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: srv.Port()})
	if err != nil {
		t.Fatalf("DialUDP failed: %v", err)
	}
	defer conn.Close()

	deviceHash := FNV1a32("rk3308-living-left")
	t1 := int64(123_456_789)
	req := EncodeUDPSyncPacket(UDPSyncPacket{
		Version:    UDPSyncVersion,
		Flags:      UDPSyncFlagHeartbeat,
		DeviceHash: deviceHash,
		Seq:        7,
		T1Us:       t1,
	})
	if _, err := conn.Write(req[:]); err != nil {
		t.Fatalf("UDP write failed: %v", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	var respBuf [64]byte
	n, err := conn.Read(respBuf[:])
	if err != nil {
		t.Fatalf("UDP read failed: %v", err)
	}
	if n != UDPSyncPacketSize {
		t.Fatalf("reply size = %d, want %d", n, UDPSyncPacketSize)
	}

	resp, err := DecodeUDPSyncPacket(respBuf[:n])
	if err != nil {
		t.Fatalf("DecodeUDPSyncPacket reply: %v", err)
	}
	if resp.Flags&UDPSyncFlagResponse == 0 {
		t.Fatalf("reply missing response flag: 0x%x", resp.Flags)
	}
	if resp.DeviceHash != deviceHash || resp.Seq != 7 || resp.T1Us != t1 {
		t.Fatalf("reply echo mismatch: %+v", resp)
	}
	if resp.T2Us <= 0 || resp.T3Us < resp.T2Us {
		t.Fatalf("invalid server timestamps: t2=%d t3=%d", resp.T2Us, resp.T3Us)
	}

	// Stop sending heartbeats -> device must expire within timeout window.
	select {
	case expiredHash := <-timedOut:
		if expiredHash != deviceHash {
			t.Fatalf("expired hash = 0x%08x, want 0x%08x", expiredHash, deviceHash)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for UDP heartbeat timeout callback")
	}
}

func TestServer_UDPSyncAdvertisedAndEvictsStalledSpeaker(t *testing.T) {
	srv, err := NewServer(ServerConfig{
		BindIP:              "127.0.0.1",
		Port:                0,
		Name:                "UDP Sync E2E Server",
		Source:              NewTestTone(48000, 2),
		EnableMDNS:          false,
		EnableUDPSync:       true,
		UDPSyncPort:         0,
		UDPHeartbeatTimeout: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	startErr := make(chan error, 1)
	go func() {
		startErr <- srv.Start()
	}()
	defer func() {
		srv.Stop()
		if err := <-startErr; err != nil {
			t.Errorf("Server.Start returned error: %v", err)
		}
	}()

	// Wait for TCP + UDP listeners to bind.
	deadline := time.Now().Add(2 * time.Second)
	for srv.Addr() == nil || srv.UDPSyncPort() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for server listeners")
		}
		time.Sleep(10 * time.Millisecond)
	}

	wsURL := fmt.Sprintf("ws://%s/sendspin", srv.Addr().String())
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket dial failed: %v", err)
	}
	defer wsConn.Close()

	// Connect a second client that does NOT send UDP heartbeats: it must NOT be evicted.
	legacyConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("legacy WebSocket dial failed: %v", err)
	}
	defer legacyConn.Close()

	sendHello := func(c *websocket.Conn, id string) protocol.ServerHello {
		hello := protocol.Message{
			Type: "client/hello",
			Payload: protocol.ClientHello{
				ClientID:       id,
				Name:           id,
				Version:        1,
				SupportedRoles: []string{"player@v1"},
				PlayerV1Support: &protocol.PlayerV1Support{
					SupportedFormats: []protocol.AudioFormat{
						{Codec: "opus", SampleRate: 48000, Channels: 2, BitDepth: 16},
					},
					BufferCapacity: 1 << 20,
				},
			},
		}
		if err := c.WriteJSON(hello); err != nil {
			t.Fatalf("write hello %s: %v", id, err)
		}
		var msg protocol.Message
		if err := c.ReadJSON(&msg); err != nil {
			t.Fatalf("read server/hello %s: %v", id, err)
		}
		if msg.Type != "server/hello" {
			t.Fatalf("first message = %q, want server/hello", msg.Type)
		}
		raw, _ := json.Marshal(msg.Payload)
		var sh protocol.ServerHello
		if err := json.Unmarshal(raw, &sh); err != nil {
			t.Fatalf("unmarshal server/hello: %v", err)
		}
		return sh
	}

	sh := sendHello(wsConn, "rk3308-udp-speaker")
	_ = sendHello(legacyConn, "legacy-ws-speaker")

	if sh.UDPSyncPort != srv.UDPSyncPort() || sh.UDPSyncPort == 0 {
		t.Fatalf("server/hello udp_sync_port = %d, want %d", sh.UDPSyncPort, srv.UDPSyncPort())
	}

	// Send one UDP heartbeat from rk3308-udp-speaker, then go silent to trigger fast eviction.
	udpConn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: sh.UDPSyncPort})
	if err != nil {
		t.Fatalf("DialUDP failed: %v", err)
	}
	defer udpConn.Close()

	req := EncodeUDPSyncPacket(UDPSyncPacket{
		Version:    UDPSyncVersion,
		Flags:      UDPSyncFlagHeartbeat,
		DeviceHash: FNV1a32("rk3308-udp-speaker"),
		Seq:        1,
		T1Us:       1000,
	})
	if _, err := udpConn.Write(req[:]); err != nil {
		t.Fatalf("UDP write failed: %v", err)
	}

	// Wait until rk3308-udp-speaker is evicted while legacy-ws-speaker remains connected.
	evictDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(evictDeadline) {
		clients := srv.Clients()
		hasUDP := false
		hasLegacy := false
		for _, ci := range clients {
			if ci.ID == "rk3308-udp-speaker" {
				hasUDP = true
			}
			if ci.ID == "legacy-ws-speaker" {
				hasLegacy = true
			}
		}
		if !hasUDP && hasLegacy {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected rk3308-udp-speaker evicted and legacy-ws-speaker kept, got clients: %+v", srv.Clients())
}
