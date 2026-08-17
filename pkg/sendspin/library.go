// ABOUTME: NAS music library scanner for control-plane HTTP clients
// ABOUTME: Recursively indexes configured roots while keeping returned fields path-safe
package sendspin

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/Sendspin/sendspin-go/internal/metadata"
)

type Library struct {
	roots     []string
	indexPath string
	mu        sync.Mutex
	loaded    bool
	entries   map[string]libraryIndexEntry
}

type LibraryTrack struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Artist       string `json:"artist,omitempty"`
	Album        string `json:"album,omitempty"`
	Year         int    `json:"year,omitempty"`
	TrackNumber  int    `json:"track_number,omitempty"`
	DurationMS   int64  `json:"duration_ms,omitempty"`
	ArtworkURL   string `json:"artwork_url,omitempty"`
	URI          string `json:"uri"`
	RelativePath string `json:"relative_path"`
	Root         string `json:"root"`
	ContentHash  string `json:"content_hash,omitempty"`
	DuplicateOf  string `json:"duplicate_of,omitempty"`
}

type LibraryQuery struct {
	Query  string
	Artist string
	Album  string
	Offset int
	Limit  int
}

type LibraryListResult struct {
	Tracks  []LibraryTrack `json:"tracks"`
	Total   int            `json:"total"`
	Offset  int            `json:"offset"`
	Limit   int            `json:"limit"`
	Artists []string       `json:"artists"`
	Albums  []string       `json:"albums"`

	Indexed int `json:"-"`
	Reused  int `json:"-"`
	Removed int `json:"-"`
}

type LibraryRefreshStats struct {
	Total     int                   `json:"total"`
	Indexed   int                   `json:"indexed"`
	Reused    int                   `json:"reused"`
	Removed   int                   `json:"removed"`
	Added     int                   `json:"added"`
	Updated   int                   `json:"updated"`
	Unchanged int                   `json:"unchanged"`
	Errors    []LibraryRefreshError `json:"errors"`
}

type LibraryRefreshError struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

type libraryIndexFile struct {
	Version int                 `json:"version"`
	Roots   []string            `json:"roots"`
	Entries []libraryIndexEntry `json:"entries"`
}

type libraryIndexEntry struct {
	Key     string       `json:"key"`
	Size    int64        `json:"size"`
	MTimeNS int64        `json:"mtime_ns"`
	SHA256  string       `json:"sha256,omitempty"`
	Track   LibraryTrack `json:"track"`
}

func NewLibrary(roots []string) *Library {
	return NewLibraryWithIndex(roots, "")
}

func NewLibraryWithIndex(roots []string, indexPath string) *Library {
	cleaned := make([]string, 0, len(roots))
	seen := make(map[string]struct{}, len(roots))
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		if _, exists := seen[abs]; exists {
			continue
		}
		seen[abs] = struct{}{}
		cleaned = append(cleaned, abs)
	}
	return &Library{
		roots:     cleaned,
		indexPath: strings.TrimSpace(indexPath),
		entries:   make(map[string]libraryIndexEntry),
	}
}

func (l *Library) Tracks(query string) ([]LibraryTrack, error) {
	if l == nil {
		return []LibraryTrack{}, nil
	}
	_, err := l.refresh(false)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	tracks := make([]LibraryTrack, 0, len(l.entries))
	for _, entry := range l.entries {
		tracks = append(tracks, entry.Track)
	}
	l.mu.Unlock()
	sortLibraryTracks(tracks)

	queryText := strings.ToLower(strings.TrimSpace(query))
	if queryText == "" {
		return tracks, nil
	}
	filtered := make([]LibraryTrack, 0, len(tracks))
	for _, track := range tracks {
		if track.matches(queryText) {
			filtered = append(filtered, track)
		}
	}
	return filtered, nil
}

const (
	defaultLibraryLimit = 100
	maxLibraryLimit     = 500
)

func (q LibraryQuery) normalized() (LibraryQuery, error) {
	q.Query = strings.TrimSpace(q.Query)
	q.Artist = strings.TrimSpace(q.Artist)
	q.Album = strings.TrimSpace(q.Album)
	if q.Offset < 0 {
		return q, fmt.Errorf("offset must be >= 0")
	}
	if q.Limit < 0 {
		return q, fmt.Errorf("limit must be >= 0")
	}
	if q.Limit == 0 {
		q.Limit = defaultLibraryLimit
	}
	if q.Limit > maxLibraryLimit {
		q.Limit = maxLibraryLimit
	}
	return q, nil
}

