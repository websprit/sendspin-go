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
library_index: "/var/lib/sendspin/library-index.json"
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
	if cfg.LibraryIndex != "/var/lib/sendspin/library-index.json" {
		t.Fatalf("library index = %q", cfg.LibraryIndex)
	}

	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	roots := NewLibraryRootsFlag(nil)
	libraryIndex := fs.String("library-index", "", "library index")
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
	if *libraryIndex != "/var/lib/sendspin/library-index.json" {
		t.Fatalf("flag library index = %q", *libraryIndex)
	}
}

func TestLibraryScanTracksFindsMediaAndRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	writeMinimalFLAC(t, filepath.Join(root, "Albums", "Kind Of Blue.FLAC"), map[string]string{}, "", nil)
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

func TestLibraryScanReportsInvalidFFmpegLocalFormatsWithoutHidingValidWAV(t *testing.T) {
	root := t.TempDir()
	writeLibraryWAV(t, filepath.Join(root, "Tape", "Room Tone.wav"), 44100, 2, 16, []int32{0, 0, 1, -1})
	for _, name := range []string{"Voice.aac", "Apple.m4a", "Lossless.alac", "Vorbis.ogg", "Opus.opus"} {
		mustWriteFile(t, filepath.Join(root, "Tape", name))
	}

	library := NewLibrary([]string{root})
	stats, err := library.Refresh()
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if stats.Total != 1 || len(stats.Errors) != 5 {
		t.Fatalf("refresh stats = %+v, want valid WAV and five invalid ffmpeg formats", stats)
	}
	tracks, err := library.Tracks("")
	if err != nil {
		t.Fatalf("tracks: %v", err)
	}
	if len(tracks) != 1 {
		t.Fatalf("tracks = %+v, want only valid WAV", tracks)
	}
	got := make(map[string]LibraryTrack, len(tracks))
	for _, track := range tracks {
		got[track.RelativePath] = track
	}
	if got["Tape/Room Tone.wav"].Title != "Room Tone" {
		t.Fatalf("wav fallback track = %+v", got["Tape/Room Tone.wav"])
	}

	mux := http.NewServeMux()
	registerControlAPI(mux, NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"}), "secret", library)
	resp := controlAPIRequest(t, mux, http.MethodGet, "/api/v1/library/tracks?query=room", "", map[string]string{"Authorization": "Bearer secret"})
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", resp.Code, resp.Body.String())
	}
	var body LibraryListResult
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Total != 1 || len(body.Tracks) != 1 || body.Tracks[0].URI == "" || body.Tracks[0].Title != "Room Tone" {
		t.Fatalf("api body = %+v", body)
	}
}

func TestLibraryRefreshReportsMalformedMP3(t *testing.T) {
	root := t.TempDir()
	bad := filepath.Join(root, "broken.mp3")
	if err := os.WriteFile(bad, []byte("not an mp3"), 0o600); err != nil {
		t.Fatalf("write malformed mp3: %v", err)
	}
	stats, err := NewLibrary([]string{root}).Refresh()
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if stats.Total != 0 || len(stats.Errors) != 1 || filepath.Base(stats.Errors[0].Path) != "broken.mp3" {
		t.Fatalf("refresh stats = %+v", stats)
	}
}

