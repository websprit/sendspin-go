// ABOUTME: Multiroom topology coordinator for Android/server control surfaces
// ABOUTME: Serializes group membership, revisioning, idempotency, and events
package sendspin

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

var (
	ErrMultiroomInvalidCommand   = errors.New("multiroom invalid command")
	ErrMultiroomNotFound         = errors.New("multiroom not found")
	ErrMultiroomAlreadyExists    = errors.New("multiroom already exists")
	ErrMultiroomRevisionConflict = errors.New("multiroom revision conflict")
)

type MultiroomCommandType string

const (
	MultiroomCommandCreateGroup           MultiroomCommandType = "group.create"
	MultiroomCommandUpdateGroup           MultiroomCommandType = "group.update"
	MultiroomCommandDeleteGroup           MultiroomCommandType = "group.delete"
	MultiroomCommandReplaceMembers        MultiroomCommandType = "members.replace"
	MultiroomCommandReplaceTopology       MultiroomCommandType = "topology.replace"
	MultiroomCommandControlPlayback       MultiroomCommandType = "playback.control"
	MultiroomCommandQueue                 MultiroomCommandType = "queue.command"
	MultiroomCommandSavePlaylist          MultiroomCommandType = "playlist.save"
	MultiroomCommandDeletePlaylist        MultiroomCommandType = "playlist.delete"
	MultiroomCommandSetSpeakerChannelRole MultiroomCommandType = "speaker.channel_role"
	multiroomCommandEnsureMembers         MultiroomCommandType = "internal.members.ensure"
)

type MultiroomEventType string

const (
	MultiroomEventGroupCreated    MultiroomEventType = "group.created"
	MultiroomEventGroupUpdated    MultiroomEventType = "group.updated"
	MultiroomEventGroupDeleted    MultiroomEventType = "group.deleted"
	MultiroomEventTopologyChanged MultiroomEventType = "topology.changed"
	MultiroomEventSpeakerUpdated  MultiroomEventType = "speaker.updated"
	MultiroomEventQueueUpdated    MultiroomEventType = "queue.updated"
	MultiroomEventPlaylistSaved   MultiroomEventType = "playlist.saved"
	MultiroomEventPlaylistDeleted MultiroomEventType = "playlist.deleted"
)

type MultiroomCoordinator interface {
	Snapshot(context.Context) (MultiroomSnapshot, error)
	Apply(context.Context, MultiroomCommand) (MultiroomResult, error)
	Subscribe(context.Context, uint64) (<-chan MultiroomEvent, error)
}

type MultiroomConfig struct {
	DefaultGroupID   string
	DefaultGroupName string
	HistoryLimit     int
}

type SourceSpec struct {
	Kind       string `json:"kind,omitempty"`
	URI        string `json:"uri,omitempty"`
	SinglePass bool   `json:"-"`
}

type PlaylistSpec struct {
	Tracks       []SourceSpec `json:"tracks"`
	CurrentIndex int          `json:"current_index"`
	Repeat       string       `json:"repeat,omitempty"`
	Shuffle      bool         `json:"shuffle,omitempty"`
	ShuffleOrder []int        `json:"shuffle_order,omitempty"`
	ShufflePos   int          `json:"shuffle_position,omitempty"`
}

type MultiroomQueueCommandType string

const (
	MultiroomQueueAppend   MultiroomQueueCommandType = "append"
	MultiroomQueuePlayNext MultiroomQueueCommandType = "play_next"
	MultiroomQueueRemove   MultiroomQueueCommandType = "remove"
	MultiroomQueueMove     MultiroomQueueCommandType = "move"
	MultiroomQueueClear    MultiroomQueueCommandType = "clear"
)

type MultiroomQueueCommand struct {
	Command   MultiroomQueueCommandType `json:"command"`
	Tracks    []SourceSpec              `json:"tracks,omitempty"`
	Index     *int                      `json:"index,omitempty"`
	FromIndex *int                      `json:"from_index,omitempty"`
	ToIndex   *int                      `json:"to_index,omitempty"`
}

type PlaybackControl string

const (
	PlaybackControlPlay         PlaybackControl = "play"
	PlaybackControlPause        PlaybackControl = "pause"
	PlaybackControlStop         PlaybackControl = "stop"
	PlaybackControlNext         PlaybackControl = "next"
	PlaybackControlPrevious     PlaybackControl = "previous"
	PlaybackControlTrackEnded   PlaybackControl = "track_ended"
	PlaybackControlRepeatOff    PlaybackControl = "repeat_off"
	PlaybackControlRepeatOne    PlaybackControl = "repeat_one"
	PlaybackControlRepeatAll    PlaybackControl = "repeat_all"
	PlaybackControlShuffle      PlaybackControl = "shuffle"
	PlaybackControlUnshuffle    PlaybackControl = "unshuffle"
	PlaybackControlSeek         PlaybackControl = "seek"
	PlaybackControlSeekRelative PlaybackControl = "seek_relative"
	PlaybackControlVolume       PlaybackControl = "volume"
	PlaybackControlVolumeRel    PlaybackControl = "volume_relative"
	PlaybackControlMute         PlaybackControl = "mute"
	PlaybackControlUnmute       PlaybackControl = "unmute"
	PlaybackControlToggleMute   PlaybackControl = "toggle_mute"
	PlaybackControlSwitch       PlaybackControl = "switch"
)

type MultiroomGroupSpec struct {
	ID            string        `json:"id,omitempty"`
	Name          string        `json:"name,omitempty"`
	Source        SourceSpec    `json:"source,omitempty"`
	Playlist      *PlaylistSpec `json:"playlist,omitempty"`
	PlaybackState string        `json:"playback_state,omitempty"`
	Volume        int           `json:"volume,omitempty"`
	Muted         bool          `json:"muted,omitempty"`
	Members       []string      `json:"members,omitempty"`
	DSP           *DSPSpec      `json:"dsp,omitempty"`
}

type MultiroomSpeakerSnapshot struct {
	ID                  string   `json:"id"`
	GroupID             string   `json:"group_id"`
	Roles               []string `json:"roles,omitempty"`
	Name                string   `json:"name,omitempty"`
	Online              bool     `json:"online"`
	State               string   `json:"state,omitempty"`
	Volume              int      `json:"volume"`
	Muted               bool     `json:"muted"`
	Codec               string   `json:"codec,omitempty"`
	StaticDelayMS       int      `json:"static_delay_ms"`
	ChannelRole         string   `json:"channel_role,omitempty"`
	BufferCapacityBytes int      `json:"buffer_capacity_bytes,omitempty"`
	SupportedCommands   []string `json:"supported_commands,omitempty"`
	SendQueueFillPct    int      `json:"send_queue_fill_pct,omitempty"`
	WriteLatencyP99MS   int      `json:"write_latency_p99_ms,omitempty"`
	DeliveryDelayP99MS  int      `json:"delivery_delay_p99_ms,omitempty"`
}

