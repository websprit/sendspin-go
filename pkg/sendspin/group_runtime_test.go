// ABOUTME: Tests per-group audio runtime isolation and timestamp sharing
// ABOUTME: Verifies one source read fans out only to members of that group
package sendspin

import (
	"encoding/binary"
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
}

func (s *runtimeTestSource) Read(samples []int32) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	for i := range samples {
		samples[i] = s.value
	}
	return len(samples), nil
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
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "tone:a"}, source, func() int64 { return 10 })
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
	runtime := newGroupRuntime("kitchen", "Kitchen", SourceSpec{}, source, func() int64 { return 0 })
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
