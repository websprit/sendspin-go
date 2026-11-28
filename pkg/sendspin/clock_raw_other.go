//go:build !darwin && !linux

// ABOUTME: Fallback monotonic clock for platforms without raw kernel clock bindings
package sendspin

import "time"

var fallbackClockOrigin = time.Now()

func monotonicRawNowUs() int64 {
	return time.Since(fallbackClockOrigin).Microseconds()
}
