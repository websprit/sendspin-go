// ABOUTME: Per-client outbound network telemetry ring buffer (write latency & queue delay P99)
// ABOUTME: Drives proactive Opus ABR hysteresis and track-boundary play-ahead buffer sizing
package sendspin

import (
	"slices"
	"sync"
	"time"
)

const (
	// netMonitorFastWindowSize holds ~10.2 seconds of 20ms audio write samples.
	netMonitorFastWindowSize = 512
	// netMonitorBucketCount * netMonitorBucketSpan holds ~60 seconds of peak-P99 history
	// so track-boundary play-ahead sizing remembers recent Wi-Fi bursts even after a quiet lull.
	netMonitorBucketCount = 30
	netMonitorBucketSpan  = 2 * time.Second
)

// ClientNetworkStats is a point-in-time snapshot of a speaker's outbound link health.
type ClientNetworkStats struct {
	SampleCount        int
	SendQueueFillPct   int // Current outbound sendChan utilization (0..100)
	WriteLatencyP99MS  int // 99th percentile WebSocket binary write duration (ms)
	DeliveryDelayP99MS int // 99th percentile (queued frames * 20ms + write latency) over recent window (ms)
	LastWriteLatencyMS int // Most recent WebSocket binary write duration (ms)
}

type netMonitorBucket struct {
	used          bool
	bucketID      int64
	maxWriteUs    int64
	maxDeliveryUs int64
}

// clientNetworkMonitor tracks per-client WebSocket binary write latencies and queue-induced
// delivery delays with O(1) allocation-free recording on the hot writer path.
type clientNetworkMonitor struct {
	mu sync.Mutex

	writeSamples    [netMonitorFastWindowSize]int64
	deliverySamples [netMonitorFastWindowSize]int64
	writeIdx        int
	count           int

	buckets        [netMonitorBucketCount]netMonitorBucket
	lastWriteUs    int64
	lastSample     time.Time
	syncErrTime    time.Time
	syncErrPenalty int64
}

func newClientNetworkMonitor() *clientNetworkMonitor {
	return &clientNetworkMonitor{}
}

// RecordWrite records one completed binary audio frame write (duration + remaining queue depth).
func (m *clientNetworkMonitor) RecordWrite(now time.Time, writeDur time.Duration, queueDepthAfterDequeue int) {
	if m == nil {
		return
	}
	writeUs := writeDur.Microseconds()
	if writeUs < 0 {
		writeUs = 0
	}
	if queueDepthAfterDequeue < 0 {
		queueDepthAfterDequeue = 0
	}
	// Each queued binary frame represents one 20ms audio chunk waiting behind TCP backpressure.
	deliveryUs := writeUs + int64(queueDepthAfterDequeue)*int64(ChunkDurationMs)*1000
	m.recordMicros(now, writeUs, deliveryUs)
}

// recordMicros is the deterministic core used by both live writer telemetry and unit tests.
func (m *clientNetworkMonitor) recordMicros(now time.Time, writeUs, deliveryUs int64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.writeSamples[m.writeIdx] = writeUs
	m.deliverySamples[m.writeIdx] = deliveryUs
	m.writeIdx = (m.writeIdx + 1) % netMonitorFastWindowSize
	if m.count < netMonitorFastWindowSize {
		m.count++
	}
	m.lastWriteUs = writeUs
	m.lastSample = now

	bucketID := now.UnixNano() / int64(netMonitorBucketSpan)
	slot := int(bucketID % netMonitorBucketCount)
	if slot < 0 {
		slot += netMonitorBucketCount
	}
	b := &m.buckets[slot]
	if !b.used || b.bucketID != bucketID {
		b.used = true
		b.bucketID = bucketID
		b.maxWriteUs = writeUs
		b.maxDeliveryUs = deliveryUs
	} else {
		if writeUs > b.maxWriteUs {
			b.maxWriteUs = writeUs
		}
		if deliveryUs > b.maxDeliveryUs {
			b.maxDeliveryUs = deliveryUs
		}
	}
}

