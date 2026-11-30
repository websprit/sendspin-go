// ABOUTME: Tests per-group audio runtime isolation and timestamp sharing
// ABOUTME: Verifies one source read fans out only to members of that group
package sendspin

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

func jsonMarshalRoundTrip[T any](value any) (T, error) {
	var out T
	data, err := json.Marshal(value)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, err
	}
	return out, nil
}

type runtimeTestSource struct {
	mu              sync.Mutex
	value           int32
	reads           int
	closed          bool
	rate            int
	channels        int
	maxRead         int
	zeroRead        bool
	err             error
	artwork         []byte
	artType         string
	durationMS      int64
	positionSamples int64
	replayGainDB    *float64
}

func (s *runtimeTestSource) Read(samples []int32) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.err != nil {
		return 0, s.err
	}
	if s.zeroRead {
		s.zeroRead = false
		return 0, nil
	}
	limit := len(samples)
	if s.maxRead > 0 && limit > s.maxRead {
		limit = s.maxRead
	}
	for i := range samples[:limit] {
		samples[i] = s.value
	}
	s.positionSamples += int64(limit)
	return limit, nil
}

func TestGroupRuntimeReportsPlaylistTrackEOFImmediately(t *testing.T) {
	source := &runtimeTestSource{rate: 48000, channels: 2, err: io.EOF}
	runtime := newGroupRuntime("playlist", "Playlist", SourceSpec{URI: "one.mp3", SinglePass: true}, source, func() int64 { return 0 }, nil)
	defer runtime.Close()

	if ended := runtime.streamAt(0, false); !ended {
		t.Fatal("single-pass EOF was not reported to playlist coordinator")
	}
	if source.reads != 1 {
		t.Fatalf("source reads = %d, want one EOF read", source.reads)
	}
}

func (s *runtimeTestSource) SampleRate() int { return s.rate }
func (s *runtimeTestSource) Channels() int   { return s.channels }
func (s *runtimeTestSource) Metadata() (string, string, string) {
	return "test", "", ""
}
func (s *runtimeTestSource) Artwork() ([]byte, string, bool) {
	if len(s.artwork) == 0 {
		return nil, "", false
	}
	return append([]byte(nil), s.artwork...), s.artType, true
}
func (s *runtimeTestSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

type dspSeekableRuntimeTestSource struct {
	*runtimeTestSource
}

func (s *dspSeekableRuntimeTestSource) PositionMS() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rate <= 0 || s.channels <= 0 {
		return 0
	}
	return s.positionSamples * 1000 / int64(s.rate*s.channels)
}

func (s *dspSeekableRuntimeTestSource) DurationMS() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.durationMS
}

func (s *dspSeekableRuntimeTestSource) SeekMS(positionMS int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if positionMS < 0 {
		positionMS = 0
	}
	s.positionSamples = positionMS * int64(s.rate*s.channels) / 1000
	return positionMS, nil
}

func (s *runtimeTestSource) ReplayGainTrackGainDB() (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayGainDB == nil {
		return 0, false
	}
	return *s.replayGainDB, true
}

func (s *runtimeTestSource) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func newRuntimeTestClient(id string) *ServerClient {
	return &ServerClient{
		id:    id,
		name:  id,
		roles: []string{"player@v1"},
		capabilities: &protocol.PlayerV1Support{SupportedFormats: []protocol.AudioFormat{{
			Codec: "pcm", SampleRate: 48000, BitDepth: DefaultBitDepth, Channels: 2,
		}}},
		sendChan: make(chan interface{}, 16),
		done:     make(chan struct{}),
	}
}

func newRuntimeTestMetadataClient(id string) *ServerClient {
	c := newRuntimeTestClient(id)
	c.roles = []string{"player@v1", "metadata@v1"}
	return c
}

func newRuntimeArtworkColorClient(id string) *ServerClient {
	c := newRuntimeTestClient(id)
	c.roles = []string{"artwork@v1", "color@v1"}
	c.artworkChannels = []protocol.ArtworkChannel{{
		Source:      "album",
		Format:      "png",
		MediaWidth:  64,
		MediaHeight: 64,
	}}
	return c
}

