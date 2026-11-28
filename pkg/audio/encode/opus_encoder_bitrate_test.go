// ABOUTME: Tests for dynamic bitrate configuration and concurrency on OpusEncoder
package encode

import (
	"sync"
	"testing"
)

func TestOpusEncoderDynamicBitrate(t *testing.T) {
	enc, err := NewOpusEncoderWithBitrate(48000, 2, 960, 256000)
	if err != nil {
		t.Fatalf("NewOpusEncoderWithBitrate failed: %v", err)
	}
	defer enc.Close()

	if got := enc.Bitrate(); got != 256000 {
		t.Fatalf("initial Bitrate() = %d, want 256000", got)
	}

	pcm := make([]int16, 960*2)
	for i := range pcm {
		pcm[i] = int16((i * 131) % 16000)
	}

	for _, target := range []int{192000, 128000, 256000} {
		if err := enc.SetBitrate(target); err != nil {
			t.Fatalf("SetBitrate(%d) failed: %v", target, err)
		}
		if got := enc.Bitrate(); got != target {
			t.Fatalf("Bitrate() = %d, want %d", got, target)
		}
		pkt, err := enc.Encode(pcm)
		if err != nil {
			t.Fatalf("Encode at %d bps failed: %v", target, err)
		}
		if len(pkt) == 0 {
			t.Fatalf("Encode at %d bps returned empty packet", target)
		}
	}

	if err := enc.SetBitrate(1000); err == nil {
		t.Fatal("SetBitrate(1000) unexpectedly succeeded")
	}
	if err := enc.SetBitrate(600000); err == nil {
		t.Fatal("SetBitrate(600000) unexpectedly succeeded")
	}
}

func TestOpusEncoderConcurrentEncodeAndSetBitrate(t *testing.T) {
	enc, err := NewOpusEncoder(48000, 2, 960)
	if err != nil {
		t.Fatalf("NewOpusEncoder failed: %v", err)
	}
	defer enc.Close()

	pcm := make([]int16, 960*2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			if _, err := enc.Encode(pcm); err != nil {
				t.Errorf("Encode failed: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		rates := []int{256000, 192000, 128000}
		for i := 0; i < 40; i++ {
			if err := enc.SetBitrate(rates[i%len(rates)]); err != nil {
				t.Errorf("SetBitrate failed: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}
