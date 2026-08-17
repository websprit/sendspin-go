// ABOUTME: Audio source abstraction for streaming from files or generating test tones
// ABOUTME: Supports MP3, FLAC, WAV files with automatic decoding
package server

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sendspin/sendspin-go/internal/metadata"
	"github.com/hajimehoshi/go-mp3"
	"github.com/mewkiz/flac"
)

// AudioSource provides PCM audio samples
type AudioSource interface {
	// Read reads PCM samples into the buffer (int32 for 24-bit support). Returns number of samples read or error.
	Read(samples []int32) (int, error)
	// SampleRate returns the sample rate of the audio
	SampleRate() int
	// Channels returns the number of channels
	Channels() int
	// Metadata returns title, artist, album
	Metadata() (title, artist, album string)
	// Close closes the audio source
	Close() error
}

// NewAudioSource creates an audio source from a file path or HTTP URL
// If path is empty, returns a test tone generator
// Automatically resamples to 48kHz if needed for Opus compatibility
func NewAudioSource(pathOrURL string) (AudioSource, error) {
	return newAudioSource(pathOrURL, true)
}

// NewSinglePassAudioSource opens a finite playlist track and reports io.EOF
// instead of rewinding it. Playlist orchestration uses that boundary to move
// every speaker in the group to the next track at the same stream timestamp.
func NewSinglePassAudioSource(pathOrURL string) (AudioSource, error) {
	return newAudioSource(pathOrURL, false)
}

func newAudioSource(pathOrURL string, loop bool) (AudioSource, error) {
	if pathOrURL == "" {
		return NewTestToneSource(), nil
	}

	var source AudioSource
	var err error

	if strings.HasPrefix(pathOrURL, "http://") || strings.HasPrefix(pathOrURL, "https://") {
		if strings.Contains(pathOrURL, ".m3u8") {
			log.Printf("Streaming from HLS URL: %s", pathOrURL)
			source, err = NewFFmpegSource(pathOrURL)
			if err != nil {
				return nil, err
			}
		} else {
			log.Printf("Streaming from HTTP URL: %s", pathOrURL)
			source, err = NewHTTPMP3Source(pathOrURL)
			if err != nil {
				return nil, err
			}
		}
	} else {
		if _, err := os.Stat(pathOrURL); os.IsNotExist(err) {
			return nil, fmt.Errorf("audio file not found: %s", pathOrURL)
		}

		ext := strings.ToLower(filepath.Ext(pathOrURL))

		switch ext {
		case ".mp3":
			source, err = newMP3Source(pathOrURL, loop)
			if err != nil {
				return nil, err
			}
		case ".flac":
			source, err = newFLACSource(pathOrURL, loop)
			if err != nil {
				return nil, err
			}
		case ".wav":
			source, err = newWAVSource(pathOrURL, loop)
			if err != nil {
				return nil, err
			}
		case ".m4a", ".aac", ".alac", ".ogg", ".opus":
			source, err = newFFmpegLocalSource(pathOrURL, loop)
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unsupported audio format: %s (supported: .mp3, .flac, .wav, .m4a, .aac, .alac, .ogg, .opus)", ext)
		}
	}

	// Note: We no longer auto-resample here. Sources are kept at native sample rate.
	// If Opus encoding is needed and source isn't 48kHz, resampling happens per-client in audio engine.
	// This allows PCM clients to receive hi-res audio at native rates!

	return source, nil
}

// MP3Source reads from an MP3 file
type MP3Source struct {
	file            *os.File
	decoder         *mp3.Decoder
	sampleRate      int
	channels        int
	title           string
	artist          string
	album           string
	artwork         *metadata.Artwork
	replayGainTrack *float64
	loop            bool
	positionSamples int64
	durationMS      int64
}

// NewMP3Source creates a new MP3 audio source
func NewMP3Source(filePath string) (*MP3Source, error) {
	return newMP3Source(filePath, true)
}