func newRuntimeVisualizerClient(id string, support protocol.VisualizerV1Support) *ServerClient {
	c := newRuntimeTestClient(id)
	c.roles = []string{"visualizer@v1"}
	c.capabilities = nil
	c.visualizerSupport = &support
	return c
}

func testPNG(t *testing.T, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func waitForRuntimeCodec(t *testing.T, c *ServerClient) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for c.Codec() == "" {
		if time.Now().After(deadline) {
			t.Fatal("client codec was not negotiated")
		}
		time.Sleep(time.Millisecond)
	}
	for len(c.sendChan) > 0 {
		<-c.sendChan
	}
}

func readRuntimePCMChunk(t *testing.T, c *ServerClient) []int32 {
	t.Helper()
	select {
	case raw := <-c.sendChan:
		chunk, ok := raw.([]byte)
		if !ok {
			t.Fatalf("received %T, want binary chunk", raw)
		}
		out := make([]int32, 0, (len(chunk)-protocol.BinaryMessageHeaderSize)/3)
		for i := protocol.BinaryMessageHeaderSize; i+2 < len(chunk); i += 3 {
			v := int32(chunk[i]) | int32(chunk[i+1])<<8 | int32(chunk[i+2])<<16
			if v&(1<<23) != 0 {
				v |= ^int32(0xffffff)
			}
			out = append(out, v)
		}
		return out
	case <-time.After(time.Second):
		t.Fatal("client did not receive audio")
	}
	return nil
}

func TestGroupRuntimeDSPDefaultPassthroughAndTwoClientsIdentical(t *testing.T) {
	source := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "tone:a"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()
	a := newRuntimeTestClient("speaker-a")
	b := newRuntimeTestClient("speaker-b")
	transitionClientGroup(a, runtime.group.ID(), false)
	transitionClientGroup(b, runtime.group.ID(), false)
	runtime.group.addClient(a)
	runtime.group.addClient(b)
	waitForRuntimeCodec(t, a)
	waitForRuntimeCodec(t, b)

	runtime.streamAt(123456, false)

	gotA := readRuntimePCMChunk(t, a)
	gotB := readRuntimePCMChunk(t, b)
	if len(gotA) == 0 || gotA[0] != source.value {
		t.Fatalf("default DSP sample = %#x, want %#x", gotA[0], source.value)
	}
	if !reflect.DeepEqual(gotA, gotB) {
		t.Fatal("two clients received different DSP output")
	}
}

func TestGroupRuntimeDSPGainReplayGainAndClipping(t *testing.T) {
	replayGain := 6.0
	source := &runtimeTestSource{value: 1 << 22, rate: 48000, channels: 2, replayGainDB: &replayGain}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "tone:a"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()
	runtime.setDSP(DSPSpec{GainDB: 12, LoudnessNormalization: true})
	client := newRuntimeTestClient("speaker-a")
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)

	runtime.streamAt(123456, false)

	got := readRuntimePCMChunk(t, client)
	if got[0] != maxSample24 {
		t.Fatalf("clipped sample = %d, want %d", got[0], maxSample24)
	}
}

