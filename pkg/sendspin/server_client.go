// ABOUTME: ServerClient represents one accepted connection on a sendspin Server
// ABOUTME: Exposes ID/Name/Roles/Send surface for the Group/GroupRole layer
package sendspin

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/audio"
	"github.com/Sendspin/sendspin-go/pkg/audio/encode"
	"github.com/Sendspin/sendspin-go/pkg/protocol"
	"github.com/gorilla/websocket"
)

// ServerClient represents one accepted WebSocket connection on a Server.
// It owns the client's negotiated roles, capabilities, playback state,
// per-codec encoder state, and the outbound send channel.
//
// Exposed accessors (ID, Name, Roles, HasRole, Send, SendBinary) are the
// stable surface the future Group/GroupRole layer depends on. Internal
// fields remain unexported so the server package can mutate them through
// the mutex without leaking that detail to callers.
type ServerClient struct {
	id           string
	name         string
	conn         *websocket.Conn
	roles        []string
	capabilities *protocol.PlayerV1Support

	state             string
	volume            int
	muted             bool
	staticDelayMS     int
	channelRole       string
	supportedCommands []string
	unavailable       bool

	goodbyeReason   string // reason from the last client/goodbye, if any
	groupID         string
	groupGeneration uint64

	codec                string
	streamChannels       int
	opusEncoder          *encode.OpusEncoder
	flacEncoder          *encode.FLACEncoder
	resampler            *audio.Resampler // non-nil only when source rate != 48kHz
	bufferTracker        *BufferTracker
	netMonitor           *clientNetworkMonitor
	writeStartNano       atomic.Int64
	syncErrorUntilNano   atomic.Int64
	consecutiveSendDrops atomic.Int32
	evictOnce            sync.Once
	evicted              atomic.Bool
	onEvict              func(*ServerClient)

	artworkChannels []protocol.ArtworkChannel
	artworkKey      string

	visualizerSupport       *protocol.VisualizerV1Support
	visualizerStarted       bool
	visualizerLastSent      int64
	visualizerPrevEnergy    float64
	visualizerBufferTracker *BufferTracker

	sendChan chan interface{}
	done     chan struct{}

	mu sync.RWMutex
}

// ID returns the client-supplied unique identifier from client/hello.
func (c *ServerClient) ID() string { return c.id }

// Name returns the human-friendly name from client/hello.
func (c *ServerClient) Name() string { return c.name }

// Roles returns the client's advertised role list as a fresh slice.
// Callers may mutate the returned slice without affecting the ServerClient.
func (c *ServerClient) Roles() []string {
	out := make([]string, len(c.roles))
	copy(out, c.roles)
	return out
}

// HasRole reports whether this client advertised a given role family.
// It matches both exact ("player") and versioned ("player@v1") forms so
// callers can query by family without tracking versions.
func (c *ServerClient) HasRole(role string) bool {
	for _, r := range c.roles {
		if r == role || strings.HasPrefix(r, role+"@") {
			return true
		}
	}
	return false
}

// Send enqueues a typed control message for transmission. Returns an
// error immediately if the client's send buffer is full rather than
// blocking — callers decide whether to drop or disconnect.
//
// A nil return means the message was enqueued, not that it was delivered:
// after the client's writer goroutine has exited (e.g., post-disconnect),
// enqueued messages are dropped silently. Callers should treat this as
// best-effort once they've observed a client leaving.
func (c *ServerClient) Send(msgType string, payload interface{}) error {
	msg := protocol.Message{
		Type:    msgType,
		Payload: payload,
	}
	select {
	case c.sendChan <- msg:
		return nil
	default:
		return fmt.Errorf("client send buffer full")
	}
}

// SendBinary enqueues a raw binary frame (e.g., an audio chunk) for
// transmission. Same non-blocking semantics as Send.
//
// A nil return means the frame was enqueued, not that it was delivered:
// after the client's writer goroutine has exited (e.g., post-disconnect),
// enqueued frames are dropped silently. Callers should treat this as
// best-effort once they've observed a client leaving.
func (c *ServerClient) SendBinary(data []byte) error {
	select {
	case c.sendChan <- data:
		return nil
	default:
		return fmt.Errorf("client send buffer full")
	}
}

// State returns the client's current playback state ("synchronized",
// "playing", "paused"). Safe to call concurrently with state updates.
func (c *ServerClient) State() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state
}

