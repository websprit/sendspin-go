// ABOUTME: Streaming linear resampler with a runtime-adjustable playback ratio
// ABOUTME: Preserves interpolation state across audio chunk boundaries
package audio

import "math"

// AdaptiveResampler makes very small, smooth rate corrections while retaining
// state across input chunks. Positive ppm consumes input faster and therefore
// produces slightly fewer output frames.
type AdaptiveResampler struct {
	channels       int
	inputPerOutput float64
	position       float64
	pending        []int32
}

func NewAdaptiveResampler(channels int) *AdaptiveResampler {
	if channels <= 0 {
		channels = 1
	}
	return &AdaptiveResampler{
		channels:       channels,
		inputPerOutput: 1,
	}
}

// SetAdjustmentPPM updates the rate correction without resetting stream state.
func (r *AdaptiveResampler) SetAdjustmentPPM(ppm float64) {
	// The controller normally limits this to ±500 ppm. Keep a wider local
	// safety bound so misuse cannot create a zero or negative step.
	ppm = clampFloat(ppm, -5000, 5000)
	r.inputPerOutput = 1 + ppm/1_000_000
}

// Process appends interleaved input and returns all output frames that can be
// interpolated without guessing beyond the latest input frame.
func (r *AdaptiveResampler) Process(input []int32) []int32 {
	completeSamples := len(input) - len(input)%r.channels
	if completeSamples > 0 {
		r.pending = append(r.pending, input[:completeSamples]...)
	}

	frames := len(r.pending) / r.channels
	if frames < 2 {
		return nil
	}

	estimatedFrames := int(math.Ceil(float64(frames)/r.inputPerOutput)) + 1
	output := make([]int32, 0, estimatedFrames*r.channels)

	for r.position+1 < float64(frames) {
		leftFrame := int(r.position)
		fraction := r.position - float64(leftFrame)
		rightFrame := leftFrame + 1

		for channel := 0; channel < r.channels; channel++ {
			left := r.pending[leftFrame*r.channels+channel]
			right := r.pending[rightFrame*r.channels+channel]
			value := float64(left)*(1-fraction) + float64(right)*fraction
			output = append(output, int32(math.Round(value)))
		}

		r.position += r.inputPerOutput
	}

	consumedFrames := int(r.position)
	if consumedFrames > 0 {
		copy(r.pending, r.pending[consumedFrames*r.channels:])
		r.pending = r.pending[:len(r.pending)-consumedFrames*r.channels]
		r.position -= float64(consumedFrames)
	}

	return output
}

// Drain emits the final frame retained for cross-chunk interpolation and then
// resets the resampler for a new stream.
func (r *AdaptiveResampler) Drain() []int32 {
	frames := len(r.pending) / r.channels
	if frames == 0 {
		r.Reset()
		return nil
	}
	lastFrame := append([]int32(nil), r.pending[(frames-1)*r.channels:frames*r.channels]...)
	output := r.Process(lastFrame)
	r.Reset()
	return output
}

func (r *AdaptiveResampler) Reset() {
	r.position = 0
	r.pending = r.pending[:0]
	r.inputPerOutput = 1
}
