// ABOUTME: Dedicated 40-byte UDP 4-timestamp clock sync and 1s/3s fast heartbeat service
// ABOUTME: Bypasses WebSocket TCP head-of-line blocking with DSCP EF (0xB8) marking
package sendspin

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"
)

const (
	// UDPSyncPacketSize is the fixed wire length of a UDP 4-timestamp sync packet.
	UDPSyncPacketSize = 40

	// UDPSyncMagic identifies UGREEN/Sendspin UDP sync packets ("UGSY").
	UDPSyncMagic uint32 = 0x55475359

	// UDPSyncVersion is the current binary packet format version.
	UDPSyncVersion uint16 = 1

	// UDPSyncFlagResponse marks a server -> client sync/heartbeat reply.
	UDPSyncFlagResponse uint16 = 1 << 0

	// UDPSyncFlagHeartbeat marks a packet that also refreshes client liveness.
	UDPSyncFlagHeartbeat uint16 = 1 << 1

	// UDPSyncDSCPEF maps to DSCP EF (46 << 2 = 0xB8 -> WMM AC_VO priority queue).
	UDPSyncDSCPEF = 0xB8

	// DefaultUDPHeartbeatTimeout is the maximum silence tolerated after a client
	// starts sending 1s UDP heartbeats before evicting its stale connection.
	DefaultUDPHeartbeatTimeout = 3 * time.Second

	defaultUDPHeartbeatSweepInterval = 500 * time.Millisecond
)

var (
	ErrUDPSyncPacketTooShort = errors.New("udp sync packet must be 40 bytes")
	ErrUDPSyncInvalidMagic   = errors.New("udp sync packet has invalid magic")
	ErrUDPSyncUnsupportedVer = errors.New("udp sync packet has unsupported version")
)

// UDPSyncPacket is the fixed 40-byte big-endian wire packet shared with sendspin-cpp:
//
//	[0..3]   magic       uint32 (0x55475359 "UGSY")
//	[4..5]   version     uint16 (1)
//	[6..7]   flags       uint16 (bit0=response, bit1=heartbeat)
//	[8..11]  device_hash uint32 (FNV-1a 32-bit of client_id)
//	[12..15] seq         uint32
//	[16..23] t1_us       int64  (client transmit raw monotonic us)
//	[24..31] t2_us       int64  (server receive raw monotonic us)
//	[32..39] t3_us       int64  (server transmit raw monotonic us)
type UDPSyncPacket struct {
	Version    uint16
	Flags      uint16
	DeviceHash uint32
	Seq        uint32
	T1Us       int64
	T2Us       int64
	T3Us       int64
}

// FNV1a32 computes the standard 32-bit FNV-1a hash of a client identifier.
// Matches sendspin-cpp's fnv1a_32() byte-for-byte.
func FNV1a32(s string) uint32 {
	const (
		offset32 uint32 = 2166136261
		prime32  uint32 = 16777619
	)
	h := offset32
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= prime32
	}
	return h
}

// EncodeUDPSyncPacket serializes pkt into a 40-byte big-endian buffer.
func EncodeUDPSyncPacket(pkt UDPSyncPacket) [UDPSyncPacketSize]byte {
	var buf [UDPSyncPacketSize]byte
	version := pkt.Version
	if version == 0 {
		version = UDPSyncVersion
	}
	binary.BigEndian.PutUint32(buf[0:4], UDPSyncMagic)
	binary.BigEndian.PutUint16(buf[4:6], version)
	binary.BigEndian.PutUint16(buf[6:8], pkt.Flags)
	binary.BigEndian.PutUint32(buf[8:12], pkt.DeviceHash)
	binary.BigEndian.PutUint32(buf[12:16], pkt.Seq)
	binary.BigEndian.PutUint64(buf[16:24], uint64(pkt.T1Us))
	binary.BigEndian.PutUint64(buf[24:32], uint64(pkt.T2Us))
	binary.BigEndian.PutUint64(buf[32:40], uint64(pkt.T3Us))
	return buf
}

// DecodeUDPSyncPacket parses a 40-byte big-endian wire packet.
func DecodeUDPSyncPacket(data []byte) (UDPSyncPacket, error) {
	if len(data) < UDPSyncPacketSize {
		return UDPSyncPacket{}, ErrUDPSyncPacketTooShort
	}
	if binary.BigEndian.Uint32(data[0:4]) != UDPSyncMagic {
		return UDPSyncPacket{}, ErrUDPSyncInvalidMagic
	}
	version := binary.BigEndian.Uint16(data[4:6])
	if version != UDPSyncVersion {
		return UDPSyncPacket{}, fmt.Errorf("%w: %d", ErrUDPSyncUnsupportedVer, version)
	}
	return UDPSyncPacket{
		Version:    version,
		Flags:      binary.BigEndian.Uint16(data[6:8]),
		DeviceHash: binary.BigEndian.Uint32(data[8:12]),
		Seq:        binary.BigEndian.Uint32(data[12:16]),
		T1Us:       int64(binary.BigEndian.Uint64(data[16:24])),
		T2Us:       int64(binary.BigEndian.Uint64(data[24:32])),
		T3Us:       int64(binary.BigEndian.Uint64(data[32:40])),
	}, nil
}

type udpSyncServerConfig struct {
	BindIP           string
	Port             int
	ClockMicros      func() int64
	HeartbeatTimeout time.Duration
	SweepInterval    time.Duration
	OnTimeout        func(deviceHash uint32)
	Debug            bool
}

