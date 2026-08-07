// ABOUTME: Defines the streaming rate-correction seam used by the audio clock
// ABOUTME: Allows quality-focused and low-cost resamplers to share one controller
package audio

// RateResampler applies small playback-rate corrections to an interleaved PCM
// stream. Implementations retain filter and fractional-position state across
// Process calls; Reset starts a new, unrelated stream.
type RateResampler interface {
	SetAdjustmentPPM(ppm float64)
	Process(input []int32) []int32
	Drain() []int32
	Reset()
}

var (
	_ RateResampler = (*AdaptiveResampler)(nil)
	_ RateResampler = (*SincResampler)(nil)
)
