// ABOUTME: Player-side audio clock loop for long-term hardware drift correction
// ABOUTME: Combines output-buffer telemetry, a PI controller, and streaming resampling
package sendspin

import (
	"time"

	"github.com/Sendspin/sendspin-go/pkg/audio"
)

const audioClockUpdateInterval = 250 * time.Millisecond

// AudioClockResampler selects the algorithm used for tiny hardware-clock rate
// corrections. The zero value selects the high-quality sinc implementation.
type AudioClockResampler string

const (
	AudioClockResamplerSinc   AudioClockResampler = "sinc"
	AudioClockResamplerLinear AudioClockResampler = "linear"
)

// AudioClockConfig controls long-term hardware clock drift correction. The
// zero value enables conservative defaults; set Disabled for legacy behavior.
type AudioClockConfig struct {
	Disabled       bool
	TargetBufferMs int
	MaxPPM         float64
	MaxStepPPM     float64
	// Resampler defaults to AudioClockResamplerSinc. Linear is available for
	// constrained systems that prefer lower CPU cost over band-limited output.
	Resampler AudioClockResampler
}

type adaptiveAudioClock struct {
	controller *audio.DriftController
	resampler  audio.RateResampler

	lastUpdate     time.Time
	filteredFrames float64
	haveFilter     bool
}

func newAdaptiveAudioClock(format audio.Format, config AudioClockConfig) *adaptiveAudioClock {
	controllerConfig := audio.DefaultDriftControllerConfig()
	if config.TargetBufferMs > 0 {
		controllerConfig.TargetBufferMs = config.TargetBufferMs
	}
	if config.MaxPPM > 0 {
		controllerConfig.MaxPPM = config.MaxPPM
	}
	if config.MaxStepPPM > 0 {
		controllerConfig.MaxStepPPM = config.MaxStepPPM
	}

	var resampler audio.RateResampler
	if config.Resampler == AudioClockResamplerLinear {
		resampler = audio.NewAdaptiveResampler(format.Channels)
	} else {
		resampler = audio.NewSincResampler(format.Channels)
	}

	return &adaptiveAudioClock{
		controller: audio.NewDriftController(format.SampleRate, controllerConfig),
		resampler:  resampler,
	}
}

func (c *adaptiveAudioClock) process(samples []int32, bufferedFrames int, now time.Time) []int32 {
	const smoothing = 0.1
	if !c.haveFilter {
		c.filteredFrames = float64(bufferedFrames)
		c.haveFilter = true
	} else {
		c.filteredFrames += smoothing * (float64(bufferedFrames) - c.filteredFrames)
	}

	if c.lastUpdate.IsZero() {
		c.lastUpdate = now
	} else if elapsed := now.Sub(c.lastUpdate); elapsed >= audioClockUpdateInterval {
		ppm := c.controller.Update(int(c.filteredFrames+0.5), elapsed)
		c.resampler.SetAdjustmentPPM(ppm)
		c.lastUpdate = now
	}

	return c.resampler.Process(samples)
}

func (c *adaptiveAudioClock) currentPPM() float64 {
	if c == nil {
		return 0
	}
	return c.controller.CurrentPPM()
}

func (c *adaptiveAudioClock) drain() []int32 {
	if c == nil {
		return nil
	}
	return c.resampler.Drain()
}

func (c *adaptiveAudioClock) reset() {
	if c == nil {
		return
	}
	c.controller.Reset()
	c.resampler.Reset()
	c.lastUpdate = time.Time{}
	c.filteredFrames = 0
	c.haveFilter = false
}
