// ABOUTME: Wire and audio-pipeline constants shared by the client and server
// ABOUTME: Kept in a neutral file so neither half depends on the other's source
package sendspin

const (
	// ProtocolVersion is the Sendspin protocol version this library implements.
	ProtocolVersion = 1

	// AudioChunkMessageType is the binary message-type ID for audio chunks.
	// Binary message type IDs per spec (bits 7-2 for role, bits 1-0 for slot);
	// player role is 000001xx (4-7), slot 0 = 4.
	AudioChunkMessageType = 4

	// Default audio parameters for built-in sources.
	DefaultSampleRate = 192000
	DefaultChannels   = 2
	DefaultBitDepth   = 24

	// ChunkDurationMs is the audio chunk duration in milliseconds (50 chunks/s).
	// Interop-critical invariant shared by the server encoder and the client
	// scheduler — do not change without re-running the conformance suite.
	ChunkDurationMs = 20

	// BufferAheadMs is how far ahead of playback the server sends audio.
	// Used as the dynamic play-ahead default when client capacity does not
	// require a smaller/larger group lead.
	BufferAheadMs = 500

	// MaxDynamicPlayAheadMs caps group lead for large client buffers.
	MaxDynamicPlayAheadMs = 1000

	// Adaptive Opus bitrate tiers (bits per second) for stereo shared fan-out.
	// Mono streams use half of these targets.
	OpusBitrateStereoPair      = 256000
	OpusBitrateStereoMultiroom = 192000
	OpusBitrateStereoFallback  = 128000

	// OpusBitrateRecoveryTicks is the number of consecutive clean 20ms ticks
	// required before stepping Opus bitrate back up after backpressure (10s).
	OpusBitrateRecoveryTicks = 500

	// DefaultSlowClientMaxConsecutiveDrops is the default number of consecutive
	// outbound send-buffer-full audio frame drops (~3s at 50 ticks/s) before a
	// stalled client connection is evicted to isolate healthy group peers.
	DefaultSlowClientMaxConsecutiveDrops = 150
)
