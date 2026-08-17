// ABOUTME: Tests for the multiroom topology coordinator public seam
// ABOUTME: Pins Android-control behavior without coupling to runtime internals
package sendspin

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestMultiroomCoordinator_CreateUpdateDeleteGroup(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default", DefaultGroupName: "Whole Home"})

	created, err := c.Apply(ctx, MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{
			ID:   "kitchen",
			Name: "Kitchen",
			Source: SourceSpec{
				Kind: "test-tone",
				URI:  "tone://440",
			},
		},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	if created.Revision != 1 {
		t.Fatalf("create revision = %d, want 1", created.Revision)
	}

	updated, err := c.Apply(ctx, MultiroomCommand{
		Type:             MultiroomCommandUpdateGroup,
		GroupID:          "kitchen",
		ExpectedRevision: uint64Ptr(created.Revision),
		Group: MultiroomGroupSpec{
			Name:          "Kitchen Pair",
			PlaybackState: "paused",
		},
	})
	if err != nil {
		t.Fatalf("update group: %v", err)
	}
	if updated.Revision != 2 {
		t.Fatalf("update revision = %d, want 2", updated.Revision)
	}

	snap, err := c.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	group := snap.Groups["kitchen"]
	if group.ID != "kitchen" || group.Name != "Kitchen Pair" || group.PlaybackState != "paused" {
		t.Fatalf("updated group = %+v", group)
	}
	if group.Source.Kind != "test-tone" || group.Source.URI != "tone://440" {
		t.Fatalf("source was not preserved across partial update: %+v", group.Source)
	}

	deleted, err := c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandDeleteGroup,
		GroupID: "kitchen",
	})
	if err != nil {
		t.Fatalf("delete empty group: %v", err)
	}
	if deleted.Revision != 3 {
		t.Fatalf("delete revision = %d, want 3", deleted.Revision)
	}

	snap, err = c.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot after delete: %v", err)
	}
	if _, ok := snap.Groups["kitchen"]; ok {
		t.Fatalf("deleted group still present: %+v", snap.Groups["kitchen"])
	}
	if _, ok := snap.Groups["default"]; !ok {
		t.Fatal("default group must remain present")
	}
}

func TestMultiroomCoordinator_DSPValidationRejectsNonFiniteDirectAPI(t *testing.T) {
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	_, err := c.Apply(context.Background(), MultiroomCommand{
		Type:    MultiroomCommandUpdateGroup,
		GroupID: "default",
		Group: MultiroomGroupSpec{DSP: &DSPSpec{
			GainDB: math.NaN(),
		}},
	})
	if !errors.Is(err, ErrMultiroomInvalidCommand) {
		t.Fatalf("NaN gain error = %v, want ErrMultiroomInvalidCommand", err)
	}

	_, err = c.Apply(context.Background(), MultiroomCommand{
		Type:    MultiroomCommandUpdateGroup,
		GroupID: "default",
		Group: MultiroomGroupSpec{DSP: &DSPSpec{
			EQ: EQSpec{HighDB: math.Inf(1)},
		}},
	})
	if !errors.Is(err, ErrMultiroomInvalidCommand) {
		t.Fatalf("Inf EQ error = %v, want ErrMultiroomInvalidCommand", err)
	}
}

func TestMultiroomCoordinator_PlaylistAdvancesAndStopsAtEnd(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})

	created, err := c.Apply(ctx, MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{
			ID: "kitchen",
			Playlist: &PlaylistSpec{
				Tracks: []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}},
				Repeat: "off",
			},
		},
	})
	if err != nil {
		t.Fatalf("create playlist group: %v", err)
	}
	group := created.Snapshot.Groups["kitchen"]
	if group.Source.URI != "one.mp3" || group.Playlist == nil || group.Playlist.CurrentIndex != 0 {
		t.Fatalf("initial playlist group = %+v", group)
	}

	advanced, err := c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandControlPlayback,
		GroupID: "kitchen",
		Control: PlaybackControlTrackEnded,
	})
	if err != nil {
		t.Fatalf("advance playlist: %v", err)
	}
	group = advanced.Snapshot.Groups["kitchen"]
	if group.Source.URI != "two.mp3" || group.Playlist.CurrentIndex != 1 || group.PlaybackState != "playing" {
		t.Fatalf("advanced playlist group = %+v", group)
	}

	ended, err := c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandControlPlayback,
		GroupID: "kitchen",
		Control: PlaybackControlTrackEnded,
	})
	if err != nil {
		t.Fatalf("end playlist: %v", err)
	}
	group = ended.Snapshot.Groups["kitchen"]
	if group.Source.URI != "two.mp3" || group.Playlist.CurrentIndex != 1 || group.PlaybackState != "stopped" {
		t.Fatalf("ended playlist group = %+v", group)
	}
}