func newMP3Source(filePath string, loop bool) (*MP3Source, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open MP3 file: %w", err)
	}

	decoder, err := mp3.NewDecoder(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("failed to decode MP3: %w", err)
	}

	tags, _ := metadata.Read(filePath)
	tags = metadata.MergeArtwork(metadata.ApplyFallback(tags, filePath), filePath)

	log.Printf("Loaded MP3: %s (sample rate: %d Hz)", tags.Title, decoder.SampleRate())

	return &MP3Source{
		file:            f,
		decoder:         decoder,
		sampleRate:      decoder.SampleRate(),
		channels:        2, // MP3 decoder outputs stereo
		title:           tags.Title,
		artist:          metadataOrUnknown(tags.Artist, "Unknown Artist"),
		album:           metadataOrUnknown(tags.Album, "Unknown Album"),
		artwork:         tags.Artwork,
		replayGainTrack: tags.ReplayGainTrackGainDB,
		loop:            loop,
		durationMS:      decoder.Length() * 1000 / int64(decoder.SampleRate()*2*2),
	}, nil
}

func (s *MP3Source) Read(samples []int32) (int, error) {
	numBytes := len(samples) * 2 // int16 = 2 bytes per sample
	buf := make([]byte, numBytes)

	n, err := s.decoder.Read(buf)
	if err != nil && err != io.EOF {
		return 0, err
	}

	// Convert bytes to int16, then scale to 24-bit range
	numSamples := n / 2
	s.positionSamples += int64(numSamples)
	for i := 0; i < numSamples; i++ {
		sample16 := int16(binary.LittleEndian.Uint16(buf[i*2 : i*2+2]))
		// Left-shift by 8 to convert 16-bit range to 24-bit range
		// Example: 32767 (max 16-bit) << 8 = 8388352 (near max 24-bit 8388607)
		samples[i] = int32(sample16) << 8
	}

	if err == io.EOF {
		if !s.loop {
			return numSamples, io.EOF
		}
		if _, seekErr := s.file.Seek(0, 0); seekErr != nil {
			return numSamples, fmt.Errorf("failed to seek to start: %w", seekErr)
		}
		newDecoder, decErr := mp3.NewDecoder(s.file)
		if decErr != nil {
			return numSamples, fmt.Errorf("failed to create new decoder: %w", decErr)
		}
		s.decoder = newDecoder
		s.positionSamples = 0
	}

	return numSamples, nil
}

func (s *MP3Source) SampleRate() int { return s.sampleRate }
func (s *MP3Source) Channels() int   { return s.channels }
func (s *MP3Source) Metadata() (string, string, string) {
	return s.title, s.artist, s.album
}
func (s *MP3Source) Artwork() ([]byte, string, bool) {
	data, contentType, err := metadata.LoadArtwork(s.artwork)
	return data, contentType, err == nil
}
func (s *MP3Source) ReplayGainTrackGainDB() (float64, bool) {
	if s.replayGainTrack == nil {
		return 0, false
	}
	return *s.replayGainTrack, true
}
func (s *MP3Source) Close() error {
	return s.file.Close()
}

func (s *MP3Source) SeekMS(positionMS int64) (int64, error) {
	if positionMS < 0 {
		positionMS = 0
	}
	if s.durationMS > 0 && positionMS >= s.durationMS {
		positionMS = s.durationMS - 1
	}
	byteOffset := positionMS * int64(s.sampleRate*s.channels*2) / 1000
	byteOffset -= byteOffset % int64(s.channels*2)
	actualBytes, err := s.decoder.Seek(byteOffset, io.SeekStart)
	if err != nil {
		return s.PositionMS(), err
	}
	s.positionSamples = actualBytes / 2
	return s.PositionMS(), nil
}

func (s *MP3Source) PositionMS() int64 {
	return s.positionSamples * 1000 / int64(s.sampleRate*s.channels)
}
func (s *MP3Source) DurationMS() int64 { return s.durationMS }

// FLACSource reads from a FLAC file
type FLACSource struct {
	file            *os.File
	stream          *flac.Stream
	sampleRate      int
	channels        int
	bitDepth        int
	title           string
	artist          string
	album           string
	artwork         *metadata.Artwork
	replayGainTrack *float64
	loop            bool
	positionSamples int64
	durationMS      int64

	// Buffer for partial frames (FLAC frames may not align with chunk boundaries)
	frameBuffer    []int32
	frameBufferPos int
}

