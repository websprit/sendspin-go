// ABOUTME: Tests Player wiring for optional hardware-clock telemetry
// ABOUTME: Preserves compatibility with plain outputs while exposing correction stats
package sendspin

import (
	"sync"
	"testing"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/audio"
)

type fakeClockedOutput struct {
	opened    bool
	cleared   bool
	buffered  int
	played    uint64
	underruns uint64
	written   int
}

type blockingClockedOutput struct {
	fakeClockedOutput
	writeStarted chan struct{}
	releaseWrite chan struct{}
	startOnce    sync.Once
}

type reportingClockedOutput struct {
	fakeClockedOutput
	writes chan int
}

func (f *reportingClockedOutput) Write(samples []int32) error {
	f.writes <- len(samples)
	return nil
}

func (f *blockingClockedOutput) Write(samples []int32) error {
	f.startOnce.Do(func() { close(f.writeStarted) })
	<-f.releaseWrite
	f.buffered += len(samples)
	return nil
}

func (f *fakeClockedOutput) Open(sampleRate, channels, bitDepth int) error {
	f.opened = true
	return nil
}
func (f *fakeClockedOutput) Write(samples []int32) error { f.written += len(samples); return nil }
func (f *fakeClockedOutput) Close() error                { return nil }
func (f *fakeClockedOutput) SetVolume(volume int)        {}
func (f *fakeClockedOutput) SetMuted(muted bool)         {}
func (f *fakeClockedOutput) BufferedFrames() int         { return f.buffered }
func (f *fakeClockedOutput) PlayedFrames() uint64        { return f.played }
func (f *fakeClockedOutput) Underruns() uint64           { return f.underruns }
func (f *fakeClockedOutput) Clear()                      { f.cleared = true; f.buffered = 0 }

func TestPlayer_OnStreamStartEnablesAdaptiveClockForClockedOutput(t *testing.T) {
	out := &fakeClockedOutput{}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	player.onStreamStart(audio.Format{SampleRate: 48000, Channels: 2, BitDepth: 16}, 1)
	if !out.opened {
		t.Fatal("clocked output was not opened")
	}
	if player.audioClock == nil {
		t.Fatal("adaptive audio clock was not created")
	}
	if _, ok := player.audioClock.resampler.(*audio.SincResampler); !ok {
		t.Fatalf("default resampler is %T, want *audio.SincResampler", player.audioClock.resampler)
	}
}

func TestPlayer_OnStreamStartClearsReusedOutput(t *testing.T) {
	out := &fakeClockedOutput{buffered: 123}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	player.onStreamStart(audio.Format{SampleRate: 48000, Channels: 2, BitDepth: 16}, 1)
	if !out.cleared || out.buffered != 0 {
		t.Fatalf("stream start did not clear reused output: cleared=%v buffered=%d", out.cleared, out.buffered)
	}
}

func TestPlayer_AudioClockCanSelectLinearResampler(t *testing.T) {
	out := &fakeClockedOutput{}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
		AudioClock: AudioClockConfig{Resampler: AudioClockResamplerLinear},
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	player.onStreamStart(audio.Format{SampleRate: 48000, Channels: 2, BitDepth: 16}, 1)
	if _, ok := player.audioClock.resampler.(*audio.AdaptiveResampler); !ok {
		t.Fatalf("selected resampler is %T, want *audio.AdaptiveResampler", player.audioClock.resampler)
	}
}

func TestPlayer_OnStreamStartKeepsPlainOutputCompatible(t *testing.T) {
	out := &fakeVolumeOutput{}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	player.onStreamStart(audio.Format{SampleRate: 48000, Channels: 2, BitDepth: 16}, 1)
	if player.audioClock != nil {
		t.Fatal("plain output unexpectedly enabled adaptive audio clock")
	}
}

func TestPlayer_AudioClockCanBeDisabled(t *testing.T) {
	out := &fakeClockedOutput{}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
		AudioClock: AudioClockConfig{Disabled: true},
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	player.onStreamStart(audio.Format{SampleRate: 48000, Channels: 2, BitDepth: 16}, 1)
	if player.audioClock != nil {
		t.Fatal("disabled adaptive audio clock was created")
	}
}

func TestPlayer_StatsIncludesClockedOutputTelemetry(t *testing.T) {
	out := &fakeClockedOutput{buffered: 321, played: 654, underruns: 7}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	stats := player.Stats()
	if stats.OutputBufferFrames != 321 || stats.OutputPlayedFrames != 654 || stats.OutputUnderruns != 7 {
		t.Errorf("unexpected output stats: %+v", stats)
	}
}