func TestMultiroomCoordinator_RejectsUnsupportedPlaylistControl(t *testing.T) {
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	_, err := c.Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "music", Playlist: &PlaylistSpec{
			Tracks: []SourceSpec{{URI: "one.mp3"}},
		}},
	})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	_, err = c.Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: "seek",
	})
	if !errors.Is(err, ErrMultiroomInvalidCommand) {
		t.Fatalf("unsupported control error = %v, want ErrMultiroomInvalidCommand", err)
	}
}

func TestMultiroomCoordinator_ShufflePersistsPermutationAndMovesBothDirections(t *testing.T) {
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	_, err := c.Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "music", Playlist: &PlaylistSpec{
			Tracks: []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}, {URI: "three.mp3"}},
		}},
	})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	shuffled, err := c.Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: PlaybackControlShuffle,
	})
	if err != nil {
		t.Fatalf("shuffle: %v", err)
	}
	playlist := shuffled.Snapshot.Groups["music"].Playlist
	if !playlist.Shuffle || len(playlist.ShuffleOrder) != 3 || playlist.ShuffleOrder[playlist.ShufflePos] != playlist.CurrentIndex {
		t.Fatalf("shuffle state = %+v", playlist)
	}
	first := playlist.CurrentIndex
	next, err := c.Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: PlaybackControlNext,
	})
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if next.Snapshot.Groups["music"].Playlist.CurrentIndex == first {
		t.Fatal("shuffle next did not change tracks")
	}
	previous, err := c.Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: PlaybackControlPrevious,
	})
	if err != nil {
		t.Fatalf("previous: %v", err)
	}
	if previous.Snapshot.Groups["music"].Playlist.CurrentIndex != first {
		t.Fatalf("shuffle previous index = %d, want %d", previous.Snapshot.Groups["music"].Playlist.CurrentIndex, first)
	}
}

func TestMultiroomCoordinator_GroupVolumePreservesMemberOffsetsWithClamp(t *testing.T) {
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	coordinator := c.(*multiroomCoordinator)
	coordinator.mu.Lock()
	coordinator.speakers["left"] = MultiroomSpeakerSnapshot{ID: "left", GroupID: "default", Volume: 20}
	coordinator.speakers["right"] = MultiroomSpeakerSnapshot{ID: "right", GroupID: "default", Volume: 80}
	group := coordinator.groups["default"]
	group.Members["left"] = struct{}{}
	group.Members["right"] = struct{}{}
	coordinator.groups["default"] = group
	coordinator.mu.Unlock()

	result, err := c.Apply(context.Background(), MultiroomCommand{
		Type:    MultiroomCommandControlPlayback,
		GroupID: "default",
		Control: PlaybackControlVolume,
		Volume:  intPointer(90),
	})
	if err != nil {
		t.Fatalf("volume: %v", err)
	}
	speakers := result.Snapshot.Speakers
	if speakers["left"].Volume != 80 || speakers["right"].Volume != 100 {
		t.Fatalf("redistributed volumes = left %d right %d, want 80/100", speakers["left"].Volume, speakers["right"].Volume)
	}
	if got := result.Snapshot.Groups["default"].Volume; got != 90 {
		t.Fatalf("group volume = %d, want 90", got)
	}
}

