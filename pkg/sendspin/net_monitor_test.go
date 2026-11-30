// ABOUTME: Unit tests for clientNetworkMonitor P99 tracking, proactive multi-tier Opus ABR,
// ABOUTME: track-boundary adaptive play-ahead sizing, and multiroom snapshot telemetry exposure.
package sendspin

import (
	"context"
	"encoding/binary"
	"testing"
	"time"
)

func TestClientNetworkMonitor_P99AndSlowMemoryBucket(t *testing.T) {
	mon := newClientNetworkMonitor()
	base := time.Unix(1_700_000_000, 0)

	// Feed 100 clean writes (2 ms) across 20 seconds -> P99 should be ~2 ms.
	for i := 0; i < 100; i++ {
		mon.RecordWrite(base.Add(time.Duration(i)*200*time.Millisecond), 2*time.Millisecond, 0)
	}
	clean := mon.Snapshot(base.Add(20*time.Second), 0, 100)
	if clean.SampleCount != 100 {
		t.Fatalf("SampleCount = %d, want 100", clean.SampleCount)
	}
	if clean.WriteLatencyP99MS != 2 || clean.DeliveryDelayP99MS != 2 {
		t.Fatalf("clean stats = %+v, want write/delivery P99 = 2ms", clean)
	}

	// Inject repeated Wi-Fi bursts across 4 distinct 2-second buckets (queueDepth=6 => 120ms + 30ms write = 150ms),
	// followed by a brief 8s calm lull before checking track-boundary slow memory.
	for b := 0; b < 4; b++ {
		ts := base.Add(time.Duration(22+b*2) * time.Second)
		mon.RecordWrite(ts, 30*time.Millisecond, 6)
	}
	// Fill fast window with calm 2ms writes over next 12s (>512 samples) so fast window is quiet,
	// while the 60s bucketed slow memory still remembers the bursts.
	lullStart := base.Add(30 * time.Second)
	for i := 0; i < 520; i++ {
		mon.RecordWrite(lullStart.Add(time.Duration(i)*20*time.Millisecond), 2*time.Millisecond, 0)
	}
	afterLull := mon.Snapshot(lullStart.Add(520*20*time.Millisecond), 5, 100)
	if afterLull.SendQueueFillPct != 5 {
		t.Fatalf("SendQueueFillPct = %d, want 5", afterLull.SendQueueFillPct)
	}
	if afterLull.DeliveryDelayP99MS < 140 {
		t.Fatalf("DeliveryDelayP99MS = %dms after short lull, want >=140ms remembered by 60s slow bucket", afterLull.DeliveryDelayP99MS)
	}
}

func TestSharedOpusPool_ProactiveWatermarkHysteresisAndSteppedRecovery(t *testing.T) {
	fakeEnc := &countingFakeOpusEncoder{bitrate: OpusBitrateStereoPair}
	pool := newSharedOpusPool(func(sampleRate, channels, chunkSamples int) (opusFrameEncoder, error) {
		return fakeEnc, nil
	})
	pool.moderateTriggerTicks = 3
	pool.downshiftCooldownTicks = 2
	pool.recoveryTicks = 3

	pcm := make([]int32, (48000*ChunkDurationMs/1000)*2)
	encodeOne := func(tick int) {
		if _, err := pool.encodeChunk(48000, 2, 2, 2, pcm, int64(tick)*20_000); err != nil {
			t.Fatalf("encodeChunk tick %d failed: %v", tick, err)
		}
	}

	// 1. Single transient moderate glitch (2 ticks < moderateTriggerTicks=3) must NOT downshift.
	encodeOne(0)
	pool.observeNetworkState(2, congestionModerate)
	pool.observeNetworkState(2, congestionModerate)
	pool.observeNetworkState(2, congestionNone)
	if got := fakeEnc.Bitrate(); got != OpusBitrateStereoPair {
		t.Fatalf("transient glitch changed bitrate to %d, want %d", got, OpusBitrateStereoPair)
	}

	// 2. Sustained moderate congestion (proactive, zero drops) steps down across all 5 tiers:
	//    256k -> 192k -> 128k -> 96k -> 64k.
	wantDown := []int{
		OpusBitrateStereoMultiroom,
		OpusBitrateStereoFallback,
		OpusBitrateStereoConstrained,
		OpusBitrateStereoEmergency,
	}
	for stepIdx, wantBps := range wantDown {
		// Burn cooldown + trigger ticks
		for k := 0; k < 5 && fakeEnc.Bitrate() != wantBps; k++ {
			pool.observeNetworkState(2, congestionModerate)
		}
		if got := fakeEnc.Bitrate(); got != wantBps {
			t.Fatalf("proactive downshift step %d: bitrate = %d, want %d", stepIdx, got, wantBps)
		}
	}

	// 3. Hysteresis deadband (congestionHold) must NOT step up even over many ticks.
	for i := 0; i < 20; i++ {
		pool.observeNetworkState(2, congestionHold)
	}
	if got := fakeEnc.Bitrate(); got != OpusBitrateStereoEmergency {
		t.Fatalf("deadband changed bitrate to %d, want %d", got, OpusBitrateStereoEmergency)
	}

	// 4. Sustained clean link steps smoothly back up one tier per recoveryTicks:
	//    64k -> 96k -> 128k -> 192k -> 256k.
	wantUp := []int{
		OpusBitrateStereoConstrained,
		OpusBitrateStereoFallback,
		OpusBitrateStereoMultiroom,
		OpusBitrateStereoPair,
	}
	for stepIdx, wantBps := range wantUp {
		for k := 0; k < pool.recoveryTicks; k++ {
			pool.observeNetworkState(2, congestionNone)
		}
		if got := fakeEnc.Bitrate(); got != wantBps {
			t.Fatalf("stepped recovery %d: bitrate = %d, want %d", stepIdx, got, wantBps)
		}
	}
}

