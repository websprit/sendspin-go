// ABOUTME: Tests for NAS library scanning and HTTP/UI exposure
// ABOUTME: Verifies safe recursive media discovery, auth reuse, search, and config plumbing
package sendspin

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadServerConfig_LibraryRoots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yaml")
	body := `library_roots:
  - "/nas/music"
  - "/usb/flac"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cfg, _, err := LoadServerConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got, want := strings.Join(cfg.LibraryRoots, ","), "/nas/music,/usb/flac"; got != want {
		t.Fatalf("library roots = %q, want %q", got, want)
	}

	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	roots := NewLibraryRootsFlag(nil)
	fs.Var(&roots, "library-root", "library root")
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := ApplyEnvAndFile(fs, map[string]bool{}, ServerEnvPrefix, cfg.AsStringMap()); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got, want := strings.Join(roots.Values(), ","), "/nas/music,/usb/flac"; got != want {
		t.Fatalf("flag roots = %q, want %q", got, want)
	}
}

func TestLibraryScanTracksFindsMediaAndRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "Albums", "Kind Of Blue.FLAC"))
	mustWriteFile(t, filepath.Join(root, "loose.mp3"))
	mustWriteFile(t, filepath.Join(root, "ignore.txt"))
	outside := t.TempDir()
	mustWriteFile(t, filepath.Join(outside, "escape.mp3"))
	if err := os.Symlink(filepath.Join(outside, "escape.mp3"), filepath.Join(root, "escape.mp3")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	library := NewLibrary([]string{root})
	tracks, err := library.Tracks("")
	if err != nil {
		t.Fatalf("tracks: %v", err)
	}
	if got, want := len(tracks), 2; got != want {
		t.Fatalf("tracks = %+v, want %d", tracks, want)
	}
	if tracks[0].RelativePath != "Albums/Kind Of Blue.FLAC" || tracks[0].Title != "Kind Of Blue" {
		t.Fatalf("first track = %+v", tracks[0])
	}
	if tracks[0].ID == "" || tracks[0].URI == "" || filepath.IsAbs(tracks[0].RelativePath) {
		t.Fatalf("unsafe or incomplete track = %+v", tracks[0])
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve root: %v", err)
	}
	if tracks[0].URI != filepath.Join(resolvedRoot, "Albums", "Kind Of Blue.FLAC") || tracks[0].Root != resolvedRoot {
		t.Fatalf("track paths = %+v, want directly playable URI under configured root", tracks[0])
	}

	again, err := library.Tracks("")
	if err != nil {
		t.Fatalf("tracks again: %v", err)
	}
	if tracks[0].ID != again[0].ID {
		t.Fatalf("track id changed: %q then %q", tracks[0].ID, again[0].ID)
	}

	filtered, err := library.Tracks("blue")
	if err != nil {
		t.Fatalf("filtered tracks: %v", err)
	}
	if len(filtered) != 1 || filtered[0].Title != "Kind Of Blue" {
		t.Fatalf("filtered = %+v, want Kind Of Blue", filtered)
	}
}

func TestControlAPI_LibraryTracksUsesBearerAuthAndSearch(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "Alice", "Quiet Song.mp3"))
	mustWriteFile(t, filepath.Join(root, "Bob", "Loud Song.flac"))
	mux := http.NewServeMux()
	registerControlAPI(mux, NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"}), "secret", NewLibrary([]string{root}))

	resp := controlAPIRequest(t, mux, http.MethodGet, "/api/v1/library/tracks?query=quiet", "", nil)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, want 401", resp.Code)
	}
	resp = controlAPIRequest(t, mux, http.MethodGet, "/api/v1/library/tracks?query=quiet", "", map[string]string{"Authorization": "Bearer secret"})
	if resp.Code != http.StatusOK {
		t.Fatalf("authorized status = %d, body %s", resp.Code, resp.Body.String())
	}
	var body struct {
		Tracks []LibraryTrack `json:"tracks"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode tracks: %v", err)
	}
	if len(body.Tracks) != 1 || body.Tracks[0].RelativePath != "Alice/Quiet Song.mp3" {
		t.Fatalf("tracks = %+v", body.Tracks)
	}
}