func TestMultiroomCoordinator_GroupMuteControlsMembers(t *testing.T) {
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	coordinator := c.(*multiroomCoordinator)
	coordinator.mu.Lock()
	coordinator.speakers["left"] = MultiroomSpeakerSnapshot{ID: "left", GroupID: "default", Muted: false}
	coordinator.speakers["right"] = MultiroomSpeakerSnapshot{ID: "right", GroupID: "default", Muted: false}
	group := coordinator.groups["default"]
	group.Members["left"] = struct{}{}
	group.Members["right"] = struct{}{}
	coordinator.groups["default"] = group
	coordinator.mu.Unlock()

	result, err := c.Apply(context.Background(), MultiroomCommand{
		Type:    MultiroomCommandControlPlayback,
		GroupID: "default",
		Control: PlaybackControlToggleMute,
	})
	if err != nil {
		t.Fatalf("toggle_mute: %v", err)
	}
	if !result.Snapshot.Groups["default"].Muted || !result.Snapshot.Speakers["left"].Muted || !result.Snapshot.Speakers["right"].Muted {
		t.Fatalf("toggle_mute snapshot = %+v speakers=%+v", result.Snapshot.Groups["default"], result.Snapshot.Speakers)
	}
}

func TestMultiroomCoordinator_GroupControlsIgnoreControllerOnlyMembers(t *testing.T) {
	ctx := context.Background()
	coordinator := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"}).(*multiroomCoordinator)
	coordinator.groups["default"].Members["player"] = struct{}{}
	coordinator.groups["default"].Members["controller"] = struct{}{}
	coordinator.speakers["player"] = MultiroomSpeakerSnapshot{ID: "player", GroupID: "default", Roles: []string{"player@v1"}, Volume: 20}
	coordinator.speakers["controller"] = MultiroomSpeakerSnapshot{ID: "controller", GroupID: "default", Roles: []string{"controller@v1"}, Volume: 99, Muted: false}

	result, err := coordinator.Apply(ctx, MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "default",
		Control: PlaybackControlVolume, Volume: intPointer(30),
	})
	if err != nil {
		t.Fatalf("volume: %v", err)
	}
	if got := result.Snapshot.Speakers["player"].Volume; got != 30 {
		t.Fatalf("player volume = %d, want 30", got)
	}
	if got := result.Snapshot.Speakers["controller"].Volume; got != 99 {
		t.Fatalf("controller volume = %d, want unchanged 99", got)
	}
	if got := result.Snapshot.Groups["default"].Volume; got != 30 {
		t.Fatalf("group volume = %d, want player-only 30", got)
	}

	result, err = coordinator.Apply(ctx, MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "default", Control: PlaybackControlMute,
	})
	if err != nil {
		t.Fatalf("mute: %v", err)
	}
	if !result.Snapshot.Speakers["player"].Muted || result.Snapshot.Speakers["controller"].Muted || !result.Snapshot.Groups["default"].Muted {
		t.Fatalf("unexpected mute snapshot: %+v", result.Snapshot.Speakers)
	}
}