func (l *Library) ListTracks(query LibraryQuery) (LibraryListResult, error) {
	query, err := query.normalized()
	if err != nil {
		return LibraryListResult{}, err
	}
	if l == nil {
		return LibraryListResult{
			Tracks:  []LibraryTrack{},
			Offset:  query.Offset,
			Limit:   query.Limit,
			Artists: []string{},
			Albums:  []string{},
		}, nil
	}
	stats, err := l.refresh(false)
	if err != nil {
		return LibraryListResult{}, err
	}
	l.mu.Lock()
	tracks := make([]LibraryTrack, 0, len(l.entries))
	for _, entry := range l.entries {
		tracks = append(tracks, entry.Track)
	}
	l.mu.Unlock()
	sortLibraryTracks(tracks)

	queryText := strings.ToLower(query.Query)
	queryMatches := make([]LibraryTrack, 0, len(tracks))
	for _, track := range tracks {
		if queryText == "" || track.matches(queryText) {
			queryMatches = append(queryMatches, track)
		}
	}
	artists := uniqueSortedFacet(queryMatches, func(track LibraryTrack) string { return track.Artist })
	albums := uniqueSortedFacet(queryMatches, func(track LibraryTrack) string { return track.Album })

	filtered := make([]LibraryTrack, 0, len(queryMatches))
	for _, track := range queryMatches {
		if query.Artist != "" && !strings.EqualFold(track.Artist, query.Artist) {
			continue
		}
		if query.Album != "" && !strings.EqualFold(track.Album, query.Album) {
			continue
		}
		filtered = append(filtered, track)
	}

	total := len(filtered)
	start := query.Offset
	if start > total {
		start = total
	}
	end := start + query.Limit
	if end > total {
		end = total
	}
	page := append([]LibraryTrack(nil), filtered[start:end]...)
	return LibraryListResult{
		Tracks:  page,
		Total:   total,
		Offset:  query.Offset,
		Limit:   query.Limit,
		Artists: artists,
		Albums:  albums,
		Indexed: stats.Indexed,
		Reused:  stats.Reused,
		Removed: stats.Removed,
	}, nil
}

func (l *Library) Refresh() (LibraryRefreshStats, error) {
	return l.refresh(true)
}

