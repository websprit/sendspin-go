package server

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWAVSourceReadsPCMAndFallbackMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fallback title.wav")
	writeWAVSourceFixture(t, path, wavFixture{
		SampleRate: 1000,
		Channels:   3,
		Bits:       24,
		Samples: []int32{
			0x7fffff, -0x800000, 0x123456,
			-1, 0, 1,
		},
	})

	source, err := NewAudioSource(path)
	if err != nil {
		t.Fatalf("new wav source: %v", err)
	}
	defer source.Close()

	if source.SampleRate() != 1000 || source.Channels() != 3 {
		t.Fatalf("format = %d Hz/%d ch", source.SampleRate(), source.Channels())
	}
	title, artist, album := source.Metadata()
	if title != "fallback title" || artist != "Unknown Artist" || album != "Unknown Album" {
		t.Fatalf("metadata = %q, %q, %q", title, artist, album)
	}

	buf := make([]int32, 6)
	n, err := source.Read(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if n != len(buf) {
		t.Fatalf("read samples = %d, want %d", n, len(buf))
	}
	want := []int32{0x7fffff, -0x800000, 0x123456, -1, 0, 1}
	if !int32SlicesEqual(buf, want) {
		t.Fatalf("samples = %#v, want %#v", buf, want)
	}
	if seekable, ok := source.(interface{ DurationMS() int64 }); !ok || seekable.DurationMS() != 2 {
		t.Fatalf("duration not exposed or wrong")
	}
}

func TestWAVSourceMaps16And32BitPCM(t *testing.T) {
	dir := t.TempDir()
	path16 := filepath.Join(dir, "sixteen.wav")
	writeWAVSourceFixture(t, path16, wavFixture{
		SampleRate: 48000,
		Channels:   2,
		Bits:       16,
		Samples:    []int32{-32768, -1, 0, 32767},
	})
	source16, err := NewSinglePassAudioSource(path16)
	if err != nil {
		t.Fatalf("new 16-bit wav: %v", err)
	}
	defer source16.Close()
	buf16 := make([]int32, 4)
	if n, err := source16.Read(buf16); n != 4 || err != nil {
		t.Fatalf("read 16-bit = %d, %v", n, err)
	}
	if want := []int32{-8388608, -256, 0, 8388352}; !int32SlicesEqual(buf16, want) {
		t.Fatalf("16-bit samples = %#v, want %#v", buf16, want)
	}

	path32 := filepath.Join(dir, "thirtytwo.wav")
	writeWAVSourceFixture(t, path32, wavFixture{
		SampleRate: 48000,
		Channels:   1,
		Bits:       32,
		Samples:    []int32{-2147483648, -1, 0, 2147483647},
	})
	source32, err := NewSinglePassAudioSource(path32)
	if err != nil {
		t.Fatalf("new 32-bit wav: %v", err)
	}
	defer source32.Close()
	buf32 := make([]int32, 4)
	if n, err := source32.Read(buf32); n != 4 || err != nil {
		t.Fatalf("read 32-bit = %d, %v", n, err)
	}
	if want := []int32{-8388608, -1, 0, 8388607}; !int32SlicesEqual(buf32, want) {
		t.Fatalf("32-bit samples = %#v, want %#v", buf32, want)
	}
}

func TestWAVSourceSeekEOFAndLoopSemantics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seek.wav")
	writeWAVSourceFixture(t, path, wavFixture{
		SampleRate: 1000,
		Channels:   1,
		Bits:       16,
		Samples:    []int32{1, 2, 3, 4},
	})

	singlePass, err := NewSinglePassAudioSource(path)
	if err != nil {
		t.Fatalf("new single-pass wav: %v", err)
	}
	defer singlePass.Close()
	seekable := singlePass.(interface {
		SeekMS(int64) (int64, error)
		PositionMS() int64
		DurationMS() int64
	})
	if got := seekable.DurationMS(); got != 4 {
		t.Fatalf("duration = %d, want 4", got)
	}
	if actual, err := seekable.SeekMS(2); err != nil || actual != 2 {
		t.Fatalf("seek = %d, %v", actual, err)
	}
	buf := make([]int32, 4)
	n, err := singlePass.Read(buf)
	if n != 2 || !errors.Is(err, io.EOF) {
		t.Fatalf("single-pass read = %d, %v", n, err)
	}
	if want := []int32{3 << 8, 4 << 8, 0, 0}; !int32SlicesEqual(buf, want) {
		t.Fatalf("single-pass samples = %#v, want %#v", buf, want)
	}

	looping, err := NewAudioSource(path)
	if err != nil {
		t.Fatalf("new looping wav: %v", err)
	}
	defer looping.Close()
	loopBuf := make([]int32, 6)
	n, err = looping.Read(loopBuf)
	if n != 6 || err != nil {
		t.Fatalf("looping read = %d, %v", n, err)
	}
	if want := []int32{1 << 8, 2 << 8, 3 << 8, 4 << 8, 1 << 8, 2 << 8}; !int32SlicesEqual(loopBuf, want) {
		t.Fatalf("looping samples = %#v, want %#v", loopBuf, want)
	}
}

