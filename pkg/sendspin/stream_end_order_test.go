// ABOUTME: Guards wire-order preservation between final audio decode and stream/end
// ABOUTME: Ensures the ASRC drain marker cannot overtake an in-flight decoder
package sendspin

import (
	"context"
	"testing"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/audio"
	"github.com/Sendspin/sendspin-go/pkg/protocol"
	sssync "github.com/Sendspin/sendspin-go/pkg/sync"
)

type blockingDecoder struct {
	started chan struct{}
	release chan struct{}
}

func (d *blockingDecoder) Decode([]byte) ([]int32, error) {
	close(d.started)
	<-d.release
	return make([]int32, 128), nil
}

func (d *blockingDecoder) Close() error { return nil }

func TestReceiver_StreamEndWaitsForEarlierAudioDecode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	decoder := &blockingDecoder{started: make(chan struct{}), release: make(chan struct{})}
	scheduler := NewScheduler(sssync.NewClockSync(), 200, 0)
	defer scheduler.Stop()
	client := &protocol.Client{
		AudioChunks: make(chan protocol.AudioChunk, 1),
		StreamEnd:   make(chan protocol.StreamEnd, 1),
	}
	endCallback := make(chan struct{}, 1)
	receiver := &Receiver{
		config:           ReceiverConfig{OnStreamEnd: func() { endCallback <- struct{}{} }},
		client:           client,
		decoder:          decoder,
		format:           audio.Format{SampleRate: 48000, Channels: 1, BitDepth: 16},
		scheduler:        scheduler,
		streamGeneration: 1,
		ctx:              ctx,
		audioProgress:    make(chan struct{}, 1),
	}

	go receiver.handleAudioChunks()
	go receiver.handleStreamEnd()
	client.AudioChunks <- protocol.AudioChunk{Sequence: 1, Timestamp: time.Now().UnixMicro(), Data: []byte{1}}
	<-decoder.started
	client.StreamEnd <- protocol.StreamEnd{AfterAudioSequence: 1}

	select {
	case <-endCallback:
		t.Fatal("stream/end overtook the in-flight final decode")
	case <-time.After(20 * time.Millisecond):
	}

	close(decoder.release)
	select {
	case <-endCallback:
	case <-time.After(time.Second):
		t.Fatal("stream/end did not complete after final decode")
	}

	scheduler.bufferMu.Lock()
	defer scheduler.bufferMu.Unlock()
	if scheduler.bufferQ.Len() != 2 {
		t.Fatalf("scheduler queue has %d items, want PCM plus end marker", scheduler.bufferQ.Len())
	}
	var sawPCM, sawEnd bool
	for _, item := range scheduler.bufferQ.items {
		sawEnd = sawEnd || item.EndOfStream
		sawPCM = sawPCM || len(item.Samples) > 0
	}
	if !sawPCM || !sawEnd {
		t.Fatalf("scheduler queue missing ordered items: pcm=%v end=%v", sawPCM, sawEnd)
	}
}

func TestReceiver_EarlierStreamEndCannotTerminateFollowingStreamStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &protocol.Client{
		StreamStart: make(chan protocol.StreamStart, 1),
		StreamClear: make(chan protocol.StreamClear, 1),
		StreamEnd:   make(chan protocol.StreamEnd, 1),
	}
	ended := make(chan struct{}, 1)
	started := make(chan struct{}, 1)
	cleared := make(chan struct{}, 1)
	receiver := &Receiver{
		config: ReceiverConfig{
			BufferMs:    200,
			OnStreamEnd: func() { ended <- struct{}{} },
			OnStreamStartGeneration: func(audio.Format, uint64) {
				started <- struct{}{}
			},
			OnStreamClear: func(uint64) { cleared <- struct{}{} },
		},
		client:           client,
		clockSync:        sssync.NewClockSync(),
		output:           make(chan audio.Buffer, 10),
		ctx:              ctx,
		audioProgress:    make(chan struct{}, 1),
		lifecycleChanged: make(chan struct{}),
	}

	// Start the later event's handler first and enqueue sequence 2. It must
	// wait until the earlier stream/end (sequence 1) completes.
	go receiver.handleStreamStart()
	client.StreamStart <- protocol.StreamStart{
		LifecycleSequence: 2,
		Player: &protocol.StreamStartPlayer{
			Codec:      "pcm",
			SampleRate: 48000,
			Channels:   1,
			BitDepth:   16,
		},
	}
	go receiver.handleStreamClear()
	client.StreamClear <- protocol.StreamClear{LifecycleSequence: 3}
	client.StreamEnd <- protocol.StreamEnd{LifecycleSequence: 1}
	go receiver.handleStreamEnd()

	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("earlier stream/end did not complete")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("following stream/start did not complete")
	}
	select {
	case <-cleared:
	case <-time.After(time.Second):
		t.Fatal("following stream/clear deadlocked behind another waiter")
	}

	receiver.streamMu.Lock()
	scheduler := receiver.scheduler
	receiver.streamMu.Unlock()
	if scheduler == nil {
		t.Fatal("following stream did not install a scheduler")
	}
	defer scheduler.Stop()
	scheduler.bufferMu.Lock()
	defer scheduler.bufferMu.Unlock()
	for _, item := range scheduler.bufferQ.items {
		if item.EndOfStream {
			t.Fatal("earlier stream/end marker was inserted into the following stream")
		}
	}
}