func TestMultiroomCoordinator_NamedPlaylistsAndQueueCommands(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})

	saved, err := c.Apply(ctx, MultiroomCommand{
		Type:         MultiroomCommandSavePlaylist,
		PlaylistName: "favorites",
		Playlist:     &PlaylistSpec{Tracks: []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}}, CurrentIndex: 1, Repeat: "all"},
	})
	if err != nil {
		t.Fatalf("save playlist: %v", err)
	}
	if saved.Event.Type != MultiroomEventPlaylistSaved || saved.Snapshot.NamedPlaylists["favorites"].Tracks[1].URI != "two.mp3" {
		t.Fatalf("saved result = %+v", saved)
	}

	_, err = c.Apply(ctx, MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "music", Source: SourceSpec{Kind: "test-tone", URI: "tone://keep"}},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	appended, err := c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandQueue,
		GroupID: "music",
		Queue: MultiroomQueueCommand{
			Command: MultiroomQueueAppend,
			Tracks:  []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}},
		},
	})
	if err != nil {
		t.Fatalf("append queue: %v", err)
	}
	group := appended.Snapshot.Groups["music"]
	if appended.Event.Type != MultiroomEventQueueUpdated || group.Source.URI != "one.mp3" || group.Playlist == nil || len(group.Playlist.Tracks) != 2 || group.Playlist.CurrentIndex != 0 {
		t.Fatalf("appended group = %+v", group)
	}

	next, err := c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandQueue,
		GroupID: "music",
		Queue:   MultiroomQueueCommand{Command: MultiroomQueuePlayNext, Tracks: []SourceSpec{{URI: "next.mp3"}}},
	})
	if err != nil {
		t.Fatalf("play next: %v", err)
	}
	group = next.Snapshot.Groups["music"]
	if got, want := group.Playlist.Tracks[1].URI, "next.mp3"; got != want || group.Playlist.CurrentIndex != 0 || group.Source.URI != "one.mp3" {
		t.Fatalf("play-next group = %+v", group)
	}

	moved, err := c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandQueue,
		GroupID: "music",
		Queue:   MultiroomQueueCommand{Command: MultiroomQueueMove, FromIndex: intPtr(0), ToIndex: intPtr(2)},
	})
	if err != nil {
		t.Fatalf("move queue: %v", err)
	}
	group = moved.Snapshot.Groups["music"]
	if group.Playlist.CurrentIndex != 2 || group.Source.URI != "one.mp3" {
		t.Fatalf("move did not preserve current track identity: %+v", group)
	}

	removed, err := c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandQueue,
		GroupID: "music",
		Queue:   MultiroomQueueCommand{Command: MultiroomQueueRemove, Index: intPtr(2)},
	})
	if err != nil {
		t.Fatalf("remove current: %v", err)
	}
	group = removed.Snapshot.Groups["music"]
	if group.Playlist.CurrentIndex != 1 || group.Source.URI != "two.mp3" || group.PositionMS != 0 {
		t.Fatalf("remove current chose wrong successor: %+v", group)
	}

	cleared, err := c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandQueue,
		GroupID: "music",
		Queue:   MultiroomQueueCommand{Command: MultiroomQueueClear},
	})
	if err != nil {
		t.Fatalf("clear queue: %v", err)
	}
	group = cleared.Snapshot.Groups["music"]
	if group.Playlist != nil || group.PlaybackState != "stopped" || group.PositionMS != 0 || group.Source.URI == "" {
		t.Fatalf("clear did not preserve source while stopping queue: %+v", group)
	}
}

func TestMultiroomCoordinator_QueueRejectsInvalidCommandsAtomically(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	_, err := c.Apply(ctx, MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "music", Playlist: &PlaylistSpec{Tracks: []SourceSpec{{URI: "one.mp3"}}, CurrentIndex: 0}},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}

	cases := []MultiroomQueueCommand{
		{Command: MultiroomQueueAppend},
		{Command: MultiroomQueuePlayNext, Tracks: []SourceSpec{{}}},
		{Command: MultiroomQueueRemove, Index: intPtr(2)},
		{Command: MultiroomQueueMove, FromIndex: intPtr(0), ToIndex: intPtr(2)},
		{Command: "shuffle_the_queue"},
	}
	for _, queue := range cases {
		_, err := c.Apply(ctx, MultiroomCommand{Type: MultiroomCommandQueue, GroupID: "music", Queue: queue})
		if !errors.Is(err, ErrMultiroomInvalidCommand) {
			t.Fatalf("queue %+v error = %v, want ErrMultiroomInvalidCommand", queue, err)
		}
	}
	snap, err := c.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Revision != 1 || snap.Groups["music"].Playlist.Tracks[0].URI != "one.mp3" {
		t.Fatalf("invalid queue mutated snapshot = %+v", snap)
	}
}

func TestMultiroomCoordinator_QueueMovePreservesDuplicateCurrentEntry(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	_, err := c.Apply(ctx, MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{
			ID: "music",
			Playlist: &PlaylistSpec{
				Tracks:       []SourceSpec{{URI: "duplicate.mp3"}, {URI: "middle.mp3"}, {URI: "duplicate.mp3"}},
				CurrentIndex: 2,
			},
		},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}

	result, err := c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandQueue,
		GroupID: "music",
		Queue:   MultiroomQueueCommand{Command: MultiroomQueueMove, FromIndex: intPtr(0), ToIndex: intPtr(1)},
	})
	if err != nil {
		t.Fatalf("move duplicate queue entry: %v", err)
	}
	group := result.Snapshot.Groups["music"]
	if group.Playlist.CurrentIndex != 2 || group.Source.URI != "duplicate.mp3" {
		t.Fatalf("current duplicate changed after move: %+v", group)
	}
}

