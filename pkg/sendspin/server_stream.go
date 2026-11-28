// ABOUTME: Audio streaming orchestration for Server
// ABOUTME: Tick-driven chunk generation, codec negotiation, per-client encode/send
package sendspin

import (
	"context"
	"encoding/binary"
	"log"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

func (s *Server) streamAudio() {
	log.Printf("Audio streaming started")

	const (
		chunkDurationUs = int64(ChunkDurationMs) * 1000
		maxCatchupBurst = 4
	)
	nextTickUs := s.getClockMicros()
	timer := time.NewTimer(time.Duration(chunkDurationUs) * time.Microsecond)
	defer timer.Stop()

	for {
		nowUs := s.getClockMicros()
		if nowUs < nextTickUs {
			waitUs := nextTickUs - nowUs
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(time.Duration(waitUs) * time.Microsecond)
			select {
			case <-timer.C:
			case <-s.stopChan:
				log.Printf("Audio streaming stopping")
				return
			}
			nowUs = s.getClockMicros()
		} else {
			select {
			case <-s.stopChan:
				log.Printf("Audio streaming stopping")
				return
			default:
			}
		}

		// If the host paused for a long sleep (>4 chunks), re-anchor cleanly instead of
		// bursting dozens of stale audio chunks at once.
		if nowUs-nextTickUs > maxCatchupBurst*chunkDurationUs {
			nextTickUs = nowUs
		}

		for burst := 0; burst < maxCatchupBurst && nextTickUs <= nowUs; burst++ {
			s.generateAndSendChunkAt(nextTickUs)
			nextTickUs += chunkDurationUs
		}
	}
}

func (s *Server) generateAndSendChunk() {
	s.generateAndSendChunkAt(s.getClockMicros())
}

func (s *Server) generateAndSendChunkAt(currentTime int64) {
	// Timestamp invariants:
	//   1. Each groupRuntime advances playbackTime using an exact rational frame counter
	//      anchored to CLOCK_MONOTONIC_RAW (anchor + totalFrames * 1_000_000 / sampleRate),
	//      eliminating both OS timer-wakeup timestamp jumps (>5ms hard-sync glitches) and
	//      cumulative integer rounding drift (aiosendspin#217 at 44.1kHz).
	//   2. ChunkDurationMs × sampleRate divides evenly by 1000 at every supported rate
	//      (20ms: 44.1k->882, 48k->960, 88.2k->1764, 96k->1920).
	s.runtimesMu.RLock()
	runtimes := make([]*groupRuntime, 0, len(s.runtimes))
	for _, runtime := range s.runtimes {
		runtimes = append(runtimes, runtime)
	}
	s.runtimesMu.RUnlock()
	for _, runtime := range runtimes {
		if runtime.streamAt(currentTime, s.config.Debug) {
			go s.handleTrackEnded(runtime.group.ID())
		}
	}
}

func (s *Server) handleTrackEnded(groupID string) {
	if _, err := s.multiroom.Apply(context.Background(), MultiroomCommand{
		Type:    MultiroomCommandControlPlayback,
		GroupID: groupID,
		Control: PlaybackControlTrackEnded,
	}); err != nil {
		log.Printf("Group %s failed to advance playlist after EOF: %v", groupID, err)
	}
}

// negotiateCodec picks the best codec by scanning the client's advertised
// formats in order. The client controls preference (via --preferred-codec);
// the server accepts the first codec it can handle.
//
// Supported: pcm (at source rate), flac, opus. Falls back to pcm.
type negotiatedPlayerFormat struct {
	codec    string
	channels int
}

func negotiatePlayerFormat(c *ServerClient, sourceSampleRate, sourceChannels int) negotiatedPlayerFormat {
	if c.capabilities == nil {
		return negotiatedPlayerFormat{codec: "pcm", channels: sourceChannels}
	}

	for _, format := range c.capabilities.SupportedFormats {
		if format.Channels != 1 && format.Channels != 2 {
			continue
		}
		switch format.Codec {
		case "pcm":
			if format.SampleRate == sourceSampleRate && format.BitDepth == DefaultBitDepth {
				return negotiatedPlayerFormat{codec: "pcm", channels: format.Channels}
			}
		case "flac":
			return negotiatedPlayerFormat{codec: "flac", channels: format.Channels}
		case "opus":
			return negotiatedPlayerFormat{codec: "opus", channels: format.Channels}
		}
	}

	return negotiatedPlayerFormat{codec: "pcm", channels: sourceChannels}
}

func convertChannels(samples []int32, sourceChannels, targetChannels int) []int32 {
	if sourceChannels == targetChannels || len(samples) == 0 {
		return samples
	}
	if sourceChannels == 2 && targetChannels == 1 {
		mono := make([]int32, len(samples)/2)
		for frame := range mono {
			left := int64(samples[frame*2])
			right := int64(samples[frame*2+1])
			mono[frame] = int32((left + right) / 2)
		}
		return mono
	}
	if sourceChannels == 1 && targetChannels == 2 {
		stereo := make([]int32, len(samples)*2)
		for frame, sample := range samples {
			stereo[frame*2] = sample
			stereo[frame*2+1] = sample
		}
		return stereo
	}
	return samples
}

func strPtr(s string) *string {
	return &s
}

// CreateAudioChunk packs timestamp + payload into a Sendspin binary frame:
// [1 byte message type][8 byte big-endian timestamp (µs)][audio bytes].
func CreateAudioChunk(timestamp int64, audioData []byte) []byte {
	chunk := make([]byte, 1+8+len(audioData))
	chunk[0] = AudioChunkMessageType
	binary.BigEndian.PutUint64(chunk[1:9], uint64(timestamp))
	copy(chunk[9:], audioData)
	return chunk
}

// CreateArtworkChunk packs an artwork frame: [1 byte message type][8 byte timestamp (us)][image bytes].
// Channel is 0-3, mapping to the artwork channel message types.
func CreateArtworkChunk(channel int, timestamp int64, imageData []byte) []byte {
	chunk := make([]byte, protocol.BinaryMessageHeaderSize+len(imageData))
	chunk[0] = byte(protocol.ArtworkChannel0MessageType + channel)
	binary.BigEndian.PutUint64(chunk[1:protocol.BinaryMessageHeaderSize], uint64(timestamp))
	copy(chunk[protocol.BinaryMessageHeaderSize:], imageData)
	return chunk
}

func CreateVisualizerChunk(messageType int, timestamp int64, payload []byte) []byte {
	chunk := make([]byte, protocol.BinaryMessageHeaderSize+len(payload))
	chunk[0] = byte(messageType)
	binary.BigEndian.PutUint64(chunk[1:protocol.BinaryMessageHeaderSize], uint64(timestamp))
	copy(chunk[protocol.BinaryMessageHeaderSize:], payload)
	return chunk
}

// convertToInt16 converts int32 samples to int16 (for Opus encoding)
func convertToInt16(samples []int32) []int16 {
	result := make([]int16, len(samples))
	for i, s := range samples {
		result[i] = int16(s >> 8)
	}
	return result
}

// encodePCM encodes int32 samples as 24-bit PCM bytes
func encodePCM(samples []int32) []byte {
	output := make([]byte, len(samples)*3)
	for i, sample := range samples {
		output[i*3] = byte(sample)
		output[i*3+1] = byte(sample >> 8)
		output[i*3+2] = byte(sample >> 16)
	}
	return output
}