// NewFLACSource creates a new FLAC audio source
func NewFLACSource(filePath string) (*FLACSource, error) {
	return newFLACSource(filePath, true)
}

func newFLACSource(filePath string, loop bool) (*FLACSource, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open FLAC file: %w", err)
	}

	stream, err := flac.NewSeek(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("failed to decode FLAC: %w", err)
	}

	info := stream.Info
	sampleRate := int(info.SampleRate)
	channels := int(info.NChannels)
	bitDepth := int(info.BitsPerSample)

	tags, _ := metadata.Read(filePath)
	tags = metadata.MergeArtwork(metadata.ApplyFallback(tags, filePath), filePath)
	if tags.DurationMS == 0 {
		tags.DurationMS = int64(info.NSamples) * 1000 / int64(sampleRate)
	}

	log.Printf("Loaded FLAC: %s (sample rate: %d Hz, channels: %d, bit depth: %d)",
		tags.Title, sampleRate, channels, bitDepth)

	return &FLACSource{
		file:            f,
		stream:          stream,
		sampleRate:      sampleRate,
		channels:        channels,
		bitDepth:        bitDepth,
		title:           tags.Title,
		artist:          metadataOrUnknown(tags.Artist, "Unknown Artist"),
		album:           metadataOrUnknown(tags.Album, "Unknown Album"),
		artwork:         tags.Artwork,
		replayGainTrack: tags.ReplayGainTrackGainDB,
		loop:            loop,
		durationMS:      tags.DurationMS,
	}, nil
}