func TestMultiroomCoordinator_TopologyAssignsOfflineSpeakersAtomically(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})

	_, err := c.Apply(ctx, MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "living", Name: "Living Room"},
	})
	if err != nil {
		t.Fatalf("create living: %v", err)
	}
	_, err = c.Apply(ctx, MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "bedroom", Name: "Bedroom"},
	})
	if err != nil {
		t.Fatalf("create bedroom: %v", err)
	}

	result, err := c.Apply(ctx, MultiroomCommand{
		Type: MultiroomCommandReplaceTopology,
		Topology: map[string][]string{
			"living": {"speaker-a", "speaker-b"},
		},
	})
	if err != nil {
		t.Fatalf("replace topology: %v", err)
	}
	if result.Revision != 3 {
		t.Fatalf("topology revision = %d, want 3", result.Revision)
	}

	snap, err := c.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got, want := snap.Groups["living"].Members, []string{"speaker-a", "speaker-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("living members = %v, want %v", got, want)
	}
	if got := snap.Speakers["speaker-a"]; got.ID != "speaker-a" || got.GroupID != "living" || got.Online {
		t.Fatalf("offline assignment for speaker-a = %+v", got)
	}
	if got := snap.Speakers["speaker-b"]; got.ID != "speaker-b" || got.GroupID != "living" || got.Online {
		t.Fatalf("offline assignment for speaker-b = %+v", got)
	}

	_, err = c.Apply(ctx, MultiroomCommand{
		Type: MultiroomCommandReplaceTopology,
		Topology: map[string][]string{
			"living": {"speaker-a"},
			"ghost":  {"speaker-c"},
		},
	})
	if !errors.Is(err, ErrMultiroomNotFound) {
		t.Fatalf("unknown group error = %v, want ErrMultiroomNotFound", err)
	}

	afterFailed, err := c.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot after failed topology: %v", err)
	}
	if afterFailed.Revision != snap.Revision {
		t.Fatalf("failed topology changed revision from %d to %d", snap.Revision, afterFailed.Revision)
	}
	if got, want := afterFailed.Groups["living"].Members, []string{"speaker-a", "speaker-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("failed topology partially mutated members = %v, want %v", got, want)
	}
}

func TestMultiroomCoordinator_RevisionConflictDoesNotMutate(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})

	_, err := c.Apply(ctx, MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "office", Name: "Office"},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}

	_, err = c.Apply(ctx, MultiroomCommand{
		Type:             MultiroomCommandUpdateGroup,
		GroupID:          "office",
		ExpectedRevision: uint64Ptr(0),
		Group:            MultiroomGroupSpec{Name: "Stale Name"},
	})
	if !errors.Is(err, ErrMultiroomRevisionConflict) {
		t.Fatalf("stale update error = %v, want ErrMultiroomRevisionConflict", err)
	}

	snap, err := c.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Revision != 1 {
		t.Fatalf("stale update changed revision to %d, want 1", snap.Revision)
	}
	if got := snap.Groups["office"].Name; got != "Office" {
		t.Fatalf("stale update changed name to %q", got)
	}
}

func TestMultiroomCoordinator_IdempotencyReturnsOriginalResult(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})

	cmd := MultiroomCommand{
		Type:           MultiroomCommandCreateGroup,
		IdempotencyKey: "android-retry-1",
		Group:          MultiroomGroupSpec{ID: "patio", Name: "Patio"},
	}
	first, err := c.Apply(ctx, cmd)
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	second, err := c.Apply(ctx, cmd)
	if err != nil {
		t.Fatalf("retry create: %v", err)
	}
	if second.Revision != first.Revision {
		t.Fatalf("retry revision = %d, want original %d", second.Revision, first.Revision)
	}

	snap, err := c.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Revision != 1 {
		t.Fatalf("retry advanced revision to %d, want 1", snap.Revision)
	}
	if len(snap.Groups) != 2 {
		t.Fatalf("groups = %d, want default + patio", len(snap.Groups))
	}
}

