// ABOUTME: Integration tests for topology commands against live group runtimes
// ABOUTME: Verifies offline assignment, atomic moves, and independent sources
package sendspin

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

type seekableRuntimeTestSource struct {
	runtimeTestSource
	positionMS int64
	durationMS int64
	seekErr    error
}

func (s *seekableRuntimeTestSource) SeekMS(positionMS int64) (int64, error) {
	if s.seekErr != nil {
		return s.positionMS, s.seekErr
	}
	if positionMS < 0 {
		positionMS = 0
	}
	if s.durationMS > 0 && positionMS > s.durationMS {
		positionMS = s.durationMS
	}
	s.positionMS = positionMS
	return positionMS, nil
}

func (s *seekableRuntimeTestSource) PositionMS() int64 { return s.positionMS }
func (s *seekableRuntimeTestSource) DurationMS() int64 { return s.durationMS }

type failingMultiroomStore struct{}

func (failingMultiroomStore) Load(context.Context) (MultiroomSnapshot, error) {
	return MultiroomSnapshot{}, nil
}
func (failingMultiroomStore) Save(context.Context, MultiroomSnapshot) error {
	return errors.New("disk full")
}

func TestServerMultiroomAssignsOfflineSpeakerAndMovesLiveRuntime(t *testing.T) {
	defaultSource := &runtimeTestSource{value: 0x100, rate: 48000, channels: 2}
	kitchenSource := &runtimeTestSource{value: 0x200, rate: 48000, channels: 2}
	server, err := NewServer(ServerConfig{
		Source: defaultSource,
		SourceFactory: func(_ context.Context, spec SourceSpec) (AudioSource, error) {
			if spec.URI != "tone:kitchen" {
				t.Fatalf("unexpected source spec: %+v", spec)
			}
			return kitchenSource, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()

	created, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "kitchen", Name: "Kitchen", Source: SourceSpec{URI: "tone:kitchen"}},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandReplaceMembers, GroupID: "kitchen", Members: []string{"speaker-a"},
	})
	if err != nil {
		t.Fatalf("assign offline speaker: %v", err)
	}

	client := newRuntimeTestClient("speaker-a")
	server.clients[client.ID()] = client
	runtime := server.multiroom.connectClient(client)
	client.setGroupID(runtime.group.ID())
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)
	if got := client.GroupID(); got != "kitchen" {
		t.Fatalf("connected group = %q, want kitchen", got)
	}
	beforeMove, _ := server.Multiroom().Snapshot(context.Background())
	eventContext, cancelEvents := context.WithCancel(context.Background())
	defer cancelEvents()
	events, err := server.Multiroom().Subscribe(eventContext, beforeMove.Revision)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	runtime.streamAt(1000, false)
	raw := (<-client.sendChan).([]byte)
	if got := decodeRuntimeTestSample(raw); got != kitchenSource.value {
		t.Fatalf("sample = %#x, want kitchen %#x", got, kitchenSource.value)
	}

	result, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandReplaceMembers, GroupID: created.Snapshot.DefaultGroupID, Members: []string{"speaker-a"},
	})
	if err != nil {
		t.Fatalf("move to default: %v", err)
	}
	if got := result.Snapshot.Speakers["speaker-a"].GroupID; got != created.Snapshot.DefaultGroupID {
		t.Fatalf("snapshot group = %q, want default", got)
	}
	event := receiveMultiroomEvent(t, events)
	if event.Revision != result.Revision || client.GroupID() != created.Snapshot.DefaultGroupID {
		t.Fatalf("topology event arrived before runtime move: event=%+v client_group=%q", event, client.GroupID())
	}
	waitForRuntimeCodec(t, client)

	runtime.streamAt(2000, false)
	if len(client.sendChan) != 0 {
		t.Fatal("old group sent audio after the move committed")
	}
	server.defaultRuntime.streamAt(2000, false)
	raw = (<-client.sendChan).([]byte)
	if got := decodeRuntimeTestSample(raw); got != defaultSource.value {
		t.Fatalf("sample = %#x, want default %#x", got, defaultSource.value)
	}
}

func decodeRuntimeTestSample(chunk []byte) int32 {
	return int32(chunk[9]) | int32(chunk[10])<<8 | int32(chunk[11])<<16
}

func TestServerMultiroomRequiresFactoryForAdditionalGroup(t *testing.T) {
	server, err := NewServer(ServerConfig{Source: NewTestTone(48000, 2)})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "office", Source: SourceSpec{URI: "file:office.flac"}},
	})
	if err != ErrSourceFactoryUnavailable {
		t.Fatalf("error = %v, want ErrSourceFactoryUnavailable", err)
	}
	snapshot, _ := server.Multiroom().Snapshot(context.Background())
	if _, exists := snapshot.Groups["office"]; exists {
		t.Fatal("group was committed even though its source could not be opened")
	}
}

func TestServerMultiroomSeekRebuildsTheWholeGroupAtOnePosition(t *testing.T) {
	defaultSource := &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000}
	var opened []*seekableRuntimeTestSource
	server, err := NewServer(ServerConfig{
		Source: defaultSource,
		SourceFactory: func(_ context.Context, _ SourceSpec) (AudioSource, error) {
			source := &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000}
			opened = append(opened, source)
			return source, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	snapshot, err := server.Multiroom().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	groupID := snapshot.DefaultGroupID

	result, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: groupID, Control: PlaybackControlSeek, PositionMS: int64Pointer(45000),
	})
	if err != nil {
		t.Fatalf("seek: %v", err)
	}
	if len(opened) != 1 || opened[0].PositionMS() != 45000 {
		t.Fatalf("prepared sources = %d, position = %d", len(opened), opened[0].PositionMS())
	}
	if got := result.Snapshot.Groups[groupID].PositionMS; got != 45000 {
		t.Fatalf("snapshot position = %d, want 45000", got)
	}
}

