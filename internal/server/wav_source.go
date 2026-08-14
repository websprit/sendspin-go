package server

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/Sendspin/sendspin-go/internal/metadata"
)

const (
	wavPCMFormat = 1
	wavHeaderLen = 12
)

type WAVSource struct {
	file            *os.File
	dataOffset      int64
	dataSize        int64
	sampleRate      int
	channels        int
	bitDepth        int
	bytesPerSample  int
	blockAlign      int
	title           string
	artist          string
	album           string
	artwork         *metadata.Artwork
	loop            bool
	positionSamples int64
	durationMS      int64
}

func NewWAVSource(filePath string) (*WAVSource, error) {
	return newWAVSource(filePath, true)
}

func newWAVSource(filePath string, loop bool) (*WAVSource, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open WAV file: %w", err)
	}

	info, err := parseWAVHeader(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := f.Seek(info.dataOffset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("failed to seek to WAV data: %w", err)
	}

	tags, _ := metadata.Read(filePath)
	tags = metadata.MergeArtwork(metadata.ApplyFallback(tags, filePath), filePath)
	durationMS := int64(info.frames) * 1000 / int64(info.sampleRate)

	log.Printf("Loaded WAV: %s (sample rate: %d Hz, channels: %d, bit depth: %d)",
		tags.Title, info.sampleRate, info.channels, info.bitDepth)

	return &WAVSource{
		file:           f,
		dataOffset:     info.dataOffset,
		dataSize:       info.dataSize,
		sampleRate:     info.sampleRate,
		channels:       info.channels,
		bitDepth:       info.bitDepth,
		bytesPerSample: info.bytesPerSample,
		blockAlign:     info.blockAlign,
		title:          tags.Title,
		artist:         metadataOrUnknown(tags.Artist, "Unknown Artist"),
		album:          metadataOrUnknown(tags.Album, "Unknown Album"),
		artwork:        tags.Artwork,
		loop:           loop,
		durationMS:     durationMS,
	}, nil
}

type wavHeaderInfo struct {
	dataOffset     int64
	dataSize       int64
	sampleRate     int
	channels       int
	bitDepth       int
	bytesPerSample int
	blockAlign     int
	frames         int64
}

func parseWAVHeader(f *os.File) (wavHeaderInfo, error) {
	stat, err := f.Stat()
	if err != nil {
		return wavHeaderInfo{}, fmt.Errorf("failed to stat WAV file: %w", err)
	}
	if stat.Size() < wavHeaderLen {
		return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: header too short")
	}

	header := make([]byte, wavHeaderLen)
	if _, err := io.ReadFull(f, header); err != nil {
		return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: %w", err)
	}
	if string(header[0:4]) != "RIFF" || string(header[8:12]) != "WAVE" {
		return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: expected RIFF/WAVE")
	}
	riffSize := int64(binary.LittleEndian.Uint32(header[4:8]))
	if riffSize < 4 || riffSize+8 > stat.Size() {
		return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: RIFF size exceeds file")
	}
	riffEnd := riffSize + 8

	var out wavHeaderInfo
	foundFmt := false
	foundData := false
	for {
		pos, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: %w", err)
		}
		if pos == riffEnd {
			break
		}
		if pos+8 > riffEnd {
			return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: truncated chunk header")
		}

		chunkHeader := make([]byte, 8)
		if _, err := io.ReadFull(f, chunkHeader); err != nil {
			return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: %w", err)
		}
		chunkID := string(chunkHeader[0:4])
		chunkSize := int64(binary.LittleEndian.Uint32(chunkHeader[4:8]))
		if chunkSize < 0 || pos+8+chunkSize > riffEnd {
			return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: chunk %q exceeds RIFF size", strings.TrimSpace(chunkID))
		}

		switch chunkID {
		case "fmt ":
			if foundFmt {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: duplicate fmt chunk")
			}
			if chunkSize < 16 {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: fmt chunk too small")
			}
			body := make([]byte, 16)
			if _, err := io.ReadFull(f, body); err != nil {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: %w", err)
			}
			if err := parseWAVFmt(body, &out); err != nil {
				return wavHeaderInfo{}, err
			}
			foundFmt = true
			if _, err := f.Seek(chunkSize-16, io.SeekCurrent); err != nil {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: %w", err)
			}
		case "data":
			if !foundFmt {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: data chunk before fmt chunk")
			}
			if foundData {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: duplicate data chunk")
			}
			if chunkSize == 0 || chunkSize%int64(out.blockAlign) != 0 {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: data chunk is not frame-aligned")
			}
			dataStart, err := f.Seek(0, io.SeekCurrent)
			if err != nil {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: %w", err)
			}
			out.dataOffset = dataStart
			out.dataSize = chunkSize
			out.frames = chunkSize / int64(out.blockAlign)
			foundData = true
			if _, err := f.Seek(chunkSize, io.SeekCurrent); err != nil {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: %w", err)
			}
		default:
			if _, err := f.Seek(chunkSize, io.SeekCurrent); err != nil {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: %w", err)
			}
		}

		if chunkSize%2 == 1 {
			if _, err := f.Seek(1, io.SeekCurrent); err != nil {
				return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: %w", err)
			}
		}
	}
	if !foundFmt {
		return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: missing fmt chunk")
	}
	if !foundData {
		return wavHeaderInfo{}, fmt.Errorf("invalid WAV file: missing data chunk")
	}
	return out, nil
}

