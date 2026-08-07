// ABOUTME: PI controller for keeping an audio device buffer near a target fill level
// ABOUTME: Converts persistent buffer error into a bounded playback-rate adjustment
package audio

import (
	"math"
	"time"
)

// DriftControllerConfig configures the audio clock drift controller.
// Gains operate on buffer error expressed in seconds and produce ppm.
type DriftControllerConfig struct {
	TargetBufferMs int
	Kp             float64
	Ki             float64
	MaxPPM         float64
	MaxStepPPM     float64
	DeadbandMs     float64
}

// DefaultDriftControllerConfig returns conservative defaults for music playback.
func DefaultDriftControllerConfig() DriftControllerConfig {
	return DriftControllerConfig{
		TargetBufferMs: 40,
		Kp:             2000,
		Ki:             200,
		MaxPPM:         500,
		MaxStepPPM:     10,
		DeadbandMs:     1,
	}
}

// DriftController keeps an output buffer near a target fill level. A positive
// adjustment means the player should consume source audio faster.
type DriftController struct {
	sampleRate int
	config     DriftControllerConfig

	integralSeconds float64
	currentPPM      float64
}

func NewDriftController(sampleRate int, config DriftControllerConfig) *DriftController {
	if sampleRate <= 0 {
		sampleRate = 48000
	}
	if config.TargetBufferMs <= 0 {
		config.TargetBufferMs = 40
	}
	if config.MaxPPM <= 0 {
		config.MaxPPM = 500
	}
	if config.MaxStepPPM <= 0 {
		config.MaxStepPPM = config.MaxPPM
	}
	return &DriftController{sampleRate: sampleRate, config: config}
}

// Update observes the current output-buffer fill and returns the new playback
// rate adjustment in parts per million. Updates are slew-limited so a noisy
// buffer measurement cannot cause an abrupt pitch change.
func (c *DriftController) Update(bufferedFrames int, elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return c.currentPPM
	}

	targetFrames := float64(c.sampleRate*c.config.TargetBufferMs) / 1000
	errorFrames := float64(bufferedFrames) - targetFrames
	deadbandFrames := float64(c.sampleRate) * c.config.DeadbandMs / 1000
	if math.Abs(errorFrames) <= deadbandFrames {
		errorFrames = 0
	}

	errorSeconds := errorFrames / float64(c.sampleRate)
	candidateIntegral := c.integralSeconds + errorSeconds*elapsed.Seconds()
	wanted := c.config.Kp*errorSeconds + c.config.Ki*candidateIntegral

	// Anti-windup: only retain integration while unsaturated, or when the
	// current error is pulling a saturated controller back toward the range.
	if math.Abs(wanted) <= c.config.MaxPPM || wanted*errorSeconds < 0 {
		c.integralSeconds = candidateIntegral
		wanted = c.config.Kp*errorSeconds + c.config.Ki*c.integralSeconds
	}

	wanted = clampFloat(wanted, -c.config.MaxPPM, c.config.MaxPPM)
	delta := clampFloat(wanted-c.currentPPM, -c.config.MaxStepPPM, c.config.MaxStepPPM)
	c.currentPPM += delta
	return c.currentPPM
}

func (c *DriftController) CurrentPPM() float64 {
	return c.currentPPM
}

func (c *DriftController) Reset() {
	c.integralSeconds = 0
	c.currentPPM = 0
}

func clampFloat(value, minimum, maximum float64) float64 {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}