func TestServerMultiroomSeekWhilePausedPreparesResumePosition(t *testing.T) {
	defaultSource := &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000}
	var opened []*seekableRuntimeTestSource
	server, err := NewServer(ServerConfig{
		Source: defaultSource,
		SourceFactory: func(_ context.Context, _ SourceSpec) (AudioSource, error) {
			source := &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000}
			opened = append(opened, source)
			return source, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	snapshot, _ := server.Multiroom().Snapshot(context.Background())
	groupID := snapshot.DefaultGroupID
	if _, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: groupID, Control: PlaybackControlPause,
	}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	result, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: groupID, Control: PlaybackControlSeek, PositionMS: int64Pointer(30000),
	})
	if err != nil {
		t.Fatalf("seek while paused: %v", err)
	}
	if len(opened) != 1 || opened[0].PositionMS() != 30000 {
		t.Fatalf("prepared sources = %d, position = %d", len(opened), opened[0].PositionMS())
	}
	if got := result.Snapshot.Groups[groupID].PlaybackState; got != "paused" {
		t.Fatalf("playback state = %q, want paused", got)
	}
}

func TestServerMultiroomGroupVolumeSendsRedistributedSpeakerCommands(t *testing.T) {
	server, err := NewServer(ServerConfig{Source: NewTestTone(48000, 2)})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	snapshot, err := server.Multiroom().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	groupID := snapshot.DefaultGroupID

	left := newRuntimeTestClient("left")
	right := newRuntimeTestClient("right")
	for _, client := range []*ServerClient{left, right} {
		client.capabilities.SupportedCommands = []string{"volume"}
		server.clients[client.ID()] = client
		server.multiroom.connectClient(client)
		client.setGroupID(server.defaultRuntime.group.ID())
		server.defaultRuntime.group.addClient(client)
	}
	left.volume = 20
	right.volume = 80
	server.multiroom.clientStateChanged(left)
	server.multiroom.clientStateChanged(right)
	drainSendChan(left.sendChan)
	drainSendChan(right.sendChan)

	result, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type:    MultiroomCommandControlPlayback,
		GroupID: groupID,
		Control: PlaybackControlVolume,
		Volume:  intPointer(90),
	})
	if err != nil {
		t.Fatalf("group volume: %v", err)
	}
	if result.Snapshot.Speakers["left"].Volume != 80 || result.Snapshot.Speakers["right"].Volume != 100 {
		t.Fatalf("snapshot volumes = %+v", result.Snapshot.Speakers)
	}
	assertQueuedPlayerCommand(t, left, "volume", 80, false)
	assertQueuedPlayerCommand(t, right, "volume", 100, false)
}

func TestServerMultiroomGroupVolumeRollsBackWhenAnyPlayerRejectsCommand(t *testing.T) {
	server, err := NewServer(ServerConfig{Source: NewTestTone(48000, 2)})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	groupID := server.defaultRuntime.group.ID()

	left := newRuntimeTestClient("left")
	right := newRuntimeTestClient("right")
	for _, client := range []*ServerClient{left, right} {
		client.capabilities.SupportedCommands = []string{"volume"}
		server.clients[client.ID()] = client
		server.multiroom.connectClient(client)
		client.volume = 10
		server.multiroom.clientStateChanged(client)
		drainSendChan(client.sendChan)
	}
	right.sendChan = make(chan interface{}, 1)
	right.sendChan <- protocol.Message{Type: "occupied"}

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: groupID,
		Control: PlaybackControlVolume, Volume: intPointer(50),
	})
	if err == nil {
		t.Fatal("group volume succeeded despite one full client queue")
	}
	snapshot, snapshotErr := server.Multiroom().Snapshot(context.Background())
	if snapshotErr != nil {
		t.Fatalf("Snapshot: %v", snapshotErr)
	}
	if snapshot.Speakers["left"].Volume != 10 || snapshot.Speakers["right"].Volume != 10 || snapshot.Groups[groupID].Volume != 10 {
		t.Fatalf("failed command changed state: %+v", snapshot)
	}
	messages := drainSendChan(left.sendChan)
	volumes := make([]int, 0, 2)
	for _, raw := range messages {
		message, ok := raw.(protocol.Message)
		if !ok || message.Type != "server/command" {
			continue
		}
		payload, ok := message.Payload.(protocol.ServerCommandMessage)
		if ok && payload.Player != nil && payload.Player.Command == "volume" {
			volumes = append(volumes, payload.Player.Volume)
		}
	}
	if !reflect.DeepEqual(volumes, []int{50, 10}) {
		t.Fatalf("left volume command sequence = %v, want apply then compensation", volumes)
	}
}

func assertQueuedPlayerCommand(t *testing.T, client *ServerClient, command string, volume int, mute bool) {
	t.Helper()
	msgs := drainSendChan(client.sendChan)
	if len(msgs) == 0 {
		t.Fatalf("client %s received no command", client.ID())
	}
	var msg protocol.Message
	found := false
	for _, candidate := range msgs {
		typed, ok := candidate.(protocol.Message)
		if ok && typed.Type == "server/command" {
			msg = typed
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("client %s messages = %#v, want server/command", client.ID(), msgs)
	}
	payload, ok := msg.Payload.(protocol.ServerCommandMessage)
	if !ok || payload.Player == nil {
		t.Fatalf("client %s payload = %#v, want player command", client.ID(), msg.Payload)
	}
	if payload.Player.Command != command {
		t.Fatalf("client %s command = %+v, want %s", client.ID(), payload.Player, command)
	}
	switch command {
	case "volume":
		if payload.Player.Volume != volume {
			t.Fatalf("client %s volume = %d, want %d", client.ID(), payload.Player.Volume, volume)
		}
	case "mute":
		if payload.Player.Mute != mute {
			t.Fatalf("client %s mute = %v, want %v", client.ID(), payload.Player.Mute, mute)
		}
	}
}

func TestServerMultiroomFailedSeekClosesPreparedSource(t *testing.T) {
	prepared := &seekableRuntimeTestSource{
		runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2},
		durationMS:        120000,
		seekErr:           errors.New("decoder seek failed"),
	}
	server, err := NewServer(ServerConfig{
		Source: &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000},
		SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
			return prepared, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	snapshot, _ := server.Multiroom().Snapshot(context.Background())
	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: snapshot.DefaultGroupID, Control: PlaybackControlSeek, PositionMS: int64Pointer(10000),
	})
	if err == nil {
		t.Fatal("seek succeeded despite decoder error")
	}
	if !prepared.closed {
		t.Fatal("prepared source was not closed after seek failure")
	}
}

