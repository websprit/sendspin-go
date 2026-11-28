// ABOUTME: Opus audio encoder for bandwidth-efficient streaming
// ABOUTME: Wraps libopus to encode PCM audio to Opus format
package encode

import (
	"fmt"
	"log"
	"sync"

	"gopkg.in/hraban/opus.v2"
)

const (
	minOpusBitrate = 6000
	maxOpusBitrate = 510000
)

// OpusEncoder wraps the Opus encoder with thread-safe dynamic bitrate control.
type OpusEncoder struct {
	mu         sync.Mutex
	encoder    *opus.Encoder
	sampleRate int
	channels   int
	frameSize  int // samples per channel per frame
	bitrate    int
}

// NewOpusEncoder creates a new Opus encoder with default bitrate (128 kbps per channel).
// frameSize is in samples per channel (e.g., 960 for 20ms at 48kHz).
func NewOpusEncoder(sampleRate, channels, frameSize int) (*OpusEncoder, error) {
	return NewOpusEncoderWithBitrate(sampleRate, channels, frameSize, 128000*channels)
}

// NewOpusEncoderWithBitrate creates a new Opus encoder configured with an explicit target bitrate.
func NewOpusEncoderWithBitrate(sampleRate, channels, frameSize, bitrate int) (*OpusEncoder, error) {
	// AppAudio mode tunes the encoder for full-bandwidth music rather than speech
	encoder, err := opus.NewEncoder(sampleRate, channels, opus.AppAudio)
	if err != nil {
		return nil, fmt.Errorf("failed to create opus encoder: %w", err)
	}

	if bitrate <= 0 {
		bitrate = 128000 * channels
	}
	if err := encoder.SetBitrate(bitrate); err != nil {
		log.Printf("Warning: Failed to set Opus bitrate: %v", err)
	}

	return &OpusEncoder{
		encoder:    encoder,
		sampleRate: sampleRate,
		channels:   channels,
		frameSize:  frameSize,
		bitrate:    bitrate,
	}, nil
}

// SetBitrate dynamically adjusts the encoder target bitrate in bits per second.
func (e *OpusEncoder) SetBitrate(bitrate int) error {
	if bitrate < minOpusBitrate || bitrate > maxOpusBitrate {
		return fmt.Errorf("opus bitrate %d out of supported range [%d, %d]", bitrate, minOpusBitrate, maxOpusBitrate)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.encoder.SetBitrate(bitrate); err != nil {
		return fmt.Errorf("failed to set opus bitrate: %w", err)
	}
	e.bitrate = bitrate
	return nil
}

// Bitrate returns the last configured target bitrate in bits per second.
func (e *OpusEncoder) Bitrate() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.bitrate
}

// Encode encodes PCM samples to Opus.
// Input: []int16 interleaved samples; output: single Opus packet.
func (e *OpusEncoder) Encode(pcm []int16) ([]byte, error) {
	// Opus spec maximum packet size is 4000 bytes
	output := make([]byte, 4000)

	e.mu.Lock()
	n, err := e.encoder.Encode(pcm, output)
	e.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("opus encode failed: %w", err)
	}

	return output[:n], nil
}

// Close is a no-op; opus.Encoder has no Close method.
func (e *OpusEncoder) Close() error {
	return nil
}
