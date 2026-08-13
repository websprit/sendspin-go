// ABOUTME: Tests per-group audio runtime isolation and timestamp sharing
// ABOUTME: Verifies one source read fans out only to members of that group
package sendspin

import (
	"encoding/binary"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

type runtimeTestSource struct {
	mu       sync.Mutex
	value    int32
	reads    int
	closed   bool
	rate     int
	channels int
	maxRead  int
	zeroRead bool
	err      error
}

func (s *runtimeTestSource) Read(samples []int32) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.err != nil {
		return 0, s.err
	}
	if s.zeroRead {
		s.zeroRead = false
		return 0, nil
	}
	limit := len(samples)
	if s.maxRead > 0 && limit > s.maxRead {
		limit = s.maxRead
	}
	for i := range samples[:limit] {
		samples[i] = s.value
	}
	return limit, nil
}

func TestGroupRuntimeReportsPlaylistTrackEOFImmediately(t *testing.T) {
	source := &runtimeTestSource{rate: 48000, channels: 2, err: io.EOF}
	runtime := newGroupRuntime("playlist", "Playlist", SourceSpec{URI: "one.mp3", SinglePass: true}, source, func() int64 { return 0 }, nil)
	defer runtime.Close()

	if ended := runtime.streamAt(0, false); !ended {
		t.Fatal("single-pass EOF was not reported to playlist coordinator")
	}
	if source.reads != 1 {
		t.Fatalf("source reads = %d, want one EOF read", source.reads)
	}
}

func (s *runtimeTestSource) SampleRate() int { return s.rate }
func (s *runtimeTestSource) Channels() int   { return s.channels }
func (s *runtimeTestSource) Metadata() (string, string, string) {
	return "test", "", ""
}
func (s *runtimeTestSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func newRuntimeTestClient(id string) *ServerClient {
	return &ServerClient{
		id:    id,
		name:  id,
		roles: []string{"player@v1"},
		capabilities: &protocol.PlayerV1Support{SupportedFormats: []protocol.AudioFormat{{
			Codec: "pcm", SampleRate: 48000, BitDepth: DefaultBitDepth, Channels: 2,
		}}},
		sendChan: make(chan interface{}, 16),
		done:     make(chan struct{}),
	}
}

func waitForRuntimeCodec(t *testing.T, c *ServerClient) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for c.Codec() == "" {
		if time.Now().After(deadline) {
			t.Fatal("client codec was not negotiated")
		}
		time.Sleep(time.Millisecond)
	}
	for len(c.sendChan) > 0 {
		<-c.sendChan
	}
}

func TestGroupRuntimeFansOneReadToMembersWithSameTimestamp(t *testing.T) {
	source := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "tone:a"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()

	a := newRuntimeTestClient("speaker-a")
	b := newRuntimeTestClient("speaker-b")
	transitionClientGroup(a, runtime.group.ID(), false)
	transitionClientGroup(b, runtime.group.ID(), false)
	runtime.group.addClient(a)
	runtime.group.addClient(b)
	waitForRuntimeCodec(t, a)
	waitForRuntimeCodec(t, b)

	runtime.streamAt(123456, false)

	var chunks [2][]byte
	for i, client := range []*ServerClient{a, b} {
		select {
		case raw := <-client.sendChan:
			var ok bool
			chunks[i], ok = raw.([]byte)
			if !ok {
				t.Fatalf("client %s received %T, want binary chunk", client.ID(), raw)
			}
		case <-time.After(time.Second):
			t.Fatalf("client %s did not receive audio", client.ID())
		}
	}

	if got, want := binary.BigEndian.Uint64(chunks[0][1:9]), uint64(123456+BufferAheadMs*1000); got != want {
		t.Fatalf("timestamp = %d, want %d", got, want)
	}
	if string(chunks[0]) != string(chunks[1]) {
		t.Fatal("members of one group received different chunks")
	}
	if source.reads != 1 {
		t.Fatalf("source reads = %d, want 1", source.reads)
	}
}

func TestGroupRuntimeDoesNotStreamUnnegotiatedClient(t *testing.T) {
	source := &runtimeTestSource{value: 1, rate: 48000, channels: 2}
	runtime := newGroupRuntime("kitchen", "Kitchen", SourceSpec{}, source, func() int64 { return 0 }, nil)
	defer runtime.Close()

	client := newRuntimeTestClient("moving-speaker")
	runtime.group.mu.Lock()
	runtime.group.clients[client.ID()] = client
	runtime.group.mu.Unlock()

	runtime.streamAt(0, false)
	if len(client.sendChan) != 0 {
		t.Fatal("runtime streamed before the new group negotiated a codec")
	}
}

func TestGroupRuntimeStreamsShort44100HzStereoReadsToTwoOpusClients(t *testing.T) {
	source := &runtimeTestSource{value: 0x10200, rate: 44100, channels: 2, maxRead: 1152}
	runtime := newGroupRuntime("mp3-group", "MP3 group", SourceSpec{URI: "song.mp3"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()

	clients := []*ServerClient{newRuntimeTestClient("atom-voice-a"), newRuntimeTestClient("atom-voice-b")}
	for _, client := range clients {
		client.capabilities.SupportedFormats = []protocol.AudioFormat{{
			Codec: "opus", SampleRate: 48000, BitDepth: 16, Channels: 2,
		}}
		transitionClientGroup(client, runtime.group.ID(), false)
		runtime.group.addClient(client)
		waitForRuntimeCodec(t, client)
	}

	runtime.streamAt(123456, false)

	for _, client := range clients {
		select {
		case raw := <-client.sendChan:
			chunk, ok := raw.([]byte)
			if !ok {
				t.Fatalf("client %s received %T, want binary Opus chunk", client.ID(), raw)
			}
			if len(chunk) <= protocol.BinaryMessageHeaderSize {
				t.Fatalf("client %s Opus chunk length = %d, want payload", client.ID(), len(chunk))
			}
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("44.1kHz stereo source produced no Opus audio chunk for %s", client.ID())
		}
	}
	if source.reads < 2 {
		t.Fatalf("source reads = %d, want short reads to be accumulated", source.reads)
	}
}

func TestGroupRuntimeRetriesOneZeroLengthRead(t *testing.T) {
	source := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2, zeroRead: true}
	runtime := newGroupRuntime("looping-file", "Looping file", SourceSpec{URI: "song.mp3"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()

	client := newRuntimeTestClient("atom-voice")
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)

	runtime.streamAt(123456, false)

	select {
	case raw := <-client.sendChan:
		if _, ok := raw.([]byte); !ok {
			t.Fatalf("client received %T, want binary chunk", raw)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("one zero-length source read dropped the audio chunk")
	}
	if source.reads != 2 {
		t.Fatalf("source reads = %d, want one immediate retry", source.reads)
	}
}