func TestGroupRuntimeCrossfadeConsumesPreloadAndUsesPerSourceReplayGain(t *testing.T) {
	currentGain := -6.0
	nextGain := 6.0
	current := &dspSeekableRuntimeTestSource{runtimeTestSource: &runtimeTestSource{value: 1 << 20, rate: 1000, channels: 1, durationMS: 100, replayGainDB: &currentGain}}
	if _, err := current.SeekMS(70); err != nil {
		t.Fatal(err)
	}
	next := &dspSeekableRuntimeTestSource{runtimeTestSource: &runtimeTestSource{value: 1 << 18, rate: 1000, channels: 1, durationMS: 100, replayGainDB: &nextGain}}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "one.wav", SinglePass: true}, current, func() int64 { return 10 }, nil)
	defer runtime.Close()
	runtime.setDSP(DSPSpec{CrossfadeMS: 20, LoudnessNormalization: true})
	if err := runtime.setPreloadedSource(SourceSpec{URI: "two.wav", SinglePass: true}, next); err != nil {
		t.Fatal(err)
	}
	client := newRuntimeTestClient("speaker-a")
	client.capabilities.SupportedFormats[0].SampleRate = 1000
	client.capabilities.SupportedFormats[0].Channels = 1
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)

	runtime.streamAt(123456, false)

	got := readRuntimePCMChunk(t, client)
	if len(got) == 0 {
		t.Fatal("no samples")
	}
	if got := next.PositionMS(); got != 10 {
		t.Fatalf("preloaded source position after chunk-start partial crossfade = %dms, want 10ms", got)
	}
	if got[0] <= current.value/2 {
		t.Fatalf("first mixed sample = %d, expected current source with its ReplayGain still present", got[0])
	}
	if got[len(got)-1] <= next.value {
		t.Fatalf("last mixed sample = %d, expected next source ReplayGain contribution", got[len(got)-1])
	}
}

func TestGroupRuntimePromotesPreloadDSPStateAfterContinuousCrossfade(t *testing.T) {
	current := &dspSeekableRuntimeTestSource{runtimeTestSource: &runtimeTestSource{value: 1 << 20, rate: 1000, channels: 1, durationMS: 100}}
	if _, err := current.SeekMS(70); err != nil {
		t.Fatal(err)
	}
	next := &dspSeekableRuntimeTestSource{runtimeTestSource: &runtimeTestSource{value: 1 << 18, rate: 1000, channels: 1, durationMS: 100}}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "one.wav", SinglePass: true}, current, func() int64 { return 10 }, nil)
	defer runtime.Close()
	runtime.setDSP(DSPSpec{CrossfadeMS: 20, EQ: EQSpec{LowDB: 6}})
	if err := runtime.setPreloadedSource(SourceSpec{URI: "two.wav", SinglePass: true}, next); err != nil {
		t.Fatal(err)
	}
	client := newRuntimeTestClient("speaker-a")
	client.capabilities.SupportedFormats[0].SampleRate = 1000
	client.capabilities.SupportedFormats[0].Channels = 1
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)

	runtime.streamAt(100000, false)
	_ = readRuntimePCMChunk(t, client)
	runtime.streamAt(120000, false)
	_ = readRuntimePCMChunk(t, client)
	runtime.mu.Lock()
	preloadProcessor := runtime.preloadDSPProcessor
	preloadLowState := float64(0)
	if preloadProcessor != nil && len(preloadProcessor.eq) != 0 {
		preloadLowState = preloadProcessor.eq[0].low
	}
	runtime.mu.Unlock()
	if preloadProcessor == nil || preloadLowState == 0 {
		t.Fatalf("preload DSP state was not advanced: processor=%v low=%f", preloadProcessor, preloadLowState)
	}

	prepared := runtime.takePreloadedSource(SourceSpec{URI: "two.wav", SinglePass: true})
	if prepared == nil {
		t.Fatal("preloaded source was not available for promotion")
	}
	if !runtime.swapToPreparedSource(SourceSpec{URI: "two.wav", SinglePass: true}, prepared) {
		t.Fatal("preload promotion failed")
	}
	runtime.mu.Lock()
	promotedProcessor := runtime.dspProcessor
	runtime.mu.Unlock()
	if promotedProcessor != preloadProcessor {
		t.Fatal("preloaded DSP processor was not promoted with the source")
	}
}

