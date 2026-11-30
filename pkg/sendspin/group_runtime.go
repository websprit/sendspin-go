// ABOUTME: Per-group audio source, roles, and streaming runtime
// ABOUTME: Keeps independent group playback out of the Server transport layer
package sendspin

import (
	"fmt"
	"io"
	"log"
	"math"
	"sync"

	"github.com/Sendspin/sendspin-go/pkg/audio/encode"
	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

type groupRuntime struct {
	mu sync.Mutex

	name                     string
	sourceSpec               SourceSpec
	source                   AudioSource
	preloadSpec              SourceSpec
	preloadSource            AudioSource
	preloadDSPProcessor      *dspProcessor
	takenPreloadDSPProcessor *dspProcessor
	group                    *Group
	readErrors               int
	eofReported              bool
	closed                   bool
	clockMicros              func() int64
	dsp                      DSPSpec
	dspProcessor             *dspProcessor
	suppressCrossfade        bool
	sharedOpus               *sharedOpusPool
	slowClientMaxDrops       int
	timelineActive           bool
	timelineHasPlayers       bool
	timelineAnchorUs         int64
	timelineFrames           int64
	timelineSampleRate       int
	activePlayAheadMs        int
}

func newGroupRuntime(id, name string, sourceSpec SourceSpec, source AudioSource, clockMicros func() int64, controllerConfig *ControllerConfig) *groupRuntime {
	r := &groupRuntime{
		name:               name,
		sourceSpec:         sourceSpec,
		source:             source,
		group:              NewGroup(id),
		clockMicros:        clockMicros,
		dsp:                DSPSpec{},
		sharedOpus:         newSharedOpusPool(nil),
		slowClientMaxDrops: DefaultSlowClientMaxConsecutiveDrops,
	}
	r.dspProcessor = newDSPProcessor(r.dsp, source.SampleRate(), source.Channels())
	r.group.RegisterRole(NewMetadataRole(MetadataConfig{
		GetMetadata: r.metadata,
		ClockMicros: clockMicros,
	}))
	r.group.RegisterRole(NewPlayerRole(PlayerRoleConfig{
		SampleRate: source.SampleRate(),
		Channels:   source.Channels(),
		BitDepth:   DefaultBitDepth,
		NewEncoder: func(sampleRate, channels, chunkSamples int) (*encode.OpusEncoder, error) {
			return encode.NewOpusEncoder(sampleRate, channels, chunkSamples)
		},
		NewFLACEncoder: func(sampleRate, channels, bitDepth, blockSize int) (*encode.FLACEncoder, error) {
			return encode.NewFLACEncoder(sampleRate, channels, bitDepth, blockSize)
		},
		EnsureSharedOpus: func(channels int) error {
			r.mu.Lock()
			sampleRate := r.source.SampleRate()
			pool := r.sharedOpus
			r.mu.Unlock()
			_, err := pool.ensureLane(sampleRate, channels)
			return err
		},
	}))
	if controllerConfig != nil {
		r.group.RegisterRole(NewControllerRole(*controllerConfig))
	}
	r.group.RegisterRole(NewMediaRole(r))
	return r
}

func (r *groupRuntime) streamAt(currentTime int64, debug bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.group.PlaybackState() != "playing" {
		r.timelineActive = false
		r.timelineHasPlayers = false
		return false
	}

	clients := r.group.Clients()
	availablePlayers := make([]*ServerClient, 0, len(clients))
	hasReadyPlayer := false
	for _, client := range clients {
		if client.HasRole("player") && client.Available() {
			availablePlayers = append(availablePlayers, client)
			if client.Codec() != "" {
				hasReadyPlayer = true
			}
		}
	}
	sampleRate := r.source.SampleRate()
	const maxTimelineSkewUs = 150_000 // Re-anchor only after large jumps (pause/seek/sleep), never on OS timer jitter.
	if !r.timelineActive || r.timelineSampleRate != sampleRate || sampleRate <= 0 || r.activePlayAheadMs <= 0 || (!r.timelineHasPlayers && hasReadyPlayer) {
		// Re-evaluate network-adaptive P99 play-ahead ONLY at stream/track boundaries
		// (or when the first negotiated player joins an idle group) so mid-track
		// playback never disturbs multi-room +/-0.5ms phase lock.
		r.activePlayAheadMs = computePlayAheadMs(availablePlayers, sampleRate, r.source.Channels())
		r.timelineActive = true
		r.timelineHasPlayers = hasReadyPlayer
		r.timelineAnchorUs = currentTime + int64(r.activePlayAheadMs)*1000
		r.timelineFrames = 0
		r.timelineSampleRate = sampleRate
	} else if len(availablePlayers) > 0 {
		// Safety guard: if a smaller-buffer speaker joins mid-stream, never exceed its RAM capacity.
		if capLimit := computeCapacityPlayAheadMs(availablePlayers, sampleRate, r.source.Channels()); capLimit < r.activePlayAheadMs {
			r.activePlayAheadMs = capLimit
		}
	}
	playAheadMs := r.activePlayAheadMs
	targetPlaybackTime := currentTime + int64(playAheadMs)*1000
	playbackTime := targetPlaybackTime
	if sampleRate > 0 {
		idealPlaybackTime := r.timelineAnchorUs + (r.timelineFrames*1_000_000)/int64(sampleRate)
		skew := targetPlaybackTime - idealPlaybackTime
		if skew > maxTimelineSkewUs || skew < -maxTimelineSkewUs {
			r.timelineAnchorUs = targetPlaybackTime
			r.timelineFrames = 0
			playbackTime = targetPlaybackTime
		} else {
			playbackTime = idealPlaybackTime
		}
	}
	chunkSamples := (sampleRate * ChunkDurationMs) / 1000
	totalSamples := chunkSamples * r.source.Channels()
	chunkStartMS := int64(0)
	hasChunkStartMS := false
	if seekable, ok := r.source.(SeekableAudioSource); ok {
		chunkStartMS = seekable.PositionMS()
		hasChunkStartMS = true
	}
	samples := make([]int32, totalSamples)
	n := 0
	var err error
	for n < len(samples) {
		var read int
		read, err = r.source.Read(samples[n:])
		if read < 0 || read > len(samples)-n {
			err = io.ErrUnexpectedEOF
			break
		}
		n += read
		if err != nil {
			break
		}
		if read == 0 {
			read, err = r.source.Read(samples[n:])
			if read < 0 || read > len(samples)-n {
				err = io.ErrUnexpectedEOF
				break
			}
			n += read
			if err != nil {
				break
			}
			if read == 0 {
				err = io.ErrNoProgress
				break
			}
		}
	}
	if err != nil {
		if err == io.EOF && r.sourceSpec.SinglePass {
			if r.eofReported {
				return false
			}
			r.eofReported = true
			return true
		}
		r.readErrors++
		if r.readErrors <= 3 || r.readErrors%50 == 0 {
			log.Printf("Group %s audio source read failed (%d consecutive): %v", r.group.ID(), r.readErrors, err)
		}
		if r.readErrors == 50 {
			r.notifyStreamEnd()
		}
		return false
	}
	r.readErrors = 0
	if r.source.Channels() > 0 {
		r.timelineFrames += int64(n / r.source.Channels())
	}
	processed := false
	samples, processed = r.applyCrossfadeLocked(samples[:n], chunkStartMS, hasChunkStartMS)
	if !processed {
		samples = r.applyDSPLocked(samples)
	}

	sharedOpusCounts := make(map[int]int)
	for _, c := range clients {
		if !c.HasRole("player") || !c.Available() {
			continue
		}
		c.mu.RLock()
		if c.groupID == r.group.ID() && c.codec == "opus" && c.opusEncoder == nil {
			ch := c.streamChannels
			if ch <= 0 {
				ch = r.source.Channels()
			}
			sharedOpusCounts[ch]++
		}
		c.mu.RUnlock()
	}

	var sharedOpusChunks map[int][]byte
	var congestionByCh map[int]congestionLevel
	if len(sharedOpusCounts) > 0 && r.sharedOpus != nil {
		sharedOpusChunks = make(map[int][]byte, len(sharedOpusCounts))
		congestionByCh = make(map[int]congestionLevel, len(sharedOpusCounts))
		for ch, count := range sharedOpusCounts {
			chunk, err := r.sharedOpus.encodeChunk(r.source.SampleRate(), r.source.Channels(), ch, count, samples, playbackTime)
			if err != nil {
				log.Printf("Shared opus encode error for group %s (%dch): %v", r.group.ID(), ch, err)
				continue
			}
			sharedOpusChunks[ch] = chunk
		}
	}

	for _, c := range clients {
		if c.HasRole("player") && !c.Available() {
			continue
		}
		r.sendArtworkColorAndVisualizer(c, currentTime, playbackTime, samples)
		r.sendSamples(c, currentTime, playbackTime, samples, sharedOpusChunks, congestionByCh, debug)
	}

	if r.sharedOpus != nil {
		for ch := range sharedOpusCounts {
			r.sharedOpus.observeNetworkState(ch, congestionByCh[ch])
		}
	}
	return false
}

func (r *groupRuntime) applyDSPLocked(samples []int32) []int32 {
	if r.dspProcessor == nil || r.dspProcessor.sampleRate != r.source.SampleRate() || r.dspProcessor.channels != r.source.Channels() || r.dspProcessor.spec != r.dsp {
		r.dspProcessor = newDSPProcessor(r.dsp, r.source.SampleRate(), r.source.Channels())
	}
	return r.dspProcessor.Apply(samples, r.source)
}

func (r *groupRuntime) applyCrossfadeLocked(samples []int32, chunkStartMS int64, hasChunkStartMS bool) ([]int32, bool) {
	if r.dsp.CrossfadeMS <= 0 || r.preloadSource == nil || len(samples) == 0 {
		return samples, false
	}
	currentSeekable, ok := r.source.(SeekableAudioSource)
	if !ok || currentSeekable.DurationMS() <= 0 {
		return samples, false
	}
	if _, ok := r.preloadSource.(SeekableAudioSource); !ok {
		return samples, false
	}
	if r.source.SampleRate() != r.preloadSource.SampleRate() || r.source.Channels() != r.preloadSource.Channels() {
		return samples, false
	}
	if !hasChunkStartMS {
		chunkStartMS = currentSeekable.PositionMS()
	}
	remainingMS := currentSeekable.DurationMS() - chunkStartMS
	chunkDurationMS := int64(len(samples)) * 1000 / int64(r.source.SampleRate()*r.source.Channels())
	if r.suppressCrossfade {
		if remainingMS > int64(r.dsp.CrossfadeMS)+chunkDurationMS {
			r.suppressCrossfade = false
		} else {
			return samples, false
		}
	}
	if remainingMS < 0 || remainingMS > int64(r.dsp.CrossfadeMS)+chunkDurationMS {
		return samples, false
	}
	crossfadeSamples := int64(r.dsp.CrossfadeMS) * int64(r.source.SampleRate()*r.source.Channels()) / 1000
	if crossfadeSamples <= 0 {
		return samples, false
	}
	start := 1 - float64(remainingMS)/float64(r.dsp.CrossfadeMS)
	step := 1 / float64(crossfadeSamples)
	if math.IsInf(step, 0) || math.IsNaN(step) {
		return samples, false
	}
	offset := 0
	if start < 0 {
		offset = int(math.Ceil(-start / step))
		if offset >= len(samples) {
			return samples, false
		}
		start += float64(offset) * step
	}
	next := make([]int32, len(samples)-offset)
	n, err := readFullLike(r.preloadSource, next)
	if n <= 0 || (err != nil && err != io.EOF) {
		return samples, false
	}
	next = next[:n]
	currentProcessed := r.applyDSPLocked(samples)
	if r.preloadDSPProcessor == nil || r.preloadDSPProcessor.sampleRate != r.preloadSource.SampleRate() || r.preloadDSPProcessor.channels != r.preloadSource.Channels() || r.preloadDSPProcessor.spec != r.dsp {
		r.preloadDSPProcessor = newDSPProcessor(r.dsp, r.preloadSource.SampleRate(), r.preloadSource.Channels())
	}
	nextProcessed := r.preloadDSPProcessor.Apply(next, r.preloadSource)
	return mixEqualPowerAt(currentProcessed, nextProcessed, offset, start, step), true
}

func readFullLike(source AudioSource, samples []int32) (int, error) {
	n := 0
	for n < len(samples) {
		read, err := source.Read(samples[n:])
		if read < 0 || read > len(samples)-n {
			return n, io.ErrUnexpectedEOF
		}
		n += read
		if err != nil {
			return n, err
		}
		if read == 0 {
			return n, io.ErrNoProgress
		}
	}
	return n, nil
}

func (r *groupRuntime) metadata() (string, string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.source == nil {
		return "", "", ""
	}
	return r.source.Metadata()
}

const minNetSamplesForAdaptivePlayAhead = 10

// computeCapacityPlayAheadMs returns the maximum play-ahead (ms) safely supported by
// the smallest advertised player RAM buffer in the group, capped at MaxDynamicPlayAheadMs.
func computeCapacityPlayAheadMs(clients []*ServerClient, sampleRate, channels int) int {
	if len(clients) == 0 {
		return BufferAheadMs
	}
	minLead := MaxDynamicPlayAheadMs
	onlinePlayers := 0
	for _, c := range clients {
		if c == nil || !c.HasRole("player") {
			continue
		}
		c.mu.RLock()
		codec := c.codec
		streamChannels := c.streamChannels
		capacity := 0
		if c.capabilities != nil {
			capacity = c.capabilities.BufferCapacity
		}
		c.mu.RUnlock()
		if codec == "" || capacity <= 0 {
			continue
		}
		if streamChannels <= 0 {
			streamChannels = channels
		}
		byteRate := worstCaseCodecByteRate(codec, sampleRate, streamChannels)
		if byteRate <= 0 {
			continue
		}
		lead := (capacity * 1000) / byteRate
		if lead > MaxDynamicPlayAheadMs {
			lead = MaxDynamicPlayAheadMs
		}
		if lead < ChunkDurationMs {
			lead = ChunkDurationMs
		}
		if lead < minLead {
			minLead = lead
		}
		onlinePlayers++
	}
	if onlinePlayers == 0 {
		return BufferAheadMs
	}
	return minLead
}

// computePlayAheadMs selects the group's play-ahead lead time (ms) at stream/track
// boundaries: tight (~300-400ms) on clean LAN/5GHz links for snappy play/seek control,
// expanding smoothly up to MaxDynamicPlayAheadMs (1000ms) based on the worst group
// member's P99 delivery delay, while always honoring client RAM capacity bounds.
func computePlayAheadMs(clients []*ServerClient, sampleRate, channels int) int {
	if len(clients) == 0 {
		return BufferAheadMs
	}
	capLimit := computeCapacityPlayAheadMs(clients, sampleRate, channels)
	hasOnlinePlayer := false
	hasNetSamples := false
	worstP99Ms := 0
	for _, c := range clients {
		if c == nil || !c.HasRole("player") {
			continue
		}
		c.mu.RLock()
		hasCodec := c.codec != ""
		c.mu.RUnlock()
		if !hasCodec {
			continue
		}
		hasOnlinePlayer = true
		stats := c.NetworkStats()
		if stats.SampleCount >= minNetSamplesForAdaptivePlayAhead {
			hasNetSamples = true
			if stats.DeliveryDelayP99MS > worstP99Ms {
				worstP99Ms = stats.DeliveryDelayP99MS
			}
		}
	}
	if !hasOnlinePlayer {
		return BufferAheadMs
	}
	desired := DefaultAdaptivePlayAheadMs
	if hasNetSamples {
		desired = MinAdaptivePlayAheadMs + 3*worstP99Ms
		if desired < MinAdaptivePlayAheadMs {
			desired = MinAdaptivePlayAheadMs
		}
		if desired > MaxDynamicPlayAheadMs {
			desired = MaxDynamicPlayAheadMs
		}
	}
	if desired > capLimit {
		return capLimit
	}
	if desired < ChunkDurationMs {
		return ChunkDurationMs
	}
	return desired
}

func classifyClientCongestion(c *ServerClient, dropped bool) congestionLevel {
	if dropped {
		return congestionSevere
	}
	fillPermille := c.SendQueueFillPermille()
	writeUs := c.observedWriteLatencyUs()
	if fillPermille >= SendQueueSeverePermille || writeUs >= WriteLatencySevereUs {
		return congestionSevere
	}
	if fillPermille >= SendQueueModeratePermille || writeUs >= WriteLatencyModerateUs || c.hasActiveSyncError() {
		return congestionModerate
	}
	if fillPermille >= SendQueueCleanPermille || writeUs >= WriteLatencyCleanUs {
		return congestionHold
	}
	return congestionNone
}

func (r *groupRuntime) telemetrySnapshot() (opusBitrateBPS int, playAheadMS int, congestion string) {
	r.mu.Lock()
	playAheadMS = r.activePlayAheadMs
	pool := r.sharedOpus
	r.mu.Unlock()
	if pool != nil {
		opusBitrateBPS, congestion = pool.telemetrySnapshot()
	}
	return opusBitrateBPS, playAheadMS, congestion
}

func worstCaseCodecByteRate(codec string, sampleRate, channels int) int {
	switch codec {
	case "opus":
		return 64 * 1024
	case "pcm", "flac":
		return sampleRate * channels * (DefaultBitDepth / 8)
	default:
		return sampleRate * channels * (DefaultBitDepth / 8)
	}
}

func (r *groupRuntime) sendSamples(c *ServerClient, currentTime, playbackTime int64, samples []int32, sharedOpusChunks map[int][]byte, congestionByCh map[int]congestionLevel, debug bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.groupID != r.group.ID() {
		return
	}
	codec := c.codec
	streamChannels := c.streamChannels
	if streamChannels <= 0 {
		streamChannels = r.source.Channels()
	}
	opusEncoder := c.opusEncoder
	flacEncoder := c.flacEncoder
	resampler := c.resampler
	tracker := c.bufferTracker

	var chunk []byte
	usingSharedOpus := false
	if codec == "opus" && opusEncoder == nil {
		chunk = sharedOpusChunks[streamChannels]
		if len(chunk) == 0 {
			return
		}
		usingSharedOpus = true
	} else {
		var audioData []byte
		var err error
		toEncode := convertChannels(samples, r.source.Channels(), streamChannels)
		switch codec {
		case "opus":
			if resampler != nil {
				resampled := make([]int32, resampler.OutputSamplesNeeded(len(toEncode)))
				written := resampler.Resample(toEncode, resampled)
				toEncode = resampled[:written]
			}
			audioData, err = opusEncoder.Encode(convertToInt16(toEncode))
		case "flac":
			if flacEncoder == nil {
				return
			}
			audioData, err = flacEncoder.Encode(toEncode)
		case "pcm":
			audioData = encodePCM(toEncode)
		default:
			// A just-connected or moving client has not received stream/start yet.
			return
		}
		if err != nil {
			log.Printf("%s encode error for %s: %v", codec, c.Name(), err)
			return
		}
		chunk = CreateAudioChunk(playbackTime, audioData)
	}

	chunkDurationUs := int64(ChunkDurationMs) * 1000
	if tracker != nil {
		tracker.PruneConsumed(currentTime)
		if !tracker.CanSend(len(chunk), chunkDurationUs) {
			if debug {
				log.Printf("Buffer full for %s, skipping group %s chunk", c.Name(), r.group.ID())
			}
			return
		}
	}
	if err := c.SendBinary(chunk); err != nil {
		if usingSharedOpus && congestionByCh != nil {
			congestionByCh[streamChannels] = congestionSevere
		}
		drops := c.recordSendDrop()
		if debug {
			log.Printf("Error sending group %s audio to %s (%d consecutive drops): %v", r.group.ID(), c.Name(), drops, err)
		}
		if r.slowClientMaxDrops > 0 && drops >= r.slowClientMaxDrops {
			c.evictSlowClient(fmt.Sprintf("outbound send buffer full for %d consecutive audio ticks", drops))
		}
		return
	}
	c.resetSendDrops()
	if usingSharedOpus && congestionByCh != nil {
		if level := classifyClientCongestion(c, false); level > congestionByCh[streamChannels] {
			congestionByCh[streamChannels] = level
		}
	}
	if tracker != nil {
		tracker.Register(playbackTime+chunkDurationUs, len(chunk), chunkDurationUs)
	}
}

func (r *groupRuntime) notifyStreamEnd() {
	for _, c := range r.group.Clients() {
		if c.HasRole("player") {
			_ = c.Send("stream/end", protocol.StreamEnd{Roles: []string{"player"}})
		}
	}
}

// setPlaybackState atomically transitions the group's playback state and
// synchronizes active player streams under r.mu so audio chunk ticks cannot
// interleave across stream/end or before stream/start:
//   - playing -> paused/stopped: sends stream/end to active players, resets
//     per-client player codec/buffer state and shared Opus history so speakers
//     stop immediately without draining play-ahead buffers or causing DAC xruns.
//   - paused/stopped -> playing: re-negotiates and sends stream/start to every
//     attached player before opening the streamAt gate on a freshly anchored
//     timeline.
func (r *groupRuntime) setPlaybackState(state string) {
	if state == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	prev := r.group.PlaybackState()
	if prev == state {
		return
	}

	r.timelineActive = false
	r.timelineHasPlayers = false
	r.timelineFrames = 0

	if state != "playing" {
		r.group.SetPlaybackState(state)
		if r.sharedOpus != nil {
			r.sharedOpus.Close()
		}
		groupID := r.group.ID()
		for _, c := range r.group.Clients() {
			if !c.HasRole("player") {
				continue
			}
			c.mu.Lock()
			if c.groupID == groupID && c.codec != "" {
				_ = c.Send("stream/end", protocol.StreamEnd{Roles: []string{"player"}})
				resetPlayerStreamLocked(c)
			}
			c.mu.Unlock()
		}
		return
	}

	if playerRole, ok := r.group.GetRole("player").(*PlayerGroupRole); ok && r.source != nil {
		sampleRate := r.source.SampleRate()
		pool := r.sharedOpus
		var ensureShared func(int) error
		if pool != nil {
			ensureShared = func(channels int) error {
				_, err := pool.ensureLane(sampleRate, channels)
				return err
			}
		}
		for _, c := range r.group.Clients() {
			if c.HasRole("player") && c.Available() && c.Codec() == "" {
				playerRole.startClientStream(c, sampleRate, ensureShared)
			}
		}
	}
	r.group.SetPlaybackState("playing")
}

func (r *groupRuntime) setPreloadedSource(spec SourceSpec, source AudioSource) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		if source != nil {
			return source.Close()
		}
		return nil
	}
	if r.preloadSource != nil {
		if r.preloadSpec == spec {
			if source != nil {
				_ = source.Close()
			}
			return nil
		}
		_ = r.preloadSource.Close()
	}
	r.preloadSpec = spec
	r.preloadSource = source
	if source == nil {
		r.preloadDSPProcessor = nil
	} else {
		r.preloadDSPProcessor = newDSPProcessor(r.dsp, source.SampleRate(), source.Channels())
	}
	return nil
}