func metadataOrUnknown(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func (s *FLACSource) Read(samples []int32) (int, error) {
	samplesRead := 0

	// Drain any buffered samples from a previous partial frame before reading more
	if s.frameBuffer != nil && s.frameBufferPos < len(s.frameBuffer) {
		available := len(s.frameBuffer) - s.frameBufferPos
		toCopy := len(samples)
		if toCopy > available {
			toCopy = available
		}

		copy(samples[samplesRead:], s.frameBuffer[s.frameBufferPos:s.frameBufferPos+toCopy])
		samplesRead += toCopy
		s.positionSamples += int64(toCopy)
		s.frameBufferPos += toCopy

		if samplesRead >= len(samples) {
			return samplesRead, nil
		}

		if s.frameBufferPos >= len(s.frameBuffer) {
			s.frameBuffer = nil
			s.frameBufferPos = 0
		}
	}

	for samplesRead < len(samples) {
		frame, err := s.stream.ParseNext()
		if err != nil {
			if err == io.EOF {
				if !s.loop {
					return samplesRead, io.EOF
				}
				if _, seekErr := s.file.Seek(0, 0); seekErr != nil {
					return samplesRead, fmt.Errorf("failed to seek to start: %w", seekErr)
				}
				newStream, decErr := flac.NewSeek(s.file)
				if decErr != nil {
					return samplesRead, fmt.Errorf("failed to create new stream: %w", decErr)
				}
				s.stream = newStream
				s.positionSamples = 0
				s.frameBuffer = nil
				s.frameBufferPos = 0
				continue
			}
			return samplesRead, err
		}

		frameSize := int(frame.BlockSize) * s.channels
		frameSamples := make([]int32, frameSize)
		frameIdx := 0

		for i := 0; i < int(frame.BlockSize); i++ {
			for ch := 0; ch < s.channels; ch++ {
				sample := frame.Subframes[ch].Samples[i]

				// Convert to int32 24-bit range
				var converted int32
				if s.bitDepth == 16 {
					// Convert 16-bit to 24-bit range
					converted = sample << 8
				} else if s.bitDepth == 24 {
					// Already 24-bit, use directly
					converted = sample
				} else {
					// For other bit depths, scale to 24-bit range
					shift := s.bitDepth - 24
					if shift > 0 {
						converted = sample >> shift
					} else {
						converted = sample << -shift
					}
				}

				frameSamples[frameIdx] = converted
				frameIdx++
			}
		}

		remaining := len(samples) - samplesRead
		toCopy := frameSize
		if toCopy > remaining {
			toCopy = remaining
		}

		copy(samples[samplesRead:], frameSamples[:toCopy])
		samplesRead += toCopy
		s.positionSamples += int64(toCopy)

		// Buffer leftover samples — FLAC frames don't align with chunk boundaries
		if toCopy < frameSize {
			s.frameBuffer = frameSamples
			s.frameBufferPos = toCopy
			break
		}
	}

	return samplesRead, nil
}

func (s *FLACSource) SampleRate() int { return s.sampleRate }
func (s *FLACSource) Channels() int   { return s.channels }
func (s *FLACSource) Metadata() (string, string, string) {
	return s.title, s.artist, s.album
}
func (s *FLACSource) Artwork() ([]byte, string, bool) {
	data, contentType, err := metadata.LoadArtwork(s.artwork)
	return data, contentType, err == nil
}
func (s *FLACSource) ReplayGainTrackGainDB() (float64, bool) {
	if s.replayGainTrack == nil {
		return 0, false
	}
	return *s.replayGainTrack, true
}
func (s *FLACSource) Close() error {
	return s.file.Close()
}

func (s *FLACSource) SeekMS(positionMS int64) (int64, error) {
	if positionMS < 0 {
		positionMS = 0
	}
	if s.durationMS > 0 && positionMS > s.durationMS {
		positionMS = s.durationMS
	}
	targetSample := uint64(positionMS) * uint64(s.sampleRate) / 1000
	if s.stream.Info.NSamples > 0 && targetSample >= s.stream.Info.NSamples {
		targetSample = s.stream.Info.NSamples - 1
	}
	actualSample, err := s.stream.Seek(targetSample)
	if err != nil {
		return s.PositionMS(), err
	}
	s.frameBuffer = nil
	s.frameBufferPos = 0
	s.positionSamples = int64(actualSample) * int64(s.channels)
	return s.PositionMS(), nil
}

func (s *FLACSource) PositionMS() int64 {
	return s.positionSamples * 1000 / int64(s.sampleRate*s.channels)
}
func (s *FLACSource) DurationMS() int64 { return s.durationMS }

// HTTPMP3Source streams MP3 from an HTTP URL
type HTTPMP3Source struct {
	url        string
	response   *http.Response
	decoder    *mp3.Decoder
	sampleRate int
	channels   int
	title      string
}

func NewHTTPMP3Source(url string) (*HTTPMP3Source, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch HTTP stream: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP error: %s", resp.Status)
	}

	decoder, err := mp3.NewDecoder(resp.Body)
	if err != nil {
		resp.Body.Close()
		return nil, fmt.Errorf("failed to decode MP3 stream: %w", err)
	}

	log.Printf("Streaming MP3 from HTTP: %s (sample rate: %d Hz)", url, decoder.SampleRate())

	return &HTTPMP3Source{
		url:        url,
		response:   resp,
		decoder:    decoder,
		sampleRate: decoder.SampleRate(),
		channels:   2, // MP3 decoder outputs stereo
		title:      "HTTP Stream",
	}, nil
}

func (s *HTTPMP3Source) Read(samples []int32) (int, error) {
	numBytes := len(samples) * 2 // int16 = 2 bytes
	buf := make([]byte, numBytes)

	n, err := s.decoder.Read(buf)
	if err != nil {
		return 0, err // Don't loop HTTP streams, just end on EOF
	}

	// Convert bytes to int16, then scale to 24-bit range
	numSamples := n / 2
	for i := 0; i < numSamples; i++ {
		sample16 := int16(binary.LittleEndian.Uint16(buf[i*2 : i*2+2]))
		// Left-shift by 8 to convert 16-bit range to 24-bit range
		samples[i] = int32(sample16) << 8
	}

	return numSamples, nil
}

func (s *HTTPMP3Source) SampleRate() int { return s.sampleRate }
func (s *HTTPMP3Source) Channels() int   { return s.channels }
func (s *HTTPMP3Source) Metadata() (string, string, string) {
	return s.title, "HTTP Stream", ""
}
func (s *HTTPMP3Source) Close() error {
	if s.response != nil {
		return s.response.Body.Close()
	}
	return nil
}

