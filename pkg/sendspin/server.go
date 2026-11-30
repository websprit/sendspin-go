// ABOUTME: High-level Server API for Sendspin streaming
// ABOUTME: Wraps server components into a simple, user-friendly interface
package sendspin

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/discovery"
	"github.com/Sendspin/sendspin-go/pkg/protocol"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

type ServerConfig struct {
	// BindIP optionally restricts TCP/UDP listeners to a specific local IP
	// (e.g., a Mac USB-Ethernet interface when multi-homed). Empty binds all.
	BindIP string

	// Port to listen on (default: 8927)
	Port int

	// EnableUDPSync enables the dedicated 40-byte UDP 4-timestamp clock sync
	// and fast heartbeat listener (DSCP EF marked).
	EnableUDPSync bool

	// UDPSyncPort is the UDP port for dedicated clock sync when EnableUDPSync
	// is true. 0 lets the OS pick an ephemeral port advertised in server/hello.
	UDPSyncPort int

	// UDPHeartbeatTimeout controls how long a UDP-heartbeat-active speaker may
	// go silent before fast eviction. 0 defaults to DefaultUDPHeartbeatTimeout (3s).
	UDPHeartbeatTimeout time.Duration

	Name string

	// Audio source to stream (required)
	Source AudioSource
	// SourceSpec describes Source in control-plane snapshots.
	SourceSpec SourceSpec
	// SourceFactory opens sources for additional groups and source changes.
	SourceFactory SourceFactory
	// ControlToken protects /api/v1 when non-empty; /sendspin is unaffected.
	ControlToken string
	// MultiroomStore persists desired groups and offline speaker assignments.
	MultiroomStore MultiroomStore
	// LibraryRoots are NAS/local roots exposed through /api/v1/library/tracks.
	LibraryRoots []string
	// LibraryIndex persists NAS/local library metadata when non-empty.
	LibraryIndex string
	// SecureIdentityPath persists the opt-in encrypted transport server
	// identity. Empty preserves the existing plaintext /sendspin path.
	SecureIdentityPath string
	// TrustedDevicesPath persists observed native clients for /api/v1/security.
	TrustedDevicesPath string
	// TrustedDeviceStore optionally injects trusted-device persistence. If nil
	// and TrustedDevicesPath is set, a JSON store is created at that path.
	TrustedDeviceStore TrustedDeviceStore

	// EnableMDNS enables mDNS service advertisement (default: true)
	EnableMDNS bool

	Debug bool

	// DiscoverClients enables server-initiated discovery: browse for
	// clients advertising _sendspin._tcp and dial out to them.
	// See https://www.sendspin-audio.com/spec/ — "server-initiated" mode.
	DiscoverClients bool

	// SupportedRoles lists the role families this server activates.
	// When nil, defaults to ["player", "metadata"] for backward compat.
	// Roles registered via Group.RegisterRole are also activated
	// regardless of this list.
	SupportedRoles []string

	// SlowClientMaxConsecutiveDrops controls how many consecutive send-buffer-full
	// audio ticks trigger eviction of a stalled client. 0 uses
	// DefaultSlowClientMaxConsecutiveDrops (150 = 3s); negative disables eviction.
	SlowClientMaxConsecutiveDrops int
}

type Server struct {
	config   ServerConfig
	serverID string

	upgrader websocket.Upgrader

	httpServer *http.Server
	mux        *http.ServeMux
	boundAddr  atomic.Pointer[net.TCPAddr]

	clients        map[string]*ServerClient
	clientsMu      sync.RWMutex
	defaultGroup   *Group
	defaultRuntime *groupRuntime
	runtimesMu     sync.RWMutex
	runtimes       map[string]*groupRuntime
	topologyMu     sync.RWMutex
	multiroom      *serverMultiroomCoordinator

	clockOriginUs int64 // CLOCK_MONOTONIC_RAW / CLOCK_UPTIME_RAW microseconds origin
	udpSync       *udpSyncServer
	udpSyncPort   atomic.Int32

	mdnsManager *discovery.Manager

	// server-initiated discovery dialer cancel
	dialerCancel context.CancelFunc

	stopChan   chan struct{}
	stopOnce   sync.Once
	shutdownMu sync.RWMutex
	isShutdown bool
	wg         sync.WaitGroup
}