func TestGroupRuntimeSuppressesCrossfadeAfterManualSeek(t *testing.T) {
	current := &dspSeekableRuntimeTestSource{runtimeTestSource: &runtimeTestSource{value: 1 << 20, rate: 1000, channels: 1, durationMS: 100}}
	if _, err := current.SeekMS(90); err != nil {
		t.Fatal(err)
	}
	next := &dspSeekableRuntimeTestSource{runtimeTestSource: &runtimeTestSource{value: 1 << 18, rate: 1000, channels: 1, durationMS: 100}}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "one.wav", SinglePass: true}, current, func() int64 { return 10 }, nil)
	defer runtime.Close()
	runtime.setDSP(DSPSpec{CrossfadeMS: 20})
	if err := runtime.setPreloadedSource(SourceSpec{URI: "two.wav", SinglePass: true}, next); err != nil {
		t.Fatal(err)
	}
	runtime.suppressNextCrossfade()
	client := newRuntimeTestClient("speaker-a")
	client.capabilities.SupportedFormats[0].SampleRate = 1000
	client.capabilities.SupportedFormats[0].Channels = 1
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)

	runtime.streamAt(123456, false)

	got := readRuntimePCMChunk(t, client)
	if next.PositionMS() != 0 {
		t.Fatalf("preloaded source was consumed after manual seek suppression: %dms", next.PositionMS())
	}
	if got[0] != current.value {
		t.Fatalf("sample after manual seek suppression = %d, want current-only %d", got[0], current.value)
	}

	runtime.streamAt(143456, false)

	got = readRuntimePCMChunk(t, client)
	if next.PositionMS() != 0 {
		t.Fatalf("preloaded source was consumed on second chunk after manual seek suppression: %dms", next.PositionMS())
	}
	if got[0] != current.value {
		t.Fatalf("second sample after manual seek suppression = %d, want current-only %d", got[0], current.value)
	}
}

func TestGroupRuntimeFansOneReadToMembersWithSameTimestamp(t *testing.T) {
	source := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "tone:a"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()

	a := newRuntimeTestClient("speaker-a")
	b := newRuntimeTestClient("speaker-b")
	transitionClientGroup(a, runtime.group.ID(), false)
	transitionClientGroup(b, runtime.group.ID(), false)
	runtime.group.addClient(a)
	runtime.group.addClient(b)
	waitForRuntimeCodec(t, a)
	waitForRuntimeCodec(t, b)

	runtime.streamAt(123456, false)

	var chunks [2][]byte
	for i, client := range []*ServerClient{a, b} {
		select {
		case raw := <-client.sendChan:
			var ok bool
			chunks[i], ok = raw.([]byte)
			if !ok {
				t.Fatalf("client %s received %T, want binary chunk", client.ID(), raw)
			}
		case <-time.After(time.Second):
			t.Fatalf("client %s did not receive audio", client.ID())
		}
	}

	if got, want := binary.BigEndian.Uint64(chunks[0][1:9]), uint64(123456+DefaultAdaptivePlayAheadMs*1000); got != want {
		t.Fatalf("timestamp = %d, want %d", got, want)
	}
	if string(chunks[0]) != string(chunks[1]) {
		t.Fatal("members of one group received different chunks")
	}
	if source.reads != 1 {
		t.Fatalf("source reads = %d, want 1", source.reads)
	}
}

func TestGroupRuntimeStreamsArtworkAndColorToRoleClients(t *testing.T) {
	cover := testPNG(t, color.RGBA{R: 0x22, G: 0x66, B: 0xcc, A: 0xff})
	source := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2, artwork: cover, artType: "image/png"}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "tone:a"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()

	client := newRuntimeArtworkColorClient("display-a")
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	<-client.sendChan // group/update

	runtime.streamAt(123456, false)

	start := <-client.sendChan
	msg, ok := start.(protocol.Message)
	if !ok || msg.Type != "stream/start" {
		t.Fatalf("first role message = %T %#v, want artwork stream/start", start, start)
	}
	payload, err := jsonMarshalRoundTrip[protocol.StreamStart](msg.Payload)
	if err != nil {
		t.Fatalf("decode stream/start: %v", err)
	}
	if payload.Artwork == nil || len(payload.Artwork.Channels) != 1 || payload.Artwork.Channels[0].Format != "png" {
		t.Fatalf("artwork stream/start = %#v", payload.Artwork)
	}

	binaryFrame := <-client.sendChan
	chunk, ok := binaryFrame.([]byte)
	if !ok {
		t.Fatalf("second role message = %T, want binary artwork", binaryFrame)
	}
	if chunk[0] != byte(protocol.ArtworkChannel0MessageType) {
		t.Fatalf("artwork chunk type = %d, want %d", chunk[0], protocol.ArtworkChannel0MessageType)
	}
	if got := chunk[protocol.BinaryMessageHeaderSize:]; !bytes.Equal(got, cover) {
		t.Fatalf("artwork payload mismatch")
	}

	colorRaw := <-client.sendChan
	colorMsg, ok := colorRaw.(protocol.Message)
	if !ok || colorMsg.Type != "server/state" {
		t.Fatalf("third role message = %T %#v, want color server/state", colorRaw, colorRaw)
	}
	state, err := jsonMarshalRoundTrip[protocol.ServerStateMessage](colorMsg.Payload)
	if err != nil {
		t.Fatalf("decode server/state: %v", err)
	}
	if state.Color == nil ||
		!rgbEqual(state.Color.BackgroundDark, []int{0, 0, 0}) ||
		!rgbEqual(state.Color.OnDark, []int{255, 255, 255}) ||
		!rgbEqual(state.Color.BackgroundLight, []int{255, 255, 255}) ||
		!rgbEqual(state.Color.OnLight, []int{0, 0, 0}) ||
		contrastRatio(state.Color.BackgroundDark, state.Color.OnDark) < 4.5 ||
		contrastRatio(state.Color.BackgroundLight, state.Color.OnLight) < 4.5 {
		t.Fatalf("color state = %#v", state.Color)
	}
}

