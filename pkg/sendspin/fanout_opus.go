// ABOUTME: Group-level shared Opus encoder pool for single-encode zero-copy fan-out
// ABOUTME: Dynamically adjusts bitrate by active speaker count and send backpressure
package sendspin

import (
	"fmt"
	"log"
	"sync"

	"github.com/Sendspin/sendspin-go/pkg/audio"
	"github.com/Sendspin/sendspin-go/pkg/audio/encode"
)

// opusFrameEncoder abstracts encode.OpusEncoder so fan-out and bitrate
// adaptation can be unit-tested deterministically without CGo overhead.
type opusFrameEncoder interface {
	Encode(pcm []int16) ([]byte, error)
	SetBitrate(bitrate int) error
	Bitrate() int
	Close() error
}

type opusEncoderFactory func(sampleRate, channels, chunkSamples int) (opusFrameEncoder, error)

func defaultOpusEncoderFactory(sampleRate, channels, chunkSamples int) (opusFrameEncoder, error) {
	return encode.NewOpusEncoder(sampleRate, channels, chunkSamples)
}

// targetOpusBitrate returns the adaptive target bitrate (bps) for a shared Opus
// stream based on target channels, online group member count, and backpressure state.
func targetOpusBitrate(channels, activeMembers int, degraded bool) int {
	stereoTarget := OpusBitrateStereoPair
	switch {
	case degraded:
		stereoTarget = OpusBitrateStereoFallback
	case activeMembers >= 3:
		stereoTarget = OpusBitrateStereoMultiroom
	default:
		stereoTarget = OpusBitrateStereoPair
	}
	if channels <= 1 {
		return stereoTarget / 2
	}
	return stereoTarget
}

type sharedOpusLane struct {
	channels       int
	sourceRate     int
	resampler      *audio.Resampler
	encoder        opusFrameEncoder
	currentBitrate int
	degraded       bool
	cleanTicks     int
}

// sharedOpusPool owns one Opus encoder + resampler per target channel layout
// (mono/stereo) for a playback group, so N group speakers share one encode pass
// and receive the same immutable binary audio chunk slice without copying.
type sharedOpusPool struct {
	mu            sync.Mutex
	factory       opusEncoderFactory
	recoveryTicks int
	lanes         map[int]*sharedOpusLane
}

func newSharedOpusPool(factory opusEncoderFactory) *sharedOpusPool {
	if factory == nil {
		factory = defaultOpusEncoderFactory
	}
	return &sharedOpusPool{
		factory:       factory,
		recoveryTicks: OpusBitrateRecoveryTicks,
		lanes:         make(map[int]*sharedOpusLane),
	}
}

func (p *sharedOpusPool) ensureLane(sourceRate, targetChannels int) (*sharedOpusLane, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ensureLaneLocked(sourceRate, targetChannels)
}

func (p *sharedOpusPool) ensureLaneLocked(sourceRate, targetChannels int) (*sharedOpusLane, error) {
	if targetChannels != 1 && targetChannels != 2 {
		return nil, fmt.Errorf("unsupported opus channel count: %d", targetChannels)
	}
	if lane, ok := p.lanes[targetChannels]; ok {
		if lane.sourceRate != sourceRate {
			lane.sourceRate = sourceRate
			if sourceRate != 48000 {
				lane.resampler = audio.NewResampler(sourceRate, 48000, targetChannels)
			} else {
				lane.resampler = nil
			}
		}
		return lane, nil
	}

	opusChunkSamples := (48000 * ChunkDurationMs) / 1000
	encoder, err := p.factory(48000, targetChannels, opusChunkSamples)
	if err != nil {
		return nil, err
	}

	var resampler *audio.Resampler
	if sourceRate != 48000 {
		resampler = audio.NewResampler(sourceRate, 48000, targetChannels)
	}

	lane := &sharedOpusLane{
		channels:       targetChannels,
		sourceRate:     sourceRate,
		resampler:      resampler,
		encoder:        encoder,
		currentBitrate: encoder.Bitrate(),
	}
	p.lanes[targetChannels] = lane
	return lane, nil
}

// encodeChunk encodes the group's PCM tick exactly once for targetChannels and
// returns an immutable binary Sendspin audio chunk suitable for zero-copy fan-out.
func (p *sharedOpusPool) encodeChunk(sourceRate, sourceChannels, targetChannels, activeMembers int, samples []int32, playbackTime int64) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	lane, err := p.ensureLaneLocked(sourceRate, targetChannels)
	if err != nil {
		return nil, err
	}

	desired := targetOpusBitrate(targetChannels, activeMembers, lane.degraded)
	if desired != lane.currentBitrate {
		prev := lane.currentBitrate
		if err := lane.encoder.SetBitrate(desired); err != nil {
			log.Printf("Shared Opus encoder bitrate update (%d -> %d bps) failed: %v", prev, desired, err)
		} else {
			lane.currentBitrate = desired
			log.Printf("Shared Opus encoder (%dch) bitrate updated: %d -> %d bps (members=%d, degraded=%v)", targetChannels, prev, desired, activeMembers, lane.degraded)
		}
	}

	toEncode := convertChannels(samples, sourceChannels, targetChannels)
	if lane.resampler != nil {
		resampled := make([]int32, lane.resampler.OutputSamplesNeeded(len(toEncode)))
		written := lane.resampler.Resample(toEncode, resampled)
		toEncode = resampled[:written]
	}

	audioData, err := lane.encoder.Encode(convertToInt16(toEncode))
	if err != nil {
		return nil, err
	}
	return CreateAudioChunk(playbackTime, audioData), nil
}

// observeBackpressure feeds per-tick outbound send health back into the adaptive
// bitrate state machine. Any outbound send-queue overflow drops immediately to
// the fallback tier; sustained clean ticks restore the member-count target.
func (p *sharedOpusPool) observeBackpressure(targetChannels int, hadBackpressure bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	lane, ok := p.lanes[targetChannels]
	if !ok {
		return
	}
	if hadBackpressure {
		lane.cleanTicks = 0
		if !lane.degraded {
			lane.degraded = true
			fallback := targetOpusBitrate(targetChannels, 1, true)
			if fallback != lane.currentBitrate {
				prev := lane.currentBitrate
				if err := lane.encoder.SetBitrate(fallback); err == nil {
					lane.currentBitrate = fallback
					log.Printf("Shared Opus encoder (%dch) backpressure fallback: %d -> %d bps", targetChannels, prev, fallback)
				}
			}
		}
		return
	}

	if lane.degraded {
		lane.cleanTicks++
		if lane.cleanTicks >= p.recoveryTicks {
			lane.degraded = false
			lane.cleanTicks = 0
			log.Printf("Shared Opus encoder (%dch) backpressure cleared after %d clean ticks", targetChannels, p.recoveryTicks)
		}
	}
}

func (p *sharedOpusPool) currentBitrate(targetChannels int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	lane, ok := p.lanes[targetChannels]
	if !ok {
		return 0
	}
	return lane.currentBitrate
}

func (p *sharedOpusPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for ch, lane := range p.lanes {
		if lane != nil && lane.encoder != nil {
			_ = lane.encoder.Close()
		}
		delete(p.lanes, ch)
	}
}
