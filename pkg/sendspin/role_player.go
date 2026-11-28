// ABOUTME: PlayerGroupRole handles player stream setup on client join
// ABOUTME: Codec negotiation, encoder creation, and stream/start message
package sendspin

import (
	"encoding/base64"
	"log"

	"github.com/Sendspin/sendspin-go/pkg/audio"
	"github.com/Sendspin/sendspin-go/pkg/audio/encode"
	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

// PlayerRoleConfig configures the PlayerGroupRole.
type PlayerRoleConfig struct {
	SampleRate int
	Channels   int
	BitDepth   int

	// NewEncoder creates an Opus encoder when needed. When nil, Opus
	// clients fall back to PCM. Typically set to encode.NewOpusEncoder.
	NewEncoder func(sampleRate, channels, chunkSamples int) (*encode.OpusEncoder, error)

	// NewFLACEncoder creates a FLAC encoder when needed. When nil, FLAC
	// clients fall back to PCM.
	NewFLACEncoder func(sampleRate, channels, bitDepth, blockSize int) (*encode.FLACEncoder, error)

	// EnsureSharedOpus validates/initializes a group-shared Opus encoding lane
	// for the given target channels. When non-nil, Opus clients share the
	// group's single encoder instead of allocating a per-client encoder.
	EnsureSharedOpus func(channels int) error
}

// PlayerGroupRole handles the "player" role family. On client join it
// negotiates a codec, creates any needed encoder/resampler, and sends
// stream/start. GroupRuntime owns audio chunk generation; this role only
// handles per-client setup.
type PlayerGroupRole struct {
	config  PlayerRoleConfig
	group   *Group
	groupID string
}

// NewPlayerRole creates a PlayerGroupRole with the given config.
func NewPlayerRole(config PlayerRoleConfig) *PlayerGroupRole {
	return &PlayerGroupRole{config: config}
}

func (r *PlayerGroupRole) attachToGroup(group *Group) {
	r.group = group
	r.groupID = group.ID()
}

func (r *PlayerGroupRole) Role() string { return "player" }

// OnClientJoin negotiates a codec, creates encoder/resampler if needed,
// and sends stream/start to clients advertising the player role.
// When the group is currently paused or stopped, stream/start is deferred until
// playback resumes so clients do not spin up an idle DAC and trigger underruns.
func (r *PlayerGroupRole) OnClientJoin(c *ServerClient) {
	if r.group != nil && r.group.PlaybackState() != "playing" {
		return
	}
	r.startClientStream(c, r.config.SampleRate, r.config.EnsureSharedOpus)
}

func (r *PlayerGroupRole) startClientStream(c *ServerClient, sampleRate int, ensureSharedOpus func(channels int) error) {
	if !c.HasRole("player") || !c.Available() {
		return
	}
	assignedGroup, assignedGeneration := c.groupAssignment()
	if r.groupID != "" && assignedGroup != r.groupID {
		return
	}
	if sampleRate <= 0 {
		sampleRate = r.config.SampleRate
	}

	format := negotiatePlayerFormat(c, sampleRate, r.config.Channels)
	codec := format.codec
	streamChannels := format.channels

	var opusEncoder *encode.OpusEncoder
	var flacEncoder *encode.FLACEncoder
	var resampler *audio.Resampler

	switch codec {
	case "opus":
		if ensureSharedOpus != nil {
			if err := ensureSharedOpus(streamChannels); err != nil {
				log.Printf("Failed to initialize shared Opus encoder for %s, falling back to PCM: %v", c.Name(), err)
				codec = "pcm"
			}
		} else {
			if sampleRate != 48000 {
				resampler = audio.NewResampler(sampleRate, 48000, streamChannels)
				log.Printf("Created resampler: %dHz -> 48kHz for Opus (client: %s)", sampleRate, c.Name())
			}

			opusChunkSamples := (48000 * ChunkDurationMs) / 1000
			if r.config.NewEncoder != nil {
				encoder, err := r.config.NewEncoder(48000, streamChannels, opusChunkSamples)
				if err != nil {
					log.Printf("Failed to create Opus encoder for %s, falling back to PCM: %v", c.Name(), err)
					codec = "pcm"
					resampler = nil
				} else {
					opusEncoder = encoder
				}
			} else {
				log.Printf("No Opus encoder factory for %s, falling back to PCM", c.Name())
				codec = "pcm"
				resampler = nil
			}
		}
	case "flac":
		chunkSamples := (sampleRate * ChunkDurationMs) / 1000
		if r.config.NewFLACEncoder != nil {
			encoder, err := r.config.NewFLACEncoder(sampleRate, streamChannels, r.config.BitDepth, chunkSamples)
			if err != nil {
				log.Printf("Failed to create FLAC encoder for %s, falling back to PCM: %v", c.Name(), err)
				codec = "pcm"
			} else {
				flacEncoder = encoder
			}
		} else {
			log.Printf("No FLAC encoder factory for %s, falling back to PCM", c.Name())
			codec = "pcm"
		}
	}

	// Create buffer tracker from client's advertised buffer_capacity.
	bufferCapacity := 1048576 // 1MB default
	if c.capabilities != nil && c.capabilities.BufferCapacity > 0 {
		bufferCapacity = c.capabilities.BufferCapacity
	}

	streamSampleRate := sampleRate
	streamBitDepth := r.config.BitDepth
	if codec == "opus" {
		streamSampleRate = 48000
		streamBitDepth = 16
	}

	var codecHeaderB64 string
	if codec == "flac" && flacEncoder != nil {
		codecHeaderB64 = base64.StdEncoding.EncodeToString(flacEncoder.CodecHeader())
	}

	streamStart := protocol.StreamStart{
		Player: &protocol.StreamStartPlayer{
			Codec:       codec,
			SampleRate:  streamSampleRate,
			Channels:    streamChannels,
			BitDepth:    streamBitDepth,
			CodecHeader: codecHeaderB64,
			ChannelRole: c.ChannelRole(),
		},
	}

	c.mu.Lock()
	if (r.groupID != "" && c.groupID != r.groupID) || c.groupGeneration != assignedGeneration || c.codec != "" {
		c.mu.Unlock()
		if opusEncoder != nil {
			opusEncoder.Close()
		}
		if flacEncoder != nil {
			flacEncoder.Close()
		}
		return
	}
	c.codec = codec
	c.streamChannels = streamChannels
	c.opusEncoder = opusEncoder
	c.flacEncoder = flacEncoder
	c.resampler = resampler
	c.bufferTracker = NewBufferTracker(bufferCapacity)
	err := c.Send("stream/start", streamStart)
	c.mu.Unlock()

	log.Printf("Added client %s with codec %s", c.Name(), codec)
	if err != nil {
		log.Printf("Error sending stream/start to %s: %v", c.Name(), err)
	}
}

func (r *PlayerGroupRole) OnClientLeave(id string, name string) {}
