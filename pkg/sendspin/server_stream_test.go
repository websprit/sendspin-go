// ABOUTME: Regression tests for jitter-free rational audio timeline generation on Linux/NAS
package sendspin

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
	"github.com/gorilla/websocket"
)

func readBinaryChunkTimestamp(t *testing.T, client *ServerClient) int64 {
	t.Helper()
	for {
		msg := <-client.sendChan
		raw, ok := msg.([]byte)
		if !ok || len(raw) < 9 || raw[0] != AudioChunkMessageType {
			continue
		}
		return int64(binary.BigEndian.Uint64(raw[1:9]))
	}
}

func drainControlMessageTypes(client *ServerClient) []string {
	var types []string
	for {
		select {
		case raw := <-client.sendChan:
			if msg, ok := raw.(protocol.Message); ok {
				types = append(types, msg.Type)
			} else if b, ok := raw.([]byte); ok && len(b) > 0 && b[0] == AudioChunkMessageType {
				types = append(types, "audio")
			}
		default:
			return types
		}
	}
}

func TestGroupRuntimePlaybackTimeImmuneToTickerWakeupJitter(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		source := &runtimeTestSource{value: 0x10200, rate: rate, channels: 2}
		rt := newGroupRuntime("jitter-test", "Jitter Test", SourceSpec{URI: "tone:a"}, source, func() int64 { return 0 }, nil)
		defer rt.Close()

		client := newRuntimeTestClient("speaker-1")
		client.capabilities.SupportedFormats = []protocol.AudioFormat{{Codec: "pcm", Channels: 2, SampleRate: rate, BitDepth: 24}}
		transitionClientGroup(client, rt.group.ID(), false)
		rt.group.addClient(client)
		waitForRuntimeCodec(t, client)

		// Inject severe OS ticker wakeup jitter (+14ms late, then catch-up, +16ms late, etc.)
		// that previously caused +6..16ms timestamp cliffs and client hard-sync audio glitches.
		jittersUs := []int64{0, 14000, -1000, 16000, 9500, 0, 12000, 500, 15500, 0}
		var firstTS int64
		for i := 0; i < 100; i++ {
			nominalNow := 1_000_000 + int64(i)*20_000
			jitteredNow := nominalNow + jittersUs[i%len(jittersUs)]
			rt.streamAt(jitteredNow, false)
			ts := readBinaryChunkTimestamp(t, client)
			if i == 0 {
				firstTS = ts
			} else {
				want := firstTS + int64(i)*20_000
				if ts != want {
					t.Fatalf("rate=%d tick=%d: playbackTime=%d want=%d (delta=%d us)", rate, i, ts, want, ts-want)
				}
			}
		}
	}
}

func TestGroupRuntimePauseEndsPlayerStreamAndResumeRestartsCleanly(t *testing.T) {
	source := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2}
	rt := newGroupRuntime("pause-test", "Pause Test", SourceSpec{URI: "tone:a"}, source, func() int64 { return 0 }, nil)
	defer rt.Close()

	client := newRuntimeTestClient("speaker-1")
	client.capabilities.SupportedFormats = []protocol.AudioFormat{{Codec: "pcm", Channels: 2, SampleRate: 48000, BitDepth: 24}}
	transitionClientGroup(client, rt.group.ID(), false)
	rt.group.addClient(client)
	waitForRuntimeCodec(t, client)
	drainControlMessageTypes(client)

	// Active playback emits audio chunks.
	rt.streamAt(1_000_000, false)
	tsBefore := readBinaryChunkTimestamp(t, client)

	// Transition playing -> paused must immediately send stream/end and clear active codec.
	rt.setPlaybackState("paused")
	if got := client.Codec(); got != "" {
		t.Fatalf("client codec after pause = %q, want empty", got)
	}
	msgs := drainControlMessageTypes(client)
	foundEnd := false
	for _, m := range msgs {
		if m == "stream/end" {
			foundEnd = true
		}
	}
	if !foundEnd {
		t.Fatalf("pause did not send stream/end to active player; got %v", msgs)
	}

	// While paused, streamAt must emit nothing and late-joining players must not receive stream/start.
	rt.streamAt(1_020_000, false)
	if got := drainControlMessageTypes(client); len(got) != 0 {
		t.Fatalf("paused streamAt emitted unexpected messages: %v", got)
	}
	late := newRuntimeTestClient("speaker-late")
	late.capabilities.SupportedFormats = []protocol.AudioFormat{{Codec: "pcm", Channels: 2, SampleRate: 48000, BitDepth: 24}}
	transitionClientGroup(late, rt.group.ID(), false)
	rt.group.addClient(late)
	for _, m := range drainControlMessageTypes(late) {
		if m == "stream/start" {
			t.Fatalf("late-joining player received stream/start while group was paused")
		}
	}
	if late.Codec() != "" {
		t.Fatalf("late-joining player codec while paused = %q, want empty", late.Codec())
	}

	// Transition paused -> playing must send stream/start synchronously before the next audio chunk
	// and re-anchor the playback timeline to the new wall clock.
	rt.setPlaybackState("playing")
	rt.streamAt(3_000_000, false)

	for _, c := range []*ServerClient{client, late} {
		seq := drainControlMessageTypes(c)
		startIdx, audioIdx := -1, -1
		startCount := 0
		for idx, m := range seq {
			if m == "stream/start" {
				startCount++
				if startIdx < 0 {
					startIdx = idx
				}
			}
			if m == "audio" && audioIdx < 0 {
				audioIdx = idx
			}
		}
		if startCount != 1 || startIdx < 0 || audioIdx <= startIdx {
			t.Fatalf("client %s resume wire order = %v, want single stream/start before audio", c.ID(), seq)
		}
	}

	// Next tick advances smoothly from the fresh anchor (+20ms), far ahead of tsBefore.
	rt.streamAt(3_020_000, false)
	tsAfter := readBinaryChunkTimestamp(t, client)
	if tsAfter-tsBefore < 1_900_000 {
		t.Fatalf("resume timeline did not re-anchor: before=%d after=%d", tsBefore, tsAfter)
	}
}