func TestGroupRuntimeSkipsArtworkWhenImageExceedsClientBounds(t *testing.T) {
	cover := testPNG(t, color.RGBA{R: 0x22, G: 0x66, B: 0xcc, A: 0xff})
	source := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2, artwork: cover, artType: "image/png"}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "tone:a"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()

	client := newRuntimeArtworkColorClient("display-a")
	client.roles = []string{"artwork@v1"}
	client.artworkChannels[0].MediaWidth = 1
	client.artworkChannels[0].MediaHeight = 1
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	<-client.sendChan // group/update

	runtime.streamAt(123456, false)
	select {
	case got := <-client.sendChan:
		t.Fatalf("oversized artwork should not send, got %T %#v", got, got)
	default:
	}
}

func TestGroupRuntimePausedLateJoinGetsArtworkAndColorImmediately(t *testing.T) {
	cover := testPNG(t, color.RGBA{R: 0x22, G: 0x66, B: 0xcc, A: 0xff})
	source := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2, artwork: cover, artType: "image/png"}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "tone:a"}, source, func() int64 { return 250000 }, nil)
	defer runtime.Close()
	runtime.group.SetPlaybackState("paused")

	client := newRuntimeArtworkColorClient("display-a")
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	<-client.sendChan // group/update

	start := waitRuntimeMessage(t, client)
	msg, ok := start.(protocol.Message)
	if !ok || msg.Type != "stream/start" {
		t.Fatalf("first paused late-join media message = %T %#v, want artwork stream/start", start, start)
	}
	binaryFrame := waitRuntimeMessage(t, client)
	if chunk, ok := binaryFrame.([]byte); !ok || chunk[0] != byte(protocol.ArtworkChannel0MessageType) {
		t.Fatalf("paused late-join artwork = %T %#v", binaryFrame, binaryFrame)
	}
	colorRaw := waitRuntimeMessage(t, client)
	colorMsg, ok := colorRaw.(protocol.Message)
	if !ok || colorMsg.Type != "server/state" {
		t.Fatalf("paused late-join color message = %T %#v", colorRaw, colorRaw)
	}
}

