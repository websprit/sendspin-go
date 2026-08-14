// ABOUTME: AudioSource — the contract a server audio source implements
// ABOUTME: Built-in implementations live alongside (see source_testtone.go)
package sendspin

// AudioSource provides PCM audio samples for streaming
type AudioSource interface {
	// Read reads PCM samples into the buffer (int32 for 24-bit support).
	// Returns number of samples read or error.
	Read(samples []int32) (int, error)

	// SampleRate returns the sample rate of the audio
	SampleRate() int

	// Channels returns the number of channels
	Channels() int

	// Metadata returns title, artist, album
	Metadata() (title, artist, album string)

	// Close closes the audio source
	Close() error
}

// SeekableAudioSource is implemented by finite sources that can reposition
// playback. Positions are milliseconds from the start of the current track.
type SeekableAudioSource interface {
	AudioSource
	SeekMS(positionMS int64) (actualPositionMS int64, err error)
	PositionMS() int64
	DurationMS() int64
}

// ArtworkAudioSource is an optional extension implemented by local file
// sources that can expose embedded or sidecar album art for artwork@v1/color.
type ArtworkAudioSource interface {
	AudioSource
	Artwork() (data []byte, contentType string, ok bool)
}

// LoudnessGainAudioSource is an optional extension implemented by local file
// sources that expose track ReplayGain metadata. The value is dB and is only
// applied when a group enables loudness normalization.
type LoudnessGainAudioSource interface {
	AudioSource
	ReplayGainTrackGainDB() (float64, bool)
}
