// ABOUTME: File tag reader shared by library indexing and local audio sources
// ABOUTME: Parses common MP3 ID3v2 and FLAC Vorbis/Picture metadata without new dependencies
package metadata

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/hajimehoshi/go-mp3"
	"github.com/mewkiz/flac"
	"github.com/mewkiz/flac/meta"
)

type Tags struct {
	Title                 string
	Artist                string
	Album                 string
	Year                  int
	TrackNumber           int
	DurationMS            int64
	Artwork               *Artwork
	ReplayGainTrackGainDB *float64
}

type Artwork struct {
	MIME string
	Data []byte
	Path string
}

func Read(path string) (Tags, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return ReadMP3(path)
	case ".flac":
		return ReadFLAC(path)
	default:
		return Tags{}, nil
	}
}

func ReadMP3(path string) (Tags, error) {
	f, err := os.Open(path)
	if err != nil {
		return Tags{}, err
	}
	defer f.Close()

	tags := Tags{}
	header := make([]byte, 10)
	if _, err := io.ReadFull(f, header); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return tags, nil
		}
		return Tags{}, err
	}
	if string(header[:3]) == "ID3" {
		version := header[3]
		if version == 3 || version == 4 {
			size := syncsafeToInt(header[6:10])
			if size > 0 {
				data := make([]byte, size)
				if _, err := io.ReadFull(f, data); err != nil {
					return Tags{}, err
				}
				tags = parseID3Frames(data, version)
			}
		}
	}
	if tags.DurationMS == 0 {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return Tags{}, err
		}
		decoder, err := mp3.NewDecoder(f)
		if err != nil {
			return Tags{}, err
		}
		if decoder.SampleRate() <= 0 {
			return Tags{}, fmt.Errorf("invalid MP3 sample rate")
		}
		tags.DurationMS = decoder.Length() * 1000 / int64(decoder.SampleRate()*2*2)
	}
	return tags, nil
}

func ReadFLAC(path string) (Tags, error) {
	f, err := os.Open(path)
	if err != nil {
		return Tags{}, err
	}
	defer f.Close()

	stream, err := flac.Parse(f)
	if err != nil {
		return Tags{}, err
	}
	tags := Tags{}
	if stream.Info != nil && stream.Info.SampleRate != 0 && stream.Info.NSamples != 0 {
		tags.DurationMS = int64(stream.Info.NSamples) * 1000 / int64(stream.Info.SampleRate)
	}
	for _, block := range stream.Blocks {
		switch body := block.Body.(type) {
		case *meta.VorbisComment:
			for _, pair := range body.Tags {
				tags.apply(pair[0], pair[1])
			}
		case *meta.Picture:
			if tags.Artwork == nil && len(body.Data) != 0 {
				tags.Artwork = &Artwork{MIME: strings.TrimSpace(body.MIME), Data: append([]byte(nil), body.Data...)}
			}
		}
	}
	return tags, nil
}

func SidecarArtwork(path string) *Artwork {
	dir := filepath.Dir(path)
	for _, name := range []string{"cover.jpg", "cover.jpeg", "cover.png", "folder.jpg", "folder.jpeg", "folder.png"} {
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		return &Artwork{MIME: contentTypeForPath(candidate), Path: candidate}
	}
	return nil
}