func TestControlAPI_LibraryTracksIncludesMP3TagsAndProtectedArtwork(t *testing.T) {
	root := t.TempDir()
	cover := []byte{0xff, 0xd8, 0xff, 0xd9}
	writeTaggedMP3(t, filepath.Join(root, "tagged.mp3"), map[string]string{
		"TIT2": "Tagged Title",
		"TPE1": "Tagged Artist",
		"TALB": "Tagged Album",
		"TYER": "1999",
		"TRCK": "7/12",
		"TLEN": "123456",
	}, "image/jpeg", cover)

	mux := http.NewServeMux()
	registerControlAPI(mux, NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"}), "secret", NewLibrary([]string{root}))

	resp := controlAPIRequest(t, mux, http.MethodGet, "/api/v1/library/tracks?query=artist", "", map[string]string{"Authorization": "Bearer secret"})
	if resp.Code != http.StatusOK {
		t.Fatalf("tracks status = %d, body %s", resp.Code, resp.Body.String())
	}
	var body struct {
		Tracks []LibraryTrack `json:"tracks"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode tracks: %v", err)
	}
	if len(body.Tracks) != 1 {
		t.Fatalf("tracks = %+v, want one tagged match", body.Tracks)
	}
	track := body.Tracks[0]
	if track.Title != "Tagged Title" || track.Artist != "Tagged Artist" || track.Album != "Tagged Album" {
		t.Fatalf("track tags = %+v", track)
	}
	if track.Year != 1999 || track.TrackNumber != 7 || track.DurationMS != 123456 {
		t.Fatalf("numeric tags = %+v", track)
	}
	if track.ArtworkURL != "/api/v1/library/tracks/"+track.ID+"/artwork" {
		t.Fatalf("artwork url = %q", track.ArtworkURL)
	}

	resp = controlAPIRequest(t, mux, http.MethodGet, track.ArtworkURL, "", nil)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized artwork status = %d, want 401", resp.Code)
	}
	resp = controlAPIRequest(t, mux, http.MethodGet, track.ArtworkURL, "", map[string]string{"Authorization": "Bearer secret"})
	if resp.Code != http.StatusOK {
		t.Fatalf("artwork status = %d, body %s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Fatalf("content-type = %q, want image/jpeg", got)
	}
	if !bytes.Equal(resp.Body.Bytes(), cover) {
		t.Fatalf("artwork bytes = %v, want %v", resp.Body.Bytes(), cover)
	}

	resp = controlAPIRequest(t, mux, http.MethodGet, "/api/v1/library/tracks/not-a-track/artwork", "", map[string]string{"Authorization": "Bearer secret"})
	if resp.Code != http.StatusNotFound {
		t.Fatalf("missing artwork status = %d, want 404", resp.Code)
	}
}

func TestLibraryTracksUsesSidecarCoverWhenNoEmbeddedArtwork(t *testing.T) {
	root := t.TempDir()
	writeMinimalFLAC(t, filepath.Join(root, "Album", "song.flac"), map[string]string{
		"TITLE":       "FLAC Title",
		"ARTIST":      "FLAC Artist",
		"ALBUM":       "FLAC Album",
		"DATE":        "2024-02-03",
		"TRACKNUMBER": "2",
		"DURATION_MS": "3456",
	}, "", nil)
	cover := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if err := os.WriteFile(filepath.Join(root, "Album", "folder.png"), cover, 0o600); err != nil {
		t.Fatalf("write cover: %v", err)
	}

	library := NewLibrary([]string{root})
	tracks, err := library.Tracks("flac artist")
	if err != nil {
		t.Fatalf("tracks: %v", err)
	}
	if len(tracks) != 1 {
		t.Fatalf("tracks = %+v, want one", tracks)
	}
	track := tracks[0]
	if track.Title != "FLAC Title" || track.Artist != "FLAC Artist" || track.Album != "FLAC Album" {
		t.Fatalf("track tags = %+v", track)
	}
	if track.Year != 2024 || track.TrackNumber != 2 || track.DurationMS != 3456 || track.ArtworkURL == "" {
		t.Fatalf("track metadata = %+v", track)
	}
}

func TestServerUIRoutesServeEmbeddedHTML(t *testing.T) {
	handler := NewServerUIHandler()
	for _, path := range []string{"/", "/ui"} {
		resp := controlAPIRequest(t, handler, http.MethodGet, path, "", nil)
		if resp.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body %s", path, resp.Code, resp.Body.String())
		}
		if !strings.Contains(resp.Body.String(), "/api/v1/library/tracks") || !strings.Contains(resp.Body.String(), "/api/v1/snapshot") {
			t.Fatalf("%s html missing API integration: %s", path, resp.Body.String())
		}
	}
}

func TestServerUIRendersTrackMetadataAndFetchesArtworkWithAuthHeader(t *testing.T) {
	html := NewServerUIHandler()
	resp := controlAPIRequest(t, html, http.MethodGet, "/ui", "", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d", resp.Code)
	}
	body := resp.Body.String()
	for _, want := range []string{"artist", "album", "artwork_url", "fetch(t.artwork_url"} {
		if !strings.Contains(body, want) {
			t.Fatalf("ui html missing %q", want)
		}
	}
	if strings.Contains(body, "artwork_url+'?") {
		t.Fatalf("ui appears to put token in artwork URL")
	}
}

func mustWriteFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func writeTaggedMP3(t *testing.T, path string, text map[string]string, artworkMIME string, artwork []byte) {
	t.Helper()
	var frames bytes.Buffer
	for id, value := range text {
		payload := append([]byte{3}, []byte(value)...)
		writeID3Frame(t, &frames, id, payload)
	}
	if artwork != nil {
		payload := []byte{3}
		payload = append(payload, []byte(artworkMIME)...)
		payload = append(payload, 0, 3, 0)
		payload = append(payload, artwork...)
		writeID3Frame(t, &frames, "APIC", payload)
	}
	var out bytes.Buffer
	out.WriteString("ID3")
	out.Write([]byte{4, 0, 0})
	out.Write(syncsafe(uint32(frames.Len())))
	out.Write(frames.Bytes())
	out.Write([]byte("not real audio"))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write mp3: %v", err)
	}
}

func writeID3Frame(t *testing.T, out *bytes.Buffer, id string, payload []byte) {
	t.Helper()
	out.WriteString(id)
	out.Write(syncsafe(uint32(len(payload))))
	out.Write([]byte{0, 0})
	out.Write(payload)
}

func syncsafe(n uint32) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

func writeMinimalFLAC(t *testing.T, path string, tags map[string]string, pictureMIME string, picture []byte) {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("fLaC")
	writeFLACBlock(&out, false, 0, minimalStreamInfo())
	writeFLACBlock(&out, picture == nil, 4, vorbisCommentBody(tags))
	if picture != nil {
		writeFLACBlock(&out, true, 6, flacPictureBody(pictureMIME, picture))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write flac: %v", err)
	}
}

func writeFLACBlock(out *bytes.Buffer, last bool, typ byte, body []byte) {
	headerType := typ
	if last {
		headerType |= 0x80
	}
	out.WriteByte(headerType)
	out.Write([]byte{byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))})
	out.Write(body)
}

func vorbisCommentBody(tags map[string]string) []byte {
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

func flacPictureBody(mime string, data []byte) []byte {
	var out bytes.Buffer
	_ = binary.Write(&out, binary.BigEndian, uint32(3))
	_ = binary.Write(&out, binary.BigEndian, uint32(len(mime)))
	out.WriteString(mime)
	_ = binary.Write(&out, binary.BigEndian, uint32(0))
	for range 4 {
		_ = binary.Write(&out, binary.BigEndian, uint32(0))
	}
	_ = binary.Write(&out, binary.BigEndian, uint32(len(data)))
	out.Write(data)
	return out.Bytes()
}

func minimalStreamInfo() []byte {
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