type ClientInfo struct {
	ID      string
	Name    string
	GroupID string
	State   string
	Volume  int
	Muted   bool
	Codec   string
}

func NewServer(config ServerConfig) (*Server, error) {
	// Port == 0 is honored as "let the OS pick an ephemeral port". The
	// CLI / config-file layers supply 8927 as the documented default
	// before reaching this point; library callers that omit Port get
	// ephemeral binding (and can read it back via Server.Addr after
	// Start). This is the substitution-free behavior tests rely on for
	// flake-free Port: 0 binding.
	if config.Name == "" {
		config.Name = "Sendspin Server"
	}
	if config.Source == nil {
		return nil, fmt.Errorf("audio source is required")
	}
	serverID := uuid.New().String()
	if config.SecureIdentityPath != "" {
		identity, err := protocol.LoadOrCreateServerIdentity(config.SecureIdentityPath)
		if err != nil {
			return nil, fmt.Errorf("load secure server identity: %w", err)
		}
		serverID = identity.ServerID
	}
	if config.SupportedRoles == nil {
		config.SupportedRoles = []string{"player", "metadata", "controller", "artwork", "visualizer", "color"}
	}
	if config.TrustedDeviceStore == nil && config.TrustedDevicesPath != "" {
		config.TrustedDeviceStore = NewJSONTrustedDeviceStore(config.TrustedDevicesPath)
	}

	mux := http.NewServeMux()

	s := &Server{
		config:   config,
		serverID: serverID,
		mux:      mux,
		upgrader: websocket.Upgrader{
			CheckOrigin: sameOriginOrNativeClient,
		},
		clients:       make(map[string]*ServerClient),
		runtimes:      make(map[string]*groupRuntime),
		clockOriginUs: monotonicRawNowUs(),
		stopChan:      make(chan struct{}),
	}

	state := NewMultiroomCoordinator(MultiroomConfig{
		DefaultGroupID: s.serverID, DefaultGroupName: "Default",
	}).(*multiroomCoordinator)
	state.groups[s.serverID] = multiroomGroupState{ID: s.serverID, Name: "Default", Source: config.SourceSpec, PlaybackState: "playing", Members: make(map[string]struct{}), DSP: DSPSpec{}}
	if config.MultiroomStore != nil {
		stored, err := config.MultiroomStore.Load(context.Background())
		if err != nil {
			return nil, fmt.Errorf("load multiroom state: %w", err)
		}
		if len(stored.Groups) != 0 {
			if err := state.restoreSnapshot(stored); err != nil {
				return nil, fmt.Errorf("restore multiroom state: %w", err)
			}
		}
	}
	for id, groupSpec := range state.snapshotLocked().Groups {
		var source AudioSource
		if id == state.defaultGroupID {
			source = config.Source
			if groupSpec.Source != (SourceSpec{}) && groupSpec.Source != config.SourceSpec && config.SourceFactory != nil {
				persistedSource, err := config.SourceFactory(context.Background(), groupSpec.Source)
				if err != nil {
					return nil, fmt.Errorf("restore default group source: %w", err)
				}
				_ = source.Close()
				source = persistedSource
			}
		} else {
			if config.SourceFactory == nil {
				return nil, fmt.Errorf("restore group %q: %w", id, ErrSourceFactoryUnavailable)
			}
			var err error
			source, err = config.SourceFactory(context.Background(), groupSpec.Source)
			if err != nil {
				return nil, fmt.Errorf("restore group %q source: %w", id, err)
			}
		}
		if groupSpec.PositionMS > 0 {
			seekable, ok := source.(SeekableAudioSource)
			if !ok {
				_ = source.Close()
				return nil, fmt.Errorf("restore group %q: source does not support seeking", id)
			}
			if _, err := seekable.SeekMS(groupSpec.PositionMS); err != nil {
				_ = source.Close()
				return nil, fmt.Errorf("restore group %q position: %w", id, err)
			}
		}
		runtime := newGroupRuntime(id, groupSpec.Name, groupSpec.Source, source, s.getClockMicros, s.controllerConfig(id, groupSpec.Playlist))
		runtime.slowClientMaxDrops = s.slowClientMaxDrops()
		runtime.setDSP(groupSpec.DSP)
		runtime.group.SetPlaybackState(groupSpec.PlaybackState)
		s.runtimes[id] = runtime
	}
	s.defaultRuntime = s.runtimes[state.defaultGroupID]
	s.defaultGroup = s.defaultRuntime.group
	s.multiroom = &serverMultiroomCoordinator{server: s, state: state, sourceFactory: config.SourceFactory, store: config.MultiroomStore}
	if snapshot, err := s.multiroom.state.Snapshot(context.Background()); err == nil {
		s.multiroom.syncPreloads(context.Background(), snapshot)
	}

	return s, nil
}

