// ABOUTME: Verifies group-level single-encode Opus fan-out, adaptive bitrate, slow client eviction, and channel roles
package sendspin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

type countingFakeOpusEncoder struct {
	mu             sync.Mutex
	encodeCalls    int
	bitrate        int
	bitrateHistory []int
	closed         bool
}

func (f *countingFakeOpusEncoder) Encode(pcm []int16) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.encodeCalls++
	return []byte{0xAA, 0xBB, byte(f.encodeCalls), byte(f.bitrate / 1000)}, nil
}

func (f *countingFakeOpusEncoder) SetBitrate(bitrate int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bitrate = bitrate
	f.bitrateHistory = append(f.bitrateHistory, bitrate)
	return nil
}

func (f *countingFakeOpusEncoder) Bitrate() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bitrate
}

func (f *countingFakeOpusEncoder) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *countingFakeOpusEncoder) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.encodeCalls
}

func newTestOpusClient(id, groupID string, chanCap int) *ServerClient {
	return &ServerClient{
		id:      id,
		name:    id,
		roles:   []string{"player@v1"},
		groupID: groupID,
		capabilities: &protocol.PlayerV1Support{
			SupportedFormats: []protocol.AudioFormat{
				{Codec: "opus", SampleRate: 48000, Channels: 2, BitDepth: 16},
			},
			BufferCapacity:    1 << 20,
			SupportedCommands: []string{"volume", "mute", "set_static_delay", "set_channel_role"},
		},
		state:    "synchronized",
		volume:   100,
		sendChan: make(chan interface{}, chanCap),
		done:     make(chan struct{}),
	}
}

func waitClientCodec(t *testing.T, c *ServerClient, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Codec() == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("client %s codec = %q after waiting, want %q", c.ID(), c.Codec(), want)
}

func waitForMessageType(t *testing.T, c *ServerClient, msgType string) protocol.Message {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case raw := <-c.sendChan:
			if msg, ok := raw.(protocol.Message); ok && msg.Type == msgType {
				return msg
			}
		case <-timer.C:
			t.Fatalf("client %s timed out waiting for message type %q", c.ID(), msgType)
		}
	}
}

func drainControlMessages(c *ServerClient) {
	for {
		select {
		case <-c.sendChan:
		default:
			return
		}
	}
}

func fillSendChan(c *ServerClient) {
	for {
		select {
		case c.sendChan <- []byte{0x00}:
		default:
			return
		}
	}
}

func TestSharedOpusFanout_SixSpeakersSingleEncodeZeroCopy(t *testing.T) {
	source := NewTestTone(48000, 2)
	fakeEnc := &countingFakeOpusEncoder{bitrate: OpusBitrateStereoPair}
	rt := newGroupRuntime("g1", "Living Room", SourceSpec{Kind: "testtone"}, source, func() int64 { return 1_000_000 }, nil)
	defer rt.Close()

	rt.sharedOpus = newSharedOpusPool(func(sampleRate, channels, chunkSamples int) (opusFrameEncoder, error) {
		return fakeEnc, nil
	})

	clients := make([]*ServerClient, 6)
	for i := range clients {
		c := newTestOpusClient(fmt.Sprintf("spk-%d", i+1), "g1", 32)
		rt.group.addClient(c)
		waitClientCodec(t, c, "opus")
		drainControlMessages(c)
		if c.opusEncoder != nil {
			t.Fatalf("client %s allocated per-client opusEncoder instead of using shared pool", c.ID())
		}
		clients[i] = c
	}

	const ticks = 10
	for tick := 0; tick < ticks; tick++ {
		rt.streamAt(int64(tick)*20_000, false)
	}

	if got := fakeEnc.calls(); got != ticks {
		t.Fatalf("Encode() called %d times for 6 speakers over %d ticks, want %d (single encode per tick)", got, ticks, ticks)
	}
	if got := fakeEnc.Bitrate(); got != OpusBitrateStereoMultiroom {
		t.Fatalf("6-speaker bitrate = %d, want %d", got, OpusBitrateStereoMultiroom)
	}

	// Verify every client received all 10 binary chunks and shares the exact same
	// backing byte array pointer per tick (zero-copy fan-out).
	for tick := 0; tick < ticks; tick++ {
		var firstPtr uintptr
		var firstBytes []byte
		for i, c := range clients {
			select {
			case raw := <-c.sendChan:
				chunk, ok := raw.([]byte)
				if !ok {
					t.Fatalf("client %d tick %d got non-binary message %T", i, tick, raw)
				}
				ptr := uintptr(unsafe.Pointer(unsafe.SliceData(chunk)))
				if i == 0 {
					firstPtr = ptr
					firstBytes = chunk
				} else {
					if ptr != firstPtr {
						t.Fatalf("client %d tick %d got copied slice (ptr %x != %x)", i, tick, ptr, firstPtr)
					}
					if !bytes.Equal(chunk, firstBytes) {
						t.Fatalf("client %d tick %d chunk bytes mismatch", i, tick)
					}
				}
			default:
				t.Fatalf("client %d missing audio chunk at tick %d", i, tick)
			}
		}
	}
}

