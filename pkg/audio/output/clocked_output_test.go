// ABOUTME: Tests hardware-facing queue telemetry without opening a real audio device
// ABOUTME: Verifies frame accounting and underrun detection for stereo callbacks
package output

import "testing"

func TestMalgoClockTelemetry_TracksFramesAndUnderruns(t *testing.T) {
	m := &Malgo{
		channels:   2,
		bitDepth:   16,
		ringBuffer: NewRingBuffer(16),
	}
	m.ringBuffer.Write(make([]int32, 12)) // 6 stereo frames
	m.started.Store(true)

	if got := m.BufferedFrames(); got != 6 {
		t.Fatalf("BufferedFrames = %d, want 6", got)
	}

	m.dataCallback(make([]byte, 4*2*2), 4)
	if got := m.BufferedFrames(); got != 2 {
		t.Errorf("BufferedFrames after callback = %d, want 2", got)
	}
	if got := m.PlayedFrames(); got != 4 {
		t.Errorf("PlayedFrames = %d, want 4", got)
	}
	if got := m.Underruns(); got != 0 {
		t.Errorf("Underruns after full callback = %d, want 0", got)
	}

	m.dataCallback(make([]byte, 4*2*2), 4)
	if got := m.PlayedFrames(); got != 8 {
		t.Errorf("PlayedFrames after underrun = %d, want 8", got)
	}
	if got := m.Underruns(); got != 1 {
		t.Errorf("Underruns = %d, want 1", got)
	}

}

func TestMalgoClockTelemetry_StreamEndBecomesIdleAfterTail(t *testing.T) {
	m := &Malgo{
		channels:   2,
		bitDepth:   16,
		ringBuffer: NewRingBuffer(16),
	}
	m.ringBuffer.Write(make([]int32, 12)) // 6 stereo frames
	m.started.Store(true)
	m.BeginStreamEnd()
	m.EndStream()

	m.dataCallback(make([]byte, 4*2*2), 4)
	m.dataCallback(make([]byte, 4*2*2), 4) // consumes final 2 frames plus silence
	m.dataCallback(make([]byte, 4*2*2), 4) // idle device callback

	if got := m.PlayedFrames(); got != 8 {
		t.Errorf("PlayedFrames after stream tail = %d, want 8", got)
	}
	if got := m.Underruns(); got != 0 {
		t.Errorf("expected stream-end silence counted as %d underruns", got)
	}
	if m.started.Load() || m.ending.Load() != 0 {
		t.Error("stream tail left telemetry active")
	}
}

func TestMalgoClockTelemetry_TailCanDrainBeforeEndIsArmed(t *testing.T) {
	m := &Malgo{
		channels:   1,
		bitDepth:   16,
		ringBuffer: NewRingBuffer(8),
	}
	m.ringBuffer.Write(make([]int32, 4))
	m.started.Store(true)
	m.BeginStreamEnd()

	// Model the hardware callback racing between the tail Write and the
	// Player's EndStream call.
	m.dataCallback(make([]byte, 4*2), 4)
	if got := m.Underruns(); got != 0 {
		t.Fatalf("tail callback counted %d underruns", got)
	}
	if !m.started.Load() || m.ending.Load() != 1 {
		t.Fatal("callback finalized the stream before EndStream armed it")
	}

	m.EndStream()
	if m.started.Load() || m.ending.Load() != 0 {
		t.Fatal("EndStream did not finalize an already-consumed tail")
	}
}

func TestMalgoClockTelemetry_IgnoresStartupSilence(t *testing.T) {
	m := &Malgo{
		channels:   2,
		bitDepth:   16,
		ringBuffer: NewRingBuffer(16),
	}
	m.dataCallback(make([]byte, 4*2*2), 4)

	if got := m.PlayedFrames(); got != 0 {
		t.Errorf("startup PlayedFrames = %d, want 0", got)
	}
	if got := m.Underruns(); got != 0 {
		t.Errorf("startup Underruns = %d, want 0", got)
	}
}

func TestMalgoClear_DiscardsQueuedFrames(t *testing.T) {
	m := &Malgo{
		channels:   2,
		bitDepth:   16,
		ringBuffer: NewRingBuffer(16),
	}
	m.ringBuffer.Write(make([]int32, 12))
	m.started.Store(true)

	m.Clear()
	if got := m.BufferedFrames(); got != 0 {
		t.Errorf("BufferedFrames after Clear = %d, want 0", got)
	}
	if m.started.Load() {
		t.Error("Clear left playback marked as started")
	}
}
