// ABOUTME: Tests local file source metadata extraction from audio tags
// ABOUTME: Guards MP3/FLAC sources against falling back to Unknown metadata
package server

import (
	"bytes"
	"encoding/binary"
	"go/build"
	"os"
	"path/filepath"
	"testing"
)

func TestMP3SourceMetadataUsesID3Tags(t *testing.T) {
	fixture := filepath.Join(build.Default.GOPATH, "pkg", "mod", "github.com", "hajimehoshi", "go-mp3@v0.3.4", "example", "classic.mp3")
	audio, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "tagged.mp3")
	writeTaggedMP3SourceFixture(t, path, map[string]string{
		"TIT2": "Source Title",
		"TPE1": "Source Artist",
		"TALB": "Source Album",
	}, audio)

	source, err := NewMP3Source(path)
	if err != nil {
		t.Fatalf("new mp3 source: %v", err)
	}
	defer source.Close()

	title, artist, album := source.Metadata()
	if title != "Source Title" || artist != "Source Artist" || album != "Source Album" {
		t.Fatalf("metadata = %q, %q, %q", title, artist, album)
	}
}

func TestFLACSourceMetadataUsesVorbisTags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tagged.flac")
	writeMinimalFLACSourceFixture(t, path, map[string]string{
		"TITLE":  "FLAC Source Title",
		"ARTIST": "FLAC Source Artist",
		"ALBUM":  "FLAC Source Album",
	})

	source, err := NewFLACSource(path)
	if err != nil {
		t.Fatalf("new flac source: %v", err)
	}
	defer source.Close()

	title, artist, album := source.Metadata()
	if title != "FLAC Source Title" || artist != "FLAC Source Artist" || album != "FLAC Source Album" {
		t.Fatalf("metadata = %q, %q, %q", title, artist, album)
	}
}

func writeTaggedMP3SourceFixture(t *testing.T, path string, text map[string]string, audio []byte) {
	t.Helper()
	var frames bytes.Buffer
	for id, value := range text {
		payload := append([]byte{3}, []byte(value)...)
		frames.WriteString(id)
		frames.Write(syncsafeSource(uint32(len(payload))))
		frames.Write([]byte{0, 0})
		frames.Write(payload)
	}
	var out bytes.Buffer
	out.WriteString("ID3")
	out.Write([]byte{4, 0, 0})
	out.Write(syncsafeSource(uint32(frames.Len())))
	out.Write(frames.Bytes())
	out.Write(audio)
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write mp3 fixture: %v", err)
	}
}

func writeMinimalFLACSourceFixture(t *testing.T, path string, tags map[string]string) {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("fLaC")
	writeFLACBlockSource(&out, false, 0, minimalStreamInfoSource())
	writeFLACBlockSource(&out, true, 4, vorbisCommentBodySource(tags))
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write flac fixture: %v", err)
	}
}

func writeFLACBlockSource(out *bytes.Buffer, last bool, typ byte, body []byte) {
	if last {
		typ |= 0x80
	}
	out.WriteByte(typ)
	out.Write([]byte{byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))})
	out.Write(body)
}

func vorbisCommentBodySource(tags map[string]string) []byte {
	var out bytes.Buffer
	vendor := []byte("sendspin-test")
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(vendor)))
	out.Write(vendor)
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(tags)))
	for k, v := range tags {
		vector := []byte(k + "=" + v)
		_ = binary.Write(&out, binary.LittleEndian, uint32(len(vector)))
		out.Write(vector)
	}
	return out.Bytes()
}

func syncsafeSource(n uint32) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

func minimalStreamInfoSource() []byte {
	body := make([]byte, 34)
	binary.BigEndian.PutUint16(body[0:2], 16)
	binary.BigEndian.PutUint16(body[2:4], 16)
	sampleRate := uint64(44100)
	channelsMinusOne := uint64(1)
	bitsPerSampleMinusOne := uint64(15)
	nSamples := uint64(44100)
	packed := sampleRate<<44 | channelsMinusOne<<41 | bitsPerSampleMinusOne<<36 | nSamples
	binary.BigEndian.PutUint64(body[10:18], packed)
	return body
}