func (r *groupRuntime) clearPreloadedSource() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.preloadSource != nil {
		_ = r.preloadSource.Close()
	}
	r.preloadSpec = SourceSpec{}
	r.preloadSource = nil
	r.preloadDSPProcessor = nil
}

func (r *groupRuntime) hasPreloadedSource(spec SourceSpec) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed && r.preloadSource != nil && r.preloadSpec == spec
}

func (r *groupRuntime) canSwapToPreloaded(spec SourceSpec) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.canSwapToPreloadedLocked(spec)
}

func (r *groupRuntime) canSwapToPreloadedLocked(spec SourceSpec) bool {
	return !r.closed &&
		r.preloadSource != nil &&
		r.preloadSpec == spec &&
		r.source.SampleRate() == r.preloadSource.SampleRate() &&
		r.source.Channels() == r.preloadSource.Channels()
}

func (r *groupRuntime) takePreloadedSource(spec SourceSpec) AudioSource {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.canSwapToPreloadedLocked(spec) {
		return nil
	}
	source := r.preloadSource
	r.takenPreloadDSPProcessor = r.preloadDSPProcessor
	r.preloadSpec = SourceSpec{}
	r.preloadSource = nil
	r.preloadDSPProcessor = nil
	return source
}

func (r *groupRuntime) swapToPreparedSource(spec SourceSpec, source AudioSource) bool {
	r.mu.Lock()
	if r.closed || source == nil || r.source.SampleRate() != source.SampleRate() || r.source.Channels() != source.Channels() {
		r.mu.Unlock()
		return false
	}
	old := r.source
	r.source = source
	r.sourceSpec = spec
	r.readErrors = 0
	r.eofReported = false
	if r.takenPreloadDSPProcessor != nil {
		r.dspProcessor = r.takenPreloadDSPProcessor
		r.takenPreloadDSPProcessor = nil
	} else {
		r.dspProcessor = newDSPProcessor(r.dsp, source.SampleRate(), source.Channels())
		r.suppressCrossfade = true
	}
	_ = old.Close()
	r.mu.Unlock()

	if metadata, ok := r.group.GetRole("metadata").(*MetadataGroupRole); ok {
		metadata.BroadcastMetadata()
	}
	return true
}

