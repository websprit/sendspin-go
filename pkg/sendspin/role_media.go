package sendspin

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"strings"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

const (
	defaultVisualizerRateMax = 10
	maxVisualizerRateMax     = 60
	maxVisualizerBins        = 64
)

type MediaGroupRole struct {
	runtime *groupRuntime
}

func NewMediaRole(runtime *groupRuntime) *MediaGroupRole {
	return &MediaGroupRole{runtime: runtime}
}

func (r *MediaGroupRole) Role() string { return "media" }

func (r *MediaGroupRole) OnClientJoin(c *ServerClient) {
	if r.runtime == nil || c == nil || (!c.HasRole("artwork") && !c.HasRole("color")) {
		return
	}
	r.runtime.sendInitialArtworkAndColor(c)
}

func (r *MediaGroupRole) OnClientLeave(id string, name string) {}

func artworkChannelsFromHello(hello protocol.ClientHello) []protocol.ArtworkChannel {
	support := hello.ArtworkV1Support
	if support == nil {
		support = hello.ArtworkSupport
	}
	if support == nil || len(support.Channels) == 0 {
		return nil
	}
	channels := append([]protocol.ArtworkChannel(nil), support.Channels...)
	if len(channels) > protocol.ArtworkChannelCount {
		channels = channels[:protocol.ArtworkChannelCount]
	}
	return channels
}

func visualizerSupportFromHello(hello protocol.ClientHello) *protocol.VisualizerV1Support {
	support := hello.VisualizerV1Support
	if support == nil {
		support = hello.VisualizerSupport
	}
	if support == nil {
		return nil
	}
	copySupport := *support
	copySupport.Types = append([]string(nil), support.Types...)
	if support.Spectrum != nil {
		spectrum := *support.Spectrum
		copySupport.Spectrum = &spectrum
	}
	return &copySupport
}

func (r *groupRuntime) sendArtworkColorAndVisualizer(c *ServerClient, currentTime, playbackTime int64, samples []int32) {
	if c == nil {
		return
	}
	if c.HasRole("artwork") || c.HasRole("color") {
		if data, contentType, ok := r.currentArtwork(); ok {
			r.sendArtworkAndColor(c, playbackTime, data, contentType)
		}
	}
	if c.HasRole("visualizer") {
		r.sendVisualizer(c, currentTime, playbackTime, samples)
	}
}

func (r *groupRuntime) sendInitialArtworkAndColor(c *ServerClient) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	currentTime := int64(0)
	if r.clockMicros != nil {
		currentTime = r.clockMicros()
	}
	playbackTime := currentTime + int64(computePlayAheadMs([]*ServerClient{c}, r.source.SampleRate(), r.source.Channels()))*1000
	data, contentType, ok := r.currentArtwork()
	r.mu.Unlock()
	if !ok {
		return
	}
	r.sendArtworkAndColor(c, playbackTime, data, contentType)
}

func (r *groupRuntime) currentArtwork() ([]byte, string, bool) {
	source := r.source
	artSource, ok := source.(ArtworkAudioSource)
	if !ok {
		return nil, "", false
	}
	return artSource.Artwork()
}

func (r *groupRuntime) sendArtworkAndColor(c *ServerClient, timestamp int64, data []byte, contentType string) {
	format := artworkFormat(contentType)
	if format == "" || len(data) == 0 {
		return
	}
	key := artworkKey(format, data)
	width, height := imageDimensions(data)

	c.mu.Lock()
	if c.artworkKey == key {
		c.mu.Unlock()
		return
	}
	channel := selectArtworkChannel(c.artworkChannels, format, width, height)
	if channel >= 0 || c.HasRole("color") {
		c.artworkKey = key
	}
	c.mu.Unlock()

	if c.HasRole("artwork") && channel >= 0 {
		start := protocol.StreamStart{
			Artwork: &protocol.StreamStartArtwork{
				Channels: []protocol.ArtworkStreamChannel{{
					Source: "album",
					Format: format,
					Width:  width,
					Height: height,
				}},
			},
		}
		if err := c.Send("stream/start", start); err == nil {
			_ = c.SendBinary(CreateArtworkChunk(channel, timestamp, data))
		}
	}
	if c.HasRole("color") {
		_ = c.Send("server/state", protocol.ServerStateMessage{
			Color: deriveColorState(timestamp, data),
		})
	}
}

