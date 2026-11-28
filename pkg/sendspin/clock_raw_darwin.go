//go:build darwin

// ABOUTME: macOS monotonic raw clock unaffected by NTP/adjtime frequency slewing
// ABOUTME: Uses CLOCK_UPTIME_RAW via golang.org/x/sys/unix
package sendspin

import (
	"log"
	"time"

	"golang.org/x/sys/unix"
)

var darwinFallbackClockOrigin = time.Now()

// monotonicRawNowUs returns a strictly monotonic microsecond timestamp backed
// by macOS CLOCK_UPTIME_RAW, which does not slew under NTP adjustments.
func monotonicRawNowUs() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_UPTIME_RAW, &ts); err != nil {
		log.Printf("Warning: CLOCK_UPTIME_RAW unavailable, falling back to monotonic time.Since: %v", err)
		return time.Since(darwinFallbackClockOrigin).Microseconds()
	}
	return ts.Sec*1_000_000 + ts.Nsec/1_000
}