func (s *Server) Start() error {
	log.Printf("Server starting: %s (ID: %s)", s.config.Name, s.serverID)
	log.Printf("Audio source: %dHz/%dbit/%dch",
		s.defaultRuntime.source.SampleRate(),
		DefaultBitDepth,
		s.defaultRuntime.source.Channels())

	if s.config.EnableMDNS {
		authMode := "none"
		if s.config.ControlToken != "" {
			authMode = "bearer"
		}
		s.mdnsManager = discovery.NewManager(discovery.Config{
			ServiceName: s.config.Name,
			Port:        s.config.Port,
			ServerMode:  true,
			TXT:         []string{"api=/api/v1", "api_version=1", "server_id=" + s.serverID, "auth=" + authMode},
		})

		if err := s.mdnsManager.Advertise(); err != nil {
			log.Printf("Failed to start mDNS advertisement: %v", err)
		} else {
			log.Printf("mDNS advertisement started")
		}
	}

	if s.config.DiscoverClients {
		if s.mdnsManager == nil {
			// If mDNS isn't running for advertising, start a manager just for browsing.
			s.mdnsManager = discovery.NewManager(discovery.Config{
				ServiceName: s.config.Name,
				Port:        s.config.Port,
				ServerMode:  true,
			})
		}

		if err := s.mdnsManager.BrowseClients(); err != nil {
			log.Printf("Failed to start client discovery: %v", err)
		} else {
			log.Printf("Browsing for clients advertising _sendspin._tcp")

			dialCtx, cancel := context.WithCancel(context.Background())
			s.dialerCancel = cancel

			dialer := newClientDialer(s.mdnsManager.Clients(), func(ctx context.Context, info *discovery.ClientInfo) error {
				return dialAndHandle(ctx, info, s.handleConnection)
			})

			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				dialer.run(dialCtx)
			}()
		}
	}

	s.mux.HandleFunc("/sendspin", s.handleWebSocket)
	registerControlAPIWithSecurityStore(s.mux, s.multiroom, s.config.ControlToken, s.config.TrustedDeviceStore, NewLibraryWithIndex(s.config.LibraryRoots, s.config.LibraryIndex))
	s.mux.Handle("/", NewServerUIHandler())

	if s.config.EnableUDPSync {
		udpSrv, err := startUDPSyncServer(udpSyncServerConfig{
			BindIP:           s.config.BindIP,
			Port:             s.config.UDPSyncPort,
			ClockMicros:      s.getClockMicros,
			HeartbeatTimeout: s.config.UDPHeartbeatTimeout,
			OnTimeout:        s.evictClientByDeviceHash,
			Debug:            s.config.Debug,
		})
		if err != nil {
			return fmt.Errorf("start UDP sync server: %w", err)
		}
		s.udpSync = udpSrv
		s.udpSyncPort.Store(int32(udpSrv.Port()))
		log.Printf("UDP time sync listening on %s (DSCP EF 0x%02X)", udpSrv.Addr(), UDPSyncDSCPEF)
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.streamAudio()
	}()

	addr := fmt.Sprintf("%s:%d", s.config.BindIP, s.config.Port)

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		if s.udpSync != nil {
			s.udpSync.Stop()
			s.udpSyncPort.Store(0)
		}
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	tcpAddr, _ := listener.Addr().(*net.TCPAddr)
	s.boundAddr.Store(tcpAddr)
	log.Printf("WebSocket server listening on %s", listener.Addr())

	s.httpServer = &http.Server{
		Handler: s.mux,
	}

	errChan := make(chan error, 1)
	go func() {
		if err := s.httpServer.Serve(listener); err != http.ErrServerClosed {
			errChan <- err
		}
	}()

	select {
	case <-s.stopChan:
		log.Printf("Server shutting down...")
	case err := <-errChan:
		log.Printf("HTTP server error: %v", err)
		return err
	}

	s.shutdownMu.Lock()
	s.isShutdown = true
	s.shutdownMu.Unlock()

	// Cancel in-flight client dials before stopping mDNS so they observe
	// context cancellation ahead of the discovery channel closing.
	if s.dialerCancel != nil {
		s.dialerCancel()
	}

	if s.mdnsManager != nil {
		s.mdnsManager.Stop()
	}

	if s.udpSync != nil {
		s.udpSync.Stop()
		s.udpSyncPort.Store(0)
	}

	// Notify active players with stream/end and close hijacked WebSocket
	// connections before waiting on clientWriter goroutines. net/http's
	// Server.Shutdown does not close hijacked connections, so without this
	// speakers would drain into DAC underruns and Server.Start would block
	// indefinitely on s.wg.Wait().
	s.clientsMu.RLock()
	activeClients := make([]*ServerClient, 0, len(s.clients))
	for _, c := range s.clients {
		activeClients = append(activeClients, c)
	}
	s.clientsMu.RUnlock()
	if len(activeClients) > 0 {
		for _, c := range activeClients {
			if c.HasRole("player") && c.Codec() != "" {
				_ = c.Send("stream/end", protocol.StreamEnd{Roles: []string{"player"}})
			}
		}
		time.Sleep(50 * time.Millisecond)
		for _, c := range activeClients {
			c.Close()
			if c.conn != nil {
				_ = c.conn.Close()
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := s.httpServer.Shutdown(ctx); err != nil {
		log.Printf("HTTP server shutdown error: %v", err)
	}

	s.runtimesMu.Lock()
	for id, runtime := range s.runtimes {
		if err := runtime.Close(); err != nil {
			log.Printf("Error closing audio source for group %s: %v", id, err)
		}
	}
	clear(s.runtimes)
	s.runtimesMu.Unlock()

	s.wg.Wait()
	log.Printf("Server stopped cleanly")

	return nil
}

func (s *Server) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopChan)
	})
}