func (r *groupRuntime) sendVisualizer(c *ServerClient, currentTime, playbackTime int64, samples []int32) {
	c.mu.Lock()
	support := c.visualizerSupport
	if support == nil {
		c.mu.Unlock()
		return
	}
	rateMax := clampVisualizerRate(support.RateMax)
	interval := int64(1_000_000 / rateMax)
	if c.visualizerLastSent != 0 && playbackTime-c.visualizerLastSent < interval {
		c.mu.Unlock()
		return
	}
	types := visualizerTypes(support.Types)
	bins := visualizerBins(support.Spectrum)
	if !c.visualizerStarted {
		tracksDownbeats := true
		start := protocol.StreamStart{
			Visualizer: &protocol.StreamStartVisualizer{
				Types:           types,
				RateMax:         rateMax,
				TracksDownbeats: tracksDownbeatsField(types, &tracksDownbeats),
				Spectrum:        spectrumStart(support.Spectrum, bins),
			},
		}
		if err := c.Send("stream/start", start); err != nil {
			c.mu.Unlock()
			return
		}
		c.visualizerStarted = true
	}
	if c.visualizerBufferTracker == nil {
		c.visualizerBufferTracker = NewBufferTracker(support.BufferCapacity)
	}
	tracker := c.visualizerBufferTracker
	prevEnergy := c.visualizerPrevEnergy
	c.visualizerLastSent = playbackTime
	c.mu.Unlock()

	frames, energy := makeVisualizerFrames(types, bins, support.Spectrum, samples, r.source.SampleRate(), r.source.Channels(), playbackTime, prevEnergy)
	for _, frame := range frames {
		tracker.PruneConsumed(currentTime)
		if !tracker.CanSend(len(frame), int64(ChunkDurationMs)*1000) {
			return
		}
		if err := c.SendBinary(frame); err != nil {
			return
		}
		tracker.Register(playbackTime+int64(ChunkDurationMs)*1000, len(frame), int64(ChunkDurationMs)*1000)
	}
	c.mu.Lock()
	c.visualizerPrevEnergy = energy
	c.mu.Unlock()
}

func artworkFormat(contentType string) string {
	switch strings.ToLower(strings.TrimSpace(contentType)) {
	case "image/jpeg", "image/jpg":
		return "jpeg"
	case "image/png":
		return "png"
	default:
		return ""
	}
}

func artworkKey(format string, data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%s:%x", format, sum[:])
}

func imageDimensions(data []byte) (int, int) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

func selectArtworkChannel(channels []protocol.ArtworkChannel, format string, width, height int) int {
	for i, ch := range channels {
		if i >= protocol.ArtworkChannelCount {
			break
		}
		if strings.EqualFold(ch.Format, format) && strings.EqualFold(ch.Source, "album") && artworkFits(ch, width, height) {
			return i
		}
	}
	for i, ch := range channels {
		if i >= protocol.ArtworkChannelCount {
			break
		}
		if strings.EqualFold(ch.Format, format) && artworkFits(ch, width, height) {
			return i
		}
	}
	return -1
}

func artworkFits(ch protocol.ArtworkChannel, width, height int) bool {
	widthOK := ch.MediaWidth <= 0 || width <= 0 || width <= ch.MediaWidth
	heightOK := ch.MediaHeight <= 0 || height <= 0 || height <= ch.MediaHeight
	return widthOK && heightOK
}

func deriveColorState(timestamp int64, data []byte) *protocol.ColorState {
	primary := averageColor(data)
	return &protocol.ColorState{
		Timestamp:       timestamp,
		Primary:         primary,
		Accent:          complementaryColor(primary),
		BackgroundDark:  []int{0, 0, 0},
		BackgroundLight: []int{255, 255, 255},
		OnDark:          []int{255, 255, 255},
		OnLight:         []int{0, 0, 0},
	}
}

func averageColor(data []byte) []int {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return []int{51, 102, 204}
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return []int{51, 102, 204}
	}
	var rSum, gSum, bSum, count uint64
	stepX := max(1, bounds.Dx()/32)
	stepY := max(1, bounds.Dy()/32)
	for y := bounds.Min.Y; y < bounds.Max.Y; y += stepY {
		for x := bounds.Min.X; x < bounds.Max.X; x += stepX {
			r, g, b, _ := img.At(x, y).RGBA()
			rSum += uint64(r >> 8)
			gSum += uint64(g >> 8)
			bSum += uint64(b >> 8)
			count++
		}
	}
	if count == 0 {
		return []int{51, 102, 204}
	}
	return []int{int(rSum / count), int(gSum / count), int(bSum / count)}
}

func complementaryColor(rgb []int) []int {
	if len(rgb) != 3 {
		return []int{204, 153, 51}
	}
	return []int{255 - rgb[0], 255 - rgb[1], 255 - rgb[2]}
}

