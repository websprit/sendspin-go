// ABOUTME: High-quality streaming ASRC using a polyphase windowed-sinc filter
// ABOUTME: Preserves filter history and smoothly follows small clock corrections
package audio

import (
	"math"
	"sync"
)

const (
	sincTaps       = 128
	sincPhases     = 1024
	sincCutoff     = 0.94
	sincHistory    = sincTaps/2 - 1
	maxResamplePPM = 5000
	phaseUnit      = uint64(1) << 32
)

var (
	sincTableOnce sync.Once
	sincTable     [sincPhases + 1][sincTaps]float64
)

// SincResampler makes small, smooth rate corrections with a band-limited,
// four-term Blackman-Harris-windowed sinc interpolator. The phase table is
// shared by all streams; each stream retains only its own PCM history.
//
// Positive ppm consumes input faster and therefore produces slightly fewer
// output frames, matching DriftController's sign convention.
type SincResampler struct {
	channels       int
	inputPerOutput float64
	position       uint64
	step           uint64
	pending        []int32
}

// NewSincResampler creates a high-quality streaming resampler. Its symmetric
// FIR needs roughly sincTaps/2 frames of look-ahead, which appears as a fixed
// startup delay rather than long-term clock drift.
func NewSincResampler(channels int) *SincResampler {
	if channels <= 0 {
		channels = 1
	}
	sincTableOnce.Do(buildSincTable)

	r := &SincResampler{channels: channels}
	r.Reset()
	return r
}

// SetAdjustmentPPM updates the conversion ratio without resetting FIR history.
func (r *SincResampler) SetAdjustmentPPM(ppm float64) {
	ppm = clampFloat(ppm, -maxResamplePPM, maxResamplePPM)
	r.inputPerOutput = 1 + ppm/1_000_000
	r.step = uint64(math.Round(r.inputPerOutput * float64(phaseUnit)))
}

// Process appends interleaved input and returns every frame for which the
// symmetric FIR has enough future input. The retained look-ahead becomes
// available naturally when the next chunk arrives.
func (r *SincResampler) Process(input []int32) []int32 {
	completeSamples := len(input) - len(input)%r.channels
	if completeSamples > 0 {
		r.pending = append(r.pending, input[:completeSamples]...)
	}

	frames := len(r.pending) / r.channels
	if frames < sincTaps {
		return nil
	}

	estimatedFrames := int(math.Ceil(float64(frames-sincTaps+1)/r.inputPerOutput)) + 1
	output := make([]int32, 0, estimatedFrames*r.channels)

	for {
		baseFrame := int(r.position >> 32)
		leftFrame := baseFrame - sincHistory
		if leftFrame < 0 || leftFrame+sincTaps > frames {
			break
		}

		fraction := uint64(uint32(r.position))
		scaledPhase := fraction * sincPhases
		phase := int(scaledPhase >> 32)
		phaseMix := float64(uint32(scaledPhase)) / float64(phaseUnit)

		for channel := 0; channel < r.channels; channel++ {
			var sum float64
			for tap := 0; tap < sincTaps; tap++ {
				coefficient := sincTable[phase][tap]
				coefficient += (sincTable[phase+1][tap] - coefficient) * phaseMix
				sum += float64(r.pending[(leftFrame+tap)*r.channels+channel]) * coefficient
			}
			output = append(output, roundedInt32(sum))
		}

		r.position += r.step
	}

	// Retain exactly the history needed by the next output frame.
	consumedFrames := int(r.position>>32) - sincHistory
	if consumedFrames > 0 {
		copy(r.pending, r.pending[consumedFrames*r.channels:])
		r.pending = r.pending[:len(r.pending)-consumedFrames*r.channels]
		r.position -= uint64(consumedFrames) * phaseUnit
	}

	return output
}

// Drain supplies the symmetric FIR's missing future samples as silence, emits
// the retained end of a finite stream, and resets state for the next stream.
func (r *SincResampler) Drain() []int32 {
	padding := make([]int32, (sincTaps/2)*r.channels)
	output := r.Process(padding)
	r.Reset()
	return output
}

// Reset clears stream history and returns the ratio to exactly 1:1.
func (r *SincResampler) Reset() {
	r.inputPerOutput = 1
	r.step = phaseUnit
	r.position = uint64(sincHistory) * phaseUnit
	initialSamples := sincHistory * r.channels
	if cap(r.pending) < initialSamples {
		r.pending = make([]int32, initialSamples)
	} else {
		r.pending = r.pending[:initialSamples]
		clear(r.pending)
	}
}

func buildSincTable() {
	for phase := 0; phase <= sincPhases; phase++ {
		fraction := float64(phase) / sincPhases
		var sum float64
		for tap := 0; tap < sincTaps; tap++ {
			offset := float64(tap-sincHistory) - fraction
			coefficient := sincCutoff * sinc(sincCutoff*offset) * blackmanHarris(offset)
			sincTable[phase][tap] = coefficient
			sum += coefficient
		}
		// Unity DC gain prevents buffer correction from changing volume.
		for tap := range sincTable[phase] {
			sincTable[phase][tap] /= sum
		}
	}
}

func sinc(value float64) float64 {
	if math.Abs(value) < 1e-12 {
		return 1
	}
	value *= math.Pi
	return math.Sin(value) / value
}

func blackmanHarris(offset float64) float64 {
	const (
		a0 = 0.35875
		a1 = 0.48829
		a2 = 0.14128
		a3 = 0.01168
	)
	support := float64(sincTaps) / 2
	if math.Abs(offset) >= support {
		return 0
	}
	angle := math.Pi * offset / support
	return a0 + a1*math.Cos(angle) + a2*math.Cos(2*angle) + a3*math.Cos(3*angle)
}

func roundedInt32(value float64) int32 {
	if value >= math.MaxInt32 {
		return math.MaxInt32
	}
	if value <= math.MinInt32 {
		return math.MinInt32
	}
	return int32(math.Round(value))
}
