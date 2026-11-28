// ABOUTME: Regression tests for jitter-free rational audio timeline generation on Linux/NAS
package sendspin

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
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
