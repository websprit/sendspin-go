// ABOUTME: Tests durable JSON persistence for desired multiroom topology
// ABOUTME: Verifies atomic round trips without persisting live connection state
package sendspin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONMultiroomStoreRoundTripForcesSpeakersOffline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "multiroom.json")
	store := NewJSONMultiroomStore(path)
	want := MultiroomSnapshot{
		Revision: 4, DefaultGroupID: "default",
		NamedPlaylists: map[string]PlaylistSpec{
			"favorites": {Tracks: []SourceSpec{{URI: "saved.mp3"}}, CurrentIndex: 0, Repeat: "off"},
		},
		Groups: map[string]MultiroomGroupSnapshot{
			"default": {ID: "default", Name: "Default", Source: SourceSpec{URI: "two.mp3"}, Playlist: &PlaylistSpec{
				Tracks: []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}}, CurrentIndex: 1, Repeat: "all",
			}, PlaybackState: "playing", Members: []string{"speaker-a"}, DSP: DSPSpec{
				CrossfadeMS: 1500, GainDB: -3, LoudnessNormalization: true, EQ: EQSpec{LowDB: 1, MidDB: -2, HighDB: 3},
			}},
		},
		Speakers: map[string]MultiroomSpeakerSnapshot{
			"speaker-a": {
				ID:                  "speaker-a",
				Name:                "Kitchen",
				GroupID:             "default",
				Online:              true,
				StaticDelayMS:       275,
				BufferCapacityBytes: 2_000_000,
				SupportedCommands:   []string{"volume", "mute", "set_static_delay"},
			},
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
	if playlist := got.Groups["default"].Playlist; playlist == nil || playlist.CurrentIndex != 1 || playlist.Tracks[1].URI != "two.mp3" {
		t.Fatalf("playlist round trip = %+v", playlist)
	}
	if got.NamedPlaylists["favorites"].Tracks[0].URI != "saved.mp3" {
		t.Fatalf("named playlist round trip = %+v", got.NamedPlaylists)
	}
	if dsp := got.Groups["default"].DSP; dsp.CrossfadeMS != 1500 || dsp.GainDB != -3 || !dsp.LoudnessNormalization || dsp.EQ.HighDB != 3 {
		t.Fatalf("dsp round trip = %+v", dsp)
	}
	if got.Speakers["speaker-a"].Online {
		t.Fatal("persisted speaker was restored as online")
	}
	speaker := got.Speakers["speaker-a"]
	if speaker.StaticDelayMS != 275 || speaker.BufferCapacityBytes != 2_000_000 {
		t.Fatalf("speaker calibration fields = %+v, want static delay and buffer capacity retained", speaker)
	}
	if got := strings.Join(speaker.SupportedCommands, ","); got != "volume,mute,set_static_delay" {
		t.Fatalf("speaker supported commands = %q", got)
	}
}

func TestJSONMultiroomStoreRestoresLegacySnapshotWithoutNamedPlaylists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "multiroom.json")
	if err := os.WriteFile(path, []byte(`{"revision":1,"default_group_id":"default","groups":{"default":{"id":"default","playback_state":"playing"}},"speakers":{}}`), 0o600); err != nil {
		t.Fatalf("seed legacy store: %v", err)
	}
	got, err := NewJSONMultiroomStore(path).Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.NamedPlaylists == nil {
		t.Fatal("legacy snapshot did not recover named_playlists map")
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