func (l *Library) refresh(forceScan bool) (LibraryRefreshStats, error) {
	if l == nil {
		return LibraryRefreshStats{Errors: []LibraryRefreshError{}}, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.loaded {
		l.loadIndexLocked()
	}
	if l.loaded && !forceScan && len(l.entries) != 0 {
		unchanged, err := l.indexStillCurrentLocked()
		if err != nil {
			return LibraryRefreshStats{}, err
		}
		if unchanged {
			return LibraryRefreshStats{Total: len(l.entries), Reused: len(l.entries), Unchanged: len(l.entries), Errors: []LibraryRefreshError{}}, nil
		}
	}
	return l.scanLocked()
}

func (l *Library) loadIndexLocked() {
	l.loaded = true
	if l.indexPath == "" {
		return
	}
	data, err := os.ReadFile(l.indexPath)
	if err != nil {
		return
	}
	var file libraryIndexFile
	if err := json.Unmarshal(data, &file); err != nil || file.Version != 1 {
		l.entries = make(map[string]libraryIndexEntry)
		return
	}
	if strings.Join(file.Roots, "\x00") != strings.Join(l.roots, "\x00") {
		l.entries = make(map[string]libraryIndexEntry)
		return
	}
	entries := make(map[string]libraryIndexEntry, len(file.Entries))
	for _, entry := range file.Entries {
		if entry.Key == "" || entry.Track.ID == "" || entry.Track.URI == "" {
			continue
		}
		entries[entry.Key] = entry
	}
	l.entries = entries
}

func (l *Library) persistIndexLocked() error {
	if l.indexPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(l.indexPath), 0o700); err != nil {
		return err
	}
	entries := make([]libraryIndexEntry, 0, len(l.entries))
	for _, entry := range l.entries {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
	data, err := json.MarshalIndent(libraryIndexFile{Version: 1, Roots: l.roots, Entries: entries}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.indexPath), filepath.Base(l.indexPath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, l.indexPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func (l *Library) indexStillCurrentLocked() (bool, error) {
	seen := make(map[string]struct{}, len(l.entries))
	for _, root := range l.roots {
		rootEval, err := filepath.EvalSymlinks(root)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false, fmt.Errorf("library root %s: %w", root, err)
		}
		rootEval = filepath.Clean(rootEval)
		err = filepath.WalkDir(rootEval, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !l.pathAllowed(rootEval, path, entry) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.IsDir() || !isLibraryMediaPath(path) {
				return nil
			}
			rel, ok := libraryRelativePath(rootEval, path)
			if !ok {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return nil
			}
			key := libraryEntryKey(rootEval, rel)
			seen[key] = struct{}{}
			cached, exists := l.entries[key]
			if !exists || cached.Size != info.Size() || cached.MTimeNS != info.ModTime().UnixNano() {
				return errIndexChanged
			}
			return nil
		})
		if err == errIndexChanged {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return len(seen) == len(l.entries), nil
}

var errIndexChanged = fmt.Errorf("library index changed")

func (l *Library) scanLocked() (LibraryRefreshStats, error) {
	previous := l.entries
	next := make(map[string]libraryIndexEntry)
	stats := LibraryRefreshStats{Errors: []LibraryRefreshError{}}
	for _, root := range l.roots {
		rootEval, err := filepath.EvalSymlinks(root)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return LibraryRefreshStats{}, fmt.Errorf("library root %s: %w", root, err)
		}
		rootEval = filepath.Clean(rootEval)
		err = filepath.WalkDir(rootEval, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !l.pathAllowed(rootEval, path, entry) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.IsDir() || !isLibraryMediaPath(path) {
				return nil
			}
			rel, ok := libraryRelativePath(rootEval, path)
			if !ok {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return nil
			}
			key := libraryEntryKey(rootEval, rel)
			if cached, exists := previous[key]; exists && cached.Size == info.Size() && cached.MTimeNS == info.ModTime().UnixNano() {
				next[key] = cached
				stats.Reused++
				stats.Unchanged++
				return nil
			}
			if info.Size() == 0 {
				stats.Errors = append(stats.Errors, LibraryRefreshError{Path: path, Error: "empty media file"})
				return nil
			}
			if requiresFFmpegValidation(path) {
				if err := validateFFmpegMedia(path); err != nil {
					stats.Errors = append(stats.Errors, LibraryRefreshError{Path: path, Error: err.Error()})
					return nil
				}
			}
			contentHash, err := fileSHA256(path)
			if err != nil {
				stats.Errors = append(stats.Errors, LibraryRefreshError{Path: path, Error: err.Error()})
				return nil
			}
			title := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
			tags, err := metadata.Read(path)
			if err != nil {
				stats.Errors = append(stats.Errors, LibraryRefreshError{Path: path, Error: err.Error()})
				return nil
			}
			tags = metadata.MergeArtwork(metadata.ApplyFallback(tags, path), path)
			if strings.TrimSpace(tags.Title) != "" {
				title = tags.Title
			}
			track := LibraryTrack{
				ID:           stableTrackID(rootEval, rel),
				Title:        title,
				Artist:       tags.Artist,
				Album:        tags.Album,
				Year:         tags.Year,
				TrackNumber:  tags.TrackNumber,
				DurationMS:   tags.DurationMS,
				URI:          path,
				RelativePath: rel,
				Root:         rootEval,
			}
			if tags.Artwork != nil {
				track.ArtworkURL = "/api/v1/library/tracks/" + track.ID + "/artwork"
			}
			next[key] = libraryIndexEntry{Key: key, Size: info.Size(), MTimeNS: info.ModTime().UnixNano(), SHA256: contentHash, Track: track}
			stats.Indexed++
			if _, existed := previous[key]; existed {
				stats.Updated++
			} else {
				stats.Added++
			}
			return nil
		})
		if err != nil {
			return LibraryRefreshStats{}, err
		}
	}
	markDuplicateTracks(next)
	for key := range previous {
		if _, exists := next[key]; !exists {
			stats.Removed++
		}
	}
	stats.Total = len(next)
	l.entries = next
	l.loaded = true
	if err := l.persistIndexLocked(); err != nil {
		return LibraryRefreshStats{}, err
	}
	return stats, nil
}

func requiresFFmpegValidation(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m4a", ".aac", ".alac", ".ogg", ".opus":
		return true
	default:
		return false
	}
}

func validateFFmpegMedia(path string) error {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return fmt.Errorf("ffmpeg is required to validate %s: %w", filepath.Ext(path), err)
	}
	cmd := exec.Command(ffmpeg, "-v", "error", "-i", path, "-map", "0:a:0", "-frames:a", "1", "-f", "null", "-")
	if output, err := cmd.CombinedOutput(); err != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			message = err.Error()
		}
		return fmt.Errorf("invalid media: %s", message)
	}
	return nil
}