func parseWAVFmt(body []byte, out *wavHeaderInfo) error {
	audioFormat := binary.LittleEndian.Uint16(body[0:2])
	channels := int(binary.LittleEndian.Uint16(body[2:4]))
	sampleRate := int(binary.LittleEndian.Uint32(body[4:8]))
	byteRate := int(binary.LittleEndian.Uint32(body[8:12]))
	blockAlign := int(binary.LittleEndian.Uint16(body[12:14]))
	bitDepth := int(binary.LittleEndian.Uint16(body[14:16]))

	if audioFormat != wavPCMFormat {
		return fmt.Errorf("unsupported WAV format: only little-endian PCM is supported")
	}
	if channels <= 0 {
		return fmt.Errorf("invalid WAV file: channel count must be positive")
	}
	if sampleRate <= 0 {
		return fmt.Errorf("invalid WAV file: sample rate must be positive")
	}
	if bitDepth != 16 && bitDepth != 24 && bitDepth != 32 {
		return fmt.Errorf("unsupported WAV bit depth: %d (supported: 16, 24, 32)", bitDepth)
	}
	bytesPerSample := bitDepth / 8
	expectedBlockAlign := channels * bytesPerSample
	if blockAlign != expectedBlockAlign {
		return fmt.Errorf("invalid WAV file: block align mismatch")
	}
	if byteRate != sampleRate*blockAlign {
		return fmt.Errorf("invalid WAV file: byte rate mismatch")
	}

	out.sampleRate = sampleRate
	out.channels = channels
	out.bitDepth = bitDepth
	out.bytesPerSample = bytesPerSample
	out.blockAlign = blockAlign
	return nil
}

func (s *WAVSource) Read(samples []int32) (int, error) {
	samplesRead := 0
	for samplesRead < len(samples) {
		offset, err := s.file.Seek(0, io.SeekCurrent)
		if err != nil {
			return samplesRead, err
		}
		dataEnd := s.dataOffset + s.dataSize
		if offset >= dataEnd {
			if !s.loop {
				return samplesRead, io.EOF
			}
			if _, err := s.file.Seek(s.dataOffset, io.SeekStart); err != nil {
				return samplesRead, fmt.Errorf("failed to seek to WAV start: %w", err)
			}
			s.positionSamples = 0
			continue
		}

		remainingSamples := int((dataEnd - offset) / int64(s.bytesPerSample))
		toRead := len(samples) - samplesRead
		if toRead > remainingSamples {
			toRead = remainingSamples
		}
		if toRead == 0 {
			if !s.loop {
				return samplesRead, io.EOF
			}
			if _, err := s.file.Seek(s.dataOffset, io.SeekStart); err != nil {
				return samplesRead, fmt.Errorf("failed to seek to WAV start: %w", err)
			}
			s.positionSamples = 0
			continue
		}

		buf := make([]byte, toRead*s.bytesPerSample)
		if _, err := io.ReadFull(s.file, buf); err != nil {
			return samplesRead, err
		}
		for i := 0; i < toRead; i++ {
			samples[samplesRead+i] = s.decodeSample(buf[i*s.bytesPerSample : (i+1)*s.bytesPerSample])
		}
		samplesRead += toRead
		s.positionSamples += int64(toRead)
	}
	return samplesRead, nil
}

func (s *WAVSource) decodeSample(data []byte) int32 {
	switch s.bitDepth {
	case 16:
		return int32(int16(binary.LittleEndian.Uint16(data))) << 8
	case 24:
		value := int32(data[0]) | int32(data[1])<<8 | int32(data[2])<<16
		if value&0x800000 != 0 {
			value |= ^int32(0xffffff)
		}
		return value
	case 32:
		// The server's internal PCM contract is signed 24-bit samples stored in
		// int32. Match the FLAC and Rust paths by discarding the least-significant
		// eight bits from 32-bit PCM instead of overflowing the 24-bit wire frame.
		return int32(binary.LittleEndian.Uint32(data)) >> 8
	default:
		return 0
	}
}

func (s *WAVSource) SampleRate() int { return s.sampleRate }
func (s *WAVSource) Channels() int   { return s.channels }
func (s *WAVSource) Metadata() (string, string, string) {
	return s.title, s.artist, s.album
}
func (s *WAVSource) Artwork() ([]byte, string, bool) {
	data, contentType, err := metadata.LoadArtwork(s.artwork)
	return data, contentType, err == nil
}
func (s *WAVSource) Close() error {
	return s.file.Close()
}

func (s *WAVSource) SeekMS(positionMS int64) (int64, error) {
	if positionMS < 0 {
		positionMS = 0
	}
	if s.durationMS > 0 && positionMS >= s.durationMS {
		positionMS = s.durationMS - 1
	}
	targetFrame := positionMS * int64(s.sampleRate) / 1000
	maxFrame := s.dataSize/int64(s.blockAlign) - 1
	if targetFrame > maxFrame {
		targetFrame = maxFrame
	}
	if targetFrame < 0 {
		targetFrame = 0
	}
	offset := s.dataOffset + targetFrame*int64(s.blockAlign)
	if _, err := s.file.Seek(offset, io.SeekStart); err != nil {
		return s.PositionMS(), err
	}
	s.positionSamples = targetFrame * int64(s.channels)
	return s.PositionMS(), nil
}

func (s *WAVSource) PositionMS() int64 {
	return s.positionSamples * 1000 / int64(s.sampleRate*s.channels)
}
func (s *WAVSource) DurationMS() int64 { return s.durationMS }