func TestGroupRuntimeVisualizerIsRateAndBufferLimited(t *testing.T) {
	source := &runtimeTestSource{value: 0x300000, rate: 48000, channels: 2}
	runtime := newGroupRuntime("living-room", "Living room", SourceSpec{URI: "tone:a"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()

	client := newRuntimeVisualizerClient("viz-a", protocol.VisualizerV1Support{
		Types:          []string{"loudness", "f_peak", "spectrum", "peak"},
		RateMax:        10,
		Spectrum:       &protocol.VisualizerSpectrumSupport{NDispBins: 4, Scale: "linear", FMin: 20, FMax: 20_000},
		BufferCapacity: 4096,
	})
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	<-client.sendChan // group/update

	runtime.streamAt(100000, false)

	start := <-client.sendChan
	msg, ok := start.(protocol.Message)
	if !ok || msg.Type != "stream/start" {
		t.Fatalf("first visualizer message = %T %#v", start, start)
	}
	payload, err := jsonMarshalRoundTrip[protocol.StreamStart](msg.Payload)
	if err != nil {
		t.Fatalf("decode stream/start: %v", err)
	}
	if payload.Visualizer == nil || payload.Visualizer.RateMax != 10 || payload.Visualizer.Spectrum == nil || payload.Visualizer.Spectrum.NDispBins != 4 {
		t.Fatalf("visualizer stream/start = %#v", payload.Visualizer)
	}
	if payload.Visualizer.TracksDownbeats != nil {
		t.Fatalf("tracks_downbeats should be omitted without beat type: %#v", payload.Visualizer.TracksDownbeats)
	}

	wantTypes := map[byte]int{
		byte(protocol.VisualizerLoudnessMessageType): 2,
		byte(protocol.VisualizerFPeakMessageType):    4,
		byte(protocol.VisualizerSpectrumMessageType): 8,
	}
	for i := 0; i < 3; i++ {
		raw := <-client.sendChan
		chunk, ok := raw.([]byte)
		if !ok {
			t.Fatalf("visualizer message %d = %T, want binary", i, raw)
		}
		wantPayloadLen, ok := wantTypes[chunk[0]]
		if !ok {
			t.Fatalf("unexpected visualizer type %d", chunk[0])
		}
		if got := len(chunk) - protocol.BinaryMessageHeaderSize; got != wantPayloadLen {
			t.Fatalf("visualizer type %d payload len = %d, want %d", chunk[0], got, wantPayloadLen)
		}
		if chunk[0] == byte(protocol.VisualizerLoudnessMessageType) {
			value := binary.BigEndian.Uint16(chunk[protocol.BinaryMessageHeaderSize:])
			if value == 0 || value > 65535 {
				t.Fatalf("loudness value = %d", value)
			}
		}
	}

	runtime.streamAt(120000, false)
	select {
	case got := <-client.sendChan:
		t.Fatalf("rate-limited frame should not send, got %T %#v", got, got)
	default:
	}
}

func rgbEqual(a, b []int) bool {
	if len(a) != 3 || len(b) != 3 {
		return false
	}
	return a[0] == b[0] && a[1] == b[1] && a[2] == b[2]
}

func waitRuntimeMessage(t *testing.T, c *ServerClient) interface{} {
	t.Helper()
	select {
	case raw := <-c.sendChan:
		return raw
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for message from %s", c.ID())
	}
	return nil
}

func contrastRatio(a, b []int) float64 {
	la := relativeLuminance(a)
	lb := relativeLuminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func relativeLuminance(rgb []int) float64 {
	if len(rgb) != 3 {
		return 0
	}
	channel := func(v int) float64 {
		c := float64(v) / 255
		if c <= 0.03928 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	return 0.2126*channel(rgb[0]) + 0.7152*channel(rgb[1]) + 0.0722*channel(rgb[2])
}

func TestGroupRuntimeDoesNotStreamUnnegotiatedClient(t *testing.T) {
	source := &runtimeTestSource{value: 1, rate: 48000, channels: 2}
	runtime := newGroupRuntime("kitchen", "Kitchen", SourceSpec{}, source, func() int64 { return 0 }, nil)
	defer runtime.Close()

	client := newRuntimeTestClient("moving-speaker")
	runtime.group.mu.Lock()
	runtime.group.clients[client.ID()] = client
	runtime.group.mu.Unlock()

	runtime.streamAt(0, false)
	if len(client.sendChan) != 0 {
		t.Fatal("runtime streamed before the new group negotiated a codec")
	}
}

func TestGroupRuntimeStreamsShort44100HzStereoReadsToTwoOpusClients(t *testing.T) {
	source := &runtimeTestSource{value: 0x10200, rate: 44100, channels: 2, maxRead: 1152}
	runtime := newGroupRuntime("mp3-group", "MP3 group", SourceSpec{URI: "song.mp3"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()

	clients := []*ServerClient{newRuntimeTestClient("atom-voice-a"), newRuntimeTestClient("atom-voice-b")}
	for _, client := range clients {
		client.capabilities.SupportedFormats = []protocol.AudioFormat{{
			Codec: "opus", SampleRate: 48000, BitDepth: 16, Channels: 2,
		}}
		transitionClientGroup(client, runtime.group.ID(), false)
		runtime.group.addClient(client)
		waitForRuntimeCodec(t, client)
	}

	runtime.streamAt(123456, false)

	for _, client := range clients {
		select {
		case raw := <-client.sendChan:
			chunk, ok := raw.([]byte)
			if !ok {
				t.Fatalf("client %s received %T, want binary Opus chunk", client.ID(), raw)
			}
			if len(chunk) <= protocol.BinaryMessageHeaderSize {
				t.Fatalf("client %s Opus chunk length = %d, want payload", client.ID(), len(chunk))
			}
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("44.1kHz stereo source produced no Opus audio chunk for %s", client.ID())
		}
	}
	if source.reads < 2 {
		t.Fatalf("source reads = %d, want short reads to be accumulated", source.reads)
	}
}

func TestGroupRuntimeRetriesOneZeroLengthRead(t *testing.T) {
	source := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2, zeroRead: true}
	runtime := newGroupRuntime("looping-file", "Looping file", SourceSpec{URI: "song.mp3"}, source, func() int64 { return 10 }, nil)
	defer runtime.Close()

	client := newRuntimeTestClient("atom-voice")
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)

	runtime.streamAt(123456, false)

	select {
	case raw := <-client.sendChan:
		if _, ok := raw.([]byte); !ok {
			t.Fatalf("client received %T, want binary chunk", raw)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("one zero-length source read dropped the audio chunk")
	}
	if source.reads != 2 {
		t.Fatalf("source reads = %d, want one immediate retry", source.reads)
	}
}

func TestComputePlayAheadMsUsesClientCapacityBounds(t *testing.T) {
	if got, want := computePlayAheadMs(nil, 48000, 2), BufferAheadMs; got != want {
		t.Fatalf("no clients play-ahead = %d, want %d", got, want)
	}

	large := newRuntimeTestClient("large")
	large.capabilities.BufferCapacity = 2_000_000
	large.codec = "pcm"
	if got, want := computeCapacityPlayAheadMs([]*ServerClient{large}, 48000, 2), MaxDynamicPlayAheadMs; got != want {
		t.Fatalf("large capacity upper bound = %d, want %d", got, want)
	}
	if got, want := computePlayAheadMs([]*ServerClient{large}, 48000, 2), DefaultAdaptivePlayAheadMs; got != want {
		t.Fatalf("large capacity cold-start play-ahead = %d, want %d", got, want)
	}

	small := newRuntimeTestClient("small")
	small.capabilities.BufferCapacity = 1024
	small.codec = "pcm"
	if got, want := computePlayAheadMs([]*ServerClient{large, small}, 48000, 2), ChunkDurationMs; got != want {
		t.Fatalf("smallest group capacity play-ahead = %d, want %d", got, want)
	}
}

func TestComputePlayAheadMsUsesNegotiatedClientChannels(t *testing.T) {
	mono := newRuntimeTestClient("mono")
	mono.capabilities.BufferCapacity = 600
	mono.codec = "pcm"
	mono.streamChannels = 1
	if got, want := computePlayAheadMs([]*ServerClient{mono}, 1000, 2), 200; got != want {
		t.Fatalf("stereo source to mono client play-ahead = %d, want %d", got, want)
	}

	stereo := newRuntimeTestClient("stereo")
	stereo.capabilities.BufferCapacity = 600
	stereo.codec = "flac"
	stereo.streamChannels = 2
	if got, want := computePlayAheadMs([]*ServerClient{stereo}, 1000, 1), 100; got != want {
		t.Fatalf("mono source to stereo client play-ahead = %d, want %d", got, want)
	}
}

func TestGroupRuntimeCompatiblePreloadSwapKeepsStreamOpenAndRefreshesMetadata(t *testing.T) {
	current := &runtimeTestSource{value: 0x10200, rate: 48000, channels: 2}
	next := &runtimeTestSource{value: 0x20400, rate: 48000, channels: 2}
	runtime := newGroupRuntime("playlist", "Playlist", SourceSpec{URI: "one.mp3"}, current, func() int64 { return 99 }, nil)
	defer runtime.Close()

	client := newRuntimeTestMetadataClient("speaker")
	transitionClientGroup(client, runtime.group.ID(), false)
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)

	if err := runtime.setPreloadedSource(SourceSpec{URI: "two.mp3"}, next); err != nil {
		t.Fatalf("set preload: %v", err)
	}
	if !runtime.canSwapToPreloaded(SourceSpec{URI: "two.mp3"}) {
		t.Fatal("compatible preload was not considered swappable")
	}
	if !runtime.swapToPreloaded(SourceSpec{URI: "two.mp3"}) {
		t.Fatal("compatible preload was not swapped")
	}

	if !current.isClosed() {
		t.Fatal("old source was not closed after preload swap")
	}
	if next.isClosed() {
		t.Fatal("new active source was closed during preload swap")
	}

	foundMetadata := false
	for len(client.sendChan) > 0 {
		raw := <-client.sendChan
		msg, ok := raw.(protocol.Message)
		if !ok {
			t.Fatalf("unexpected binary/control payload after swap: %T", raw)
		}
		switch msg.Type {
		case "server/state":
			foundMetadata = true
		case "stream/start", "stream/end", "stream/clear":
			t.Fatalf("preload swap sent %s, want stream continuity", msg.Type)
		}
	}
	if !foundMetadata {
		t.Fatal("metadata was not refreshed after preload swap")
	}
}

func TestGroupRuntimeIncompatiblePreloadDoesNotSwap(t *testing.T) {
	current := &runtimeTestSource{rate: 48000, channels: 2}
	next := &runtimeTestSource{rate: 44100, channels: 2}
	runtime := newGroupRuntime("playlist", "Playlist", SourceSpec{URI: "one.mp3"}, current, func() int64 { return 0 }, nil)
	defer runtime.Close()

	if err := runtime.setPreloadedSource(SourceSpec{URI: "two.mp3"}, next); err != nil {
		t.Fatalf("set preload: %v", err)
	}
	if runtime.canSwapToPreloaded(SourceSpec{URI: "two.mp3"}) {
		t.Fatal("incompatible sample rate preload was considered swappable")
	}
	if runtime.swapToPreloaded(SourceSpec{URI: "two.mp3"}) {
		t.Fatal("incompatible preload swapped")
	}
	if current.isClosed() {
		t.Fatal("current source was closed by rejected preload")
	}
}

func TestGroupRuntimeClosesReplacedAndOwnedPreloads(t *testing.T) {
	current := &runtimeTestSource{rate: 48000, channels: 2}
	first := &runtimeTestSource{rate: 48000, channels: 2}
	second := &runtimeTestSource{rate: 48000, channels: 2}
	runtime := newGroupRuntime("playlist", "Playlist", SourceSpec{URI: "one.mp3"}, current, func() int64 { return 0 }, nil)

	if err := runtime.setPreloadedSource(SourceSpec{URI: "two.mp3"}, first); err != nil {
		t.Fatalf("set first preload: %v", err)
	}
	if err := runtime.setPreloadedSource(SourceSpec{URI: "three.mp3"}, second); err != nil {
		t.Fatalf("replace preload: %v", err)
	}
	if !first.isClosed() {
		t.Fatal("replaced preload was not closed")
	}
	if second.isClosed() {
		t.Fatal("active preload closed too early")
	}

	if err := runtime.Close(); err != nil {
		t.Fatalf("close runtime: %v", err)
	}
	if !current.isClosed() || !second.isClosed() {
		t.Fatalf("runtime close did not close current/preload: current=%v preload=%v", current.isClosed(), second.isClosed())
	}
}