func TestServerMultiroomUnsupportedSeekClosesPreparedSource(t *testing.T) {
	prepared := &runtimeTestSource{rate: 48000, channels: 2}
	server, err := NewServer(ServerConfig{
		Source: &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000},
		SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
			return prepared, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	snapshot, _ := server.Multiroom().Snapshot(context.Background())
	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: snapshot.DefaultGroupID, Control: PlaybackControlSeek, PositionMS: int64Pointer(10000),
	})
	if !errors.Is(err, ErrMultiroomInvalidCommand) {
		t.Fatalf("seek error = %v, want invalid command", err)
	}
	if !prepared.closed {
		t.Fatal("non-seekable prepared source was not closed")
	}
}

func TestServerMultiroomRelativeSeekIdempotentReplayDoesNotMoveAgain(t *testing.T) {
	defaultSource := &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000, positionMS: 30000}
	server, err := NewServer(ServerConfig{
		Source: defaultSource,
		SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
			return &seekableRuntimeTestSource{runtimeTestSource: runtimeTestSource{rate: 48000, channels: 2}, durationMS: 120000}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	snapshot, _ := server.Multiroom().Snapshot(context.Background())
	cmd := MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: snapshot.DefaultGroupID, Control: PlaybackControlSeekRelative,
		PositionMS: int64Pointer(10000), IdempotencyKey: "relative-once",
	}
	first, err := server.Multiroom().Apply(context.Background(), cmd)
	if err != nil {
		t.Fatalf("first seek: %v", err)
	}
	second, err := server.Multiroom().Apply(context.Background(), cmd)
	if err != nil {
		t.Fatalf("replay seek: %v", err)
	}
	if !second.IdempotentReplay || second.Revision != first.Revision {
		t.Fatalf("replay = %+v, first revision = %d", second, first.Revision)
	}
	if got := second.Snapshot.Groups[snapshot.DefaultGroupID].PositionMS; got != 40000 {
		t.Fatalf("replayed position = %d, want 40000", got)
	}
}

func int64Pointer(value int64) *int64 { return &value }

func intPointer(value int) *int { return &value }

func TestNewServerRestoresPersistedGroupsAndAssignments(t *testing.T) {
	store := NewJSONMultiroomStore(filepath.Join(t.TempDir(), "multiroom.json"))
	persisted := MultiroomSnapshot{
		Revision: 7, DefaultGroupID: "stable-default",
		Groups: map[string]MultiroomGroupSnapshot{
			"stable-default": {ID: "stable-default", Name: "Everywhere", Source: SourceSpec{URI: "tone:persisted"}, PlaybackState: "playing", Members: []string{}},
			"kitchen":        {ID: "kitchen", Name: "Kitchen", Source: SourceSpec{URI: "tone:kitchen"}, PlaybackState: "paused", Members: []string{"speaker-a"}},
		},
		Speakers: map[string]MultiroomSpeakerSnapshot{
			"speaker-a": {ID: "speaker-a", GroupID: "kitchen", Name: "Kitchen speaker"},
		},
	}
	if err := store.Save(context.Background(), persisted); err != nil {
		t.Fatalf("seed store: %v", err)
	}
	configuredSource := &runtimeTestSource{value: 1, rate: 48000, channels: 2}
	server, err := NewServer(ServerConfig{
		Source:         configuredSource,
		SourceSpec:     SourceSpec{URI: "tone:cli"},
		MultiroomStore: store,
		SourceFactory: func(_ context.Context, spec SourceSpec) (AudioSource, error) {
			value := int32(2)
			if spec.URI == "tone:persisted" {
				value = 3
			}
			return &runtimeTestSource{value: value, rate: 48000, channels: 2}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, runtime := range server.runtimes {
			_ = runtime.Close()
		}
	}()
	if got := server.Group().ID(); got != "stable-default" {
		t.Fatalf("default group id = %q", got)
	}
	if got := server.defaultRuntime.source.(*runtimeTestSource).value; got != 3 {
		t.Fatalf("restored default source value = %d, want persisted source 3", got)
	}
	if !configuredSource.closed {
		t.Fatal("unused configured default source was not closed")
	}
	snapshot, err := server.Multiroom().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snapshot.Revision != 7 || snapshot.Speakers["speaker-a"].GroupID != "kitchen" || snapshot.Groups["kitchen"].PlaybackState != "paused" {
		t.Fatalf("restored snapshot = %+v", snapshot)
	}
}

func TestServerMultiroomSpeakerSnapshotIncludesCalibrationFields(t *testing.T) {
	server, err := NewServer(ServerConfig{Source: &runtimeTestSource{rate: 48000, channels: 2}})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()

	client := newRuntimeTestClient("speaker-a")
	client.capabilities.BufferCapacity = 2_000_000
	client.capabilities.SupportedCommands = []string{"volume", "mute", "set_static_delay"}
	client.staticDelayMS = 125
	server.multiroom.connectClient(client)

	snapshot, err := server.Multiroom().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot after connect: %v", err)
	}
	speaker := snapshot.Speakers["speaker-a"]
	if speaker.StaticDelayMS != 125 || speaker.BufferCapacityBytes != 2_000_000 {
		t.Fatalf("speaker snapshot after connect = %+v, want calibration fields", speaker)
	}
	if got := strings.Join(speaker.SupportedCommands, ","); got != "volume,mute,set_static_delay" {
		t.Fatalf("speaker supported commands after connect = %q", got)
	}

	client.mu.Lock()
	client.staticDelayMS = 375
	client.supportedCommands = []string{"set_static_delay"}
	client.mu.Unlock()
	server.multiroom.clientStateChanged(client)

	snapshot, err = server.Multiroom().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot after state change: %v", err)
	}
	speaker = snapshot.Speakers["speaker-a"]
	if speaker.StaticDelayMS != 375 {
		t.Fatalf("speaker static delay after state change = %+v, want 375", speaker)
	}
	if got := strings.Join(speaker.SupportedCommands, ","); got != "volume,mute,set_static_delay" {
		t.Fatalf("speaker supported commands after state change = %q, want hello and state capabilities merged", got)
	}
}