func TestComputePlayAheadMs_NetworkAdaptiveP99AndCapacityCap(t *testing.T) {
	now := time.Now()
	makeClient := func(id string, bufCap int, p99WriteMs int, queueDepth int) *ServerClient {
		c := newTestOpusClient(id, "g1", 100)
		c.codec = "opus"
		c.streamChannels = 2
		c.capabilities.BufferCapacity = bufCap
		c.netMonitor = newClientNetworkMonitor()
		for i := 0; i < 20; i++ {
			c.netMonitor.RecordWrite(now.Add(time.Duration(i)*20*time.Millisecond), time.Duration(p99WriteMs)*time.Millisecond, queueDepth)
		}
		return c
	}

	// Clean LAN/5GHz (2ms P99) -> tight 306ms lead (~3x snappier than old fixed 1000ms).
	clean := makeClient("clean", 1<<20, 2, 0)
	if got := computePlayAheadMs([]*ServerClient{clean}, 48000, 2); got != 306 {
		t.Fatalf("clean link play-ahead = %dms, want 306ms", got)
	}

	// Mixed group: one clean (2ms) + one noisy 2.4GHz speaker (60ms P99) -> sized for worst member (300 + 3*60 = 480ms).
	noisy := makeClient("noisy", 1<<20, 20, 2) // 20ms + 2*20ms = 60ms
	if got := computePlayAheadMs([]*ServerClient{clean, noisy}, 48000, 2); got != 480 {
		t.Fatalf("mixed group play-ahead = %dms, want 480ms", got)
	}

	// Severe congestion (300ms P99) -> capped at MaxDynamicPlayAheadMs (1000ms).
	bad := makeClient("bad", 1<<20, 100, 10) // 100 + 200 = 300ms
	if got := computePlayAheadMs([]*ServerClient{bad}, 48000, 2); got != MaxDynamicPlayAheadMs {
		t.Fatalf("severe link play-ahead = %dms, want %dms", got, MaxDynamicPlayAheadMs)
	}

	// Tiny RAM client (16 KB @ 64 KB/s worst-case opus => 250ms cap) overrides bad network target safely.
	tiny := makeClient("tiny", 16*1024, 100, 10)
	if got := computePlayAheadMs([]*ServerClient{bad, tiny}, 48000, 2); got != 250 {
		t.Fatalf("tiny RAM cap play-ahead = %dms, want 250ms", got)
	}
}