func clampVisualizerRate(rate int) int {
	if rate <= 0 {
		return defaultVisualizerRateMax
	}
	if rate > maxVisualizerRateMax {
		return maxVisualizerRateMax
	}
	return rate
}

func visualizerTypes(types []string) []string {
	if len(types) == 0 {
		return []string{"loudness", "f_peak", "spectrum", "peak"}
	}
	allowed := map[string]bool{"loudness": true, "f_peak": true, "peak": true, "spectrum": true}
	out := make([]string, 0, len(types))
	seen := map[string]bool{}
	for _, typ := range types {
		typ = strings.ToLower(strings.TrimSpace(typ))
		if allowed[typ] && !seen[typ] {
			out = append(out, typ)
			seen[typ] = true
		}
	}
	return out
}

func visualizerBins(spectrum *protocol.VisualizerSpectrumSupport) int {
	if spectrum == nil || spectrum.NDispBins <= 0 {
		return 16
	}
	if spectrum.NDispBins > maxVisualizerBins {
		return maxVisualizerBins
	}
	return spectrum.NDispBins
}

func spectrumStart(spectrum *protocol.VisualizerSpectrumSupport, bins int) *protocol.VisualizerSpectrumSupport {
	if spectrum == nil {
		return nil
	}
	return &protocol.VisualizerSpectrumSupport{
		NDispBins: bins,
		Scale:     spectrum.Scale,
		FMin:      spectrum.FMin,
		FMax:      spectrum.FMax,
	}
}

func tracksDownbeatsField(types []string, value *bool) *bool {
	for _, typ := range types {
		if typ == "beat" {
			return value
		}
	}
	return nil
}

func makeVisualizerFrames(types []string, bins int, spectrumConfig *protocol.VisualizerSpectrumSupport, samples []int32, sampleRate, channels int, timestamp int64, prevEnergy float64) ([][]byte, float64) {
	energy, peak := energyAndPeak(samples)
	loudness := loudnessUint16(energy)
	fPeak, spectrum := spectrumValues(samples, sampleRate, channels, bins, spectrumConfig)
	out := make([][]byte, 0, len(types))
	for _, typ := range types {
		switch typ {
		case "loudness":
			out = append(out, CreateVisualizerChunk(protocol.VisualizerLoudnessMessageType, timestamp, uint16Payload(loudness)))
		case "f_peak":
			out = append(out, CreateVisualizerChunk(protocol.VisualizerFPeakMessageType, timestamp, twoUint16Payload(fPeak, amplitudeUint16(peak))))
		case "peak":
			if onsetStrength := onsetStrength(prevEnergy, energy); onsetStrength > 0 {
				out = append(out, CreateVisualizerChunk(protocol.VisualizerPeakMessageType, timestamp, []byte{onsetStrength}))
			}
		case "spectrum":
			out = append(out, CreateVisualizerChunk(protocol.VisualizerSpectrumMessageType, timestamp, uint16SlicePayload(spectrum)))
		}
	}
	return out, energy
}

func energyAndPeak(samples []int32) (float64, float64) {
	if len(samples) == 0 {
		return 0, 0
	}
	var sumSquares float64
	var peak float64
	for _, s := range samples {
		v := math.Abs(float64(s) / 8_388_608.0)
		sumSquares += v * v
		if v > peak {
			peak = v
		}
	}
	return math.Sqrt(sumSquares / float64(len(samples))), peak
}

func loudnessUint16(rms float64) uint16 {
	if rms <= 0 {
		return 0
	}
	db := 20 * math.Log10(rms)
	if db < -60 {
		db = -60
	}
	if db > 0 {
		db = 0
	}
	return uint16(math.Round(((db + 60) / 60) * 65535))
}

func amplitudeUint16(amp float64) uint16 {
	if amp <= 0 {
		return 0
	}
	if amp >= 1 {
		return 65535
	}
	return uint16(math.Round(amp * 65535))
}

func onsetStrength(prev, current float64) byte {
	if prev <= 0 || current < 0.02 || current < prev*1.5 {
		return 0
	}
	strength := (current - prev) / math.Max(prev, 0.000001)
	if strength > 1 {
		strength = 1
	}
	return byte(math.Round(strength * 255))
}