func TestServerClientStateUpdatesSpeakerCalibrationFields(t *testing.T) {
	server, err := NewServer(ServerConfig{Source: &runtimeTestSource{rate: 48000, channels: 2}})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()

	client := newRuntimeTestClient("speaker-a")
	client.capabilities.SupportedCommands = []string{"volume", "mute"}
	server.clients[client.ID()] = client
	server.multiroom.connectClient(client)

	server.handleClientState(client, protocol.ClientStateMessage{
		Player: &protocol.PlayerState{
			State:             "synchronized",
			Volume:            81,
			Muted:             true,
			StaticDelayMS:     intPointer(415),
			SupportedCommands: []string{"set_static_delay"},
		},
	})

	snapshot, err := server.Multiroom().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	speaker := snapshot.Speakers["speaker-a"]
	if speaker.StaticDelayMS != 415 || speaker.Volume != 81 || !speaker.Muted {
		t.Fatalf("speaker snapshot after client/state = %+v, want reported state", speaker)
	}
	if got := strings.Join(speaker.SupportedCommands, ","); got != "volume,mute,set_static_delay" {
		t.Fatalf("speaker supported_commands after client/state = %q, want hello and state capabilities merged", got)
	}

	server.handleClientState(client, protocol.ClientStateMessage{Player: &protocol.PlayerState{
		State: "synchronized", SupportedCommands: []string{"volume", "mute"},
	}})
	snapshot, err = server.Multiroom().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot after withdrawal: %v", err)
	}
	if got := strings.Join(snapshot.Speakers["speaker-a"].SupportedCommands, ","); got != "volume,mute" {
		t.Fatalf("speaker supported_commands after withdrawal = %q, want hello commands only", got)
	}
}

func TestSendSpeakerCommandReflectsPlayerAndGroupState(t *testing.T) {
	store := NewJSONMultiroomStore(filepath.Join(t.TempDir(), "multiroom.json"))
	server, err := NewServer(ServerConfig{Source: &runtimeTestSource{rate: 48000, channels: 2}, MultiroomStore: store})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()

	client := newRuntimeTestClient("speaker-a")
	client.capabilities.SupportedCommands = []string{"volume", "mute"}
	server.clients[client.ID()] = client
	server.multiroom.connectClient(client)

	if err := server.multiroom.SendSpeakerCommand(context.Background(), "speaker-a", protocol.PlayerCommand{Command: "volume", Volume: 37}); err != nil {
		t.Fatalf("volume command: %v", err)
	}
	snapshot, err := server.Multiroom().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got := snapshot.Speakers["speaker-a"].Volume; got != 37 {
		t.Fatalf("speaker volume = %d, want 37", got)
	}
	if got := snapshot.Groups[snapshot.DefaultGroupID].Volume; got != 37 {
		t.Fatalf("group volume = %d, want aggregate 37", got)
	}
	persisted, err := store.Load(context.Background())
	if err != nil {
		t.Fatalf("Load persisted state: %v", err)
	}
	if persisted.Revision != snapshot.Revision || persisted.Speakers["speaker-a"].Volume != 37 {
		t.Fatalf("persisted state = %+v, want revision %d and volume 37", persisted, snapshot.Revision)
	}
}

func TestSendSpeakerCommandCompensatesDeviceWhenPersistenceFails(t *testing.T) {
	server, err := NewServer(ServerConfig{Source: &runtimeTestSource{rate: 48000, channels: 2}, MultiroomStore: failingMultiroomStore{}})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	client := newRuntimeTestClient("speaker-a")
	client.capabilities.SupportedCommands = []string{"volume"}
	server.clients[client.ID()] = client
	server.multiroom.connectClient(client)
	drainSendChan(client.sendChan)

	err = server.multiroom.SendSpeakerCommand(context.Background(), client.ID(), protocol.PlayerCommand{Command: "volume", Volume: 37})
	if err == nil {
		t.Fatal("volume command succeeded despite persistence failure")
	}
	messages := drainSendChan(client.sendChan)
	volumes := []int{}
	for _, raw := range messages {
		message, ok := raw.(protocol.Message)
		if !ok || message.Type != "server/command" {
			continue
		}
		payload, ok := message.Payload.(protocol.ServerCommandMessage)
		if ok && payload.Player != nil && payload.Player.Command == "volume" {
			volumes = append(volumes, payload.Player.Volume)
		}
	}
	if !reflect.DeepEqual(volumes, []int{37, 0}) {
		t.Fatalf("device volume sequence = %v, want command then compensation", volumes)
	}
	snapshot, snapshotErr := server.Multiroom().Snapshot(context.Background())
	if snapshotErr != nil {
		t.Fatalf("Snapshot: %v", snapshotErr)
	}
	if snapshot.Speakers[client.ID()].Volume != 0 {
		t.Fatalf("snapshot volume = %d, want unchanged 0", snapshot.Speakers[client.ID()].Volume)
	}
}