func (l *Library) pathAllowed(rootEval, path string, entry os.DirEntry) bool {
	if path == rootEval {
		return true
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	resolved = filepath.Clean(resolved)
	inside, err := pathWithinRoot(rootEval, resolved)
	return err == nil && inside
}

func (l *Library) Artwork(id string) ([]byte, string, bool, error) {
	tracks, err := l.Tracks("")
	if err != nil {
		return nil, "", false, err
	}
	for _, track := range tracks {
		if track.ID != id {
			continue
		}
		tags, err := metadata.Read(track.URI)
		if err != nil {
			return nil, "", false, nil
		}
		tags = metadata.MergeArtwork(tags, track.URI)
		data, contentType, err := metadata.LoadArtwork(tags.Artwork)
		if err != nil {
			return nil, "", false, nil
		}
		return data, contentType, true, nil
	}
	return nil, "", false, nil
}

func sortLibraryTracks(tracks []LibraryTrack) {
	sort.SliceStable(tracks, func(i, j int) bool {
		if tracks[i].Root != tracks[j].Root {
			return tracks[i].Root < tracks[j].Root
		}
		return tracks[i].RelativePath < tracks[j].RelativePath
	})
}

func uniqueSortedFacet(tracks []LibraryTrack, value func(LibraryTrack) string) []string {
	seen := make(map[string]string)
	for _, track := range tracks {
		v := strings.TrimSpace(value(track))
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if _, exists := seen[key]; !exists {
			seen[key] = v
		}
	}
	values := make([]string, 0, len(seen))
	for _, v := range seen {
		values = append(values, v)
	}
	sort.Slice(values, func(i, j int) bool { return strings.ToLower(values[i]) < strings.ToLower(values[j]) })
	return values
}

func isLibraryMediaPath(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".mp3", ".flac", ".wav", ".m4a", ".aac", ".alac", ".ogg", ".opus":
		return true
	default:
		return false
	}
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func markDuplicateTracks(entries map[string]libraryIndexEntry) {
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		left := entries[keys[i]].Track
		right := entries[keys[j]].Track
		if leftRank, rightRank := duplicateCanonicalRank(left.RelativePath), duplicateCanonicalRank(right.RelativePath); leftRank != rightRank {
			return leftRank < rightRank
		}
		if left.Root != right.Root {
			return left.Root < right.Root
		}
		if len(left.RelativePath) != len(right.RelativePath) {
			return len(left.RelativePath) < len(right.RelativePath)
		}
		return left.RelativePath < right.RelativePath
	})
	firstByHash := make(map[string]string, len(keys))
	for _, key := range keys {
		entry := entries[key]
		entry.Track.ContentHash = entry.SHA256
		entry.Track.DuplicateOf = ""
		if entry.SHA256 != "" {
			if firstID, exists := firstByHash[entry.SHA256]; exists {
				entry.Track.DuplicateOf = firstID
			} else {
				firstByHash[entry.SHA256] = entry.Track.ID
			}
		}
		entries[key] = entry
	}
}

func duplicateCanonicalRank(path string) int {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3", ".flac", ".wav":
		return 0
	default:
		return 1
	}
}

func libraryRelativePath(rootEval, path string) (string, bool) {
	rel, err := filepath.Rel(rootEval, path)
	if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func libraryEntryKey(root, rel string) string {
	return root + "\x00" + rel
}

func (t LibraryTrack) matches(query string) bool {
	for _, value := range []string{t.Title, t.Artist, t.Album, t.RelativePath, t.Root} {
		if strings.Contains(strings.ToLower(value), query) {
			return true
		}
	}
	if t.Year != 0 && strings.Contains(fmt.Sprintf("%d", t.Year), query) {
		return true
	}
	return false
}

func pathWithinRoot(root, path string) (bool, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false, err
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))), nil
}

func stableTrackID(root, rel string) string {
	const (
		offset = uint64(0xcbf29ce484222325)
		prime  = uint64(0x100000001b3)
	)
	hash := offset
	for _, value := range []byte(root + "\x00" + rel) {
		hash ^= uint64(value)
		hash *= prime
	}
	return fmt.Sprintf("%016x", hash)
}

type LibraryRootsFlag struct {
	values []string
}

func NewLibraryRootsFlag(values []string) LibraryRootsFlag {
	var flag LibraryRootsFlag
	for _, value := range values {
		_ = flag.Set(value)
	}
	return flag
}

func (f *LibraryRootsFlag) Set(value string) error {
	for _, part := range splitLibraryRoots(value) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		f.values = append(f.values, part)
	}
	return nil
}

func (f LibraryRootsFlag) String() string {
	return strings.Join(f.values, string(os.PathListSeparator))
}

func (f LibraryRootsFlag) Values() []string {
	return append([]string(nil), f.values...)
}

func splitLibraryRoots(value string) []string {
	if strings.ContainsRune(value, os.PathListSeparator) {
		return strings.Split(value, string(os.PathListSeparator))
	}
	return []string{value}
}