// FFmpegSource streams audio from any URL/format using ffmpeg
// Supports HLS (.m3u8), DASH, and other streaming protocols
type FFmpegSource struct {
	input      string
	cmd        *exec.Cmd
	stdout     io.ReadCloser
	reader     *bufio.Reader
	sampleRate int
	channels   int
	title      string
	artist     string
	album      string
	loop       bool
	local      bool
	waited     bool
}

// NewFFmpegSource creates an ffmpeg-backed source for HLS and other streaming URLs.
func NewFFmpegSource(url string) (*FFmpegSource, error) {
	// Validate URL scheme to prevent command injection
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return nil, fmt.Errorf("unsupported URL scheme: only http and https are allowed")
	}
	return newFFmpegProcessSource(url, "Live Stream", "Live Stream", "", false, false)
}

func newFFmpegLocalSource(path string, loop bool) (*FFmpegSource, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("failed to stat ffmpeg audio file: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("ffmpeg audio path is a directory: %s", path)
	}
	tags, _ := metadata.Read(path)
	tags = metadata.ApplyFallback(tags, path)
	return newFFmpegProcessSource(filepath.Clean(path), tags.Title, metadataOrUnknown(tags.Artist, "Unknown Artist"), metadataOrUnknown(tags.Album, "Unknown Album"), loop, true)
}

func newFFmpegProcessSource(input, title, artist, album string, loop, local bool) (*FFmpegSource, error) {
	// Check if ffmpeg is available
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, fmt.Errorf("ffmpeg not found in PATH: %w (install with: brew install ffmpeg)", err)
	}

	sampleRate := 48000
	channels := 2

	source := &FFmpegSource{
		input:      input,
		sampleRate: sampleRate,
		channels:   channels,
		title:      title,
		artist:     artist,
		album:      album,
		loop:       loop,
		local:      local,
	}
	if err := source.start(); err != nil {
		return nil, err
	}

	log.Printf("Streaming via ffmpeg: %s (sample rate: %d Hz, channels: %d)", input, sampleRate, channels)

	return source, nil
}

func (s *FFmpegSource) start() error {
	cmd := exec.Command("ffmpeg",
		"-nostdin",
		"-loglevel", "error",
		"-i", s.input,
		"-f", "s16le",
		"-ar", fmt.Sprintf("%d", s.sampleRate),
		"-ac", fmt.Sprintf("%d", s.channels),
		"-")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to get ffmpeg stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start ffmpeg: %w", err)
	}
	s.cmd = cmd
	s.stdout = stdout
	s.reader = bufio.NewReader(stdout)
	s.waited = false
	return nil
}

func (s *FFmpegSource) Read(samples []int32) (int, error) {
	total := 0
	processSamples := 0
	buf := make([]byte, 4096)
	for total < len(samples) {
		remainingBytes := (len(samples) - total) * 2
		if remainingBytes < len(buf) {
			buf = buf[:remainingBytes]
		}
		n, err := s.reader.Read(buf)
		numSamples := n / 2
		for i := 0; i < numSamples; i++ {
			sample16 := int16(binary.LittleEndian.Uint16(buf[i*2 : i*2+2]))
			samples[total+i] = int32(sample16) << 8
		}
		total += numSamples
		processSamples += numSamples
		if err == nil {
			continue
		}
		if err != io.EOF {
			return total, err
		}
		if waitErr := s.wait(); waitErr != nil {
			return total, fmt.Errorf("ffmpeg exited: %w", waitErr)
		}
		if !s.loop || !s.local {
			return total, io.EOF
		}
		if processSamples == 0 {
			return total, io.EOF
		}
		if err := s.start(); err != nil {
			return total, err
		}
		processSamples = 0
	}
	return total, nil
}

func (s *FFmpegSource) SampleRate() int { return s.sampleRate }
func (s *FFmpegSource) Channels() int   { return s.channels }
func (s *FFmpegSource) Metadata() (string, string, string) {
	return s.title, s.artist, s.album
}
func (s *FFmpegSource) Close() error {
	if s.stdout != nil {
		_ = s.stdout.Close()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		if !s.waited {
			_ = s.cmd.Process.Kill()
			return s.wait()
		}
	}
	return nil
}

func (s *FFmpegSource) wait() error {
	if s.cmd == nil || s.waited {
		return nil
	}
	s.waited = true
	return s.cmd.Wait()
}
