// ABOUTME: Regression tests for jitter-free rational audio timeline generation on Linux/NAS
package sendspin

import (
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