func TestSwitchSpeakerGroupCyclesPlayerThroughSoloAndPlayingGroup(t *testing.T) {
	server, err := NewServer(ServerConfig{
		Source: NewTestTone(48000, 2),
		SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
			return NewTestTone(48000, 2), nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()

	client := newRuntimeTestClient("speaker-a")
	server.clients[client.ID()] = client
	runtime := server.multiroom.connectClient(client)
	client.setGroupID(runtime.group.ID())
	runtime.group.addClient(client)
	defaultID := runtime.group.ID()

	result, err := server.multiroom.SwitchSpeakerGroup(context.Background(), client.ID())
	if err != nil {
		t.Fatalf("switch to solo: %v", err)
	}
	if got := result.Snapshot.Speakers[client.ID()].GroupID; got != "solo:"+client.ID() {
		t.Fatalf("group after first switch = %q, want solo", got)
	}
	result, err = server.multiroom.SwitchSpeakerGroup(context.Background(), client.ID())
	if err != nil {
		t.Fatalf("switch to playing group: %v", err)
	}
	if got := result.Snapshot.Speakers[client.ID()].GroupID; got != defaultID {
		t.Fatalf("group after second switch = %q, want %q", got, defaultID)
	}
}

func TestSwitchSpeakerGroupKeepsStableCycleAcrossMembershipChanges(t *testing.T) {
	store := NewJSONMultiroomStore(filepath.Join(t.TempDir(), "multiroom.json"))
	server, err := NewServer(ServerConfig{
		Source:         NewTestTone(48000, 2),
		MultiroomStore: store,
		SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
			return NewTestTone(48000, 2), nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, runtime := range server.runtimes {
			runtime.Close()
		}
	}()

	client := newRuntimeTestClient("speaker-a")
	server.clients[client.ID()] = client
	runtime := server.multiroom.connectClient(client)
	client.setGroupID(runtime.group.ID())
	defaultID := runtime.group.ID()

	commands := []MultiroomCommand{
		{Type: MultiroomCommandReplaceMembers, GroupID: defaultID, Members: []string{client.ID(), "peer-a"}},
		{Type: MultiroomCommandCreateGroup, Group: MultiroomGroupSpec{ID: "room-b", Name: "Room B", PlaybackState: "playing"}},
		{Type: MultiroomCommandReplaceMembers, GroupID: "room-b", Members: []string{"peer-b"}},
		{Type: MultiroomCommandCreateGroup, Group: MultiroomGroupSpec{ID: "room-c", Name: "Room C", PlaybackState: "playing"}},
		{Type: MultiroomCommandReplaceMembers, GroupID: "room-c", Members: []string{"peer-c"}},
	}
	for _, command := range commands {
		if _, err := server.multiroom.Apply(context.Background(), command); err != nil {
			t.Fatalf("prepare topology with %+v: %v", command, err)
		}
	}

	visited := make(map[string]bool)
	for i := 0; i < 3; i++ {
		result, err := server.multiroom.SwitchSpeakerGroup(context.Background(), client.ID())
		if err != nil {
			t.Fatalf("switch %d: %v", i+1, err)
		}
		groupID := result.Snapshot.Speakers[client.ID()].GroupID
		if visited[groupID] {
			t.Fatalf("cycle repeated %q before visiting every target: %+v", groupID, visited)
		}
		visited[groupID] = true
	}
	for _, groupID := range []string{"room-b", "room-c", "solo:" + client.ID()} {
		if !visited[groupID] {
			t.Fatalf("stable cycle did not visit %q: %+v", groupID, visited)
		}
	}
	result, err := server.multiroom.SwitchSpeakerGroup(context.Background(), client.ID())
	if err != nil {
		t.Fatalf("switch back to default: %v", err)
	}
	if got := result.Snapshot.Speakers[client.ID()].GroupID; got != defaultID {
		t.Fatalf("group after full cycle = %q, want %q", got, defaultID)
	}
	persisted, err := store.Load(context.Background())
	if err != nil {
		t.Fatalf("Load persisted cycle: %v", err)
	}
	if _, ok := persisted.SwitchCycles[client.ID()]; !ok {
		t.Fatalf("persisted snapshot lost switch cycle: %+v", persisted.SwitchCycles)
	}
}

func TestSwitchSpeakerGroupPrioritizesActualMultiClientGroup(t *testing.T) {
	server, err := NewServer(ServerConfig{
		Source: NewTestTone(48000, 2),
		SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
			return NewTestTone(48000, 2), nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, runtime := range server.runtimes {
			runtime.Close()
		}
	}()
	client := newRuntimeTestClient("speaker-a")
	server.clients[client.ID()] = client
	server.multiroom.connectClient(client)

	commands := []MultiroomCommand{
		{Type: MultiroomCommandCreateGroup, Group: MultiroomGroupSpec{ID: "z-current", PlaybackState: "playing"}},
		{Type: MultiroomCommandReplaceMembers, GroupID: "z-current", Members: []string{client.ID(), "peer-a"}},
		{Type: MultiroomCommandCreateGroup, Group: MultiroomGroupSpec{ID: "a-single", PlaybackState: "playing"}},
		{Type: MultiroomCommandReplaceMembers, GroupID: "a-single", Members: []string{"peer-b"}},
	}
	for _, command := range commands {
		if _, err := server.multiroom.Apply(context.Background(), command); err != nil {
			t.Fatalf("prepare topology with %+v: %v", command, err)
		}
	}
	result, err := server.multiroom.SwitchSpeakerGroup(context.Background(), client.ID())
	if err != nil {
		t.Fatalf("SwitchSpeakerGroup: %v", err)
	}
	if got := result.Snapshot.Speakers[client.ID()].GroupID; got != "a-single" {
		t.Fatalf("first target = %q, want single group after current multi-client group", got)
	}
}

func TestSwitchAndUnavailableRollbackHiddenStateWithFailedPersistence(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(*serverMultiroomCoordinator, string) error
	}{
		{name: "switch", run: func(coordinator *serverMultiroomCoordinator, speakerID string) error {
			_, err := coordinator.SwitchSpeakerGroup(context.Background(), speakerID)
			return err
		}},
		{name: "unavailable", run: func(coordinator *serverMultiroomCoordinator, speakerID string) error {
			return coordinator.MarkSpeakerUnavailable(context.Background(), speakerID)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, err := NewServer(ServerConfig{
				Source: NewTestTone(48000, 2), MultiroomStore: failingMultiroomStore{},
				SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
					return NewTestTone(48000, 2), nil
				},
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			defer server.defaultRuntime.Close()
			client := newRuntimeTestClient("speaker-a")
			server.clients[client.ID()] = client
			server.multiroom.connectClient(client)

			if err := test.run(server.multiroom, client.ID()); err == nil {
				t.Fatal("operation succeeded despite persistence failure")
			}
			snapshot, err := server.multiroom.Snapshot(context.Background())
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if _, exists := snapshot.Groups["solo:"+client.ID()]; exists {
				t.Fatalf("failed operation left solo group behind: %+v", snapshot.Groups)
			}
			if _, exists := snapshot.PreviousGroups[client.ID()]; exists {
				t.Fatalf("failed operation left previous group behind: %+v", snapshot.PreviousGroups)
			}
			if _, exists := snapshot.SwitchCycles[client.ID()]; exists {
				t.Fatalf("failed operation left switch cycle behind: %+v", snapshot.SwitchCycles)
			}
		})
	}
}

func TestConcurrentSwitchSpeakerGroupIsLinearizable(t *testing.T) {
	server, err := NewServer(ServerConfig{
		Source: NewTestTone(48000, 2),
		SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
			return NewTestTone(48000, 2), nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, runtime := range server.runtimes {
			runtime.Close()
		}
	}()
	client := newRuntimeTestClient("speaker-a")
	server.clients[client.ID()] = client
	runtime := server.multiroom.connectClient(client)
	defaultID := runtime.group.ID()

	errors := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := server.multiroom.SwitchSpeakerGroup(context.Background(), client.ID())
			errors <- err
		}()
	}
	for range 2 {
		if err := <-errors; err != nil {
			t.Fatalf("concurrent switch: %v", err)
		}
	}
	snapshot, err := server.multiroom.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got := snapshot.Speakers[client.ID()].GroupID; got != defaultID {
		t.Fatalf("group after two serialized switches = %q, want %q", got, defaultID)
	}
}

func TestSwitchControllerOnlyWithNoTargetReturnsInvalid(t *testing.T) {
	server, err := NewServer(ServerConfig{Source: NewTestTone(48000, 2)})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	client := newRuntimeTestClient("controller-a")
	client.roles = []string{"controller@v1"}
	client.capabilities = nil
	server.clients[client.ID()] = client
	server.multiroom.connectClient(client)

	if _, err := server.multiroom.SwitchSpeakerGroup(context.Background(), client.ID()); !errors.Is(err, ErrMultiroomInvalidCommand) {
		t.Fatalf("SwitchSpeakerGroup error = %v, want ErrMultiroomInvalidCommand", err)
	}
	snapshot, err := server.multiroom.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if _, exists := snapshot.SwitchCycles[client.ID()]; exists {
		t.Fatalf("failed no-op switch left cycle behind: %+v", snapshot.SwitchCycles)
	}
}

func TestUnavailablePlayerMovesToSoloAndSwitchReturnsToPreviousGroup(t *testing.T) {
	server, err := NewServer(ServerConfig{
		Source: NewTestTone(48000, 2),
		SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
			return NewTestTone(48000, 2), nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	client := newRuntimeTestClient("speaker-a")
	server.clients[client.ID()] = client
	runtime := server.multiroom.connectClient(client)
	client.setGroupID(runtime.group.ID())
	runtime.group.addClient(client)

	if _, err := server.multiroom.Apply(context.Background(), MultiroomCommand{
		Type:  MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "kitchen", Name: "Kitchen", PlaybackState: "playing"},
	}); err != nil {
		t.Fatalf("create kitchen: %v", err)
	}
	if _, err := server.multiroom.Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandReplaceMembers, GroupID: "kitchen", Members: []string{client.ID()},
	}); err != nil {
		t.Fatalf("move to kitchen: %v", err)
	}
	available := false
	server.handleClientState(client, protocol.ClientStateMessage{
		Available: &available,
		Player:    &protocol.PlayerState{State: "synchronized", Volume: 42},
	})
	snapshot, err := server.Multiroom().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot unavailable: %v", err)
	}
	if got := snapshot.Speakers[client.ID()].GroupID; got != "solo:"+client.ID() {
		t.Fatalf("unavailable group = %q, want solo", got)
	}
	if got := snapshot.Speakers[client.ID()].State; got != "external_source" {
		t.Fatalf("unavailable state = %q, want external_source", got)
	}
	available = true
	server.handleClientState(client, protocol.ClientStateMessage{Available: &available})
	result, err := server.multiroom.SwitchSpeakerGroup(context.Background(), client.ID())
	if err != nil {
		t.Fatalf("switch to previous: %v", err)
	}
	if got := result.Snapshot.Speakers[client.ID()].GroupID; got != "kitchen" {
		t.Fatalf("group after switch = %q, want previous kitchen", got)
	}
}

func TestServerMultiroomPersistenceFailureLeavesStateAndRuntimeUnchanged(t *testing.T) {
	prepared := &runtimeTestSource{rate: 48000, channels: 2}
	server, err := NewServer(ServerConfig{
		Source:         &runtimeTestSource{rate: 48000, channels: 2},
		MultiroomStore: failingMultiroomStore{},
		SourceFactory: func(context.Context, SourceSpec) (AudioSource, error) {
			return prepared, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer server.defaultRuntime.Close()
	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup, Group: MultiroomGroupSpec{ID: "office", Source: SourceSpec{URI: "tone:office"}},
	})
	if err == nil {
		t.Fatal("create group succeeded despite persistence failure")
	}
	snapshot, _ := server.Multiroom().Snapshot(context.Background())
	if _, exists := snapshot.Groups["office"]; exists {
		t.Fatal("failed command changed coordinator state")
	}
	if _, exists := server.runtimes["office"]; exists {
		t.Fatal("failed command created a runtime")
	}
	if !prepared.closed {
		t.Fatal("prepared source was leaked after persistence failure")
	}
}

func TestServerMultiroomPlaylistNextReplacesSourceForAllMembers(t *testing.T) {
	defaultSource := &runtimeTestSource{value: 1, rate: 48000, channels: 2}
	opened := make([]SourceSpec, 0, 2)
	server, err := NewServer(ServerConfig{
		Source: defaultSource,
		SourceFactory: func(_ context.Context, spec SourceSpec) (AudioSource, error) {
			opened = append(opened, spec)
			value := int32(0x100)
			if spec.URI == "two.mp3" {
				value = 0x200
			}
			return &runtimeTestSource{value: value, rate: 48000, channels: 2}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, runtime := range server.runtimes {
			_ = runtime.Close()
		}
	}()

	created, err := server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "music", Playlist: &PlaylistSpec{
			Tracks: []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}}, Repeat: "all",
		}},
	})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	if got := opened[0]; got.URI != "one.mp3" || !got.SinglePass {
		t.Fatalf("initial source spec = %+v", got)
	}

	client := newRuntimeTestClient("speaker-a")
	server.clients[client.ID()] = client
	runtime := server.multiroom.connectClient(client)
	client.setGroupID(runtime.group.ID())
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)
	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandReplaceMembers, GroupID: "music", Members: []string{client.ID()},
	})
	if err != nil {
		t.Fatalf("assign member: %v", err)
	}
	waitForRuntimeCodec(t, client)

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: PlaybackControlNext,
	})
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	openedTwo := 0
	for _, spec := range opened {
		if spec.URI == "two.mp3" && spec.SinglePass {
			openedTwo++
		}
	}
	if openedTwo < 2 {
		t.Fatalf("next did not reopen two.mp3 for explicit hard restart, opened = %+v", opened)
	}
	if client.GroupID() != "music" {
		t.Fatalf("client group = %q, want music", client.GroupID())
	}
	waitForRuntimeCodec(t, client)
	server.runtimes["music"].streamAt(1000, false)
	raw := (<-client.sendChan).([]byte)
	if got := decodeRuntimeTestSample(raw); got != 0x200 {
		t.Fatalf("sample after next = %#x, want %#x", got, 0x200)
	}
	if created.Snapshot.Groups["music"].Playlist.CurrentIndex != 0 {
		t.Fatalf("created playlist changed unexpectedly: %+v", created.Snapshot.Groups["music"])
	}
}

