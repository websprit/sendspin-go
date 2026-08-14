// ABOUTME: Persistence seam and atomic JSON-file adapter for multiroom state
// ABOUTME: Stores desired topology only; live sockets are always restored offline
package sendspin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type MultiroomStore interface {
	Load(context.Context) (MultiroomSnapshot, error)
	Save(context.Context, MultiroomSnapshot) error
}

type JSONMultiroomStore struct{ path string }

func NewJSONMultiroomStore(path string) *JSONMultiroomStore {
	return &JSONMultiroomStore{path: path}
}

func (s *JSONMultiroomStore) Load(ctx context.Context) (MultiroomSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return MultiroomSnapshot{}, err
	}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return MultiroomSnapshot{}, nil
	}
	if err != nil {
		return MultiroomSnapshot{}, fmt.Errorf("read multiroom state: %w", err)
	}
	var snapshot MultiroomSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return MultiroomSnapshot{}, fmt.Errorf("decode multiroom state: %w", err)
	}
	if snapshot.NamedPlaylists == nil {
		snapshot.NamedPlaylists = make(map[string]PlaylistSpec)
	}
	for id, speaker := range snapshot.Speakers {
		speaker.Online = false
		snapshot.Speakers[id] = speaker
	}
	return snapshot, nil
}

func (s *JSONMultiroomStore) Save(ctx context.Context, snapshot MultiroomSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for id, speaker := range snapshot.Speakers {
		speaker.Online = false
		snapshot.Speakers[id] = speaker
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return fmt.Errorf("encode multiroom state: %w", err)
	}
	data = append(data, '\n')
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create multiroom state directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".multiroom-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary multiroom state: %w", err)
	}
	tmpPath := tmp.Name()
	removeTemp := true
	defer func() {
		_ = tmp.Close()
		if removeTemp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("protect temporary multiroom state: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temporary multiroom state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temporary multiroom state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary multiroom state: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("replace multiroom state: %w", err)
	}
	removeTemp = false
	return nil
}
