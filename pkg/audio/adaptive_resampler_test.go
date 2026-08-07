// ABOUTME: Tests streaming continuity and dynamic ratio behavior
// ABOUTME: Ensures chunk boundaries do not reset interpolation state
package audio

import (
	"math"
	"testing"
)

func TestAdaptiveResampler_SplitInputMatchesSingleBlock(t *testing.T) {
	input := make([]int32, 400)
	for frame := 0; frame < 200; frame++ {
		input[frame*2] = int32(frame * 100)
		input[frame*2+1] = int32(-frame * 100)
	}

	whole := NewAdaptiveResampler(2)
	whole.SetAdjustmentPPM(350)
	want := whole.Process(input)

	split := NewAdaptiveResampler(2)
	split.SetAdjustmentPPM(350)
	var got []int32
	for _, part := range [][]int32{input[:34], input[34:116], input[116:238], input[238:]} {
		got = append(got, split.Process(part)...)
	}

	if len(got) != len(want) {
		t.Fatalf("split output length = %d samples, want %d", len(got), len(want))
	}
	for i := range got {
		if difference := math.Abs(float64(got[i] - want[i])); difference > 1 {
			t.Fatalf("split output[%d] = %d, whole = %d", i, got[i], want[i])
		}
	}
}

func TestAdaptiveResampler_RateDirectionAndLongRunFrameCount(t *testing.T) {
	const inputFrames = 48000
	input := make([]int32, inputFrames)

	fast := NewAdaptiveResampler(1)
	fast.SetAdjustmentPPM(500)
	fastFrames := len(fast.Process(input))

	slow := NewAdaptiveResampler(1)
	slow.SetAdjustmentPPM(-500)
	slowFrames := len(slow.Process(input))

	if fastFrames >= inputFrames {
		t.Errorf("positive ppm produced %d frames, want fewer than %d", fastFrames, inputFrames)
	}
	if slowFrames <= inputFrames {
		t.Errorf("negative ppm produced %d frames, want more than %d", slowFrames, inputFrames)
	}

	wantFast := float64(inputFrames) / 1.0005
	if math.Abs(float64(fastFrames)-wantFast) > 2 {
		t.Errorf("positive ppm frame count = %d, want about %.1f", fastFrames, wantFast)
	}
}

func TestAdaptiveResampler_RatioChangeKeepsContinuity(t *testing.T) {
	resampler := NewAdaptiveResampler(1)
	first := make([]int32, 100)
	second := make([]int32, 100)
	for i := range first {
		first[i] = int32(i * 1000)
		second[i] = int32((i + 100) * 1000)
	}

	output := append([]int32(nil), resampler.Process(first)...)
	resampler.SetAdjustmentPPM(500)
	output = append(output, resampler.Process(second)...)

	for i := 1; i < len(output); i++ {
		if jump := output[i] - output[i-1]; jump < 900 || jump > 1100 {
			t.Fatalf("discontinuity at output %d: jump=%d", i, jump)
		}
	}
}

func TestAdaptiveResampler_DrainPreservesFiniteStreamFrameCount(t *testing.T) {
	input := make([]int32, 4096)
	r := NewAdaptiveResampler(1)
	output := append([]int32(nil), r.Process(input)...)
	output = append(output, r.Drain()...)

	if len(output) != len(input) {
		t.Fatalf("drained output has %d frames, want %d", len(output), len(input))
	}
}
