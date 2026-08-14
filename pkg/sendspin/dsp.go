// ABOUTME: Per-group PCM DSP helpers for gain, loudness normalization, EQ, and crossfade
// ABOUTME: Keeps default playback byte-identical by doing no work for zero-valued settings
package sendspin

import (
	"fmt"
	"math"
)

const (
	minSample24 = -1 << 23
	maxSample24 = 1<<23 - 1
)

// DSPSpec is persisted in each multiroom group and applied once before fan-out.
// All fields default to the neutral/pass-through value.
type DSPSpec struct {
	CrossfadeMS           int     `json:"crossfade_ms"`
	GainDB                float64 `json:"gain_db"`
	LoudnessNormalization bool    `json:"loudness_normalization"`
	EQ                    EQSpec  `json:"eq"`
}

type EQSpec struct {
	LowDB  float64 `json:"low_db"`
	MidDB  float64 `json:"mid_db"`
	HighDB float64 `json:"high_db"`
}

func dspSpecOrDefault(spec *DSPSpec) DSPSpec {
	if spec == nil {
		return DSPSpec{}
	}
	out := *spec
	return out
}

func validateDSPSpec(spec DSPSpec) error {
	if spec.CrossfadeMS < 0 || spec.CrossfadeMS > 10_000 {
		return fmt.Errorf("%w: dsp.crossfade_ms must be in [0,10000]", ErrMultiroomInvalidCommand)
	}
	if math.IsNaN(spec.GainDB) || math.IsInf(spec.GainDB, 0) || spec.GainDB < -24 || spec.GainDB > 12 {
		return fmt.Errorf("%w: dsp.gain_db must be in [-24,12]", ErrMultiroomInvalidCommand)
	}
	if math.IsNaN(spec.EQ.LowDB) || math.IsInf(spec.EQ.LowDB, 0) || spec.EQ.LowDB < -12 || spec.EQ.LowDB > 12 {
		return fmt.Errorf("%w: dsp.eq.low_db must be in [-12,12]", ErrMultiroomInvalidCommand)
	}
	if math.IsNaN(spec.EQ.MidDB) || math.IsInf(spec.EQ.MidDB, 0) || spec.EQ.MidDB < -12 || spec.EQ.MidDB > 12 {
		return fmt.Errorf("%w: dsp.eq.mid_db must be in [-12,12]", ErrMultiroomInvalidCommand)
	}
	if math.IsNaN(spec.EQ.HighDB) || math.IsInf(spec.EQ.HighDB, 0) || spec.EQ.HighDB < -12 || spec.EQ.HighDB > 12 {
		return fmt.Errorf("%w: dsp.eq.high_db must be in [-12,12]", ErrMultiroomInvalidCommand)
	}
	return nil
}

func (s DSPSpec) isPassthrough() bool {
	return s.GainDB == 0 && !s.LoudnessNormalization &&
		s.EQ.LowDB == 0 && s.EQ.MidDB == 0 && s.EQ.HighDB == 0
}

type dspProcessor struct {
	spec       DSPSpec
	sampleRate int
	channels   int
	eq         []channelEQState
}

type channelEQState struct {
	low  float64
	high float64
}

func newDSPProcessor(spec DSPSpec, sampleRate, channels int) *dspProcessor {
	p := &dspProcessor{}
	p.Reset(spec, sampleRate, channels)
	return p
}

func (p *dspProcessor) Reset(spec DSPSpec, sampleRate, channels int) {
	p.spec = dspSpecOrDefault(&spec)
	p.sampleRate = sampleRate
	p.channels = channels
	if channels < 1 {
		channels = 1
	}
	p.eq = make([]channelEQState, channels)
}

func (p *dspProcessor) Apply(samples []int32, source AudioSource) []int32 {
	if p == nil || p.spec.isPassthrough() || len(samples) == 0 {
		return samples
	}
	gainDB := p.spec.GainDB
	if p.spec.LoudnessNormalization {
		if loud, ok := source.(LoudnessGainAudioSource); ok {
			if trackGain, has := loud.ReplayGainTrackGainDB(); has {
				gainDB += trackGain
			}
		}
	}
	gain := math.Pow(10, gainDB/20)
	lowGain := math.Pow(10, p.spec.EQ.LowDB/20)
	midGain := math.Pow(10, p.spec.EQ.MidDB/20)
	highGain := math.Pow(10, p.spec.EQ.HighDB/20)
	eqEnabled := p.spec.EQ.LowDB != 0 || p.spec.EQ.MidDB != 0 || p.spec.EQ.HighDB != 0
	out := make([]int32, len(samples))
	if !eqEnabled {
		for i, sample := range samples {
			out[i] = clip24(float64(sample) * gain)
		}
		return out
	}
	lowAlpha := lowpassAlpha(250, p.sampleRate)
	highAlpha := lowpassAlpha(4000, p.sampleRate)
	channels := p.channels
	if channels <= 0 {
		channels = 1
	}
	for i, sample := range samples {
		ch := i % channels
		x := float64(sample)
		state := &p.eq[ch]
		state.low += lowAlpha * (x - state.low)
		state.high += highAlpha * (x - state.high)
		low := state.low
		high := x - state.high
		mid := x - low - high
		out[i] = clip24((low*lowGain + mid*midGain + high*highGain) * gain)
	}
	return out
}

func lowpassAlpha(cutoff, sampleRate int) float64 {
	if sampleRate <= 0 {
		sampleRate = 48000
	}
	rc := 1 / (2 * math.Pi * float64(cutoff))
	dt := 1 / float64(sampleRate)
	return dt / (rc + dt)
}

func clip24(value float64) int32 {
	if value > maxSample24 {
		return maxSample24
	}
	if value < minSample24 {
		return minSample24
	}
	return int32(math.Round(value))
}

func mixEqualPower(current, next []int32, startProgress, progressStep float64) []int32 {
	return mixEqualPowerAt(current, next, 0, startProgress, progressStep)
}

func mixEqualPowerAt(current, next []int32, currentOffset int, startProgress, progressStep float64) []int32 {
	if len(current) == 0 || len(next) == 0 {
		return current
	}
	if currentOffset < 0 {
		currentOffset = 0
	}
	if currentOffset >= len(current) {
		return current
	}
	limit := len(current) - currentOffset
	if len(next) < limit {
		limit = len(next)
	}
	out := append([]int32(nil), current...)
	progress := startProgress
	for i := 0; i < limit; i++ {
		if progress < 0 {
			progress = 0
		}
		if progress > 1 {
			progress = 1
		}
		theta := progress * math.Pi / 2
		dst := currentOffset + i
		out[dst] = clip24(float64(current[dst])*math.Cos(theta) + float64(next[i])*math.Sin(theta))
		progress += progressStep
	}
	return out
}