// getClockMicros returns server uptime in microseconds backed by a raw
// monotonic clock (CLOCK_MONOTONIC_RAW on Linux, CLOCK_UPTIME_RAW on macOS)
// that is immune to NTP/adjtime frequency slewing.
func (s *Server) getClockMicros() int64 {
	return monotonicRawNowUs() - s.clockOriginUs
}

func (s *Server) slowClientMaxDrops() int {
	if s.config.SlowClientMaxConsecutiveDrops < 0 {
		return 0
	}
	if s.config.SlowClientMaxConsecutiveDrops == 0 {
		return DefaultSlowClientMaxConsecutiveDrops
	}
	return s.config.SlowClientMaxConsecutiveDrops
}

// UDPSyncPort returns the active UDP 4-timestamp sync port, or 0 if disabled.
func (s *Server) UDPSyncPort() int {
	return int(s.udpSyncPort.Load())
}

func (s *Server) evictClientByDeviceHash(deviceHash uint32) {
	s.clientsMu.RLock()
	var targets []*ServerClient
	for _, c := range s.clients {
		if FNV1a32(c.ID()) == deviceHash {
			targets = append(targets, c)
		}
	}
	s.clientsMu.RUnlock()
	for _, c := range targets {
		c.evictSlowClient("UDP heartbeat timeout")
	}
}