func TestWAVSourceRejectsUnsupportedAndMalformedFormats(t *testing.T) {
	dir := t.TempDir()
	for name, fixture := range map[string]wavFixture{
		"float.wav":      {AudioFormat: 3, SampleRate: 48000, Channels: 2, Bits: 32, Samples: []int32{0, 0}},
		"compressed.wav": {AudioFormat: 6, SampleRate: 48000, Channels: 1, Bits: 16, Samples: []int32{0}},
		"eightbit.wav":   {SampleRate: 48000, Channels: 1, Bits: 8, Samples: []int32{0}},
	} {
		path := filepath.Join(dir, name)
		writeWAVSourceFixture(t, path, fixture)
		if _, err := NewAudioSource(path); err == nil {
			t.Fatalf("%s accepted unexpectedly", name)
		}
	}

	bad := filepath.Join(dir, "bad.wav")
	if err := os.WriteFile(bad, []byte("RIFF\x04\x00\x00\x00WAVEfmt "), 0o600); err != nil {
		t.Fatalf("write bad wav: %v", err)
	}
	if _, err := NewAudioSource(bad); err == nil {
		t.Fatalf("malformed wav accepted unexpectedly")
	}

	txt := filepath.Join(dir, "track.txt")
	if err := os.WriteFile(txt, []byte("audio"), 0o600); err != nil {
		t.Fatalf("write txt: %v", err)
	}
	_, err := NewAudioSource(txt)
	if err == nil || !strings.Contains(err.Error(), "supported: .mp3, .flac, .wav, .m4a, .aac, .alac, .ogg, .opus") {
		t.Fatalf("unsupported error = %v", err)
	}
}

func TestFFmpegLocalSourceSinglePassLoopAndExitErrors(t *testing.T) {
	dir := t.TempDir()
	installFakeFFmpeg(t, dir, `#!/bin/sh
printf '\001\000\377\377\002\000\376\377'
exit 0
`)
	path := filepath.Join(dir, "track.m4a")
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatalf("write m4a: %v", err)
	}

	singlePass, err := NewSinglePassAudioSource(path)
	if err != nil {
		t.Fatalf("new single-pass m4a: %v", err)
	}
	defer singlePass.Close()
	if singlePass.SampleRate() != 48000 || singlePass.Channels() != 2 {
		t.Fatalf("format = %d/%d", singlePass.SampleRate(), singlePass.Channels())
	}
	title, artist, album := singlePass.Metadata()
	if title != "track" || artist != "Unknown Artist" || album != "Unknown Album" {
		t.Fatalf("metadata = %q, %q, %q", title, artist, album)
	}
	buf := make([]int32, 8)
	n, err := singlePass.Read(buf)
	if n != 4 || !errors.Is(err, io.EOF) {
		t.Fatalf("single-pass read = %d, %v", n, err)
	}
	if want := []int32{1 << 8, -1 << 8, 2 << 8, -2 << 8, 0, 0, 0, 0}; !int32SlicesEqual(buf, want) {
		t.Fatalf("single-pass samples = %#v, want %#v", buf, want)
	}

	looping, err := NewAudioSource(path)
	if err != nil {
		t.Fatalf("new looping m4a: %v", err)
	}
	defer looping.Close()
	loopBuf := make([]int32, 6)
	n, err = looping.Read(loopBuf)
	if n != 6 || err != nil {
		t.Fatalf("looping read = %d, %v", n, err)
	}
	if want := []int32{1 << 8, -1 << 8, 2 << 8, -2 << 8, 1 << 8, -1 << 8}; !int32SlicesEqual(loopBuf, want) {
		t.Fatalf("looping samples = %#v, want %#v", loopBuf, want)
	}

	installFakeFFmpeg(t, dir, `#!/bin/sh
printf '\001\000'
exit 3
`)
	failing, err := NewSinglePassAudioSource(path)
	if err != nil {
		t.Fatalf("new failing source: %v", err)
	}
	defer failing.Close()
	n, err = failing.Read(make([]int32, 4))
	if n != 1 || err == nil || !strings.Contains(err.Error(), "ffmpeg exited") {
		t.Fatalf("failing read = %d, %v", n, err)
	}
}

type wavFixture struct {
	AudioFormat uint16
	SampleRate  uint32
	Channels    uint16
	Bits        uint16
	Samples     []int32
}

func writeWAVSourceFixture(t *testing.T, path string, fixture wavFixture) {
	t.Helper()
	if fixture.AudioFormat == 0 {
		fixture.AudioFormat = 1
	}
	bytesPerSample := int(fixture.Bits / 8)
	blockAlign := fixture.Channels * fixture.Bits / 8
	byteRate := fixture.SampleRate * uint32(blockAlign)

	var fmtChunk bytes.Buffer
	_ = binary.Write(&fmtChunk, binary.LittleEndian, fixture.AudioFormat)
	_ = binary.Write(&fmtChunk, binary.LittleEndian, fixture.Channels)
	_ = binary.Write(&fmtChunk, binary.LittleEndian, fixture.SampleRate)
	_ = binary.Write(&fmtChunk, binary.LittleEndian, byteRate)
	_ = binary.Write(&fmtChunk, binary.LittleEndian, blockAlign)
	_ = binary.Write(&fmtChunk, binary.LittleEndian, fixture.Bits)

	var data bytes.Buffer
	for _, sample := range fixture.Samples {
		switch bytesPerSample {
		case 1:
			data.WriteByte(byte(sample))
		case 2:
			_ = binary.Write(&data, binary.LittleEndian, int16(sample))
		case 3:
			data.Write([]byte{byte(sample), byte(sample >> 8), byte(sample >> 16)})
		case 4:
			_ = binary.Write(&data, binary.LittleEndian, sample)
		}
	}

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(4+8+fmtChunk.Len()+8+data.Len()))
	out.WriteString("WAVE")
	out.WriteString("fmt ")
	_ = binary.Write(&out, binary.LittleEndian, uint32(fmtChunk.Len()))
	out.Write(fmtChunk.Bytes())
	out.WriteString("data")
	_ = binary.Write(&out, binary.LittleEndian, uint32(data.Len()))
	out.Write(data.Bytes())
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write wav: %v", err)
	}
}

func int32SlicesEqual(a, b []int32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func installFakeFFmpeg(t *testing.T, dir, script string) {
	t.Helper()
	path := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