func TestLibraryTracksCompatibilityReturnsAllMatches(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 505; i++ {
		mustWriteFile(t, filepath.Join(root, "song-"+string(rune('a'+i%26))+"-"+strings.Repeat("x", i/26)+".mp3"))
	}
	tracks, err := NewLibrary([]string{root}).Tracks("")
	if err != nil {
		t.Fatalf("tracks: %v", err)
	}
	if len(tracks) != 505 {
		t.Fatalf("tracks = %d, want all 505 legacy results", len(tracks))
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
		Total  int            `json:"total"`
		Offset int            `json:"offset"`
		Limit  int            `json:"limit"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode tracks: %v", err)
	}
	if len(body.Tracks) != 1 || body.Tracks[0].RelativePath != "Alice/Quiet Song.mp3" {
		t.Fatalf("tracks = %+v", body.Tracks)
	}
	if body.Total != 1 || body.Offset != 0 || body.Limit != 100 {
		t.Fatalf("pagination = total %d offset %d limit %d", body.Total, body.Offset, body.Limit)
	}
}

func TestControlAPI_LibraryTracksSupportsFiltersPaginationAndFacets(t *testing.T) {
	root := t.TempDir()
	writeTaggedMP3(t, filepath.Join(root, "a.mp3"), map[string]string{"TIT2": "Alpha", "TPE1": "Alice", "TALB": "Blue"}, "", nil)
	writeTaggedMP3(t, filepath.Join(root, "b.mp3"), map[string]string{"TIT2": "Beta", "TPE1": "Bob", "TALB": "Blue"}, "", nil)
	writeTaggedMP3(t, filepath.Join(root, "c.mp3"), map[string]string{"TIT2": "Gamma", "TPE1": "Alice", "TALB": "Green"}, "", nil)
	mux := http.NewServeMux()
	registerControlAPI(mux, NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"}), "secret", NewLibrary([]string{root}))

	resp := controlAPIRequest(t, mux, http.MethodGet, "/api/v1/library/tracks?query=a&artist=Alice&offset=1&limit=1", "", map[string]string{"Authorization": "Bearer secret"})
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", resp.Code, resp.Body.String())
	}
	var body LibraryListResult
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Total != 2 || body.Offset != 1 || body.Limit != 1 || len(body.Tracks) != 1 || body.Tracks[0].Title != "Gamma" {
		t.Fatalf("body = %+v", body)
	}
	if got, want := strings.Join(body.Artists, ","), "Alice,Bob"; got != want {
		t.Fatalf("artists = %q, want %q", got, want)
	}
	if got, want := strings.Join(body.Albums, ","), "Blue,Green"; got != want {
		t.Fatalf("albums = %q, want %q", got, want)
	}

	resp = controlAPIRequest(t, mux, http.MethodGet, "/api/v1/library/tracks?offset=-1", "", map[string]string{"Authorization": "Bearer secret"})
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("bad offset status = %d, want 400", resp.Code)
	}
	if !strings.Contains(resp.Body.String(), `"code":"bad_request"`) {
		t.Fatalf("bad offset body = %s", resp.Body.String())
	}
}

func TestControlAPI_LibraryRefreshRequiresAuthJSONAndReturnsStats(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "one.mp3"))
	mux := http.NewServeMux()
	registerControlAPI(mux, NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"}), "secret", NewLibrary([]string{root}))

	resp := controlAPIRequest(t, mux, http.MethodPost, "/api/v1/library/refresh", "{}", nil)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, want 401", resp.Code)
	}
	resp = controlAPIRequest(t, mux, http.MethodPost, "/api/v1/library/refresh", "", map[string]string{"Authorization": "Bearer secret"})
	if resp.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("missing json status = %d, want 415", resp.Code)
	}
	resp = controlAPIRequest(t, mux, http.MethodPost, "/api/v1/library/refresh", "{}", map[string]string{"Authorization": "Bearer secret"})
	if resp.Code != http.StatusOK {
		t.Fatalf("refresh status = %d, body %s", resp.Code, resp.Body.String())
	}
	var stats LibraryRefreshStats
	if err := json.Unmarshal(resp.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if stats.Total != 1 || stats.Indexed != 1 || stats.Reused != 0 || stats.Removed != 0 {
		t.Fatalf("stats = %+v", stats)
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

func TestLibraryListTracksReusesUnchangedMetadataAndPersistsIndex(t *testing.T) {
	root := t.TempDir()
	indexPath := filepath.Join(t.TempDir(), "library-index.json")
	trackPath := filepath.Join(root, "one.mp3")
	writeTaggedMP3(t, trackPath, map[string]string{
		"TIT2": "Original Title",
		"TPE1": "Artist",
		"TALB": "Album",
	}, "", nil)

	library := NewLibraryWithIndex([]string{root}, indexPath)
	first, err := library.ListTracks(LibraryQuery{})
	if err != nil {
		t.Fatalf("first list: %v", err)
	}
	if first.Total != 1 || first.Tracks[0].Title != "Original Title" || first.Indexed != 1 || first.Reused != 0 {
		t.Fatalf("first result = %+v", first)
	}
	info, err := os.Stat(trackPath)
	if err != nil {
		t.Fatalf("stat track: %v", err)
	}
	if _, err := os.Stat(indexPath); err != nil {
		t.Fatalf("index was not persisted: %v", err)
	}

	writeTaggedMP3(t, trackPath, map[string]string{
		"TIT2": "Retagged But Same Stat",
		"TPE1": "Artist",
		"TALB": "Album",
	}, "", nil)
	if err := os.Truncate(trackPath, info.Size()); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if err := os.Chtimes(trackPath, info.ModTime(), info.ModTime()); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	second, err := library.ListTracks(LibraryQuery{})
	if err != nil {
		t.Fatalf("second list: %v", err)
	}
	if second.Indexed != 0 || second.Reused != 1 || second.Tracks[0].Title != "Original Title" {
		t.Fatalf("second result = %+v, want reused cached metadata", second)
	}

	restarted := NewLibraryWithIndex([]string{root}, indexPath)
	afterRestart, err := restarted.ListTracks(LibraryQuery{})
	if err != nil {
		t.Fatalf("restart list: %v", err)
	}
	if afterRestart.Indexed != 0 || afterRestart.Reused != 1 || afterRestart.Tracks[0].Title != "Original Title" {
		t.Fatalf("restart result = %+v, want persisted reuse", afterRestart)
	}
}

func TestLibraryRefreshReportsIndexedReusedAndRemoved(t *testing.T) {
	root := t.TempDir()
	one := filepath.Join(root, "one.mp3")
	two := filepath.Join(root, "two.mp3")
	mustWriteFile(t, one)
	mustWriteFile(t, two)
	library := NewLibrary([]string{root})

	initial, err := library.Refresh()
	if err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	if initial.Total != 2 || initial.Indexed != 2 || initial.Reused != 0 || initial.Removed != 0 {
		t.Fatalf("initial stats = %+v", initial)
	}
	if initial.Added != 2 || initial.Updated != 0 || initial.Unchanged != 0 || len(initial.Errors) != 0 {
		t.Fatalf("initial incremental stats = %+v", initial)
	}
	if err := os.Remove(two); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.WriteFile(one, append(testMP3Frame(), testMP3Frame()...), 0o600); err != nil {
		t.Fatalf("change: %v", err)
	}
	updated, err := library.Refresh()
	if err != nil {
		t.Fatalf("updated refresh: %v", err)
	}
	if updated.Total != 1 || updated.Indexed != 1 || updated.Reused != 0 || updated.Removed != 1 {
		t.Fatalf("updated stats = %+v", updated)
	}
	if updated.Added != 0 || updated.Updated != 1 || updated.Unchanged != 0 || len(updated.Errors) != 0 {
		t.Fatalf("updated incremental stats = %+v", updated)
	}
}

func TestLibraryRefreshReusesUnchangedMarksDuplicatesAndSkipsDamagedMedia(t *testing.T) {
	root := t.TempDir()
	original := filepath.Join(root, "one.mp3")
	duplicate := filepath.Join(root, "z-copy.mp3")
	changed := filepath.Join(root, "changed.mp3")
	damaged := filepath.Join(root, "empty.m4a")
	mustWriteFile(t, original)
	mustWriteFile(t, duplicate)
	mustWriteFile(t, changed)
	if err := os.WriteFile(damaged, nil, 0o600); err != nil {
		t.Fatalf("write damaged: %v", err)
	}
	library := NewLibrary([]string{root})

	initial, err := library.Refresh()
	if err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	if initial.Total != 3 || initial.Added != 3 || len(initial.Errors) != 1 {
		t.Fatalf("initial stats = %+v, want three indexed and one damaged error", initial)
	}
	if filepath.Base(initial.Errors[0].Path) != filepath.Base(damaged) || initial.Errors[0].Error == "" {
		t.Fatalf("damaged media error = %+v", initial.Errors[0])
	}
	first, err := library.Tracks("")
	if err != nil {
		t.Fatalf("tracks: %v", err)
	}
	if len(first) != 3 {
		t.Fatalf("tracks = %+v, want damaged media skipped", first)
	}
	byRel := libraryTracksByRelativePath(first)
	if len(byRel["one.mp3"].ContentHash) != 64 || byRel["z-copy.mp3"].ContentHash != byRel["one.mp3"].ContentHash {
		t.Fatalf("content hashes = original %q duplicate %q", byRel["one.mp3"].ContentHash, byRel["z-copy.mp3"].ContentHash)
	}
	if byRel["z-copy.mp3"].DuplicateOf != byRel["one.mp3"].ID {
		t.Fatalf("duplicate marker = %+v, original = %+v", byRel["z-copy.mp3"], byRel["one.mp3"])
	}

	if err := os.WriteFile(changed, append(testMP3Frame(), testMP3Frame()...), 0o600); err != nil {
		t.Fatalf("change: %v", err)
	}
	next, err := library.Refresh()
	if err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	if next.Total != 3 || next.Added != 0 || next.Updated != 1 || next.Unchanged != 2 || next.Removed != 0 || len(next.Errors) != 1 {
		t.Fatalf("second stats = %+v, want incremental reuse with recurring damaged-media error", next)
	}
}

func TestLibraryListTracksFiltersPaginationAndFacets(t *testing.T) {
	root := t.TempDir()
	writeTaggedMP3(t, filepath.Join(root, "a.mp3"), map[string]string{"TIT2": "Alpha", "TPE1": "Alice", "TALB": "Blue"}, "", nil)
	writeTaggedMP3(t, filepath.Join(root, "b.mp3"), map[string]string{"TIT2": "Beta", "TPE1": "Bob", "TALB": "Blue"}, "", nil)
	writeTaggedMP3(t, filepath.Join(root, "c.mp3"), map[string]string{"TIT2": "Gamma", "TPE1": "Alice", "TALB": "Green"}, "", nil)
	library := NewLibrary([]string{root})

	result, err := library.ListTracks(LibraryQuery{Query: "a", Artist: "Alice", Offset: 0, Limit: 1})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if result.Total != 2 || len(result.Tracks) != 1 || result.Offset != 0 || result.Limit != 1 {
		t.Fatalf("paged result = %+v", result)
	}
	if got, want := strings.Join(result.Artists, ","), "Alice,Bob"; got != want {
		t.Fatalf("artists = %q, want %q", got, want)
	}
	if got, want := strings.Join(result.Albums, ","), "Blue,Green"; got != want {
		t.Fatalf("albums = %q, want %q", got, want)
	}
}

func TestLibraryListTracksRebuildsCorruptIndex(t *testing.T) {
	root := t.TempDir()
	indexPath := filepath.Join(t.TempDir(), "library-index.json")
	mustWriteFile(t, filepath.Join(root, "one.mp3"))
	if err := os.WriteFile(indexPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("seed corrupt index: %v", err)
	}

	result, err := NewLibraryWithIndex([]string{root}, indexPath).ListTracks(LibraryQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if result.Total != 1 || result.Indexed != 1 || result.Reused != 0 {
		t.Fatalf("result = %+v, want rebuilt index", result)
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
	for _, want := range []string{"artist", "album", "artwork_url", "fetch(t.artwork_url", "artistFilter", "albumFilter", "prevPage", "nextPage", "pageInfo", "/api/v1/library/refresh"} {
		if !strings.Contains(body, want) {
			t.Fatalf("ui html missing %q", want)
		}
	}
	if strings.Contains(body, "artwork_url+'?") {
		t.Fatalf("ui appears to put token in artwork URL")
	}
}

func TestServerUIExposesMultiroomAndSpeakerControls(t *testing.T) {
	html := NewServerUIHandler()
	resp := controlAPIRequest(t, html, http.MethodGet, "/ui", "", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d", resp.Code)
	}
	body := resp.Body.String()
	for _, want := range []string{
		"position_ms",
		"current_index",
		"seek_relative",
		"next",
		"previous",
		"repeat_off",
		"repeat_one",
		"repeat_all",
		"shuffle",
		"unshuffle",
		"/api/v1/groups",
		"method:'DELETE'",
		"/api/v1/groups/'+encodeURIComponent(group)+'/members",
		"/api/v1/topology",
		"/api/v1/groups/'+encodeURIComponent(group)+'/speaker-control",
		"/api/v1/speakers/'+encodeURIComponent(speakerID)+'/control",
		"Apply calibration",
		"RTT/clock offset 尚未由 client/state 上报",
		"buffer_capacity_bytes",
		"supported_commands",
		"static_delay_ms",
		"codec",
		"volume",
		"mute",
		"set_static_delay",
		"snapshot.speakers",
		"online",
		"muted",
		"/api/v1/groups/'+encodeURIComponent(group)+'/queue",
		"/api/v1/playlists",
		"Append",
		"Play next",
		"Move up",
		"Move down",
		"Clear",
		"Save playlist",
		"Load playlist",
		"Delete playlist",
		"align-items:start",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("ui html missing %q", want)
		}
	}
}

func mustWriteFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	data := []byte("audio")
	if strings.EqualFold(filepath.Ext(path), ".mp3") {
		data = testMP3Frame()
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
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
	out.Write(testMP3Frame())
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write mp3: %v", err)
	}
}

func testMP3Frame() []byte {
	frame := make([]byte, 417)
	copy(frame, []byte{0xff, 0xfb, 0x90, 0x64})
	return frame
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

func writeLibraryWAV(t *testing.T, path string, sampleRate uint32, channels, bits uint16, samples []int32) {
	t.Helper()
	bytesPerSample := int(bits / 8)
	blockAlign := channels * bits / 8
	byteRate := sampleRate * uint32(blockAlign)

	var fmtChunk bytes.Buffer
	_ = binary.Write(&fmtChunk, binary.LittleEndian, uint16(1))
	_ = binary.Write(&fmtChunk, binary.LittleEndian, channels)
	_ = binary.Write(&fmtChunk, binary.LittleEndian, sampleRate)
	_ = binary.Write(&fmtChunk, binary.LittleEndian, byteRate)
	_ = binary.Write(&fmtChunk, binary.LittleEndian, blockAlign)
	_ = binary.Write(&fmtChunk, binary.LittleEndian, bits)

	var data bytes.Buffer
	for _, sample := range samples {
		switch bytesPerSample {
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

func libraryTracksByRelativePath(tracks []LibraryTrack) map[string]LibraryTrack {
	byRel := make(map[string]LibraryTrack, len(tracks))
	for _, track := range tracks {
		byRel[track.RelativePath] = track
	}
	return byRel
}