// Group returns the default playback group for backward compatibility.
// Multi-group callers should use Multiroom instead.
func (s *Server) Group() *Group {
	return s.defaultGroup
}

// Multiroom returns the server's topology and group control surface.
func (s *Server) Multiroom() MultiroomCoordinator { return s.multiroom }

// Addr returns the network address the server is listening on, or nil if
// Start has not yet bound a listener. Useful in tests that configure
// Port: 0 (OS-assigned ephemeral port) and need to know the actual port
// after Start runs.
func (s *Server) Addr() net.Addr {
	if a := s.boundAddr.Load(); a != nil {
		return a
	}
	return nil
}

func (s *Server) Clients() []ClientInfo {
	s.clientsMu.RLock()
	defer s.clientsMu.RUnlock()

	clients := make([]ClientInfo, 0, len(s.clients))
	for _, c := range s.clients {
		clients = append(clients, ClientInfo{
			ID:      c.ID(),
			Name:    c.Name(),
			GroupID: c.GroupID(),
			State:   c.State(),
			Volume:  c.Volume(),
			Muted:   c.Muted(),
			Codec:   c.Codec(),
		})
	}

	return clients
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket upgrade error: %v", err)
		return
	}

	log.Printf("New WebSocket connection from %s", r.RemoteAddr)
	s.handleConnection(conn)
}

// handleConnection serves one client connection until it closes. The returned
// retry flag is true only when the client left with a "restart" goodbye,
// signalling that a server-dialed client should be re-dialed; it is ignored
// for client-initiated connections.
// AudioStreamDSCPAF41 maps to DSCP AF41 (34 << 2 = 0x88 -> WMM AC_VI video/media queue),
// forming a 3-tier Wi-Fi QoS ladder: UDP clock sync (AC_VO) > Audio TCP stream (AC_VI) > Best-effort (AC_BE).
const AudioStreamDSCPAF41 = 0x88

