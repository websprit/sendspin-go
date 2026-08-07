// ABOUTME: Specifies the streaming behavior of the high-quality sinc ASRC
// ABOUTME: Covers chunk continuity, drift direction, reset, and DC accuracy
package audio

import (
	"math"
	"slices"
	"testing"
)

func TestSincResampler_StreamingChunksMatchSingleChunk(t *testing.T) {
	input := makeStereoSine(48000, 997, 24000)

	whole := NewSincResampler(2)
	whole.SetAdjustmentPPM(350)
	want := whole.Process(input)

	split := NewSincResampler(2)
	split.SetAdjustmentPPM(350)
	var got []int32
	for offset := 0; offset < len(input); {
		next := min(offset+746, len(input))
		got = append(got, split.Process(input[offset:next])...)
		offset = next
	}

	if !slices.Equal(got, want) {
		t.Fatalf("split output differs from whole output: got %d samples, want %d", len(got), len(want))
	}
}

func TestSincResampler_AdjustmentDirectionMatchesAudioClock(t *testing.T) {
	input := make([]int32, 48000)

	fast := NewSincResampler(1)
	fast.SetAdjustmentPPM(500)
	fastFrames := len(fast.Process(input))

	slow := NewSincResampler(1)
	slow.SetAdjustmentPPM(-500)
	slowFrames := len(slow.Process(input))

	if fastFrames >= slowFrames {
		t.Fatalf("positive ppm produced %d frames, negative ppm produced %d; positive must consume input faster", fastFrames, slowFrames)
	}
}

func TestSincResampler_PreservesConstantSignalAfterStartup(t *testing.T) {
	const level = int32(1 << 28)
	input := make([]int32, 4096)
	for i := range input {
		input[i] = level
	}

	r := NewSincResampler(1)
	output := r.Process(input)
	if len(output) < 3000 {
		t.Fatalf("unexpectedly short output: %d", len(output))
	}

	// Ignore the causal filter's zero-padded startup transient.
	for i, sample := range output[256:] {
		if delta := abs64(int64(sample) - int64(level)); delta > 2 {
			t.Fatalf("constant signal changed at frame %d: got %d, want %d (delta %d)", i+256, sample, level, delta)
		}
	}
}

func TestSincResampler_BandLimitsNearNyquist(t *testing.T) {
	const sampleRate = 48000
	passband := monoSine(sampleRate, 20000, sampleRate)
	stopband := monoSine(sampleRate, 23900, sampleRate)

	passOutput := NewSincResampler(1).Process(passband)
	stopOutput := NewSincResampler(1).Process(stopband)
	passGain := rms(passOutput[512:]) / rms(passband[512:len(passOutput)])
	stopGain := rms(stopOutput[512:]) / rms(stopband[512:len(stopOutput)])

	if passGain < 0.99 {
		t.Errorf("20kHz passband gain = %.6f, want at least 0.99", passGain)
	}
	if stopGain > 0.001 {
		t.Errorf("23.9kHz stopband gain = %.6f, want at most 0.001 (-60dB)", stopGain)
	}
}

func TestSincResampler_ResetRestoresInitialState(t *testing.T) {
	input := makeStereoSine(48000, 440, 4096)
	r := NewSincResampler(2)
	r.SetAdjustmentPPM(123)
	want := slices.Clone(r.Process(input))

	r.Reset()
	r.SetAdjustmentPPM(123)
	got := r.Process(input)
	if !slices.Equal(got, want) {
		t.Fatal("output after Reset differs from a fresh stream")
	}
}

func TestSincResampler_DrainPreservesFiniteStreamFrameCount(t *testing.T) {
	input := monoSine(48000, 440, 4096)
	r := NewSincResampler(1)
	output := append([]int32(nil), r.Process(input)...)
	output = append(output, r.Drain()...)

	if len(output) != len(input) {
		t.Fatalf("drained output has %d frames, want %d", len(output), len(input))
	}
}

func makeStereoSine(sampleRate int, frequency float64, frames int) []int32 {
	result := make([]int32, frames*2)
	for frame := 0; frame < frames; frame++ {
		value := int32(math.Round(math.Sin(2*math.Pi*frequency*float64(frame)/float64(sampleRate)) * (1 << 29)))
		result[frame*2] = value
		result[frame*2+1] = -value
	}
	return result
}

func monoSine(sampleRate int, frequency float64, frames int) []int32 {
	result := make([]int32, frames)
	for frame := range result {
		result[frame] = int32(math.Round(math.Sin(2*math.Pi*frequency*float64(frame)/float64(sampleRate)) * (1 << 28)))
	}
	return result
}

func rms(samples []int32) float64 {
	var sum float64
	for _, sample := range samples {
		value := float64(sample)
		sum += value * value
	}
	return math.Sqrt(sum / float64(len(samples)))
}

func abs64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

func BenchmarkSincResampler_Stereo48kTwentyMillisecondChunk(b *testing.B) {
	input := makeStereoSine(48000, 997, 960)
	r := NewSincResampler(2)
	r.Process(input) // prime FIR history and exclude coefficient-table setup
	b.ReportAllocs()
	b.SetBytes(int64(len(input) * 4))
	b.ResetTimer()
	for range b.N {
		r.Process(input)
	}
}
