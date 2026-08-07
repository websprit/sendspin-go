// ABOUTME: Audio output interface definition
// ABOUTME: Common interface for audio playback backends
package output

// Output represents an audio output device
type Output interface {
	Open(sampleRate, channels, bitDepth int) error
	Write(samples []int32) error
	Close() error
	SetVolume(volume int)
	SetMuted(muted bool)
}

// ClockedOutput is an optional extension implemented by outputs that can
// report their hardware-facing queue. Player uses this telemetry to correct
// long-term audio clock drift. Outputs implementing only Output remain valid.
type ClockedOutput interface {
	Output
	BufferedFrames() int
	PlayedFrames() uint64
	Underruns() uint64
}

// ClearableOutput is an optional extension for outputs that buffer PCM.
// Stream seeks and pauses use it to prevent stale samples from playing later.
type ClearableOutput interface {
	Clear()
}

// StreamEndingOutput lets a backend distinguish expected end-of-stream silence
// from a hardware underrun after all already-queued PCM has played.
type StreamEndingOutput interface {
	BeginStreamEnd()
	EndStream()
}