func TestGroupRuntime_PlayAheadFrozenMidTrackAndUpdatedOnTrackBoundary(t *testing.T) {
	source := NewTestTone(48000, 2)
	rt := newGroupRuntime("g-freeze", "Freeze", SourceSpec{Kind: "testtone"}, source, func() int64 { return 1_000_000 }, nil)
	defer rt.Close()

	c := newTestOpusClient("spk-1", "g-freeze", 100)
	c.netMonitor = newClientNetworkMonitor()
	now := time.Now()
	for i := 0; i < 20; i++ {
		c.netMonitor.RecordWrite(now.Add(time.Duration(i)*20*time.Millisecond), 3*time.Millisecond, 0)
	}
	rt.group.addClient(c)
	waitClientCodec(t, c, "opus")
	drainControlMessages(c)

	// Start playback on clean network -> locks play-ahead at 309ms.
	rt.streamAt(1_000_000, false)
	raw1 := (<-c.sendChan).([]byte)
	ts1 := int64(binary.BigEndian.Uint64(raw1[1:9]))
	if got := (ts1 - 1_000_000) / 1000; got != 309 {
		t.Fatalf("initial play-ahead = %dms, want 309ms", got)
	}

	// Inject severe 200ms network spikes MID-TRACK.
	for i := 0; i < 25; i++ {
		c.netMonitor.RecordWrite(now.Add(time.Duration(100+i)*20*time.Millisecond), 40*time.Millisecond, 8) // 200ms delivery
	}
	// Mid-track streaming MUST stay frozen at 309ms (no timeline jump / no sync glitch!).
	rt.streamAt(1_020_000, false)
	raw2 := (<-c.sendChan).([]byte)
	ts2 := int64(binary.BigEndian.Uint64(raw2[1:9]))
	if ts2-ts1 != 20_000 {
		t.Fatalf("mid-track timestamp delta = %dus, want exact 20000us (frozen play-ahead)", ts2-ts1)
	}

	// Pause + Resume (track/stream boundary) re-evaluates P99 -> expands to 300 + 3*200 = 900ms!
	rt.setPlaybackState("paused")
	drainControlMessages(c)
	rt.setPlaybackState("playing")
	drainControlMessages(c)

	rt.streamAt(2_000_000, false)
	raw3 := (<-c.sendChan).([]byte)
	ts3 := int64(binary.BigEndian.Uint64(raw3[1:9]))
	if got := (ts3 - 2_000_000) / 1000; got != 900 {
		t.Fatalf("post-boundary adaptive play-ahead = %dms, want 900ms", got)
	}
}