func TestMultiroomCoordinator_RejectsIdempotencyKeyReuseForDifferentCommand(t *testing.T) {
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	_, err := c.Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup, IdempotencyKey: "same-key", Group: MultiroomGroupSpec{ID: "office"},
	})
	if err != nil {
		t.Fatalf("first command: %v", err)
	}
	_, err = c.Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup, IdempotencyKey: "same-key", Group: MultiroomGroupSpec{ID: "kitchen"},
	})
	if !errors.Is(err, ErrMultiroomInvalidCommand) {
		t.Fatalf("reused key error = %v, want ErrMultiroomInvalidCommand", err)
	}
}

func TestMultiroomCoordinator_SubscribeReplaysHistoryAfterRevision(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})

	_, err := c.Apply(ctx, MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "kitchen", Name: "Kitchen"},
	})
	if err != nil {
		t.Fatalf("create kitchen: %v", err)
	}
	_, err = c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandReplaceMembers,
		GroupID: "kitchen",
		Members: []string{"speaker-a"},
	})
	if err != nil {
		t.Fatalf("replace members: %v", err)
	}

	events, err := c.Subscribe(ctx, 0)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	first := receiveMultiroomEvent(t, events)
	second := receiveMultiroomEvent(t, events)
	if first.Revision != 1 || first.Type != MultiroomEventGroupCreated {
		t.Fatalf("first replay event = %+v", first)
	}
	if second.Revision != 2 || second.Type != MultiroomEventTopologyChanged {
		t.Fatalf("second replay event = %+v", second)
	}

	_, err = c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandUpdateGroup,
		GroupID: "kitchen",
		Group:   MultiroomGroupSpec{PlaybackState: "paused"},
	})
	if err != nil {
		t.Fatalf("update playback: %v", err)
	}
	live := receiveMultiroomEvent(t, events)
	if live.Revision != 3 || live.Type != MultiroomEventGroupUpdated {
		t.Fatalf("live event = %+v", live)
	}
}

func TestMultiroomCoordinator_DeleteDefaultAndNonEmptyGroupRejected(t *testing.T) {
	ctx := context.Background()
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})

	_, err := c.Apply(ctx, MultiroomCommand{Type: MultiroomCommandDeleteGroup, GroupID: "default"})
	if !errors.Is(err, ErrMultiroomInvalidCommand) {
		t.Fatalf("delete default error = %v, want ErrMultiroomInvalidCommand", err)
	}

	_, err = c.Apply(ctx, MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "kids", Name: "Kids Room"},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	_, err = c.Apply(ctx, MultiroomCommand{
		Type:    MultiroomCommandReplaceMembers,
		GroupID: "kids",
		Members: []string{"speaker-a"},
	})
	if err != nil {
		t.Fatalf("replace members: %v", err)
	}
	_, err = c.Apply(ctx, MultiroomCommand{Type: MultiroomCommandDeleteGroup, GroupID: "kids"})
	if !errors.Is(err, ErrMultiroomInvalidCommand) {
		t.Fatalf("delete non-empty error = %v, want ErrMultiroomInvalidCommand", err)
	}
}

func TestMultiroomCoordinator_RejectsInvalidPlaybackState(t *testing.T) {
	c := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	_, err := c.Apply(context.Background(), MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "office", PlaybackState: "buffering-forever"},
	})
	if !errors.Is(err, ErrMultiroomInvalidCommand) {
		t.Fatalf("error = %v, want ErrMultiroomInvalidCommand", err)
	}
}

func receiveMultiroomEvent(t *testing.T, events <-chan MultiroomEvent) MultiroomEvent {
	t.Helper()
	select {
	case evt := <-events:
		return evt
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for multiroom event")
		return MultiroomEvent{}
	}
}

func uint64Ptr(v uint64) *uint64 {
	return &v
}

func intPtr(v int) *int {
	return &v
}