func TestPlayer_StreamClearResetsOutputAndAudioClock(t *testing.T) {
	out := &fakeClockedOutput{buffered: 321}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	player.onStreamStart(audio.Format{SampleRate: 48000, Channels: 2, BitDepth: 16}, 1)
	player.audioClock.controller.Update(48000, audioClockUpdateInterval)
	if player.audioClock.currentPPM() == 0 {
		t.Fatal("test setup did not create a rate adjustment")
	}

	player.onStreamClear(2)
	if !out.cleared {
		t.Error("stream clear did not clear output")
	}
	if got := player.audioClock.currentPPM(); got != 0 {
		t.Errorf("rate adjustment after clear = %v, want 0", got)
	}
}

func TestPlayer_ConsumeAudioDropsStaleStreamGeneration(t *testing.T) {
	out := &fakeClockedOutput{}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
		AudioClock: AudioClockConfig{Disabled: true},
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	format := audio.Format{SampleRate: 48000, Channels: 2, BitDepth: 16}
	player.onStreamStart(format, 2)

	receiver := &Receiver{output: make(chan audio.Buffer, 2)}
	receiver.output <- audio.Buffer{Samples: make([]int32, 8), Format: format, StreamGeneration: 1}
	receiver.output <- audio.Buffer{Samples: make([]int32, 6), Format: format, StreamGeneration: 2}
	close(receiver.output)

	player.consumeAudio(receiver)
	if out.written != 6 {
		t.Errorf("written samples = %d, want only 6 current-generation samples", out.written)
	}
}

func TestPlayer_StreamClearCannotBeOvertakenByInFlightWrite(t *testing.T) {
	out := &blockingClockedOutput{
		writeStarted: make(chan struct{}),
		releaseWrite: make(chan struct{}),
	}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	player.onStreamStart(audio.Format{SampleRate: 48000, Channels: 1, BitDepth: 16}, 1)

	recv := &Receiver{output: make(chan audio.Buffer, 1)}
	consumeDone := make(chan struct{})
	go func() {
		player.consumeAudio(recv)
		close(consumeDone)
	}()
	recv.output <- audio.Buffer{Samples: make([]int32, 1024), StreamGeneration: 1}

	select {
	case <-out.writeStarted:
	case <-time.After(time.Second):
		t.Fatal("audio write did not start")
	}

	clearDone := make(chan struct{})
	go func() {
		player.onStreamClear(2)
		close(clearDone)
	}()
	select {
	case <-clearDone:
		t.Fatal("stream clear completed while the old generation was still writing")
	case <-time.After(20 * time.Millisecond):
	}

	close(out.releaseWrite)
	select {
	case <-clearDone:
	case <-time.After(time.Second):
		t.Fatal("stream clear did not complete after write finished")
	}
	if out.buffered != 0 {
		t.Fatalf("old stream PCM survived clear: buffered=%d", out.buffered)
	}

	player.cancel()
	select {
	case <-consumeDone:
	case <-time.After(time.Second):
		t.Fatal("consumeAudio did not stop")
	}
}

func TestPlayer_EndMarkerDrainsResamplerTail(t *testing.T) {
	out := &reportingClockedOutput{writes: make(chan int, 2)}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	player.onStreamStart(audio.Format{SampleRate: 48000, Channels: 1, BitDepth: 16}, 1)

	recv := &Receiver{output: make(chan audio.Buffer, 2)}
	consumeDone := make(chan struct{})
	go func() {
		player.consumeAudio(recv)
		close(consumeDone)
	}()
	recv.output <- audio.Buffer{Samples: make([]int32, 4096), StreamGeneration: 1}
	recv.output <- audio.Buffer{EndOfStream: true, StreamGeneration: 1}

	written := 0
	for range 2 {
		select {
		case count := <-out.writes:
			written += count
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for resampler output")
		}
	}
	if written != 4096 {
		t.Fatalf("written samples after end marker = %d, want 4096", written)
	}

	player.cancel()
	select {
	case <-consumeDone:
	case <-time.After(time.Second):
		t.Fatal("consumeAudio did not stop")
	}
}

func TestPlayer_IgnoresOutOfOrderLifecycleCallback(t *testing.T) {
	out := &fakeClockedOutput{buffered: 12}
	player, err := NewPlayer(PlayerConfig{
		ServerAddr: "localhost:8927",
		PlayerName: "Test",
		Output:     out,
	})
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	player.onStreamStart(audio.Format{SampleRate: 48000, Channels: 2, BitDepth: 16}, 3)
	out.cleared = false // Observe only the older clear callback below.

	player.onStreamClear(2)
	if out.cleared {
		t.Error("older clear callback cleared the current stream")
	}
	if player.streamGeneration != 3 {
		t.Errorf("stream generation = %d, want 3", player.streamGeneration)
	}
}
