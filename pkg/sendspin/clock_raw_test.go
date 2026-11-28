// ABOUTME: Verifies platform raw monotonic clock monotonicity and progression
package sendspin

import (
	"testing"
	"time"
)

func TestMonotonicRawNowUs(t *testing.T) {
	t0 := monotonicRawNowUs()
	if t0 <= 0 {
		t.Fatalf("monotonicRawNowUs() = %d, want > 0", t0)
	}

	prev := t0
	for i := 0; i < 100; i++ {
		cur := monotonicRawNowUs()
		if cur < prev {
			t.Fatalf("raw clock went backwards: %d < %d", cur, prev)
		}
		prev = cur
	}

	time.Sleep(15 * time.Millisecond)
	t1 := monotonicRawNowUs()
	deltaUs := t1 - t0
	if deltaUs < 10_000 || deltaUs > 500_000 {
		t.Fatalf("raw clock delta after 15ms sleep = %d us, out of expected bounds", deltaUs)
	}
}