// Volume returns the client's reported volume (0-100). Safe to call
// concurrently with state updates.
func (c *ServerClient) Volume() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.volume
}

// Muted returns the client's mute state. Safe to call concurrently with
// state updates.
func (c *ServerClient) Muted() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.muted
}

func (c *ServerClient) Available() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.unavailable
}

func (c *ServerClient) setAvailable(available bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unavailable = !available
	if available && c.state == "external_source" {
		c.state = "synchronized"
	} else if !available {
		c.state = "external_source"
	}
}

// StaticDelayMS returns the client's reported fixed playback delay in
// milliseconds. Safe to call concurrently with state updates.
func (c *ServerClient) StaticDelayMS() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.staticDelayMS
}

// ChannelRole returns the assigned speaker channel role ("stereo", "left",
// "right", "mono", or empty when default). Safe to call concurrently.
func (c *ServerClient) ChannelRole() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.channelRole
}

// SetChannelRole updates the speaker's configured channel role.
func (c *ServerClient) SetChannelRole(role string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.channelRole = role
}

func (c *ServerClient) recordSendDrop() int {
	return int(c.consecutiveSendDrops.Add(1))
}

func (c *ServerClient) resetSendDrops() {
	if c.consecutiveSendDrops.Load() != 0 {
		c.consecutiveSendDrops.Store(0)
	}
}

func (c *ServerClient) ConsecutiveSendDrops() int {
	return int(c.consecutiveSendDrops.Load())
}

func (c *ServerClient) Evicted() bool {
	return c.evicted.Load()
}

// SendQueueFillPermille returns the current sendChan utilization in permille (0..1000).
func (c *ServerClient) SendQueueFillPermille() int {
	if c == nil || c.sendChan == nil {
		return 0
	}
	capacity := cap(c.sendChan)
	if capacity <= 0 {
		return 0
	}
	fill := (len(c.sendChan) * 1000) / capacity
	if fill > 1000 {
		return 1000
	}
	return fill
}

// beginBinaryWrite marks the start of a blocking WebSocket binary write so the
// streaming loop can observe in-flight TCP stalls before WriteMessage returns.
func (c *ServerClient) beginBinaryWrite(now time.Time) {
	c.writeStartNano.Store(now.UnixNano())
}

// endBinaryWrite clears the in-flight marker and records the completed write sample.
func (c *ServerClient) endBinaryWrite(start time.Time) {
	c.writeStartNano.Store(0)
	if c.netMonitor == nil {
		return
	}
	now := time.Now()
	c.netMonitor.RecordWrite(now, now.Sub(start), len(c.sendChan))
}

// observedWriteLatencyUs returns the larger of the last completed binary write
// duration and any currently in-flight blocked write duration (microseconds).
func (c *ServerClient) observedWriteLatencyUs() int64 {
	var best int64
	if c.netMonitor != nil {
		best = c.netMonitor.LastWriteLatencyUs()
	}
	if startNano := c.writeStartNano.Load(); startNano > 0 {
		inFlightUs := (time.Now().UnixNano() - startNano) / 1000
		if inFlightUs > best {
			best = inFlightUs
		}
	}
	return best
}

// RecordSyncError registers a player-reported sync loss ("error" state) as a
// congestion signal and records a latency penalty for track-boundary play-ahead sizing.
func (c *ServerClient) RecordSyncError() {
	if c == nil {
		return
	}
	now := time.Now()
	c.syncErrorUntilNano.Store(now.Add(2 * time.Second).UnixNano())
	if c.netMonitor != nil {
		c.netMonitor.RecordSyncError(now, 180*time.Millisecond)
	}
}

// ClearSyncError clears the active congestion flag once the player reports synchronized.
func (c *ServerClient) ClearSyncError() {
	if c == nil {
		return
	}
	c.syncErrorUntilNano.Store(0)
}

func (c *ServerClient) hasActiveSyncError() bool {
	if c == nil {
		return false
	}
	until := c.syncErrorUntilNano.Load()
	return until > 0 && time.Now().UnixNano() < until
}

// NetworkStats returns point-in-time outbound link health metrics for this client.
func (c *ServerClient) NetworkStats() ClientNetworkStats {
	if c == nil {
		return ClientNetworkStats{}
	}
	var qLen, qCap int
	if c.sendChan != nil {
		qLen = len(c.sendChan)
		qCap = cap(c.sendChan)
	}
	return c.netMonitor.Snapshot(time.Now(), qLen, qCap)
}

