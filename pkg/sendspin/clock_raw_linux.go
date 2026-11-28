//go:build linux

// ABOUTME: Linux monotonic raw clock unaffected by NTP/adjtime frequency slewing
// ABOUTME: Uses CLOCK_MONOTONIC_RAW via golang.org/x/sys/unix
package sendspin

import (
	"log"
	"time"

	"golang.org/x/sys/unix"
)

var linuxFallbackClockOrigin = time.Now()

// monotonicRawNowUs returns a strictly monotonic microsecond timestamp backed
// by Linux CLOCK_MONOTONIC_RAW, which is immune to NTP/adjtime slewing.
func monotonicRawNowUs() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &ts); err != nil {
		log.Printf("Warning: CLOCK_MONOTONIC_RAW unavailable, falling back to monotonic time.Since: %v", err)
		return time.Since(linuxFallbackClockOrigin).Microseconds()
	}
	return int64(ts.Sec)*1_000_000 + int64(ts.Nsec)/1_000
}