func spectrumValues(samples []int32, sampleRate, channels, bins int, config *protocol.VisualizerSpectrumSupport) (uint16, []uint16) {
	if bins <= 0 {
		return 0, nil
	}
	mono := makeMono(samples, channels)
	if len(mono) == 0 || sampleRate <= 0 {
		return 0, make([]uint16, bins)
	}
	out := make([]uint16, bins)
	limit := min(len(mono), 1024)
	fMin, fMax := safeSpectrumBounds(config, sampleRate)
	maxMag := 0.0
	maxFreq := 0.0
	maxDFTBin := min(limit/2, 512)
	for k := 1; k <= maxDFTBin; k++ {
		freq := float64(k) * float64(sampleRate) / float64(limit)
		mag := dftMagnitude(mono, limit, k) * aWeighting(freq)
		if mag > maxMag {
			maxMag = mag
			maxFreq = freq
		}
	}
	for b := 0; b < bins; b++ {
		freq := spectrumBinCenter(b, bins, fMin, fMax, config)
		k := int(math.Round(freq * float64(limit) / float64(sampleRate)))
		if k < 1 {
			k = 1
		}
		if k > maxDFTBin {
			k = maxDFTBin
		}
		mag := dftMagnitude(mono, limit, k) * aWeighting(freq)
		if mag > 1 {
			mag = 1
		}
		out[b] = amplitudeUint16(mag)
	}
	if maxFreq > 65535 {
		maxFreq = 65535
	}
	return uint16(math.Round(maxFreq)), out
}

func safeSpectrumBounds(config *protocol.VisualizerSpectrumSupport, sampleRate int) (float64, float64) {
	nyquist := float64(sampleRate) / 2
	fMin := 20.0
	fMax := nyquist
	if config != nil {
		if config.FMin >= 0 {
			fMin = config.FMin
		}
		if config.FMax > 0 && config.FMax <= nyquist {
			fMax = config.FMax
		}
	}
	if fMax <= fMin {
		return 20, nyquist
	}
	return fMin, fMax
}

func spectrumBinCenter(index, bins int, fMin, fMax float64, config *protocol.VisualizerSpectrumSupport) float64 {
	scale := "linear"
	if config != nil && strings.TrimSpace(config.Scale) != "" {
		scale = strings.ToLower(strings.TrimSpace(config.Scale))
	}
	pos := (float64(index) + 0.5) / float64(bins)
	switch scale {
	case "log":
		minLog := math.Log(math.Max(fMin, 1))
		maxLog := math.Log(math.Max(fMax, fMin+1))
		return math.Exp(minLog + pos*(maxLog-minLog))
	case "mel":
		minMel := hzToMel(fMin)
		maxMel := hzToMel(fMax)
		return melToHz(minMel + pos*(maxMel-minMel))
	default:
		return fMin + pos*(fMax-fMin)
	}
}

func hzToMel(hz float64) float64 {
	return 2595 * math.Log10(1+hz/700)
}

func melToHz(mel float64) float64 {
	return 700 * (math.Pow(10, mel/2595) - 1)
}

func dftMagnitude(mono []float64, limit, k int) float64 {
	var real, imag float64
	for n := 0; n < limit; n++ {
		angle := 2 * math.Pi * float64(k*n) / float64(limit)
		real += mono[n] * math.Cos(angle)
		imag -= mono[n] * math.Sin(angle)
	}
	return math.Sqrt(real*real+imag*imag) / float64(limit)
}

// aWeighting returns a normalized approximate A-weighting amplitude factor.
// It is intentionally simple and bounded for the server hot path; loudness
// still uses RMS-to-dB mapping, while f_peak/spectrum use this frequency bias.
func aWeighting(freq float64) float64 {
	if freq <= 0 {
		return 0
	}
	f2 := freq * freq
	ra := (12200 * 12200 * f2 * f2) /
		((f2 + 20.6*20.6) *
			math.Sqrt((f2+107.7*107.7)*(f2+737.9*737.9)) *
			(f2 + 12200*12200))
	if ra < 0 {
		return 0
	}
	// Normalize near 1 kHz.
	return math.Min(1, ra/0.794346)
}

func makeMono(samples []int32, channels int) []float64 {
	if channels <= 0 {
		channels = 1
	}
	frames := len(samples) / channels
	mono := make([]float64, frames)
	for f := 0; f < frames; f++ {
		var sum float64
		for ch := 0; ch < channels; ch++ {
			sum += float64(samples[f*channels+ch]) / 8_388_608.0
		}
		mono[f] = sum / float64(channels)
	}
	return mono
}

func uint16Payload(value uint16) []byte {
	payload := make([]byte, 2)
	binary.BigEndian.PutUint16(payload, value)
	return payload
}

func twoUint16Payload(a, b uint16) []byte {
	payload := make([]byte, 4)
	binary.BigEndian.PutUint16(payload[0:2], a)
	binary.BigEndian.PutUint16(payload[2:4], b)
	return payload
}

func uint16SlicePayload(values []uint16) []byte {
	payload := make([]byte, 2*len(values))
	for i, value := range values {
		binary.BigEndian.PutUint16(payload[i*2:], value)
	}
	return payload
}