// evictSlowClient non-blockingly disconnects a stalled client whose outbound
// send queue stayed full past the configured drop budget.
func (c *ServerClient) evictSlowClient(reason string) {
	c.evictOnce.Do(func() {
		c.evicted.Store(true)
		log.Printf("Evicting stalled client %s (ID: %s): %s", c.name, c.id, reason)
		onEvict := c.onEvict
		conn := c.conn
		go func() {
			c.Close()
			if conn != nil {
				_ = conn.Close()
			}
			if onEvict != nil {
				onEvict(c)
			}
		}()
	})
}

// BufferCapacityBytes returns the player buffer capacity advertised in
// client/hello. Safe to call concurrently with state updates.
func (c *ServerClient) BufferCapacityBytes() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.capabilities == nil {
		return 0
	}
	return c.capabilities.BufferCapacity
}

// SupportedCommands returns the stable union of the player's hello and state
// command sets. A client/state update may add dynamic commands, but must not
// erase capabilities advertised during negotiation.
func (c *ServerClient) SupportedCommands() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var helloCommands []string
	if c.capabilities != nil {
		helloCommands = c.capabilities.SupportedCommands
	}
	return mergeSupportedCommands(helloCommands, c.supportedCommands)
}

// setGoodbyeReason records the reason from a client/goodbye message.
func (c *ServerClient) setGoodbyeReason(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.goodbyeReason = reason
}

// GoodbyeReason returns the reason from the client's last client/goodbye, or
// the empty string if none was received. Safe to call concurrently.
func (c *ServerClient) GoodbyeReason() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.goodbyeReason
}

// Codec returns the currently-negotiated codec name ("pcm", "opus", "").
// Returns the empty string before stream negotiation completes. Safe to
// call concurrently with state updates.
func (c *ServerClient) Codec() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.codec
}

// GroupID returns the playback group currently owning this connection.
func (c *ServerClient) GroupID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.groupID
}

func (c *ServerClient) setGroupID(groupID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.groupID = groupID
	c.groupGeneration++
}

func (c *ServerClient) groupAssignment() (string, uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.groupID, c.groupGeneration
}

// NewServerClientFromConn wraps an existing WebSocket connection in a
// ServerClient and starts a background writer goroutine. This is the
// entry point for code that accepts its own WebSocket connections
// (e.g., conformance adapters) and wants to use the typed Send/SendBinary
// API without constructing a full Server.
//
// The caller is responsible for reading from the connection; the writer
// goroutine handles outbound messages via Send/SendBinary. Call Close()
// when done to stop the writer and release resources.
func NewServerClientFromConn(conn *websocket.Conn, id, name string, roles []string, capabilities *protocol.PlayerV1Support) *ServerClient {
	c := &ServerClient{
		id:           id,
		name:         name,
		conn:         conn,
		roles:        roles,
		capabilities: capabilities,
		state:        "synchronized",
		volume:       100,
		netMonitor:   newClientNetworkMonitor(),
		sendChan:     make(chan interface{}, 100),
		done:         make(chan struct{}),
	}
	go c.runWriter()
	return c
}

// runWriter drains the sendChan and writes messages to the WebSocket.
// Exits when the done channel is closed (via Close). This is the
// standalone equivalent of Server.clientWriter for ServerClients
// created via NewServerClientFromConn.
func (c *ServerClient) runWriter() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	const writeDeadline = 10 * time.Second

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
					return
				}
			default:
				data, err := json.Marshal(v)
				if err != nil {
					continue
				}
				c.conn.SetWriteDeadline(time.Now().Add(writeDeadline))
				if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
					return
				}
			}

		case <-ticker.C:
			if err := c.conn.WriteControl(websocket.PingMessage, []byte{}, time.Now().Add(10*time.Second)); err != nil {
				return
			}

		case <-c.done:
			return
		}
	}
}

// Close stops the writer goroutine and signals that this ServerClient
// is done. Safe to call multiple times. Does NOT close the underlying
// WebSocket connection — the caller owns that lifecycle.
func (c *ServerClient) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done == nil {
		return
	}
	select {
	case <-c.done:
		// Already closed
	default:
		close(c.done)
	}
}