func (r *groupRuntime) swapToPreloaded(spec SourceSpec) bool {
	r.mu.Lock()
	if !r.canSwapToPreloadedLocked(spec) {
		r.mu.Unlock()
		return false
	}
	old := r.source
	r.source = r.preloadSource
	r.sourceSpec = spec
	r.preloadSpec = SourceSpec{}
	r.preloadSource = nil
	r.dspProcessor = r.preloadDSPProcessor
	r.preloadDSPProcessor = nil
	r.readErrors = 0
	r.eofReported = false
	if r.dspProcessor == nil {
		r.dspProcessor = newDSPProcessor(r.dsp, r.source.SampleRate(), r.source.Channels())
	}
	_ = old.Close()
	r.mu.Unlock()

	if metadata, ok := r.group.GetRole("metadata").(*MetadataGroupRole); ok {
		metadata.BroadcastMetadata()
	}
	return true
}

func (r *groupRuntime) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.group.Close()
	if r.sharedOpus != nil {
		r.sharedOpus.Close()
	}
	sourceErr := r.source.Close()
	if r.preloadSource != nil {
		if err := r.preloadSource.Close(); sourceErr == nil {
			sourceErr = err
		}
	}
	r.preloadSpec = SourceSpec{}
	r.preloadSource = nil
	r.preloadDSPProcessor = nil
	return sourceErr
}

