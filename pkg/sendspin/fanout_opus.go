// ABOUTME: Group-level shared Opus encoder pool for single-encode zero-copy fan-out
// ABOUTME: Multi-tier hysteresis ABR driven by proactive queue watermarks and write latency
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

// congestionLevel classifies per-tick outbound network health for a shared Opus lane.
type congestionLevel int

const (
	congestionNone     congestionLevel = iota // Low queue fill & low write latency: eligible for step-up recovery
	congestionHold                            // Hysteresis deadband: neither step down nor step up
	congestionModerate                        // Proactive warning (elevated queue fill or slow writes, no drops yet)
	congestionSevere                          // Outbound queue overflow / drop or critically full queue
)

func (c congestionLevel) String() string {
	switch c {
	case congestionSevere:
		return "severe"
	case congestionModerate:
		return "moderate"
	case congestionHold:
		return "elevated"
	default:
		return "normal"
	}
}

var stereoOpusBitrateTiers = [...]int{
	OpusBitrateStereoPair,        // Tier 0: 256 kbps
	OpusBitrateStereoMultiroom,   // Tier 1: 192 kbps
	OpusBitrateStereoFallback,    // Tier 2: 128 kbps
	OpusBitrateStereoConstrained, // Tier 3:  96 kbps
	OpusBitrateStereoEmergency,   // Tier 4:  64 kbps
}

const maxOpusBitrateTier = len(stereoOpusBitrateTiers) - 1

func baseOpusBitrateTier(activeMembers int) int {
	if activeMembers >= 3 {
		return 1 // 192 kbps
	}
	return 0 // 256 kbps
}

func bitrateForTier(channels, tier int) int {
	if tier < 0 {
		tier = 0
	}
	if tier > maxOpusBitrateTier {
		tier = maxOpusBitrateTier
	}
	stereo := stereoOpusBitrateTiers[tier]
	if channels <= 1 {
		return stereo / 2
	}
	return stereo
}

// targetOpusBitrate returns the adaptive target bitrate (bps) for a shared Opus
// stream based on target channels, online group member count, and degrade tier.
func targetOpusBitrate(channels, activeMembers, degradeTier int) int {
	tier := baseOpusBitrateTier(activeMembers)
	if degradeTier > tier {
		tier = degradeTier
	}
	return bitrateForTier(channels, tier)
}

type sharedOpusLane struct {
	channels          int
	sourceRate        int
	resampler         *audio.Resampler
	encoder           opusFrameEncoder
	currentBitrate    int
	lastActiveMembers int
	degradeTier       int // 0 = healthy (use base tier), 1..4 = capped down to tier N
	moderateTicks     int
	cleanTicks        int
	downshiftCooldown int
	lastCongestion    congestionLevel
}

// sharedOpusPool owns one Opus encoder + resampler per target channel layout
// (mono/stereo) for a playback group, so N group speakers share one encode pass
// and receive the same immutable binary audio chunk slice without copying.
type sharedOpusPool struct {
	mu                     sync.Mutex
	factory                opusEncoderFactory
	moderateTriggerTicks   int
	downshiftCooldownTicks int
	recoveryTicks          int
	inheritedDegradeTier   map[int]int
	lanes                  map[int]*sharedOpusLane
}

func newSharedOpusPool(factory opusEncoderFactory) *sharedOpusPool {
	if factory == nil {
		factory = defaultOpusEncoderFactory
	}
	return &sharedOpusPool{
		factory:                factory,
		moderateTriggerTicks:   OpusBitrateModerateTriggerTicks,
		downshiftCooldownTicks: OpusBitrateDownshiftCooldownTicks,
		recoveryTicks:          OpusBitrateRecoveryTicks,
		inheritedDegradeTier:   make(map[int]int),
		lanes:                  make(map[int]*sharedOpusLane),
	}
}