func TestServerMultiroomManualNextSuppressesImmediateCrossfade(t *testing.T) {
	defaultSource := &runtimeTestSource{rate: 1000, channels: 1}
	opened := make(map[string][]*seekableRuntimeTestSource)
	server, err := NewServer(ServerConfig{
		Source: defaultSource,
		SourceFactory: func(_ context.Context, spec SourceSpec) (AudioSource, error) {
			value := int32(0x100)
			if spec.URI == "two.mp3" {
				value = 0x200
			}
			if spec.URI == "three.mp3" {
				value = 0x300
			}
			source := &seekableRuntimeTestSource{
				runtimeTestSource: runtimeTestSource{value: value, rate: 1000, channels: 1},
				durationMS:        100,
			}
			if spec.URI == "two.mp3" && len(opened["two.mp3"]) > 0 {
				source.positionMS = 90
			}
			opened[spec.URI] = append(opened[spec.URI], source)
			return source, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, runtime := range server.runtimes {
			_ = runtime.Close()
		}
	}()

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "music", Playlist: &PlaylistSpec{
			Tracks: []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}, {URI: "three.mp3"}}, Repeat: "all",
		}, DSP: &DSPSpec{CrossfadeMS: 20}},
	})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}

	client := newRuntimeTestClient("speaker-a")
	client.capabilities.SupportedFormats[0].SampleRate = 1000
	client.capabilities.SupportedFormats[0].Channels = 1
	server.clients[client.ID()] = client
	runtime := server.multiroom.connectClient(client)
	client.setGroupID(runtime.group.ID())
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)
	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandReplaceMembers, GroupID: "music", Members: []string{client.ID()},
	})
	if err != nil {
		t.Fatalf("assign member: %v", err)
	}
	waitForRuntimeCodec(t, client)

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: PlaybackControlNext,
	})
	if err != nil {
		t.Fatalf("manual next: %v", err)
	}
	waitForRuntimeCodec(t, client)
	if len(opened["three.mp3"]) == 0 {
		t.Fatal("manual next did not preload the following track")
	}
	preloadedThree := opened["three.mp3"][0]

	server.runtimes["music"].streamAt(1000, false)

	raw := (<-client.sendChan).([]byte)
	if got := decodeRuntimeTestSample(raw); got != 0x200 {
		t.Fatalf("sample after manual next = %#x, want current-only %#x", got, 0x200)
	}
	if preloadedThree.PositionMS() != 0 {
		t.Fatalf("manual next immediately consumed following preload via crossfade: %dms", preloadedThree.PositionMS())
	}
}

