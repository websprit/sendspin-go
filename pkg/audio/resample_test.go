// ABOUTME: Tests fixed-rate interleaved PCM resampling.
// ABOUTME: Locks exact chunk sizes required by packet codecs such as Opus.
package audio

import "testing"

func TestResampler44100To48000ProducesExactStereoChunk(t *testing.T) {
	const (
		channels    = 2
		inputFrames = 882
		wantFrames  = 960
	)

	resampler := NewResampler(44100, 48000, channels)
	input := make([]int32, inputFrames*channels)
	for i := range input {
		input[i] = int32(i)
	}

	for chunk := 0; chunk < 3; chunk++ {
		output := make([]int32, resampler.OutputSamplesNeeded(len(input)))
		if got, want := resampler.Resample(input, output), wantFrames*channels; got != want {
			t.Fatalf("chunk %d output samples = %d, want %d", chunk, got, want)
		}
	}
}