type MultiroomGroupSnapshot struct {
	ID              string        `json:"id"`
	Name            string        `json:"name"`
	Source          SourceSpec    `json:"source,omitempty"`
	Playlist        *PlaylistSpec `json:"playlist,omitempty"`
	PlaybackState   string        `json:"playback_state"`
	Volume          int           `json:"volume"`
	Muted           bool          `json:"muted"`
	PositionMS      int64         `json:"position_ms"`
	Members         []string      `json:"members"`
	DSP             DSPSpec       `json:"dsp"`
	OpusBitrateBPS  int           `json:"opus_bitrate_bps,omitempty"`
	PlayAheadMS     int           `json:"play_ahead_ms,omitempty"`
	CongestionState string        `json:"congestion_state,omitempty"`
}

type MultiroomSnapshot struct {
	Revision       uint64                              `json:"revision"`
	DefaultGroupID string                              `json:"default_group_id"`
	PreviousGroups map[string]string                   `json:"previous_groups,omitempty"`
	SwitchCycles   map[string]SwitchCycleState         `json:"switch_cycles,omitempty"`
	NamedPlaylists map[string]PlaylistSpec             `json:"named_playlists"`
	Groups         map[string]MultiroomGroupSnapshot   `json:"groups"`
	Speakers       map[string]MultiroomSpeakerSnapshot `json:"speakers"`
}

type SwitchCycleState struct {
	Signature string   `json:"signature"`
	Groups    []string `json:"groups"`
	Next      int      `json:"next"`
}

type MultiroomCommand struct {
	Type               MultiroomCommandType  `json:"type"`
	ExpectedRevision   *uint64               `json:"expected_revision,omitempty"`
	IdempotencyKey     string                `json:"idempotency_key,omitempty"`
	GroupID            string                `json:"group_id,omitempty"`
	Group              MultiroomGroupSpec    `json:"group,omitempty"`
	Members            []string              `json:"members,omitempty"`
	Topology           map[string][]string   `json:"topology,omitempty"`
	Control            PlaybackControl       `json:"control,omitempty"`
	PositionMS         *int64                `json:"position_ms,omitempty"`
	Volume             *int                  `json:"volume,omitempty"`
	VolumeRelative     *int                  `json:"volume_relative,omitempty"`
	ResolvedPositionMS *int64                `json:"-"`
	Queue              MultiroomQueueCommand `json:"queue,omitempty"`
	PlaylistName       string                `json:"playlist_name,omitempty"`
	Playlist           *PlaylistSpec         `json:"playlist,omitempty"`
	SpeakerID          string                `json:"speaker_id,omitempty"`
	ChannelRole        string                `json:"channel_role,omitempty"`
}

type MultiroomResult struct {
	Revision         uint64            `json:"revision"`
	Event            MultiroomEvent    `json:"event"`
	Snapshot         MultiroomSnapshot `json:"snapshot"`
	IdempotentReplay bool              `json:"-"`
}

type MultiroomEvent struct {
	Revision uint64             `json:"revision"`
	Type     MultiroomEventType `json:"type"`
	GroupID  string             `json:"group_id,omitempty"`
	Speaker  string             `json:"speaker_id,omitempty"`
	Snapshot MultiroomSnapshot  `json:"snapshot"`
}

type multiroomCoordinator struct {
	mu sync.Mutex

	revision       uint64
	defaultGroupID string
	namedPlaylists map[string]PlaylistSpec
	groups         map[string]multiroomGroupState
	speakers       map[string]MultiroomSpeakerSnapshot
	previousGroups map[string]string
	switchCycles   map[string]SwitchCycleState

	history          []MultiroomEvent
	historyLimit     int
	idempotency      map[string]multiroomIdempotencyRecord
	idempotencyOrder []string

	subs   map[int]chan MultiroomEvent
	nextID int
}

type multiroomGroupState struct {
	ID            string
	Name          string
	Source        SourceSpec
	Playlist      *PlaylistSpec
	PlaybackState string
	Volume        int
	Muted         bool
	PositionMS    int64
	Members       map[string]struct{}
	DSP           DSPSpec
}

type multiroomIdempotencyRecord struct {
	command MultiroomCommand
	result  MultiroomResult
}

func NewMultiroomCoordinator(config MultiroomConfig) MultiroomCoordinator {
	defaultID := strings.TrimSpace(config.DefaultGroupID)
	if defaultID == "" {
		defaultID = "default"
	}
	defaultName := strings.TrimSpace(config.DefaultGroupName)
	if defaultName == "" {
		defaultName = "Default"
	}
	historyLimit := config.HistoryLimit
	if historyLimit <= 0 {
		historyLimit = 256
	}

	return &multiroomCoordinator{
		defaultGroupID: defaultID,
		namedPlaylists: make(map[string]PlaylistSpec),
		groups: map[string]multiroomGroupState{
			defaultID: {
				ID:            defaultID,
				Name:          defaultName,
				PlaybackState: "playing",
				Members:       make(map[string]struct{}),
			},
		},
		speakers:       make(map[string]MultiroomSpeakerSnapshot),
		previousGroups: make(map[string]string),
		switchCycles:   make(map[string]SwitchCycleState),
		historyLimit:   historyLimit,
		idempotency:    make(map[string]multiroomIdempotencyRecord),
		subs:           make(map[int]chan MultiroomEvent),
	}
}