func TestServerMultiroomTrackEndedConsumesCompatiblePreloadWithoutRestartingStream(t *testing.T) {
	defaultSource := &runtimeTestSource{rate: 48000, channels: 2}
	opened := make(map[string][]*runtimeTestSource)
	server, err := NewServer(ServerConfig{
		Source: defaultSource,
		SourceFactory: func(_ context.Context, spec SourceSpec) (AudioSource, error) {
			source := &runtimeTestSource{rate: 48000, channels: 2}
			opened[spec.URI] = append(opened[spec.URI], source)
			return source, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, runtime := range server.runtimes {
			_ = runtime.Close()
		}
	}()

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "music", Playlist: &PlaylistSpec{
			Tracks: []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}}, Repeat: "all",
		}},
	})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	if len(opened["one.mp3"]) != 1 || len(opened["two.mp3"]) != 1 {
		t.Fatalf("opened sources after create = %+v, want one current and one preload", opened)
	}
	current := opened["one.mp3"][0]
	preloaded := opened["two.mp3"][0]

	client := newRuntimeTestMetadataClient("speaker-a")
	server.clients[client.ID()] = client
	runtime := server.multiroom.connectClient(client)
	client.setGroupID(runtime.group.ID())
	runtime.group.addClient(client)
	waitForRuntimeCodec(t, client)
	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandReplaceMembers, GroupID: "music", Members: []string{client.ID()},
	})
	if err != nil {
		t.Fatalf("assign member: %v", err)
	}
	waitForRuntimeCodec(t, client)

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: PlaybackControlTrackEnded,
	})
	if err != nil {
		t.Fatalf("track ended: %v", err)
	}
	if !current.isClosed() {
		t.Fatal("previous current source was not closed after consuming preload")
	}
	if preloaded.isClosed() {
		t.Fatal("preloaded source was closed instead of becoming active")
	}
	if len(opened["two.mp3"]) != 1 {
		t.Fatalf("track ended opened two.mp3 %d times, want only the existing preload", len(opened["two.mp3"]))
	}
	for len(client.sendChan) > 0 {
		raw := <-client.sendChan
		msg, ok := raw.(protocol.Message)
		if !ok {
			continue
		}
		switch msg.Type {
		case "stream/start", "stream/end", "stream/clear":
			t.Fatalf("compatible track-ended preload swap sent %s", msg.Type)
		}
	}
}

