// ABOUTME: NAS music library scanner for control-plane HTTP clients
// ABOUTME: Recursively indexes configured roots while keeping returned fields path-safe
package sendspin

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Sendspin/sendspin-go/internal/metadata"
)

type Library struct {
	roots []string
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
}

func NewLibrary(roots []string) *Library {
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
	return &Library{roots: cleaned}
}

func (l *Library) Tracks(query string) ([]LibraryTrack, error) {
	if l == nil {
		return []LibraryTrack{}, nil
	}
	query = strings.ToLower(strings.TrimSpace(query))
	tracks := make([]LibraryTrack, 0)
	for _, root := range l.roots {
		rootEval, err := filepath.EvalSymlinks(root)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("library root %s: %w", root, err)
		}
		rootEval = filepath.Clean(rootEval)
		err = filepath.WalkDir(rootEval, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if path != rootEval {
				resolved, err := filepath.EvalSymlinks(path)
				if err != nil {
					return nil
				}
				resolved = filepath.Clean(resolved)
				inside, err := pathWithinRoot(rootEval, resolved)
				if err != nil || !inside {
					if entry.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
			if entry.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if ext != ".mp3" && ext != ".flac" {
				return nil
			}
			rel, err := filepath.Rel(rootEval, path)
			if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
				return nil
			}
			rel = filepath.ToSlash(rel)
			title := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
			tags, _ := metadata.Read(path)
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
			if query == "" || track.matches(query) {
				tracks = append(tracks, track)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(tracks, func(i, j int) bool {
		if tracks[i].Root != tracks[j].Root {
			return tracks[i].Root < tracks[j].Root
		}
		return tracks[i].RelativePath < tracks[j].RelativePath
	})
	return tracks, nil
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
