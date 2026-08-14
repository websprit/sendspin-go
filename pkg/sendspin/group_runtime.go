// ABOUTME: Per-group audio source, roles, and streaming runtime
// ABOUTME: Keeps independent group playback out of the Server transport layer
package sendspin

import (
	"io"
	"log"
	"sync"

	"github.com/Sendspin/sendspin-go/pkg/audio/encode"
	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

type groupRuntime struct {
	mu sync.Mutex

	name          string
	sourceSpec    SourceSpec
	source        AudioSource
	preloadSpec   SourceSpec
	preloadSource AudioSource
	group         *Group
	readErrors    int
	eofReported   bool
	closed        bool
}

func newGroupRuntime(id, name string, sourceSpec SourceSpec, source AudioSource, clockMicros func() int64, controllerConfig *ControllerConfig) *groupRuntime {
	r := &groupRuntime{
		name:       name,
		sourceSpec: sourceSpec,
		source:     source,
		group:      NewGroup(id),
	}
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
	}))
	if controllerConfig != nil {
		r.group.RegisterRole(NewControllerRole(*controllerConfig))
	}
	return r
}

func (r *groupRuntime) streamAt(currentTime int64, debug bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.group.PlaybackState() != "playing" {
		return false
	}

	playAheadMs := computePlayAheadMs(r.group.Clients(), r.source.SampleRate(), r.source.Channels())
	playbackTime := currentTime + int64(playAheadMs)*1000
	chunkSamples := (r.source.SampleRate() * ChunkDurationMs) / 1000
	totalSamples := chunkSamples * r.source.Channels()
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

	for _, c := range r.group.Clients() {
		r.sendSamples(c, currentTime, playbackTime, samples[:n], debug)
	}
	return false
}

func (r *groupRuntime) metadata() (string, string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.source == nil {
		return "", "", ""
	}
	return r.source.Metadata()
}

func computePlayAheadMs(clients []*ServerClient, sampleRate, channels int) int {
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
		capacity := 0
		if c.capabilities != nil {
			capacity = c.capabilities.BufferCapacity
		}
		c.mu.RUnlock()
		if codec == "" || capacity <= 0 {
			continue
		}
		byteRate := worstCaseCodecByteRate(codec, sampleRate, channels)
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

func (r *groupRuntime) sendSamples(c *ServerClient, currentTime, playbackTime int64, samples []int32, debug bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.groupID != r.group.ID() {
		return
	}
	codec := c.codec
	opusEncoder := c.opusEncoder
	flacEncoder := c.flacEncoder
	resampler := c.resampler
	tracker := c.bufferTracker

	var audioData []byte
	var err error
	switch codec {
	case "opus":
		if opusEncoder == nil {
			return
		}
		toEncode := samples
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
		audioData, err = flacEncoder.Encode(samples)
	case "pcm":
		audioData = encodePCM(samples)
	default:
		// A just-connected or moving client has not received stream/start yet.
		return
	}
	if err != nil {
		log.Printf("%s encode error for %s: %v", codec, c.Name(), err)
		return
	}

	chunk := CreateAudioChunk(playbackTime, audioData)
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
		if debug {
			log.Printf("Error sending group %s audio to %s: %v", r.group.ID(), c.Name(), err)
		}
		return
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
	r.preloadSpec = SourceSpec{}
	r.preloadSource = nil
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
	r.readErrors = 0
	r.eofReported = false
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
	sourceErr := r.source.Close()
	if r.preloadSource != nil {
		if err := r.preloadSource.Close(); sourceErr == nil {
			sourceErr = err
		}
	}
	r.preloadSpec = SourceSpec{}
	r.preloadSource = nil
	return sourceErr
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

func resetClientStreamLocked(c *ServerClient) {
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