func (s *Server) handleConnection(conn *websocket.Conn) (retry bool) {
	defer conn.Close()
	conn.SetReadLimit(1 << 20) // 1MB
	// Keep per-client TCP send buffer bounded (~16 KB, ~0.5s of 256 kbps Opus) so a
	// stalled Wi-Fi speaker surfaces backpressure to WriteMessage/sendChan quickly
	// instead of silently queueing hundreds of KB in the kernel socket buffer.
	// Also mark the audio stream DSCP AF41 (WMM AC_VI) and enable TCP keepalive.
	if tcpConn, ok := conn.NetConn().(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
		_ = tcpConn.SetWriteBuffer(16 * 1024)
		_ = tcpConn.SetKeepAlive(true)
		_ = tcpConn.SetKeepAlivePeriod(10 * time.Second)
		_ = setTCPSocketTOS(tcpConn, AudioStreamDSCPAF41)
	}

	s.shutdownMu.RLock()
	if s.isShutdown {
		s.shutdownMu.RUnlock()
		log.Printf("Rejecting connection during shutdown")
		return
	}
	s.shutdownMu.RUnlock()

	_, data, err := conn.ReadMessage()
	if err != nil {
		log.Printf("Error reading hello: %v", err)
		return
	}

	var msg protocol.Message
	if err := json.Unmarshal(data, &msg); err != nil {
		log.Printf("Error unmarshaling message: %v", err)
		return
	}

	if msg.Type != "client/hello" {
		log.Printf("Expected client/hello, got %s", msg.Type)
		return
	}

	helloData, err := json.Marshal(msg.Payload)
	if err != nil {
		log.Printf("Error marshaling hello payload: %v", err)
		return
	}

	var hello protocol.ClientHello
	if err := json.Unmarshal(helloData, &hello); err != nil {
		log.Printf("Error unmarshaling client hello: %v", err)
		return
	}

	if hello.ClientID == "" || hello.Name == "" {
		log.Printf("Client hello missing required fields")
		return
	}
	if len(hello.ClientID) > 256 || len(hello.Name) > 256 || len(hello.SupportedRoles) > 20 {
		log.Printf("Client hello fields exceed size limits")
		return
	}

	log.Printf("Client hello: %s (ID: %s, Roles: %v)", hello.Name, hello.ClientID, hello.SupportedRoles)
	s.rememberTrustedDevice(hello)

	c := &ServerClient{
		id:                hello.ClientID,
		name:              hello.Name,
		conn:              conn,
		roles:             hello.SupportedRoles,
		capabilities:      hello.PlayerV1Support,
		artworkChannels:   artworkChannelsFromHello(hello),
		visualizerSupport: visualizerSupportFromHello(hello),
		state:             "synchronized",
		volume:            100,
		muted:             false,
		netMonitor:        newClientNetworkMonitor(),
		sendChan:          make(chan interface{}, 100),
		done:              make(chan struct{}),
	}

	s.clientsMu.Lock()
	if _, exists := s.clients[hello.ClientID]; exists {
		s.clientsMu.Unlock()
		log.Printf("Client ID %s already connected, rejecting duplicate", hello.ClientID)
		return
	}
	s.clients[c.id] = c
	s.clientsMu.Unlock()

	defer func() {
		s.removeClient(c)
		log.Printf("Client disconnected: %s", c.name)
	}()

	activeRoles := s.activateRoles(hello.SupportedRoles)
	serverHello := protocol.ServerHello{
		ServerID:         s.serverID,
		Name:             s.config.Name,
		Version:          ProtocolVersion,
		ActiveRoles:      activeRoles,
		ConnectionReason: "playback",
		UDPSyncPort:      s.UDPSyncPort(),
	}

	if err := c.Send("server/hello", serverHello); err != nil {
		log.Printf("Error sending server hello: %v", err)
		return
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.clientWriter(c)
	}()

	// Add to group AFTER server/hello and writer start so that:
	// 1. server/hello is the first message the client receives
	// 2. The writer goroutine is running to deliver group/update
	//    (from addClient) and role-dispatched messages (stream/start,
	//    server/state) via sendChan.
	runtime := s.multiroom.connectClient(c)
	transitionClientGroup(c, runtime.group.ID(), false)
	runtime.group.addClient(c)

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("WebSocket error: %v", err)
			}
			break
		}

		s.handleClientMessage(c, data)
	}

	// Once the connection has closed, a "restart" goodbye means the client
	// intends to return — signal the dialer to re-dial. Any other reason (or
	// none) leaves retry false so the client stays latched / not re-dialed.
	return c.GoodbyeReason() == goodbyeReasonRestart
}

func (s *Server) rememberTrustedDevice(hello protocol.ClientHello) {
	if s.config.TrustedDeviceStore == nil {
		return
	}
	now := time.Now().UTC()
	if err := s.config.TrustedDeviceStore.TrustDevice(context.Background(), TrustedDevice{
		ClientID:   hello.ClientID,
		Name:       hello.Name,
		TrustLevel: "native",
		CreatedAt:  now,
		LastSeenAt: now,
	}); err != nil {
		log.Printf("Failed to persist trusted device %s: %v", hello.ClientID, err)
	}
}

func (s *Server) clientWriter(c *ServerClient) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	const writeDeadline = 4 * time.Second

	for {
		select {
		case msg := <-c.sendChan:
			switch v := msg.(type) {
			case []byte:
				writeStart := time.Now()
				c.beginBinaryWrite(writeStart)
				c.conn.SetWriteDeadline(writeStart.Add(writeDeadline))
				err := c.conn.WriteMessage(websocket.BinaryMessage, v)
				c.endBinaryWrite(writeStart)
				if err != nil {
					c.evictSlowClient(fmt.Sprintf("websocket binary write failed: %v", err))
					return
				}
			default:
				data, err := json.Marshal(v)
				if err != nil {
					continue
				}
				c.conn.SetWriteDeadline(time.Now().Add(writeDeadline))
				if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
					c.evictSlowClient(fmt.Sprintf("websocket text write failed: %v", err))
					return
				}
			}

		case <-ticker.C:
			if err := c.conn.WriteControl(websocket.PingMessage, []byte{}, time.Now().Add(writeDeadline)); err != nil {
				c.evictSlowClient(fmt.Sprintf("websocket ping write failed: %v", err))
				return
			}

		case <-c.done:
			return
		}
	}
}