func TestSharedOpusFanout_AdaptiveBitrateAndSlowClientEviction(t *testing.T) {
	source := NewTestTone(48000, 2)
	fakeEnc := &countingFakeOpusEncoder{bitrate: OpusBitrateStereoPair}
	rt := newGroupRuntime("g-adapt", "Adaptive", SourceSpec{Kind: "testtone"}, source, func() int64 { return 1_000_000 }, nil)
	defer rt.Close()

	rt.sharedOpus = newSharedOpusPool(func(sampleRate, channels, chunkSamples int) (opusFrameEncoder, error) {
		return fakeEnc, nil
	})
	rt.sharedOpus.recoveryTicks = 3
	rt.slowClientMaxDrops = 3

	// Start with 2 speakers (stereo pair -> 256 kbps). Give healthy test channels enough
	// headroom so accumulated test chunks stay below the 15% clean-queue watermark.
	c1 := newTestOpusClient("spk-1", "g-adapt", 128)
	c2 := newTestOpusClient("spk-2", "g-adapt", 128)
	rt.group.addClient(c1)
	rt.group.addClient(c2)
	waitClientCodec(t, c1, "opus")
	waitClientCodec(t, c2, "opus")
	drainControlMessages(c1)
	drainControlMessages(c2)

	rt.streamAt(100_000, false)
	if got := fakeEnc.Bitrate(); got != OpusBitrateStereoPair {
		t.Fatalf("2-speaker bitrate = %d, want %d", got, OpusBitrateStereoPair)
	}

	// Add 3rd speaker (multiroom -> 192 kbps) and saturate its outbound sendChan.
	evictedCh := make(chan string, 1)
	slow := newTestOpusClient("spk-slow", "g-adapt", 16)
	slow.onEvict = func(c *ServerClient) {
		evictedCh <- c.ID()
	}
	rt.group.addClient(slow)
	waitClientCodec(t, slow, "opus")
	drainControlMessages(slow)
	fillSendChan(slow)

	// Tick 1 with 3 speakers: encodes at 192k, then observes backpressure -> drops to 128k.
	rt.streamAt(120_000, false)
	if got := fakeEnc.Bitrate(); got != OpusBitrateStereoFallback {
		t.Fatalf("post-backpressure bitrate = %d, want %d", got, OpusBitrateStereoFallback)
	}
	if slow.Evicted() {
		t.Fatalf("slow client evicted too early after 1 drop")
	}

	// Ticks 2 & 3 hit slowClientMaxDrops=3 -> slow client gets evicted while c1/c2 remain unaffected.
	rt.streamAt(140_000, false)
	rt.streamAt(160_000, false)

	select {
	case id := <-evictedCh:
		if id != "spk-slow" {
			t.Fatalf("evicted client = %q, want spk-slow", id)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for slow client eviction callback")
	}
	if !slow.Evicted() {
		t.Fatal("slow.Evicted() = false, want true")
	}

	// Remove evicted client from group and run clean recovery ticks:
	// stepped hysteresis climbs smoothly 128k -> 192k -> 256k across two recovery intervals.
	rt.group.removeClient(slow)
	for i := 0; i < 3; i++ {
		rt.streamAt(int64(180_000+i*20_000), false)
	}
	if got := fakeEnc.Bitrate(); got != OpusBitrateStereoMultiroom {
		t.Fatalf("first-step recovered 2-speaker bitrate = %d, want %d", got, OpusBitrateStereoMultiroom)
	}
	for i := 3; i < 6; i++ {
		rt.streamAt(int64(180_000+i*20_000), false)
	}
	// Back to 2 healthy speakers with sustained clean link -> fully recovered to 256 kbps.
	if got := fakeEnc.Bitrate(); got != OpusBitrateStereoPair {
		t.Fatalf("fully recovered 2-speaker bitrate = %d, want %d", got, OpusBitrateStereoPair)
	}

	// Verify healthy speakers received every single tick (1 + 3 + 6 = 10 chunks).
	for _, healthy := range []*ServerClient{c1, c2} {
		if got := len(healthy.sendChan); got != 10 {
			t.Fatalf("healthy client %s received %d chunks, want 10", healthy.ID(), got)
		}
	}
}

func TestChannelRole_ControlAPIAndStreamStartPropagation(t *testing.T) {
	srv, err := NewServer(ServerConfig{
		Port:       0,
		Name:       "ChannelRole Test",
		Source:     NewTestTone(48000, 2),
		EnableMDNS: false,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	defer srv.defaultRuntime.Close()

	// Register a live speaker in server + multiroom coordinator.
	spk := newTestOpusClient("spk-left", "", 16)
	srv.clientsMu.Lock()
	srv.clients[spk.ID()] = spk
	srv.clientsMu.Unlock()
	rt := srv.multiroom.connectClient(spk)
	transitionClientGroup(spk, rt.group.ID(), false)
	rt.group.addClient(spk)
	waitClientCodec(t, spk, "opus")
	drainControlMessages(spk)

	mux := http.NewServeMux()
	registerControlAPI(mux, srv.multiroom, "")

	// Invalid channel role must return 400.
	badReq := httptest.NewRequest(http.MethodPut, "/api/v1/speakers/spk-left/channel-role", bytes.NewBufferString(`{"channel_role":"center"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid channel_role status = %d, want 400 (body: %s)", badRec.Code, badRec.Body.String())
	}

	// Valid PUT /api/v1/speakers/{id}/channel-role updates snapshot and dispatches server/command.
	req := httptest.NewRequest(http.MethodPut, "/api/v1/speakers/spk-left/channel-role", bytes.NewBufferString(`{"channel_role":"left"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT channel-role status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	var result MultiroomResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if got := result.Snapshot.Speakers["spk-left"].ChannelRole; got != protocol.ChannelRoleLeft {
		t.Fatalf("snapshot speaker channel_role = %q, want left", got)
	}

	// Speaker must immediately receive server/command set_channel_role.
	msg := waitForMessageType(t, spk, "server/command")
	wire, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal server/command: %v", err)
	}
	if !bytes.Contains(wire, []byte(`"command":"set_channel_role"`)) || !bytes.Contains(wire, []byte(`"channel_role":"left"`)) {
		t.Fatalf("unexpected server/command wire JSON: %s", string(wire))
	}

	// Simulate disconnect + reconnect: persisted channel_role must appear in new stream/start.
	srv.multiroom.disconnectClient(spk)
	reconnected := newTestOpusClient("spk-left", "", 16)
	srv.clientsMu.Lock()
	srv.clients[reconnected.ID()] = reconnected
	srv.clientsMu.Unlock()
	rt2 := srv.multiroom.connectClient(reconnected)
	transitionClientGroup(reconnected, rt2.group.ID(), false)
	rt2.group.addClient(reconnected)

	startMsg := waitForMessageType(t, reconnected, "stream/start")
	start, ok := startMsg.Payload.(protocol.StreamStart)
	if !ok || start.Player == nil {
		t.Fatalf("stream/start payload = %#v", startMsg.Payload)
	}
	if start.Player.ChannelRole != protocol.ChannelRoleLeft {
		t.Fatalf("reconnected stream/start channel_role = %q, want left", start.Player.ChannelRole)
	}

	// Also test POST /api/v1/speakers/{id}/control with command="set_channel_role".
	ctrlReq := httptest.NewRequest(http.MethodPost, "/api/v1/speakers/spk-left/control", bytes.NewBufferString(`{"command":"set_channel_role","channel_role":"right"}`))
	ctrlReq.Header.Set("Content-Type", "application/json")
	ctrlRec := httptest.NewRecorder()
	mux.ServeHTTP(ctrlRec, ctrlReq)
	if ctrlRec.Code != http.StatusOK {
		t.Fatalf("POST control set_channel_role status = %d, want 200 (body: %s)", ctrlRec.Code, ctrlRec.Body.String())
	}
	snap, err := srv.multiroom.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	if got := snap.Speakers["spk-left"].ChannelRole; got != protocol.ChannelRoleRight {
		t.Fatalf("snapshot channel_role after POST control = %q, want right", got)
	}
}