func TestServerMultiroomPauseSeekResumeDoesNotEmitPrematureStreamStart(t *testing.T) {
	defaultSource := &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000}
	server, err := NewServer(ServerConfig{
		Source: defaultSource,
		SourceFactory: func(_ context.Context, _ SourceSpec) (AudioSource, error) {
			return &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, rt := range server.runtimes {
			_ = rt.Close()
		}
	}()

	groupID := server.defaultRuntime.group.ID()
	client := newRuntimeTestClient("spk-1")
	server.clients[client.ID()] = client
	rt := server.multiroom.connectClient(client)
	transitionClientGroup(client, rt.group.ID(), false)
	rt.group.addClient(client)
	waitForRuntimeCodec(t, client)
	drainControlMessageTypes(client)

	// 1. Pause sends stream/end.
	if _, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: groupID, Control: PlaybackControlPause,
	}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	pauseMsgs := drainControlMessageTypes(client)
	if len(pauseMsgs) == 0 || pauseMsgs[len(pauseMsgs)-1] != "stream/end" {
		t.Fatalf("pause messages = %v, want stream/end", pauseMsgs)
	}

	// 2. Seek while paused keeps group paused and must NOT emit stream/start.
	if _, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: groupID, Control: PlaybackControlSeek, PositionMS: int64Pointer(30000),
	}); err != nil {
		t.Fatalf("seek while paused: %v", err)
	}
	for _, m := range drainControlMessageTypes(client) {
		if m == "stream/start" {
			t.Fatalf("seek while paused emitted premature stream/start")
		}
	}

	// 3. Play emits stream/start cleanly.
	if _, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: groupID, Control: PlaybackControlPlay,
	}); err != nil {
		t.Fatalf("play: %v", err)
	}
	playMsgs := drainControlMessageTypes(client)
	foundStart := false
	for _, m := range playMsgs {
		if m == "stream/start" {
			foundStart = true
		}
	}
	if !foundStart {
		t.Fatalf("play after paused seek did not send stream/start; got %v", playMsgs)
	}
}

func TestServerStopSendsStreamEndAndExitsPromptlyWithActiveClient(t *testing.T) {
	srv, err := NewServer(ServerConfig{
		BindIP:     "127.0.0.1",
		Port:       0,
		Name:       "shutdown-test",
		Source:     NewTestTone(48000, 2),
		EnableMDNS: false,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	startDone := make(chan error, 1)
	go func() {
		startDone <- srv.Start()
	}()

	// Wait until TCP listener is bound.
	var port int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if addr := srv.boundAddr.Load(); addr != nil && addr.Port > 0 {
			port = addr.Port
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if port == 0 {
		t.Fatal("server did not bind listener in time")
	}

	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/sendspin", port)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", wsURL, err)
	}
	defer conn.Close()

	hello := protocol.Message{
		Type: "client/hello",
		Payload: protocol.ClientHello{
			ClientID:       "shutdown-spk-1",
			Name:           "Shutdown Speaker",
			Version:        ProtocolVersion,
			SupportedRoles: []string{"player@v1"},
			PlayerV1Support: &protocol.PlayerV1Support{
				SupportedFormats: []protocol.AudioFormat{
					{Codec: "pcm", Channels: 2, SampleRate: 48000, BitDepth: 24},
				},
				BufferCapacity:    1048576,
				SupportedCommands: []string{"volume", "mute"},
			},
		},
	}
	if err := conn.WriteJSON(hello); err != nil {
		t.Fatalf("send client/hello: %v", err)
	}

	// Read until stream/start arrives so the player stream is active.
	sawStart := false
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for !sawStart {
		mt, data, readErr := conn.ReadMessage()
		if readErr != nil {
			t.Fatalf("read waiting for stream/start: %v", readErr)
		}
		if mt != websocket.TextMessage {
			continue
		}
		var msg protocol.Message
		if json.Unmarshal(data, &msg) == nil && msg.Type == "stream/start" {
			sawStart = true
		}
	}

	// Trigger graceful shutdown and verify both prompt server exit and stream/end delivery.
	stopAt := time.Now()
	srv.Stop()

	sawEnd := false
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		mt, data, readErr := conn.ReadMessage()
		if readErr != nil {
			break
		}
		if mt != websocket.TextMessage {
			continue
		}
		var msg protocol.Message
		if json.Unmarshal(data, &msg) == nil && msg.Type == "stream/end" {
			sawEnd = true
		}
	}

	select {
	case srvErr := <-startDone:
		if srvErr != nil {
			t.Fatalf("server returned error on stop: %v", srvErr)
		}
		if elapsed := time.Since(stopAt); elapsed > 1500*time.Millisecond {
			t.Fatalf("server shutdown took %v (>1.5s); hijacked client likely hung shutdown", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server.Start() hung after Stop() with active WebSocket client")
	}

	if !sawEnd {
		t.Fatal("active player did not receive stream/end before server shutdown closed socket")
	}
}
