// ABOUTME: Tests durable JSON persistence for desired multiroom topology
// ABOUTME: Verifies atomic round trips without persisting live connection state
package sendspin

import (
	"context"
	"path/filepath"
	"testing"
)

func TestJSONMultiroomStoreRoundTripForcesSpeakersOffline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "multiroom.json")
	store := NewJSONMultiroomStore(path)
	want := MultiroomSnapshot{
		Revision: 4, DefaultGroupID: "default",
		Groups: map[string]MultiroomGroupSnapshot{
			"default": {ID: "default", Name: "Default", PlaybackState: "playing", Members: []string{"speaker-a"}},
		},
		Speakers: map[string]MultiroomSpeakerSnapshot{
			"speaker-a": {ID: "speaker-a", Name: "Kitchen", GroupID: "default", Online: true},
		},
	}
	if err := store.Save(context.Background(), want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := store.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Revision != want.Revision || got.Groups["default"].Name != "Default" {
		t.Fatalf("snapshot = %+v", got)
	}
	if got.Speakers["speaker-a"].Online {
		t.Fatal("persisted speaker was restored as online")
	}
}

func TestJSONMultiroomStoreMissingFileIsEmpty(t *testing.T) {
	store := NewJSONMultiroomStore(filepath.Join(t.TempDir(), "missing.json"))
	got, err := store.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Revision != 0 || len(got.Groups) != 0 {
		t.Fatalf("missing file snapshot = %+v", got)
	}
}