func TestServerMultiroomTrackEndedRestoresReservedPreloadWhenPersistenceFails(t *testing.T) {
	defaultSource := &runtimeTestSource{rate: 48000, channels: 2}
	opened := make(map[string][]*runtimeTestSource)
	server, err := NewServer(ServerConfig{
		Source: defaultSource,
		SourceFactory: func(_ context.Context, spec SourceSpec) (AudioSource, error) {
			source := &runtimeTestSource{rate: 48000, channels: 2}
			opened[spec.URI] = append(opened[spec.URI], source)
			return source, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, runtime := range server.runtimes {
			_ = runtime.Close()
		}
	}()

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "music", Playlist: &PlaylistSpec{
			Tracks: []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}}, Repeat: "all",
		}},
	})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	current := opened["one.mp3"][0]
	preloaded := opened["two.mp3"][0]
	server.multiroom.store = failingMultiroomStore{}

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: PlaybackControlTrackEnded,
	})
	if err == nil || !strings.Contains(err.Error(), "persist multiroom state") {
		t.Fatalf("track ended error = %v, want persistence failure", err)
	}
	if current.isClosed() {
		t.Fatal("active source changed despite persistence failure")
	}
	if preloaded.isClosed() || !server.runtimes["music"].hasPreloadedSource(SourceSpec{URI: "two.mp3", SinglePass: true}) {
		t.Fatal("reserved preload was not restored after persistence failure")
	}
	snapshot, snapshotErr := server.Multiroom().Snapshot(context.Background())
	if snapshotErr != nil {
		t.Fatalf("snapshot: %v", snapshotErr)
	}
	if got := snapshot.Groups["music"].Playlist.CurrentIndex; got != 0 {
		t.Fatalf("playlist index = %d, want 0 after failed persistence", got)
	}
}

func TestNextPreloadSourceSpecHonorsRepeatBoundaries(t *testing.T) {
	tracks := []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}}
	tests := []struct {
		name     string
		playlist *PlaylistSpec
		wantURI  string
		wantOK   bool
	}{
		{
			name:     "repeat off middle preloads next",
			playlist: &PlaylistSpec{Tracks: tracks, CurrentIndex: 0, Repeat: "off"},
			wantURI:  "two.mp3",
			wantOK:   true,
		},
		{
			name:     "repeat off final track has no preload",
			playlist: &PlaylistSpec{Tracks: tracks, CurrentIndex: 1, Repeat: "off"},
			wantOK:   false,
		},
		{
			name:     "repeat all wraps to first",
			playlist: &PlaylistSpec{Tracks: tracks, CurrentIndex: 1, Repeat: "all"},
			wantURI:  "one.mp3",
			wantOK:   true,
		},
		{
			name:     "repeat one preloads current",
			playlist: &PlaylistSpec{Tracks: tracks, CurrentIndex: 1, Repeat: "one"},
			wantURI:  "two.mp3",
			wantOK:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := nextPreloadSourceSpec(tt.playlist, "playing")
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if got.URI != tt.wantURI || !got.SinglePass {
				t.Fatalf("preload source = %+v, want uri %q single-pass", got, tt.wantURI)
			}
		})
	}
}

func TestServerMultiroomRepeatAndShuffleUpdateControllerRole(t *testing.T) {
	server, err := NewServer(ServerConfig{
		Source: &runtimeTestSource{rate: 48000, channels: 2},
		SourceFactory: func(_ context.Context, spec SourceSpec) (AudioSource, error) {
			return &runtimeTestSource{rate: 48000, channels: 2}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		for _, runtime := range server.runtimes {
			_ = runtime.Close()
		}
	}()
	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandCreateGroup,
		Group: MultiroomGroupSpec{ID: "music", Playlist: &PlaylistSpec{
			Tracks: []SourceSpec{{URI: "one.mp3"}, {URI: "two.mp3"}},
		}},
	})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	controller := server.runtimes["music"].group.GetRole("controller").(*ControllerGroupRole)

	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: PlaybackControlRepeatAll,
	})
	if err != nil {
		t.Fatalf("repeat all: %v", err)
	}
	_, err = server.Multiroom().Apply(context.Background(), MultiroomCommand{
		Type: MultiroomCommandControlPlayback, GroupID: "music", Control: PlaybackControlShuffle,
	})
	if err != nil {
		t.Fatalf("shuffle: %v", err)
	}
	if controller.Repeat() != "all" || !controller.Shuffle() {
		t.Fatalf("controller state repeat=%q shuffle=%v", controller.Repeat(), controller.Shuffle())
	}
}