type udpSyncServer struct {
	conn             *net.UDPConn
	clockMicros      func() int64
	heartbeatTimeout time.Duration
	sweepInterval    time.Duration
	onTimeout        func(deviceHash uint32)
	debug            bool

	mu         sync.Mutex
	heartbeats map[uint32]int64 // deviceHash -> last seen clockMicros

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func startUDPSyncServer(cfg udpSyncServerConfig) (*udpSyncServer, error) {
	if cfg.ClockMicros == nil {
		return nil, fmt.Errorf("udp sync server requires ClockMicros")
	}
	if cfg.HeartbeatTimeout <= 0 {
		cfg.HeartbeatTimeout = DefaultUDPHeartbeatTimeout
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultUDPHeartbeatSweepInterval
		if cfg.HeartbeatTimeout < cfg.SweepInterval*2 {
			cfg.SweepInterval = cfg.HeartbeatTimeout / 3
			if cfg.SweepInterval < 10*time.Millisecond {
				cfg.SweepInterval = 10 * time.Millisecond
			}
		}
	}

	var bindIP net.IP
	if cfg.BindIP != "" {
		bindIP = net.ParseIP(cfg.BindIP)
		if bindIP == nil {
			return nil, fmt.Errorf("invalid UDP sync bind IP %q", cfg.BindIP)
		}
	}

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: bindIP, Port: cfg.Port})
	if err != nil {
		return nil, fmt.Errorf("listen UDP sync on %s:%d: %w", cfg.BindIP, cfg.Port, err)
	}

	if err := setUDPSocketTOS(conn, UDPSyncDSCPEF); err != nil && cfg.Debug {
		log.Printf("UDP sync IP_TOS DSCP EF (0x%02X) best-effort failed: %v", UDPSyncDSCPEF, err)
	}

	u := &udpSyncServer{
		conn:             conn,
		clockMicros:      cfg.ClockMicros,
		heartbeatTimeout: cfg.HeartbeatTimeout,
		sweepInterval:    cfg.SweepInterval,
		onTimeout:        cfg.OnTimeout,
		debug:            cfg.Debug,
		heartbeats:       make(map[uint32]int64),
		stopCh:           make(chan struct{}),
	}

	u.wg.Add(2)
	go u.serveLoop()
	go u.sweepLoop()
	return u, nil
}

func (u *udpSyncServer) Port() int {
	if u == nil || u.conn == nil {
		return 0
	}
	if addr, ok := u.conn.LocalAddr().(*net.UDPAddr); ok {
		return addr.Port
	}
	return 0
}

func (u *udpSyncServer) Addr() *net.UDPAddr {
	if u == nil || u.conn == nil {
		return nil
	}
	addr, _ := u.conn.LocalAddr().(*net.UDPAddr)
	return addr
}

func (u *udpSyncServer) ForgetDevice(deviceHash uint32) {
	if u == nil {
		return
	}
	u.mu.Lock()
	delete(u.heartbeats, deviceHash)
	u.mu.Unlock()
}

func (u *udpSyncServer) Stop() {
	if u == nil {
		return
	}
	u.stopOnce.Do(func() {
		close(u.stopCh)
		_ = u.conn.Close()
	})
	u.wg.Wait()
}

func (u *udpSyncServer) serveLoop() {
	defer u.wg.Done()
	var buf [128]byte
	for {
		n, remoteAddr, err := u.conn.ReadFromUDP(buf[:])
		if err != nil {
			select {
			case <-u.stopCh:
				return
			default:
				if u.debug {
					log.Printf("UDP sync read error: %v", err)
				}
				continue
			}
		}

		// Capture T2 immediately upon socket return to minimize jitter.
		t2 := u.clockMicros()

		req, err := DecodeUDPSyncPacket(buf[:n])
		if err != nil {
			if u.debug {
				log.Printf("UDP sync invalid packet from %s: %v", remoteAddr, err)
			}
			continue
		}
		// Ignore stray response packets to avoid reflection loops.
		if req.Flags&UDPSyncFlagResponse != 0 {
			continue
		}

		if req.DeviceHash != 0 {
			u.mu.Lock()
			u.heartbeats[req.DeviceHash] = t2
			u.mu.Unlock()
		}

		t3 := u.clockMicros()
		reply := EncodeUDPSyncPacket(UDPSyncPacket{
			Version:    UDPSyncVersion,
			Flags:      req.Flags | UDPSyncFlagResponse,
			DeviceHash: req.DeviceHash,
			Seq:        req.Seq,
			T1Us:       req.T1Us,
			T2Us:       t2,
			T3Us:       t3,
		})
		if _, err := u.conn.WriteToUDP(reply[:], remoteAddr); err != nil && u.debug {
			log.Printf("UDP sync write error to %s: %v", remoteAddr, err)
		}
	}
}

func (u *udpSyncServer) sweepLoop() {
	defer u.wg.Done()
	ticker := time.NewTicker(u.sweepInterval)
	defer ticker.Stop()

	timeoutUs := u.heartbeatTimeout.Microseconds()
	for {
		select {
		case <-u.stopCh:
			return
		case <-ticker.C:
			nowUs := u.clockMicros()
			var expired []uint32
			u.mu.Lock()
			for hash, lastSeenUs := range u.heartbeats {
				if nowUs-lastSeenUs > timeoutUs {
					expired = append(expired, hash)
					delete(u.heartbeats, hash)
				}
			}
			u.mu.Unlock()

			if u.onTimeout != nil {
				for _, hash := range expired {
					u.onTimeout(hash)
				}
			}
		}
	}
}