func (c *multiroomCoordinator) Snapshot(ctx context.Context) (MultiroomSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return MultiroomSnapshot{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked(), nil
}

func (c *multiroomCoordinator) Apply(ctx context.Context, cmd MultiroomCommand) (MultiroomResult, error) {
	if err := ctx.Err(); err != nil {
		return MultiroomResult{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	key := strings.TrimSpace(cmd.IdempotencyKey)
	if key != "" {
		if record, ok := c.idempotency[key]; ok {
			if !sameIdempotentCommand(record.command, cmd) {
				return MultiroomResult{}, fmt.Errorf("%w: idempotency key %q was already used for another command", ErrMultiroomInvalidCommand, key)
			}
			result := record.result
			result.IdempotentReplay = true
			return result, nil
		}
	}

	if cmd.ExpectedRevision != nil && *cmd.ExpectedRevision != c.revision {
		return MultiroomResult{}, fmt.Errorf("%w: expected %d, current %d", ErrMultiroomRevisionConflict, *cmd.ExpectedRevision, c.revision)
	}

	eventType, groupID, err := c.applyLocked(cmd)
	if err != nil {
		return MultiroomResult{}, err
	}

	c.revision++
	speakerID := ""
	if cmd.Type == MultiroomCommandSetSpeakerChannelRole {
		speakerID = strings.TrimSpace(cmd.SpeakerID)
	}
	event := MultiroomEvent{
		Revision: c.revision,
		Type:     eventType,
		GroupID:  groupID,
		Speaker:  speakerID,
		Snapshot: c.snapshotLocked(),
	}
	c.appendHistoryLocked(event)
	c.publishLocked(event)

	result := MultiroomResult{
		Revision: c.revision,
		Event:    event,
		Snapshot: event.Snapshot,
	}
	if key != "" {
		c.idempotency[key] = multiroomIdempotencyRecord{command: cmd, result: result}
		c.idempotencyOrder = append(c.idempotencyOrder, key)
		if len(c.idempotencyOrder) > c.historyLimit {
			oldest := c.idempotencyOrder[0]
			c.idempotencyOrder = c.idempotencyOrder[1:]
			delete(c.idempotency, oldest)
		}
	}
	return result, nil
}

func (c *multiroomCoordinator) Subscribe(ctx context.Context, afterRevision uint64) (<-chan MultiroomEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	id := c.nextID
	c.nextID++

	replay := make([]MultiroomEvent, 0)
	for _, evt := range c.history {
		if evt.Revision > afterRevision {
			replay = append(replay, evt)
		}
	}
	ch := make(chan MultiroomEvent, len(replay)+32)
	for _, evt := range replay {
		ch <- evt
	}
	c.subs[id] = ch
	c.mu.Unlock()

	go func() {
		<-ctx.Done()
		c.mu.Lock()
		if existing, ok := c.subs[id]; ok {
			delete(c.subs, id)
			close(existing)
		}
		c.mu.Unlock()
	}()

	return ch, nil
}

func (c *multiroomCoordinator) applyLocked(cmd MultiroomCommand) (MultiroomEventType, string, error) {
	switch cmd.Type {
	case MultiroomCommandCreateGroup:
		id, err := c.createGroupLocked(cmd.Group)
		if err != nil {
			return "", "", err
		}
		return MultiroomEventGroupCreated, id, nil

	case multiroomCommandEnsureMembers:
		id := strings.TrimSpace(cmd.GroupID)
		if err := validateSpeakerList(cmd.Members); err != nil {
			return "", "", err
		}
		if _, exists := c.groups[id]; !exists {
			group := cmd.Group
			group.ID = id
			if _, err := c.createGroupLocked(group); err != nil {
				return "", "", err
			}
		}
		c.replaceMembersLocked(id, cmd.Members)
		return MultiroomEventTopologyChanged, id, nil

	case MultiroomCommandUpdateGroup:
		id := strings.TrimSpace(cmd.GroupID)
		group, ok := c.groups[id]
		if !ok {
			return "", "", fmt.Errorf("%w: group %q", ErrMultiroomNotFound, id)
		}
		if err := validateGroupPatch(cmd.Group); err != nil {
			return "", "", err
		}
		if name := strings.TrimSpace(cmd.Group.Name); name != "" {
			group.Name = name
		}
		if cmd.Group.Source.Kind != "" || cmd.Group.Source.URI != "" {
			group.Source = cmd.Group.Source
			group.Playlist = nil
			group.PositionMS = 0
		}
		if cmd.Group.Playlist != nil {
			group.Playlist = clonePlaylist(cmd.Group.Playlist)
			group.Source = effectiveSource(SourceSpec{}, group.Playlist)
			group.PositionMS = 0
		}
		if playback := strings.TrimSpace(cmd.Group.PlaybackState); playback != "" {
			group.PlaybackState = playback
		}
		if cmd.Group.DSP != nil {
			group.DSP = dspSpecOrDefault(cmd.Group.DSP)
		}
		c.groups[id] = group
		return MultiroomEventGroupUpdated, id, nil

	case MultiroomCommandControlPlayback:
		id := strings.TrimSpace(cmd.GroupID)
		group, ok := c.groups[id]
		if !ok {
			return "", "", fmt.Errorf("%w: group %q", ErrMultiroomNotFound, id)
		}
		control := cmd.Control
		positionMS := cmd.PositionMS
		if cmd.ResolvedPositionMS != nil {
			control = PlaybackControlSeek
			positionMS = cmd.ResolvedPositionMS
		}
		if err := c.applyPlaybackControlLocked(&group, control, positionMS, cmd.Volume, cmd.VolumeRelative); err != nil {
			return "", "", err
		}
		c.groups[id] = group
		return MultiroomEventGroupUpdated, id, nil

	case MultiroomCommandQueue:
		id := strings.TrimSpace(cmd.GroupID)
		group, ok := c.groups[id]
		if !ok {
			return "", "", fmt.Errorf("%w: group %q", ErrMultiroomNotFound, id)
		}
		if err := applyQueueCommand(&group, cmd.Queue); err != nil {
			return "", "", err
		}
		c.groups[id] = group
		return MultiroomEventQueueUpdated, id, nil

	case MultiroomCommandSavePlaylist:
		name := strings.TrimSpace(cmd.PlaylistName)
		if err := validateMultiroomID(name, "playlist name"); err != nil {
			return "", "", err
		}
		if cmd.Playlist == nil {
			return "", "", fmt.Errorf("%w: playlist is required", ErrMultiroomInvalidCommand)
		}
		if err := validatePlaylistSpec(cmd.Playlist); err != nil {
			return "", "", err
		}
		c.namedPlaylists[name] = *clonePlaylist(cmd.Playlist)
		return MultiroomEventPlaylistSaved, "", nil

	case MultiroomCommandDeletePlaylist:
		name := strings.TrimSpace(cmd.PlaylistName)
		if err := validateMultiroomID(name, "playlist name"); err != nil {
			return "", "", err
		}
		if _, ok := c.namedPlaylists[name]; !ok {
			return "", "", fmt.Errorf("%w: playlist %q", ErrMultiroomNotFound, name)
		}
		delete(c.namedPlaylists, name)
		return MultiroomEventPlaylistDeleted, "", nil

	case MultiroomCommandSetSpeakerChannelRole:
		speakerID := strings.TrimSpace(cmd.SpeakerID)
		if err := validateMultiroomID(speakerID, "speaker id"); err != nil {
			return "", "", err
		}
		speaker, ok := c.speakers[speakerID]
		if !ok {
			return "", "", fmt.Errorf("%w: speaker %q", ErrMultiroomNotFound, speakerID)
		}
		role, valid := protocol.NormalizeChannelRole(cmd.ChannelRole)
		if !valid {
			return "", "", fmt.Errorf("%w: unsupported channel role %q", ErrMultiroomInvalidCommand, cmd.ChannelRole)
		}
		speaker.ChannelRole = role
		c.speakers[speakerID] = speaker
		return MultiroomEventSpeakerUpdated, speaker.GroupID, nil

	case MultiroomCommandDeleteGroup:
		id := strings.TrimSpace(cmd.GroupID)
		group, ok := c.groups[id]
		if !ok {
			return "", "", fmt.Errorf("%w: group %q", ErrMultiroomNotFound, id)
		}
		if id == c.defaultGroupID {
			return "", "", fmt.Errorf("%w: default group cannot be deleted", ErrMultiroomInvalidCommand)
		}
		if len(group.Members) != 0 {
			return "", "", fmt.Errorf("%w: group %q is not empty", ErrMultiroomInvalidCommand, id)
		}
		delete(c.groups, id)
		return MultiroomEventGroupDeleted, id, nil

	case MultiroomCommandReplaceMembers:
		id := strings.TrimSpace(cmd.GroupID)
		if _, ok := c.groups[id]; !ok {
			return "", "", fmt.Errorf("%w: group %q", ErrMultiroomNotFound, id)
		}
		if err := validateSpeakerList(cmd.Members); err != nil {
			return "", "", err
		}
		c.replaceMembersLocked(id, cmd.Members)
		return MultiroomEventTopologyChanged, id, nil

	case MultiroomCommandReplaceTopology:
		if err := c.validateTopologyLocked(cmd.Topology); err != nil {
			return "", "", err
		}
		for id, group := range c.groups {
			group.Members = make(map[string]struct{})
			c.groups[id] = group
		}
		defaultGroup := c.groups[c.defaultGroupID]
		for speakerID, speaker := range c.speakers {
			speaker.GroupID = c.defaultGroupID
			c.speakers[speakerID] = speaker
			defaultGroup.Members[speakerID] = struct{}{}
		}
		c.groups[c.defaultGroupID] = defaultGroup
		groupIDs := sortedTopologyGroupIDs(cmd.Topology)
		for _, groupID := range groupIDs {
			c.replaceMembersLocked(groupID, cmd.Topology[groupID])
		}
		return MultiroomEventTopologyChanged, "", nil

	default:
		return "", "", fmt.Errorf("%w: unknown command type %q", ErrMultiroomInvalidCommand, cmd.Type)
	}
}

func (c *multiroomCoordinator) createGroupLocked(spec MultiroomGroupSpec) (string, error) {
	id := strings.TrimSpace(spec.ID)
	if err := validateMultiroomID(id, "group id"); err != nil {
		return "", err
	}
	if _, exists := c.groups[id]; exists {
		return "", fmt.Errorf("%w: group %q", ErrMultiroomAlreadyExists, id)
	}
	if err := validateGroupPatch(spec); err != nil {
		return "", err
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = id
	}
	playback := strings.TrimSpace(spec.PlaybackState)
	if playback == "" {
		playback = "playing"
	}
	c.groups[id] = multiroomGroupState{
		ID: id, Name: name, Source: effectiveSource(spec.Source, spec.Playlist),
		Playlist: clonePlaylist(spec.Playlist), PlaybackState: playback,
		Volume: clampInt(spec.Volume, 0, 100), Muted: spec.Muted,
		Members: make(map[string]struct{}), DSP: dspSpecOrDefault(spec.DSP),
	}
	return id, nil
}

func (c *multiroomCoordinator) replaceMembersLocked(groupID string, members []string) {
	normalized := normalizeSpeakerIDs(members)
	memberSet := make(map[string]struct{}, len(normalized))
	for _, speakerID := range normalized {
		memberSet[speakerID] = struct{}{}
	}

	for id, group := range c.groups {
		for speakerID := range memberSet {
			delete(group.Members, speakerID)
		}
		if id == groupID {
			group.Members = memberSet
		}
		c.groups[id] = group
	}

	for speakerID, speaker := range c.speakers {
		if _, keep := memberSet[speakerID]; !keep && speaker.GroupID == groupID {
			if groupID == c.defaultGroupID {
				delete(c.speakers, speakerID)
			} else {
				speaker.GroupID = c.defaultGroupID
				c.speakers[speakerID] = speaker
				defaultGroup := c.groups[c.defaultGroupID]
				defaultGroup.Members[speakerID] = struct{}{}
				c.groups[c.defaultGroupID] = defaultGroup
			}
		}
	}
	for _, speakerID := range normalized {
		speaker := c.speakers[speakerID]
		speaker.ID = speakerID
		speaker.GroupID = groupID
		c.speakers[speakerID] = speaker
	}
}

func (c *multiroomCoordinator) validateTopologyLocked(topology map[string][]string) error {
	seen := make(map[string]string)
	for groupID, members := range topology {
		groupID = strings.TrimSpace(groupID)
		if _, ok := c.groups[groupID]; !ok {
			return fmt.Errorf("%w: group %q", ErrMultiroomNotFound, groupID)
		}
		if err := validateSpeakerList(members); err != nil {
			return err
		}
		for _, speakerID := range normalizeSpeakerIDs(members) {
			if previous, ok := seen[speakerID]; ok && previous != groupID {
				return fmt.Errorf("%w: speaker %q appears in both %q and %q", ErrMultiroomInvalidCommand, speakerID, previous, groupID)
			}
			seen[speakerID] = groupID
		}
	}
	return nil
}

func (c *multiroomCoordinator) snapshotLocked() MultiroomSnapshot {
	groups := make(map[string]MultiroomGroupSnapshot, len(c.groups))
	speakers := make(map[string]MultiroomSpeakerSnapshot, len(c.speakers))
	namedPlaylists := cloneNamedPlaylists(c.namedPlaylists)

	for id, group := range c.groups {
		groups[id] = MultiroomGroupSnapshot{
			ID:            group.ID,
			Name:          group.Name,
			Source:        group.Source,
			Playlist:      clonePlaylist(group.Playlist),
			PlaybackState: group.PlaybackState,
			Volume:        group.Volume,
			Muted:         group.Muted,
			PositionMS:    group.PositionMS,
			Members:       sortedSet(group.Members),
			DSP:           dspSpecOrDefault(&group.DSP),
		}
	}
	for id, speaker := range c.speakers {
		speakers[id] = speaker
	}
	return MultiroomSnapshot{
		Revision:       c.revision,
		DefaultGroupID: c.defaultGroupID,
		PreviousGroups: cloneStringMap(c.previousGroups),
		SwitchCycles:   cloneSwitchCycles(c.switchCycles),
		NamedPlaylists: namedPlaylists,
		Groups:         groups,
		Speakers:       speakers,
	}
}

func (c *multiroomCoordinator) appendHistoryLocked(evt MultiroomEvent) {
	c.history = append(c.history, evt)
	if len(c.history) > c.historyLimit {
		copy(c.history, c.history[len(c.history)-c.historyLimit:])
		c.history = c.history[:c.historyLimit]
	}
}

func (c *multiroomCoordinator) publishLocked(evt MultiroomEvent) {
	for id, ch := range c.subs {
		select {
		case ch <- evt:
		default:
			delete(c.subs, id)
			close(ch)
		}
	}
}

func (c *multiroomCoordinator) recordEventLocked(eventType MultiroomEventType, groupID string) MultiroomEvent {
	c.revision++
	event := MultiroomEvent{
		Revision: c.revision,
		Type:     eventType,
		GroupID:  groupID,
		Snapshot: c.snapshotLocked(),
	}
	c.appendHistoryLocked(event)
	c.publishLocked(event)
	return event
}

func (c *multiroomCoordinator) restoreSnapshot(snapshot MultiroomSnapshot) error {
	if snapshot.DefaultGroupID == "" {
		return fmt.Errorf("%w: default group id is required", ErrMultiroomInvalidCommand)
	}
	if _, ok := snapshot.Groups[snapshot.DefaultGroupID]; !ok {
		return fmt.Errorf("%w: default group %q is missing", ErrMultiroomInvalidCommand, snapshot.DefaultGroupID)
	}
	namedPlaylists := cloneNamedPlaylists(snapshot.NamedPlaylists)
	if namedPlaylists == nil {
		namedPlaylists = make(map[string]PlaylistSpec)
	}
	for name, playlist := range namedPlaylists {
		if err := validateMultiroomID(name, "playlist name"); err != nil {
			return err
		}
		if err := validatePlaylistSpec(&playlist); err != nil {
			return err
		}
	}
	groups := make(map[string]multiroomGroupState, len(snapshot.Groups))
	seen := make(map[string]string)
	for id, group := range snapshot.Groups {
		if err := validateMultiroomID(id, "group id"); err != nil {
			return err
		}
		members := make(map[string]struct{}, len(group.Members))
		for _, speakerID := range group.Members {
			if previous, exists := seen[speakerID]; exists {
				return fmt.Errorf("%w: speaker %q appears in both %q and %q", ErrMultiroomInvalidCommand, speakerID, previous, id)
			}
			seen[speakerID] = id
			members[speakerID] = struct{}{}
		}
		playback := group.PlaybackState
		if playback == "" {
			playback = "playing"
		}
		if err := validateGroupPatch(MultiroomGroupSpec{Source: group.Source, Playlist: group.Playlist, PlaybackState: playback, DSP: &group.DSP}); err != nil {
			return err
		}
		groups[id] = multiroomGroupState{ID: id, Name: group.Name, Source: effectiveSource(group.Source, group.Playlist), Playlist: clonePlaylist(group.Playlist), PlaybackState: playback, Volume: clampInt(group.Volume, 0, 100), Muted: group.Muted, PositionMS: group.PositionMS, Members: members, DSP: dspSpecOrDefault(&group.DSP)}
	}
	speakers := make(map[string]MultiroomSpeakerSnapshot, len(snapshot.Speakers))
	for id, speaker := range snapshot.Speakers {
		if _, exists := groups[speaker.GroupID]; !exists {
			return fmt.Errorf("%w: speaker %q references group %q", ErrMultiroomInvalidCommand, id, speaker.GroupID)
		}
		if speaker.ChannelRole != "" {
			normalized, ok := protocol.NormalizeChannelRole(speaker.ChannelRole)
			if !ok {
				return fmt.Errorf("%w: speaker %q has invalid channel_role %q", ErrMultiroomInvalidCommand, id, speaker.ChannelRole)
			}
			speaker.ChannelRole = normalized
		}
		speaker.ID = id
		speaker.Online = false
		speakers[id] = speaker
	}
	for speakerID, groupID := range seen {
		speaker, exists := speakers[speakerID]
		if exists && speaker.GroupID != groupID {
			return fmt.Errorf("%w: speaker %q membership disagrees with its group_id", ErrMultiroomInvalidCommand, speakerID)
		}
		if !exists {
			speakers[speakerID] = MultiroomSpeakerSnapshot{ID: speakerID, GroupID: groupID}
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.revision = snapshot.Revision
	c.defaultGroupID = snapshot.DefaultGroupID
	c.namedPlaylists = namedPlaylists
	c.groups = groups
	c.speakers = speakers
	c.previousGroups = cloneStringMap(snapshot.PreviousGroups)
	if c.previousGroups == nil {
		c.previousGroups = make(map[string]string)
	}
	c.switchCycles = cloneSwitchCycles(snapshot.SwitchCycles)
	if c.switchCycles == nil {
		c.switchCycles = make(map[string]SwitchCycleState)
	}
	c.history = nil
	c.idempotency = make(map[string]multiroomIdempotencyRecord)
	c.idempotencyOrder = nil
	return nil
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func cloneSwitchCycles(values map[string]SwitchCycleState) map[string]SwitchCycleState {
	if values == nil {
		return nil
	}
	out := make(map[string]SwitchCycleState, len(values))
	for key, value := range values {
		value.Groups = append([]string(nil), value.Groups...)
		out[key] = value
	}
	return out
}

func sameIdempotentCommand(a, b MultiroomCommand) bool {
	a.ExpectedRevision = nil
	b.ExpectedRevision = nil
	a.IdempotencyKey = ""
	b.IdempotencyKey = ""
	a.ResolvedPositionMS = nil
	b.ResolvedPositionMS = nil
	return reflect.DeepEqual(a, b)
}

func validateMultiroomID(id, label string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: %s is required", ErrMultiroomInvalidCommand, label)
	}
	if len(id) > 128 {
		return fmt.Errorf("%w: %s is too long", ErrMultiroomInvalidCommand, label)
	}
	return nil
}

func validateSpeakerList(members []string) error {
	seen := make(map[string]struct{}, len(members))
	for _, raw := range members {
		id := strings.TrimSpace(raw)
		if err := validateMultiroomID(id, "speaker id"); err != nil {
			return err
		}
		if _, ok := seen[id]; ok {
			return fmt.Errorf("%w: duplicate speaker %q", ErrMultiroomInvalidCommand, id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

func validateGroupPatch(group MultiroomGroupSpec) error {
	if len(group.Name) > 256 {
		return fmt.Errorf("%w: group name is too long", ErrMultiroomInvalidCommand)
	}
	if len(group.Source.Kind) > 64 || len(group.Source.URI) > 8192 {
		return fmt.Errorf("%w: source description is too long", ErrMultiroomInvalidCommand)
	}
	if group.Playlist != nil {
		if err := validatePlaylistSpec(group.Playlist); err != nil {
			return err
		}
	}
	if group.DSP != nil {
		if err := validateDSPSpec(*group.DSP); err != nil {
			return err
		}
	}
	switch group.PlaybackState {
	case "", "playing", "paused", "stopped":
		return nil
	default:
		return fmt.Errorf("%w: unsupported playback state %q", ErrMultiroomInvalidCommand, group.PlaybackState)
	}
}

func validatePlaylistSpec(playlist *PlaylistSpec) error {
	if playlist == nil {
		return fmt.Errorf("%w: playlist is required", ErrMultiroomInvalidCommand)
	}
	if len(playlist.Tracks) == 0 {
		return fmt.Errorf("%w: playlist must contain at least one track", ErrMultiroomInvalidCommand)
	}
	if len(playlist.Tracks) > 10000 {
		return fmt.Errorf("%w: playlist contains too many tracks", ErrMultiroomInvalidCommand)
	}
	if playlist.CurrentIndex < 0 || playlist.CurrentIndex >= len(playlist.Tracks) {
		return fmt.Errorf("%w: playlist current_index %d is out of range", ErrMultiroomInvalidCommand, playlist.CurrentIndex)
	}
	if playlist.Repeat != "" && playlist.Repeat != "off" && playlist.Repeat != "one" && playlist.Repeat != "all" {
		return fmt.Errorf("%w: unsupported repeat mode %q", ErrMultiroomInvalidCommand, playlist.Repeat)
	}
	if err := validateShuffleState(playlist); err != nil {
		return err
	}
	for _, track := range playlist.Tracks {
		if strings.TrimSpace(track.URI) == "" {
			return fmt.Errorf("%w: playlist track uri is required", ErrMultiroomInvalidCommand)
		}
		if len(track.Kind) > 64 || len(track.URI) > 8192 {
			return fmt.Errorf("%w: playlist track description is too long", ErrMultiroomInvalidCommand)
		}
	}
	return nil
}

func effectiveSource(source SourceSpec, playlist *PlaylistSpec) SourceSpec {
	if playlist == nil || len(playlist.Tracks) == 0 || playlist.CurrentIndex < 0 || playlist.CurrentIndex >= len(playlist.Tracks) {
		return source
	}
	track := playlist.Tracks[playlist.CurrentIndex]
	track.SinglePass = true
	return track
}

func clonePlaylist(playlist *PlaylistSpec) *PlaylistSpec {
	if playlist == nil {
		return nil
	}
	copy := *playlist
	copy.Tracks = append([]SourceSpec(nil), playlist.Tracks...)
	copy.ShuffleOrder = append([]int(nil), playlist.ShuffleOrder...)
	if copy.Repeat == "" {
		copy.Repeat = "off"
	}
	return &copy
}

func cloneNamedPlaylists(playlists map[string]PlaylistSpec) map[string]PlaylistSpec {
	out := make(map[string]PlaylistSpec, len(playlists))
	for name, playlist := range playlists {
		out[name] = *clonePlaylist(&playlist)
	}
	return out
}

func applyQueueCommand(group *multiroomGroupState, queue MultiroomQueueCommand) error {
	switch queue.Command {
	case MultiroomQueueAppend, MultiroomQueuePlayNext:
		if len(queue.Tracks) == 0 {
			return fmt.Errorf("%w: tracks are required for %q", ErrMultiroomInvalidCommand, queue.Command)
		}
		if queue.Index != nil || queue.FromIndex != nil || queue.ToIndex != nil {
			return fmt.Errorf("%w: %q accepts only tracks", ErrMultiroomInvalidCommand, queue.Command)
		}
		if err := validateQueueTracks(queue.Tracks); err != nil {
			return err
		}
		playlist := queuePlaylist(group)
		if queue.Command == MultiroomQueueAppend || len(playlist.Tracks) == 0 {
			playlist.Tracks = append(playlist.Tracks, queue.Tracks...)
		} else {
			insertAt := playlist.CurrentIndex + 1
			playlist.Tracks = append(playlist.Tracks[:insertAt], append(queue.Tracks, playlist.Tracks[insertAt:]...)...)
		}
		if len(playlist.Tracks) == len(queue.Tracks) {
			playlist.CurrentIndex = 0
			group.PositionMS = 0
		}
		resetShuffleForQueueMutation(playlist)
		group.Playlist = playlist
		group.Source = effectiveSource(group.Source, playlist)
		if group.PlaybackState == "" || group.PlaybackState == "stopped" {
			group.PlaybackState = "playing"
		}
		return nil

	case MultiroomQueueRemove:
		if queue.Index == nil {
			return fmt.Errorf("%w: index is required for remove", ErrMultiroomInvalidCommand)
		}
		if len(queue.Tracks) != 0 || queue.FromIndex != nil || queue.ToIndex != nil {
			return fmt.Errorf("%w: remove accepts only index", ErrMultiroomInvalidCommand)
		}
		playlist, err := existingQueuePlaylist(group)
		if err != nil {
			return err
		}
		index := *queue.Index
		if index < 0 || index >= len(playlist.Tracks) {
			return fmt.Errorf("%w: queue index %d is out of range", ErrMultiroomInvalidCommand, index)
		}
		wasCurrent := index == playlist.CurrentIndex
		playlist.Tracks = append(playlist.Tracks[:index], playlist.Tracks[index+1:]...)
		switch {
		case len(playlist.Tracks) == 0:
			group.Playlist = nil
			group.PlaybackState = "stopped"
			group.PositionMS = 0
			return nil
		case index < playlist.CurrentIndex:
			playlist.CurrentIndex--
		case wasCurrent && playlist.CurrentIndex >= len(playlist.Tracks):
			playlist.CurrentIndex = len(playlist.Tracks) - 1
		}
		if wasCurrent {
			group.PositionMS = 0
		}
		resetShuffleForQueueMutation(playlist)
		group.Playlist = playlist
		group.Source = effectiveSource(group.Source, playlist)
		return nil

	case MultiroomQueueMove:
		if queue.FromIndex == nil || queue.ToIndex == nil {
			return fmt.Errorf("%w: from_index and to_index are required for move", ErrMultiroomInvalidCommand)
		}
		if len(queue.Tracks) != 0 || queue.Index != nil {
			return fmt.Errorf("%w: move accepts only from_index and to_index", ErrMultiroomInvalidCommand)
		}
		playlist, err := existingQueuePlaylist(group)
		if err != nil {
			return err
		}
		from, to := *queue.FromIndex, *queue.ToIndex
		if from < 0 || from >= len(playlist.Tracks) || to < 0 || to >= len(playlist.Tracks) {
			return fmt.Errorf("%w: queue move indexes are out of range", ErrMultiroomInvalidCommand)
		}
		track := playlist.Tracks[from]
		playlist.Tracks = append(playlist.Tracks[:from], playlist.Tracks[from+1:]...)
		playlist.Tracks = append(playlist.Tracks[:to], append([]SourceSpec{track}, playlist.Tracks[to:]...)...)
		playlist.CurrentIndex = currentIndexAfterQueueMove(playlist.CurrentIndex, from, to)
		resetShuffleForQueueMutation(playlist)
		group.Playlist = playlist
		group.Source = effectiveSource(group.Source, playlist)
		return nil

	case MultiroomQueueClear:
		if len(queue.Tracks) != 0 || queue.Index != nil || queue.FromIndex != nil || queue.ToIndex != nil {
			return fmt.Errorf("%w: clear accepts no queue arguments", ErrMultiroomInvalidCommand)
		}
		group.Playlist = nil
		group.PlaybackState = "stopped"
		group.PositionMS = 0
		return nil

	default:
		return fmt.Errorf("%w: unsupported queue command %q", ErrMultiroomInvalidCommand, queue.Command)
	}
}

func validateQueueTracks(tracks []SourceSpec) error {
	return validatePlaylistSpec(&PlaylistSpec{Tracks: tracks, CurrentIndex: 0})
}

func queuePlaylist(group *multiroomGroupState) *PlaylistSpec {
	if group.Playlist != nil {
		return clonePlaylist(group.Playlist)
	}
	return &PlaylistSpec{Tracks: nil, CurrentIndex: 0, Repeat: "off"}
}

func existingQueuePlaylist(group *multiroomGroupState) (*PlaylistSpec, error) {
	if group.Playlist == nil || len(group.Playlist.Tracks) == 0 {
		return nil, fmt.Errorf("%w: group has no queue", ErrMultiroomInvalidCommand)
	}
	return clonePlaylist(group.Playlist), nil
}

func resetShuffleForQueueMutation(playlist *PlaylistSpec) {
	playlist.Shuffle = false
	playlist.ShuffleOrder = nil
	playlist.ShufflePos = 0
	if playlist.Repeat == "" {
		playlist.Repeat = "off"
	}
}

func currentIndexAfterQueueMove(current, from, to int) int {
	if current == from {
		return to
	}
	if from < current && current <= to {
		return current - 1
	}
	if to <= current && current < from {
		return current + 1
	}
	return current
}

func (c *multiroomCoordinator) applyPlaybackControlLocked(group *multiroomGroupState, control PlaybackControl, positionMS *int64, volume *int, volumeRelative *int) error {
	switch control {
	case PlaybackControlPlay:
		group.PlaybackState = "playing"
		return nil
	case PlaybackControlPause:
		group.PlaybackState = "paused"
		return nil
	case PlaybackControlStop:
		group.PlaybackState = "stopped"
		group.PositionMS = 0
		return nil
	case PlaybackControlSeek, PlaybackControlSeekRelative:
		if positionMS == nil {
			return fmt.Errorf("%w: position_ms is required for %q", ErrMultiroomInvalidCommand, control)
		}
		target := *positionMS
		if control == PlaybackControlSeekRelative {
			target += group.PositionMS
		}
		if target < 0 {
			target = 0
		}
		group.PositionMS = target
		return nil
	case PlaybackControlVolume:
		if volume == nil {
			return fmt.Errorf("%w: volume is required for %q", ErrMultiroomInvalidCommand, control)
		}
		if *volume < 0 || *volume > 100 {
			return fmt.Errorf("%w: volume must be between 0 and 100", ErrMultiroomInvalidCommand)
		}
		c.applyGroupVolumeLocked(group, *volume)
		return nil
	case PlaybackControlVolumeRel:
		if volumeRelative == nil {
			return fmt.Errorf("%w: volume_relative is required for %q", ErrMultiroomInvalidCommand, control)
		}
		c.applyGroupVolumeLocked(group, clampInt(c.currentGroupVolumeLocked(group)+*volumeRelative, 0, 100))
		return nil
	case PlaybackControlMute:
		c.applyGroupMuteLocked(group, true)
		return nil
	case PlaybackControlUnmute:
		c.applyGroupMuteLocked(group, false)
		return nil
	case PlaybackControlToggleMute:
		c.applyGroupMuteLocked(group, !group.Muted)
		return nil
	case PlaybackControlSwitch:
		return nil
	}
	if group.Playlist == nil || len(group.Playlist.Tracks) == 0 {
		return fmt.Errorf("%w: group has no playlist", ErrMultiroomInvalidCommand)
	}
	playlist := clonePlaylist(group.Playlist)
	switch control {
	case PlaybackControlNext:
		playlist.CurrentIndex = nextPlaylistIndex(playlist)
		group.PlaybackState = "playing"
		group.PositionMS = 0
	case PlaybackControlPrevious:
		playlist.CurrentIndex = previousPlaylistIndex(playlist)
		group.PlaybackState = "playing"
		group.PositionMS = 0
	case PlaybackControlTrackEnded:
		group.PositionMS = 0
		switch playlist.Repeat {
		case "one":
			// Reopen the same source from the beginning.
		case "all":
			playlist.CurrentIndex = nextPlaylistIndex(playlist)
		default:
			if playlistFinished(playlist) {
				group.PlaybackState = "stopped"
			} else {
				playlist.CurrentIndex = nextPlaylistIndex(playlist)
			}
		}
	case PlaybackControlRepeatOff:
		playlist.Repeat = "off"
	case PlaybackControlRepeatOne:
		playlist.Repeat = "one"
	case PlaybackControlRepeatAll:
		playlist.Repeat = "all"
	case PlaybackControlShuffle:
		playlist.Shuffle = true
		initializeShuffleOrder(playlist)
	case PlaybackControlUnshuffle:
		playlist.Shuffle = false
		playlist.ShuffleOrder = nil
		playlist.ShufflePos = 0
	default:
		return fmt.Errorf("%w: unsupported playback control %q", ErrMultiroomInvalidCommand, control)
	}
	group.Playlist = playlist
	group.Source = effectiveSource(group.Source, playlist)
	return nil
}

func (c *multiroomCoordinator) applyGroupVolumeLocked(group *multiroomGroupState, target int) {
	target = clampInt(target, 0, 100)
	members := c.playerMembersLocked(group)
	if len(members) == 0 {
		group.Volume = target
		return
	}
	current := c.currentGroupVolumeLocked(group)
	delta := target - current
	total := 0
	for _, speakerID := range members {
		speaker := c.speakers[speakerID]
		speaker.Volume = clampInt(speaker.Volume+delta, 0, 100)
		c.speakers[speakerID] = speaker
		total += speaker.Volume
	}
	wantedTotal := target * len(members)
	remaining := wantedTotal - total
	for remaining != 0 {
		changed := false
		for _, speakerID := range members {
			if remaining == 0 {
				break
			}
			speaker := c.speakers[speakerID]
			switch {
			case remaining > 0 && speaker.Volume < 100:
				step := minInt(remaining, 100-speaker.Volume)
				speaker.Volume += step
				remaining -= step
				changed = true
			case remaining < 0 && speaker.Volume > 0:
				step := minInt(-remaining, speaker.Volume)
				speaker.Volume -= step
				remaining += step
				changed = true
			}
			c.speakers[speakerID] = speaker
		}
		if !changed {
			break
		}
	}
	group.Volume = target
}

func (c *multiroomCoordinator) currentGroupVolumeLocked(group *multiroomGroupState) int {
	members := c.playerMembersLocked(group)
	if len(members) == 0 {
		return group.Volume
	}
	sum := 0
	count := 0
	for _, speakerID := range members {
		speaker, ok := c.speakers[speakerID]
		if !ok {
			continue
		}
		sum += speaker.Volume
		count++
	}
	if count == 0 {
		return group.Volume
	}
	return (sum + count/2) / count
}

func (c *multiroomCoordinator) applyGroupMuteLocked(group *multiroomGroupState, muted bool) {
	for _, speakerID := range c.playerMembersLocked(group) {
		speaker := c.speakers[speakerID]
		speaker.Muted = muted
		c.speakers[speakerID] = speaker
	}
	group.Muted = muted
}

func (c *multiroomCoordinator) refreshGroupControlsLocked(groupID string) {
	group, exists := c.groups[groupID]
	if !exists {
		return
	}
	members := c.playerMembersLocked(&group)
	if len(members) == 0 {
		return
	}
	total := 0
	allMuted := true
	for _, speakerID := range members {
		speaker := c.speakers[speakerID]
		total += speaker.Volume
		allMuted = allMuted && speaker.Muted
	}
	group.Volume = (total + len(members)/2) / len(members)
	group.Muted = allMuted
	c.groups[groupID] = group
}

func (c *multiroomCoordinator) playerMembersLocked(group *multiroomGroupState) []string {
	members := make([]string, 0, len(group.Members))
	for _, speakerID := range sortedSet(group.Members) {
		speaker, exists := c.speakers[speakerID]
		if exists && speakerHasRole(speaker, "player") {
			members = append(members, speakerID)
		}
	}
	return members
}

func speakerHasRole(speaker MultiroomSpeakerSnapshot, role string) bool {
	// Snapshots written before roles were persisted only contained players.
	if len(speaker.Roles) == 0 {
		return role == "player"
	}
	for _, advertised := range speaker.Roles {
		if advertised == role || strings.HasPrefix(advertised, role+"@") {
			return true
		}
	}
	return false
}

func playlistFinished(playlist *PlaylistSpec) bool {
	if playlist.Shuffle && len(playlist.ShuffleOrder) > 0 {
		return playlist.ShufflePos == len(playlist.ShuffleOrder)-1
	}
	return playlist.CurrentIndex == len(playlist.Tracks)-1
}

func nextPlaylistIndex(playlist *PlaylistSpec) int {
	if playlist.Shuffle && len(playlist.Tracks) > 1 {
		ensureShuffleOrder(playlist)
		playlist.ShufflePos = (playlist.ShufflePos + 1) % len(playlist.ShuffleOrder)
		return playlist.ShuffleOrder[playlist.ShufflePos]
	}
	return (playlist.CurrentIndex + 1) % len(playlist.Tracks)
}

func previousPlaylistIndex(playlist *PlaylistSpec) int {
	if playlist.Shuffle && len(playlist.Tracks) > 1 {
		ensureShuffleOrder(playlist)
		playlist.ShufflePos = (playlist.ShufflePos - 1 + len(playlist.ShuffleOrder)) % len(playlist.ShuffleOrder)
		return playlist.ShuffleOrder[playlist.ShufflePos]
	}
	return (playlist.CurrentIndex - 1 + len(playlist.Tracks)) % len(playlist.Tracks)
}

func ensureShuffleOrder(playlist *PlaylistSpec) {
	if validateShuffleState(playlist) != nil || len(playlist.ShuffleOrder) == 0 {
		initializeShuffleOrder(playlist)
	}
}

func initializeShuffleOrder(playlist *PlaylistSpec) {
	playlist.ShuffleOrder = make([]int, len(playlist.Tracks))
	for i := range playlist.ShuffleOrder {
		playlist.ShuffleOrder[i] = i
	}
	for i := len(playlist.ShuffleOrder) - 1; i > 0; i-- {
		j := secureRandomIndex(i + 1)
		playlist.ShuffleOrder[i], playlist.ShuffleOrder[j] = playlist.ShuffleOrder[j], playlist.ShuffleOrder[i]
	}
	for pos, index := range playlist.ShuffleOrder {
		if index == playlist.CurrentIndex {
			playlist.ShuffleOrder[0], playlist.ShuffleOrder[pos] = playlist.ShuffleOrder[pos], playlist.ShuffleOrder[0]
			break
		}
	}
	playlist.ShufflePos = 0
}

func secureRandomIndex(limit int) int {
	var bytes [8]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return int(time.Now().UnixNano() % int64(limit))
	}
	return int(binary.LittleEndian.Uint64(bytes[:]) % uint64(limit))
}

func validateShuffleState(playlist *PlaylistSpec) error {
	if len(playlist.ShuffleOrder) == 0 {
		return nil
	}
	if len(playlist.ShuffleOrder) != len(playlist.Tracks) || playlist.ShufflePos < 0 || playlist.ShufflePos >= len(playlist.ShuffleOrder) {
		return fmt.Errorf("%w: invalid playlist shuffle state", ErrMultiroomInvalidCommand)
	}
	seen := make([]bool, len(playlist.Tracks))
	for _, index := range playlist.ShuffleOrder {
		if index < 0 || index >= len(seen) || seen[index] {
			return fmt.Errorf("%w: invalid playlist shuffle order", ErrMultiroomInvalidCommand)
		}
		seen[index] = true
	}
	if playlist.ShuffleOrder[playlist.ShufflePos] != playlist.CurrentIndex {
		return fmt.Errorf("%w: shuffle position does not match current_index", ErrMultiroomInvalidCommand)
	}
	return nil
}

func normalizeSpeakerIDs(members []string) []string {
	out := make([]string, 0, len(members))
	for _, raw := range members {
		out = append(out, strings.TrimSpace(raw))
	}
	sort.Strings(out)
	return out
}

func sortedSet(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func sortedTopologyGroupIDs(topology map[string][]string) []string {
	out := make([]string, 0, len(topology))
	for id := range topology {
		out = append(out, strings.TrimSpace(id))
	}
	sort.Strings(out)
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