func (r *groupRuntime) setDSP(spec DSPSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	spec = dspSpecOrDefault(&spec)
	if r.dsp == spec {
		return
	}
	r.dsp = spec
	if r.source != nil {
		r.dspProcessor = newDSPProcessor(spec, r.source.SampleRate(), r.source.Channels())
	}
	if r.preloadSource != nil {
		r.preloadDSPProcessor = newDSPProcessor(spec, r.preloadSource.SampleRate(), r.preloadSource.Channels())
	}
}

func (r *groupRuntime) suppressNextCrossfade() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.suppressCrossfade = true
}

func (r *groupRuntime) positionMS() (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	seekable, ok := r.source.(SeekableAudioSource)
	if !ok {
		return 0, false
	}
	return seekable.PositionMS(), true
}

func resetClientStream(c *ServerClient) {
	c.mu.Lock()
	defer c.mu.Unlock()
	resetClientStreamLocked(c)
}

func transitionClientGroup(c *ServerClient, groupID string, sendStreamEnd bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sendStreamEnd {
		_ = c.Send("stream/end", protocol.StreamEnd{Roles: []string{"player"}})
	}
	resetClientStreamLocked(c)
	c.groupID = groupID
	c.groupGeneration++
}

func resetPlayerStreamLocked(c *ServerClient) {
	if c.opusEncoder != nil {
		c.opusEncoder.Close()
	}
	if c.flacEncoder != nil {
		c.flacEncoder.Close()
	}
	c.codec = ""
	c.opusEncoder = nil
	c.flacEncoder = nil
	c.resampler = nil
	c.bufferTracker = nil
}

func resetClientStreamLocked(c *ServerClient) {
	resetPlayerStreamLocked(c)
	c.artworkKey = ""
	c.visualizerStarted = false
	c.visualizerLastSent = 0
	c.visualizerPrevEnergy = 0
	c.visualizerBufferTracker = nil
}
