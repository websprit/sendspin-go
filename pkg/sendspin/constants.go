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
	// Used as the play-ahead default when no online players are attached.
	BufferAheadMs = 500

	// MinAdaptivePlayAheadMs is the tight play-ahead floor on clean LAN/5 GHz links
	// (~0.3s play/track-switch responsiveness).
	MinAdaptivePlayAheadMs = 300

	// DefaultAdaptivePlayAheadMs is the initial play-ahead used before a group's
	// speakers accumulate enough outbound latency samples for P99 sizing.
	DefaultAdaptivePlayAheadMs = 400

	// MaxDynamicPlayAheadMs caps group lead for large client buffers and poor Wi-Fi.
	MaxDynamicPlayAheadMs = 1000

	// Adaptive Opus bitrate tiers (bits per second) for stereo shared fan-out.
	// Mono streams use half of these targets.
	OpusBitrateStereoPair        = 256000
	OpusBitrateStereoMultiroom   = 192000
	OpusBitrateStereoFallback    = 128000
	OpusBitrateStereoConstrained = 96000
	OpusBitrateStereoEmergency   = 64000

	// OpusBitrateModerateTriggerTicks is consecutive moderate-congestion ticks
	// (300ms at 50 ticks/s) before proactively stepping down one bitrate tier.
	OpusBitrateModerateTriggerTicks = 15

	// OpusBitrateDownshiftCooldownTicks spaces consecutive step-downs (1.0s at 50 ticks/s)
	// so the TCP queue has time to drain after each bitrate reduction.
	OpusBitrateDownshiftCooldownTicks = 50

	// OpusBitrateRecoveryTicks is the number of consecutive clean 20ms ticks
	// required before stepping Opus bitrate back up one tier after congestion (10s).
	OpusBitrateRecoveryTicks = 500

	// Proactive sendChan watermark thresholds (in permille of cap, 0..1000).
	// Hysteresis deadband [150..300) prevents ping-ponging on boundary jitter.
	SendQueueCleanPermille    = 150
	SendQueueModeratePermille = 300
	SendQueueSeverePermille   = 700

	// Proactive WebSocket binary write latency thresholds (microseconds).
	WriteLatencyCleanUs    = 40_000  // 40 ms
	WriteLatencyModerateUs = 80_000  // 80 ms
	WriteLatencySevereUs   = 250_000 // 250 ms

	// DefaultSlowClientMaxConsecutiveDrops is the default number of consecutive
	// outbound send-buffer-full audio frame drops (~3s at 50 ticks/s) before a
	// stalled client connection is evicted to isolate healthy group peers.
	DefaultSlowClientMaxConsecutiveDrops = 150
)