func TestServerMultiroomSnapshot_ExposesAdaptiveTelemetry(t *testing.T) {
	srv, err := NewServer(ServerConfig{
		Port:       0,
		Name:       "Telemetry Test",
		Source:     NewTestTone(48000, 2),
		EnableMDNS: false,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	defer srv.defaultRuntime.Close()

	spk := newTestOpusClient("spk-tel", "", 100)
	spk.netMonitor = newClientNetworkMonitor()
	now := time.Now()
	for i := 0; i < 20; i++ {
		spk.netMonitor.RecordWrite(now.Add(time.Duration(i)*20*time.Millisecond), 15*time.Millisecond, 2) // 55ms delivery
	}
	srv.clientsMu.Lock()
	srv.clients[spk.ID()] = spk
	srv.clientsMu.Unlock()

	rt := srv.multiroom.connectClient(spk)
	transitionClientGroup(spk, rt.group.ID(), false)
	rt.group.addClient(spk)
	waitClientCodec(t, spk, "opus")
	drainControlMessages(spk)

	// Push 1 tick so runtime locks activePlayAheadMs (300 + 3*55 = 465ms) and initializes shared Opus lane.
	rt.streamAt(500_000, false)

	snap, err := srv.multiroom.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	grp := snap.Groups[snap.DefaultGroupID]
	if grp.OpusBitrateBPS != OpusBitrateStereoPair {
		t.Fatalf("snapshot group opus_bitrate_bps = %d, want %d", grp.OpusBitrateBPS, OpusBitrateStereoPair)
	}
	if grp.PlayAheadMS != 465 {
		t.Fatalf("snapshot group play_ahead_ms = %d, want 465", grp.PlayAheadMS)
	}
	if grp.CongestionState != "normal" {
		t.Fatalf("snapshot group congestion_state = %q, want normal", grp.CongestionState)
	}
	sSnap := snap.Speakers["spk-tel"]
	if sSnap.WriteLatencyP99MS != 15 || sSnap.DeliveryDelayP99MS != 55 {
		t.Fatalf("snapshot speaker telemetry = %+v, want write_p99=15 delivery_p99=55", sSnap)
	}
}

func TestClientSyncErrorTriggersCongestionAndExpandsNextTrackPlayAhead(t *testing.T) {
	c := newTestOpusClient("spk-err", "g1", 100)
	c.codec = "opus"
	c.streamChannels = 2
	c.netMonitor = newClientNetworkMonitor()
	now := time.Now()
	for i := 0; i < 20; i++ {
		c.netMonitor.RecordWrite(now.Add(time.Duration(i)*20*time.Millisecond), 2*time.Millisecond, 0)
	}
	if got := classifyClientCongestion(c, false); got != congestionNone {
		t.Fatalf("pre-error congestion = %v, want none", got)
	}
	if got := computePlayAheadMs([]*ServerClient{c}, 48000, 2); got != 306 {
		t.Fatalf("pre-error play-ahead = %dms, want 306ms", got)
	}

	// Player reports Lost sync ("error") due to short Wi-Fi RF stall
	c.RecordSyncError()
	if got := classifyClientCongestion(c, false); got != congestionModerate {
		t.Fatalf("active sync-error congestion = %v, want moderate", got)
	}
	// Even after player re-synchronizes, 60s P99 memory widens the next track's play-ahead.
	c.ClearSyncError()
	if got := classifyClientCongestion(c, false); got != congestionNone {
		t.Fatalf("post-clear congestion = %v, want none", got)
	}
	if got := computePlayAheadMs([]*ServerClient{c}, 48000, 2); got < 800 {
		t.Fatalf("post-error track-boundary play-ahead = %dms, want >=800ms", got)
	}
}

func TestSharedOpusPool_InheritDegradeTierAcrossRuntimeReplacement(t *testing.T) {
	enc1 := &countingFakeOpusEncoder{bitrate: OpusBitrateStereoPair}
	pool1 := newSharedOpusPool(func(sampleRate, channels, chunkSamples int) (opusFrameEncoder, error) {
		return enc1, nil
	})
	pool1.downshiftCooldownTicks = 0
	pcm := make([]int32, (48000*ChunkDurationMs/1000)*2)
	if _, err := pool1.encodeChunk(48000, 2, 2, 2, pcm, 20_000); err != nil {
		t.Fatalf("pool1 encode failed: %v", err)
	}
	// Step down to 96 kbps (tier 3)
	pool1.observeNetworkState(2, congestionSevere)
	pool1.observeNetworkState(2, congestionSevere)
	if got := enc1.Bitrate(); got != OpusBitrateStereoConstrained {
		t.Fatalf("pool1 bitrate = %d, want %d", got, OpusBitrateStereoConstrained)
	}

	// Simulate track switch creating a fresh sharedOpusPool that inherits pool1's degrade state
	enc2 := &countingFakeOpusEncoder{bitrate: OpusBitrateStereoPair}
	pool2 := newSharedOpusPool(func(sampleRate, channels, chunkSamples int) (opusFrameEncoder, error) {
		return enc2, nil
	})
	pool2.inheritStateFrom(pool1)
	if _, err := pool2.encodeChunk(48000, 2, 2, 2, pcm, 40_000); err != nil {
		t.Fatalf("pool2 encode failed: %v", err)
	}
	if got := enc2.Bitrate(); got != OpusBitrateStereoConstrained {
		t.Fatalf("inherited pool2 bitrate = %d, want %d (must not spike back to 256k on track switch)", got, OpusBitrateStereoConstrained)
	}
}

func TestGroupRuntime_IdleFirstTickDoesNotPinPlayAheadAtDefault(t *testing.T) {
	source := NewTestTone(48000, 2)
	rt := newGroupRuntime("g-idle", "Idle", SourceSpec{Kind: "testtone"}, source, func() int64 { return 1_000_000 }, nil)
	defer rt.Close()

	// Tick 1 runs while no players are attached yet -> idle fallback 500ms, timelineHasPlayers=false.
	rt.streamAt(1_000_000, false)

	// Now attach a speaker whose 60s P99 history shows 250ms congestion.
	c := newTestOpusClient("spk-late", "g-idle", 100)
	c.netMonitor = newClientNetworkMonitor()
	now := time.Now()
	for i := 0; i < 20; i++ {
		c.netMonitor.RecordWrite(now.Add(time.Duration(i)*20*time.Millisecond), 50*time.Millisecond, 10) // 250ms
	}
	rt.group.addClient(c)
	waitClientCodec(t, c, "opus")
	drainControlMessages(c)

	// Next tick with ready player MUST re-evaluate P99 and expand to 1000ms (not stay pinned at 500ms).
	rt.streamAt(1_020_000, false)
	raw := (<-c.sendChan).([]byte)
	ts := int64(binary.BigEndian.Uint64(raw[1:9]))
	if got := (ts - 1_020_000) / 1000; got != MaxDynamicPlayAheadMs {
		t.Fatalf("first ready-player play-ahead after idle tick = %dms, want %dms", got, MaxDynamicPlayAheadMs)
	}
}