func LoadArtwork(art *Artwork) ([]byte, string, error) {
	if art == nil {
		return nil, "", os.ErrNotExist
	}
	mimeType := strings.TrimSpace(art.MIME)
	if mimeType == "" && art.Path != "" {
		mimeType = contentTypeForPath(art.Path)
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	if len(art.Data) != 0 {
		return append([]byte(nil), art.Data...), mimeType, nil
	}
	if art.Path == "" {
		return nil, "", os.ErrNotExist
	}
	data, err := os.ReadFile(art.Path)
	if err != nil {
		return nil, "", err
	}
	return data, mimeType, nil
}

func parseID3Frames(data []byte, version byte) Tags {
	tags := Tags{}
	for len(data) >= 10 {
		id := string(data[:4])
		if strings.Trim(id, "\x00") == "" {
			break
		}
		size := 0
		if version == 4 {
			size = syncsafeToInt(data[4:8])
		} else {
			size = int(binary.BigEndian.Uint32(data[4:8]))
		}
		if size <= 0 || size > len(data)-10 {
			break
		}
		payload := data[10 : 10+size]
		switch id {
		case "TIT2", "TPE1", "TALB", "TYER", "TDRC", "TRCK", "TLEN":
			tags.apply(id, decodeID3Text(payload))
		case "TXXX":
			key, value := decodeID3UserText(payload)
			tags.apply(key, value)
		case "APIC":
			if tags.Artwork == nil {
				tags.Artwork = parseAPIC(payload)
			}
		}
		data = data[10+size:]
	}
	return tags
}

func (t *Tags) apply(key, value string) {
	value = strings.TrimSpace(strings.Trim(value, "\x00"))
	if value == "" {
		return
	}
	switch strings.ToUpper(key) {
	case "TIT2", "TITLE":
		t.Title = value
	case "TPE1", "ARTIST", "ALBUMARTIST":
		t.Artist = value
	case "TALB", "ALBUM":
		t.Album = value
	case "TYER", "TDRC", "DATE", "YEAR":
		t.Year = parseYear(value)
	case "TRCK", "TRACKNUMBER", "TRACK":
		t.TrackNumber = parseLeadingInt(value)
	case "TLEN", "DURATION_MS", "DURATIONMS":
		if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil && n > 0 {
			t.DurationMS = n
		}
	case "REPLAYGAIN_TRACK_GAIN":
		if gain, ok := parseReplayGainDB(value); ok {
			t.ReplayGainTrackGainDB = &gain
		}
	}
}

func decodeID3Text(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	encoding := payload[0]
	data := payload[1:]
	switch encoding {
	case 0:
		runes := make([]rune, len(data))
		for i, b := range data {
			runes[i] = rune(b)
		}
		return string(runes)
	case 1:
		return decodeUTF16(data, true)
	case 2:
		return decodeUTF16(data, false)
	case 3:
		return string(data)
	default:
		return string(data)
	}
}

func decodeID3UserText(payload []byte) (string, string) {
	if len(payload) == 0 {
		return "", ""
	}
	encoding := payload[0]
	data := payload[1:]
	sep := textTerminatorIndex(data, encoding)
	if sep < 0 {
		return "", ""
	}
	desc := decodeID3Text(append([]byte{encoding}, data[:sep]...))
	valueStart := sep + terminatorLen(encoding)
	if valueStart > len(data) {
		return strings.TrimSpace(desc), ""
	}
	value := decodeID3Text(append([]byte{encoding}, data[valueStart:]...))
	return strings.TrimSpace(desc), strings.TrimSpace(value)
}

func parseReplayGainDB(value string) (float64, bool) {
	value = strings.TrimSpace(strings.ToLower(value))
	value = strings.TrimSuffix(value, "db")
	value = strings.TrimSpace(value)
	gain, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, false
	}
	return gain, true
}

func decodeUTF16(data []byte, allowBOM bool) string {
	if len(data) < 2 {
		return ""
	}
	var order binary.ByteOrder = binary.BigEndian
	if allowBOM {
		switch {
		case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
			order = binary.LittleEndian
			data = data[2:]
		case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
			order = binary.BigEndian
			data = data[2:]
		}
	}
	if len(data)%2 == 1 {
		data = data[:len(data)-1]
	}
	u16 := make([]uint16, len(data)/2)
	for i := range u16 {
		u16[i] = order.Uint16(data[i*2 : i*2+2])
	}
	return string(utf16.Decode(u16))
}

func parseAPIC(payload []byte) *Artwork {
	if len(payload) < 4 {
		return nil
	}
	encoding := payload[0]
	rest := payload[1:]
	mimeEnd := bytes.IndexByte(rest, 0)
	if mimeEnd < 0 || mimeEnd+2 > len(rest) {
		return nil
	}
	mimeType := string(rest[:mimeEnd])
	rest = rest[mimeEnd+1:]
	if len(rest) == 0 {
		return nil
	}
	rest = rest[1:]
	descEnd := textTerminatorIndex(rest, encoding)
	if descEnd < 0 {
		return nil
	}
	dataStart := descEnd + terminatorLen(encoding)
	if dataStart > len(rest) {
		return nil
	}
	image := rest[dataStart:]
	if len(image) == 0 {
		return nil
	}
	return &Artwork{MIME: mimeType, Data: append([]byte(nil), image...)}
}

func textTerminatorIndex(data []byte, encoding byte) int {
	if terminatorLen(encoding) == 2 {
		for i := 0; i+1 < len(data); i += 2 {
			if data[i] == 0 && data[i+1] == 0 {
				return i
			}
		}
		return -1
	}
	return bytes.IndexByte(data, 0)
}

func terminatorLen(encoding byte) int {
	if encoding == 1 || encoding == 2 {
		return 2
	}
	return 1
}

func parseYear(value string) int {
	for i := 0; i+4 <= len(value); i++ {
		if value[i] >= '0' && value[i] <= '9' {
			if n, err := strconv.Atoi(value[i : i+4]); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func parseLeadingInt(value string) int {
	part := strings.TrimSpace(strings.Split(value, "/")[0])
	n, err := strconv.Atoi(part)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func syncsafeToInt(data []byte) int {
	if len(data) != 4 {
		return 0
	}
	return int(data[0]&0x7f)<<21 | int(data[1]&0x7f)<<14 | int(data[2]&0x7f)<<7 | int(data[3]&0x7f)
}

func contentTypeForPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	}
	if typ := mime.TypeByExtension(filepath.Ext(path)); typ != "" {
		return typ
	}
	return "application/octet-stream"
}

func MergeArtwork(tags Tags, path string) Tags {
	if tags.Artwork == nil {
		tags.Artwork = SidecarArtwork(path)
	}
	return tags
}

func ApplyFallback(tags Tags, path string) Tags {
	title := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if strings.TrimSpace(tags.Title) == "" {
		tags.Title = title
	}
	return tags
}