func (s *Server) removeClient(c *ServerClient) {
	s.clientsMu.Lock()
	delete(s.clients, c.id)
	s.clientsMu.Unlock()
	if s.udpSync != nil {
		s.udpSync.ForgetDevice(FNV1a32(c.id))
	}
	s.multiroom.disconnectClient(c)
	resetClientStream(c)

	c.Close()
}

func (s *Server) runtimeForClient(c *ServerClient) *groupRuntime {
	groupID := c.GroupID()
	s.runtimesMu.RLock()
	defer s.runtimesMu.RUnlock()
	return s.runtimes[groupID]
}

func (s *Server) controllerConfig(groupID string, playlist *PlaylistSpec) *ControllerConfig {
	commands := []string{"play", "pause", "stop", "volume", "volume_relative", "mute", "unmute", "toggle_mute", "seek", "seek_relative", "switch"}
	repeat := "off"
	shuffle := false
	volume := 0
	muted := false
	positionMS := int64(0)
	if playlist != nil {
		commands = append(commands, "next", "previous", "repeat_off", "repeat_one", "repeat_all", "shuffle", "unshuffle")
		repeat = playlist.Repeat
		shuffle = playlist.Shuffle
	}
	if s.multiroom != nil && s.multiroom.state != nil {
		s.multiroom.state.mu.Lock()
		if group, ok := s.multiroom.state.groups[groupID]; ok {
			volume = group.Volume
			muted = group.Muted
			positionMS = group.PositionMS
		}
		s.multiroom.state.mu.Unlock()
	}
	return &ControllerConfig{
		SupportedCommands: commands,
		Volume:            volume,
		Muted:             muted,
		PositionMS:        positionMS,
		Repeat:            repeat,
		Shuffle:           shuffle,
		ClockMicros:       s.getClockMicros,
		OnControllerCommand: func(client *ServerClient, command protocol.ControllerCommand) {
			if command.Command == string(PlaybackControlSwitch) {
				if _, err := s.multiroom.SwitchSpeakerGroup(context.Background(), client.ID()); err != nil {
					log.Printf("Client %s switch group failed: %v", client.ID(), err)
				}
				return
			}
			if _, err := s.multiroom.Apply(context.Background(), MultiroomCommand{
				Type:           MultiroomCommandControlPlayback,
				GroupID:        groupID,
				Control:        PlaybackControl(command.Command),
				PositionMS:     command.PositionMS,
				Volume:         command.Volume,
				VolumeRelative: command.VolumeRelative,
			}); err != nil {
				log.Printf("Group %s controller command %q failed: %v", groupID, command.Command, err)
			}
		},
	}
}

// activateRoles filters a client's advertised role list down to the roles
// this server supports (via config + registered GroupRoles), keeping only
// the first version of each role family so "player@v1" wins over a later
// "player@v2" entry in the same hello.
func (s *Server) activateRoles(supportedRoles []string) []string {
	// Build the set of role families this server supports.
	allowed := make(map[string]bool)
	for _, family := range s.config.SupportedRoles {
		allowed[family] = true
	}

	// Roles registered on the Group are also allowed.
	if s.defaultGroup != nil {
		s.defaultGroup.mu.RLock()
		for family := range s.defaultGroup.roles {
			allowed[family] = true
		}
		s.defaultGroup.mu.RUnlock()
	}

	seen := make(map[string]bool)
	result := make([]string, 0, len(supportedRoles))

	for _, role := range supportedRoles {
		family := role
		if idx := strings.Index(role, "@"); idx > 0 {
			family = role[:idx]
		}

		if seen[family] {
			continue
		}

		if allowed[family] {
			seen[family] = true
			result = append(result, role)
		}
	}

	return result
}