// RecordSyncError records a player-reported sync loss / underrun event ("error" state)
// into the 60s slow bucket memory so the next track boundary automatically widens play-ahead
// even when a short RF stall did not saturate the kernel TCP send buffer.
// Deliberately does NOT overwrite lastWriteUs so active congestion clears immediately once
// the player reports synchronized again.
func (m *clientNetworkMonitor) RecordSyncError(now time.Time, penalty time.Duration) {
	if m == nil {
		return
	}
	us := penalty.Microseconds()
	if us <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.syncErrTime = now
	if us > m.syncErrPenalty {
		m.syncErrPenalty = us
	}
	m.deliverySamples[m.writeIdx] = us
	m.writeIdx = (m.writeIdx + 1) % netMonitorFastWindowSize
	if m.count < netMonitorFastWindowSize {
		m.count++
	}
	bucketID := now.UnixNano() / int64(netMonitorBucketSpan)
	slot := int(bucketID % netMonitorBucketCount)
	if slot < 0 {
		slot += netMonitorBucketCount
	}
	b := &m.buckets[slot]
	if !b.used || b.bucketID != bucketID {
		b.used = true
		b.bucketID = bucketID
		b.maxDeliveryUs = us
	} else if us > b.maxDeliveryUs {
		b.maxDeliveryUs = us
	}
}

// LastWriteLatencyUs returns the most recent binary write latency in microseconds in O(1).
func (m *clientNetworkMonitor) LastWriteLatencyUs() int64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastWriteUs
}

// Snapshot computes current P99 latencies from the sliding window plus 60s slow memory.
func (m *clientNetworkMonitor) Snapshot(now time.Time, queueDepth, queueCap int) ClientNetworkStats {
	var fillPct int
	if queueCap > 0 && queueDepth > 0 {
		fillPct = (queueDepth * 100) / queueCap
		if fillPct > 100 {
			fillPct = 100
		}
	}
	if m == nil {
		return ClientNetworkStats{SendQueueFillPct: fillPct}
	}

	m.mu.Lock()
	n := m.count
	var writeBuf [netMonitorFastWindowSize]int64
	var delivBuf [netMonitorFastWindowSize]int64
	copy(writeBuf[:n], m.writeSamples[:n])
	copy(delivBuf[:n], m.deliverySamples[:n])
	lastWriteUs := m.lastWriteUs
	buckets := m.buckets
	syncErrTime := m.syncErrTime
	syncErrPenalty := m.syncErrPenalty
	m.mu.Unlock()

	if n == 0 {
		return ClientNetworkStats{SendQueueFillPct: fillPct}
	}

	writeP99Us := percentile99(writeBuf[:n])
	delivP99Us := percentile99(delivBuf[:n])
	if syncErrPenalty > 0 && now.Sub(syncErrTime) < netMonitorBucketCount*netMonitorBucketSpan {
		if syncErrPenalty > delivP99Us {
			delivP99Us = syncErrPenalty
		}
	}

	// Blend in 60s bucketed memory: take the 90th percentile of active 2-second bucket peaks
	// so a single transient glitch does not permanently pin play-ahead high, while repeated
	// Wi-Fi bursts or a client-reported sync loss over the last minute are remembered across
	// track boundaries.
	currentBucket := now.UnixNano() / int64(netMonitorBucketSpan)
	var slowDeliv []int64
	for _, b := range buckets {
		if !b.used {
			continue
		}
		age := currentBucket - b.bucketID
		if age >= 0 && age < netMonitorBucketCount {
			slowDeliv = append(slowDeliv, b.maxDeliveryUs)
		}
	}
	if len(slowDeliv) >= 2 {
		slowP90Us := percentile(slowDeliv, 90)
		if slowP90Us > delivP99Us {
			delivP99Us = slowP90Us
		}
	}

	return ClientNetworkStats{
		SampleCount:        n,
		SendQueueFillPct:   fillPct,
		WriteLatencyP99MS:  int((writeP99Us + 500) / 1000),
		DeliveryDelayP99MS: int((delivP99Us + 500) / 1000),
		LastWriteLatencyMS: int((lastWriteUs + 500) / 1000),
	}
}

func percentile99(vals []int64) int64 {
	return percentile(vals, 99)
}

func percentile(vals []int64, pct int) int64 {
	if len(vals) == 0 {
		return 0
	}
	slices.Sort(vals)
	// Standard nearest-rank percentile: ceil(pct/100 * N) - 1
	idx := (len(vals)*pct+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(vals) {
		idx = len(vals) - 1
	}
	return vals[idx]
}
