// ABOUTME: Tests playback-rate control from audio buffer fill
// ABOUTME: Covers direction, bounds, slew limiting, anti-windup, and simulated drift
package audio

import (
	"math"
	"testing"
	"time"
)

func TestDriftController_DirectionAndSlew(t *testing.T) {
	config := DefaultDriftControllerConfig()
	config.MaxStepPPM = 7
	controller := NewDriftController(48000, config)

	if got := controller.Update(48000*60/1000, time.Second); got != 7 {
		t.Fatalf("overfilled buffer adjustment = %v ppm, want +7 ppm slew step", got)
	}
	controller.Reset()
	if got := controller.Update(48000*20/1000, time.Second); got != -7 {
		t.Fatalf("underfilled buffer adjustment = %v ppm, want -7 ppm slew step", got)
	}
}

func TestDriftController_ClampsAndUnwinds(t *testing.T) {
	config := DefaultDriftControllerConfig()
	config.MaxPPM = 30
	config.MaxStepPPM = 30
	controller := NewDriftController(48000, config)

	for range 100 {
		if got := controller.Update(48000, time.Second); got > 30 {
			t.Fatalf("adjustment exceeded max: %v", got)
		}
	}
	if got := controller.CurrentPPM(); got != 30 {
		t.Fatalf("saturated adjustment = %v, want 30", got)
	}

	if got := controller.Update(0, time.Second); got >= 30 {
		t.Fatalf("controller did not unwind after error reversal: %v", got)
	}
}

func TestDriftController_TracksSimulatedSlowDevice(t *testing.T) {
	const (
		sampleRate     = 48000
		deviceDriftPPM = 50.0
	)
	config := DefaultDriftControllerConfig()
	config.MaxStepPPM = 10
	config.DeadbandMs = 0
	controller := NewDriftController(sampleRate, config)

	dt := 250 * time.Millisecond
	buffered := float64(sampleRate*config.TargetBufferMs) / 1000
	ppm := 0.0
	averagePPM := 0.0
	for step := range 2400 { // ten simulated minutes
		generated := float64(sampleRate) * dt.Seconds() / (1 + ppm/1_000_000)
		consumed := float64(sampleRate) * (1 - deviceDriftPPM/1_000_000) * dt.Seconds()
		buffered += generated - consumed
		ppm = controller.Update(int(math.Round(buffered)), dt)
		if step >= 2000 {
			averagePPM += ppm / 400
		}
	}

	if math.Abs(averagePPM-deviceDriftPPM) > 5 {
		t.Errorf("average settled adjustment = %.2f ppm, want near %.2f ppm (final %.2f)", averagePPM, deviceDriftPPM, ppm)
	}
	target := float64(sampleRate*config.TargetBufferMs) / 1000
	if math.Abs(buffered-target) > float64(sampleRate)*0.005 {
		t.Errorf("buffer settled %.1f frames from target, want within 5ms", buffered-target)
	}
}