// inheritStateFrom carries active congestion degrade tiers across track-switch
// groupRuntime replacements so switching songs on weak Wi-Fi does not abruptly
// spike bitrate back to 256 kbps and re-trigger congestion.
func (p *sharedOpusPool) inheritStateFrom(prev *sharedOpusPool) {
	if p == nil || prev == nil || p == prev {
		return
	}
	prev.mu.Lock()
	carried := make(map[int]int, len(prev.lanes)+len(prev.inheritedDegradeTier))
	for ch, tier := range prev.inheritedDegradeTier {
		if tier > 0 {
			carried[ch] = tier
		}
	}
	for ch, lane := range prev.lanes {
		if lane != nil && lane.degradeTier > 0 {
			carried[ch] = lane.degradeTier
		}
	}
	prev.mu.Unlock()

	if len(carried) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for ch, tier := range carried {
		p.inheritedDegradeTier[ch] = tier
		if lane, ok := p.lanes[ch]; ok && lane != nil && tier > lane.degradeTier {
			lane.degradeTier = tier
			p.applyBitrateLocked(lane, targetOpusBitrate(ch, lane.lastActiveMembers, lane.degradeTier), "inherited")
		}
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

	initialDegrade := p.inheritedDegradeTier[targetChannels]
	lane := &sharedOpusLane{
		channels:          targetChannels,
		sourceRate:        sourceRate,
		resampler:         resampler,
		encoder:           encoder,
		currentBitrate:    encoder.Bitrate(),
		lastActiveMembers: 1,
		degradeTier:       initialDegrade,
	}
	if initialDegrade > 0 {
		p.applyBitrateLocked(lane, targetOpusBitrate(targetChannels, 1, initialDegrade), "inherited")
	}
	p.lanes[targetChannels] = lane
	return lane, nil
}

func (p *sharedOpusPool) applyBitrateLocked(lane *sharedOpusLane, desired int, reason string) {
	if desired == lane.currentBitrate {
		return
	}
	prev := lane.currentBitrate
	if err := lane.encoder.SetBitrate(desired); err != nil {
		log.Printf("Shared Opus encoder bitrate update (%d -> %d bps, %s) failed: %v", prev, desired, reason, err)
		return
	}
	lane.currentBitrate = desired
	log.Printf("Shared Opus encoder (%dch) bitrate updated: %d -> %d bps (%s, members=%d, degrade_tier=%d)",
		lane.channels, prev, desired, reason, lane.lastActiveMembers, lane.degradeTier)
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
	if activeMembers < 1 {
		activeMembers = 1
	}
	lane.lastActiveMembers = activeMembers

	desired := targetOpusBitrate(targetChannels, activeMembers, lane.degradeTier)
	p.applyBitrateLocked(lane, desired, "target")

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

// observeNetworkState feeds per-tick worst-member congestion into the multi-tier
// hysteresis ABR state machine:
//   - severe (drop or queue >= 70%): jumps immediately to <= 128 kbps, then steps down
//     further (96 -> 64 kbps) after each cooldown if severe congestion persists.
//   - moderate (queue >= 30% or slow write >= 80ms): proactively steps down one tier
//     after moderateTriggerTicks (300ms) before outbound drops happen.
//   - hold (hysteresis deadband 15%..30%): preserves current tier without oscillating.
//   - none (clean < 15% & fast writes): steps up one tier per recoveryTicks (10s).
func (p *sharedOpusPool) observeNetworkState(targetChannels int, level congestionLevel) {
	p.mu.Lock()
	defer p.mu.Unlock()

	lane, ok := p.lanes[targetChannels]
	if !ok {
		return
	}
	lane.lastCongestion = level
	if lane.downshiftCooldown > 0 {
		lane.downshiftCooldown--
	}

	baseTier := baseOpusBitrateTier(lane.lastActiveMembers)
	effectiveTier := baseTier
	if lane.degradeTier > effectiveTier {
		effectiveTier = lane.degradeTier
	}

	switch level {
	case congestionSevere:
		lane.cleanTicks = 0
		lane.moderateTicks = 0
		if effectiveTier < 2 {
			// Immediately drop to fallback tier (128 kbps) to arrest buffer overflow.
			lane.degradeTier = 2
			lane.downshiftCooldown = p.downshiftCooldownTicks
			p.applyBitrateLocked(lane, targetOpusBitrate(targetChannels, lane.lastActiveMembers, lane.degradeTier), "severe-fallback")
		} else if lane.downshiftCooldown == 0 && effectiveTier < maxOpusBitrateTier {
			lane.degradeTier = effectiveTier + 1
			lane.downshiftCooldown = p.downshiftCooldownTicks
			p.applyBitrateLocked(lane, targetOpusBitrate(targetChannels, lane.lastActiveMembers, lane.degradeTier), "severe-stepdown")
		}

	case congestionModerate:
		lane.cleanTicks = 0
		lane.moderateTicks++
		if lane.moderateTicks >= p.moderateTriggerTicks && lane.downshiftCooldown == 0 {
			lane.moderateTicks = 0
			if effectiveTier < maxOpusBitrateTier {
				lane.degradeTier = effectiveTier + 1
				lane.downshiftCooldown = p.downshiftCooldownTicks
				p.applyBitrateLocked(lane, targetOpusBitrate(targetChannels, lane.lastActiveMembers, lane.degradeTier), "proactive-stepdown")
			}
		}

	case congestionHold:
		// Deadband: do not escalate, do not recover.
		lane.moderateTicks = 0
		lane.cleanTicks = 0

	case congestionNone:
		lane.moderateTicks = 0
		if lane.degradeTier > 0 {
			lane.cleanTicks++
			if lane.cleanTicks >= p.recoveryTicks {
				lane.cleanTicks = 0
				lane.degradeTier--
				if lane.degradeTier <= baseTier {
					lane.degradeTier = 0
				}
				p.applyBitrateLocked(lane, targetOpusBitrate(targetChannels, lane.lastActiveMembers, lane.degradeTier), "recovery-stepup")
			}
		}
	}
}

// observeBackpressure is kept as a convenience wrapper for binary drop/clean signals.
func (p *sharedOpusPool) observeBackpressure(targetChannels int, hadBackpressure bool) {
	if hadBackpressure {
		p.observeNetworkState(targetChannels, congestionSevere)
	} else {
		p.observeNetworkState(targetChannels, congestionNone)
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

// telemetrySnapshot returns the primary lane's active Opus bitrate and congestion label.
func (p *sharedOpusPool) telemetrySnapshot() (bitrateBPS int, congestion string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if lane, ok := p.lanes[2]; ok && lane != nil {
		return lane.currentBitrate, lane.lastCongestion.String()
	}
	if lane, ok := p.lanes[1]; ok && lane != nil {
		return lane.currentBitrate, lane.lastCongestion.String()
	}
	return 0, ""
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
