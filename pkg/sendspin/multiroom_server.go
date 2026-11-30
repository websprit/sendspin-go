// ABOUTME: Binds the pure multiroom coordinator to live Sendspin group runtimes
// ABOUTME: Opens sources and atomically reconciles connected speakers after commands
package sendspin

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

var ErrSourceFactoryUnavailable = errors.New("source factory unavailable")

// SourceFactory adapts product-specific source locations to the library's
// AudioSource interface. The CLI supplies file/HTTP/HLS support.
type SourceFactory func(context.Context, SourceSpec) (AudioSource, error)

type serverMultiroomCoordinator struct {
	mu sync.Mutex

	server        *Server
	state         *multiroomCoordinator
	sourceFactory SourceFactory
	store         MultiroomStore
}

func (m *serverMultiroomCoordinator) SwitchSpeakerGroup(ctx context.Context, speakerID string) (MultiroomResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	speakerID = strings.TrimSpace(speakerID)
	snapshot, err := m.state.Snapshot(ctx)
	if err != nil {
		return MultiroomResult{}, err
	}
	speaker, exists := snapshot.Speakers[speakerID]
	if !exists {
		return MultiroomResult{}, fmt.Errorf("%w: speaker %q", ErrMultiroomNotFound, speakerID)
	}
	if !speaker.Online {
		return MultiroomResult{}, ErrSpeakerControlOffline
	}
	isPlayer := speakerHasRole(speaker, "player")

	multi := make([]string, 0)
	single := make([]string, 0)
	for groupID, group := range snapshot.Groups {
		if group.PlaybackState != "playing" || strings.HasPrefix(groupID, "solo:") {
			continue
		}
		if len(group.Members) == 0 && groupID != speaker.GroupID {
			continue
		}
		if !isPlayer && len(group.Members) == 1 && group.Members[0] == speakerID {
			continue
		}
		if len(group.Members) > 1 {
			multi = append(multi, groupID)
		} else {
			single = append(single, groupID)
		}
	}
	sort.Strings(multi)
	sort.Strings(single)
	order := append(multi, single...)
	soloID := "solo:" + speakerID
	if isPlayer {
		order = append(order, soloID)
	}
	if len(order) == 0 {
		return MultiroomResult{}, fmt.Errorf("%w: no playing group is available", ErrMultiroomInvalidCommand)
	}
	targetID := ""
	signature := switchCycleSignature(snapshot, speakerID)
	m.state.mu.Lock()
	oldPrevious, hadPrevious := m.state.previousGroups[speakerID]
	oldCycle, hadCycle := m.state.switchCycles[speakerID]
	previousID := m.state.previousGroups[speakerID]
	if strings.HasPrefix(speaker.GroupID, "solo:") {
		if previous, ok := snapshot.Groups[previousID]; ok && previousID != speaker.GroupID && previous.PlaybackState == "playing" {
			targetID = previousID
			delete(m.state.previousGroups, speakerID)
			delete(m.state.switchCycles, speakerID)
		}
	}
	cycle, cycleExists := m.state.switchCycles[speakerID]
	if targetID == "" {
		if !cycleExists || cycle.Signature != signature {
			cycle = SwitchCycleState{Signature: signature, Groups: append([]string(nil), order...)}
			currentIndex := -1
			for i, groupID := range order {
				if groupID == speaker.GroupID {
					currentIndex = i
					break
				}
			}
			cycle.Next = (currentIndex + 1) % len(order)
		}
		targetID = cycle.Groups[cycle.Next%len(cycle.Groups)]
		cycle.Next = (cycle.Next + 1) % len(cycle.Groups)
		m.state.switchCycles[speakerID] = cycle
	}
	m.state.mu.Unlock()
	restoreHiddenState := func() {
		m.state.mu.Lock()
		defer m.state.mu.Unlock()
		if hadPrevious {
			m.state.previousGroups[speakerID] = oldPrevious
		} else {
			delete(m.state.previousGroups, speakerID)
		}
		if hadCycle {
			m.state.switchCycles[speakerID] = oldCycle
		} else {
			delete(m.state.switchCycles, speakerID)
		}
	}
	if targetID == speaker.GroupID {
		return MultiroomResult{Revision: snapshot.Revision, Snapshot: snapshot}, nil
	}

	target := snapshot.Groups[targetID]
	members := append([]string(nil), target.Members...)
	if targetID == soloID {
		members = []string{speakerID}
	} else {
		found := false
		for _, member := range members {
			found = found || member == speakerID
		}
		if !found {
			members = append(members, speakerID)
		}
	}
	current := snapshot.Groups[speaker.GroupID]
	result, err := m.applyLocked(ctx, MultiroomCommand{
		Type: multiroomCommandEnsureMembers, GroupID: targetID, Members: members,
		Group: MultiroomGroupSpec{
			ID: targetID, Name: speaker.Name + " Solo", Source: current.Source,
			Playlist: clonePlaylist(current.Playlist), PlaybackState: "playing",
			Volume: speaker.Volume, Muted: speaker.Muted,
		},
	})
	if err != nil {
		restoreHiddenState()
	}
	return result, err
}

func switchCycleSignature(snapshot MultiroomSnapshot, speakerID string) string {
	groupIDs := make([]string, 0, len(snapshot.Groups))
	for groupID := range snapshot.Groups {
		if !strings.HasPrefix(groupID, "solo:") {
			groupIDs = append(groupIDs, groupID)
		}
	}
	sort.Strings(groupIDs)
	var signature strings.Builder
	for _, groupID := range groupIDs {
		group := snapshot.Groups[groupID]
		signature.WriteString(groupID)
		signature.WriteByte('=')
		signature.WriteString(group.PlaybackState)
		signature.WriteByte(':')
		for _, member := range group.Members {
			if member != speakerID {
				signature.WriteString(member)
				signature.WriteByte(',')
			}
		}
		signature.WriteByte(';')
	}
	return signature.String()
}

func (m *serverMultiroomCoordinator) MarkSpeakerUnavailable(ctx context.Context, speakerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	snapshot, err := m.state.Snapshot(ctx)
	if err != nil {
		return err
	}
	speaker, exists := snapshot.Speakers[speakerID]
	if !exists || !speakerHasRole(speaker, "player") {
		return nil
	}
	soloID := "solo:" + speakerID
	if speaker.GroupID == soloID {
		return nil
	}
	m.state.mu.Lock()
	oldPrevious, hadPrevious := m.state.previousGroups[speakerID]
	m.state.previousGroups[speakerID] = speaker.GroupID
	m.state.mu.Unlock()
	current := snapshot.Groups[speaker.GroupID]
	_, err = m.applyLocked(ctx, MultiroomCommand{
		Type: multiroomCommandEnsureMembers, GroupID: soloID, Members: []string{speakerID},
		Group: MultiroomGroupSpec{
			ID: soloID, Name: speaker.Name + " Solo", Source: current.Source,
			Playlist: clonePlaylist(current.Playlist), PlaybackState: "playing",
			Volume: speaker.Volume, Muted: speaker.Muted,
		},
	})
	if err != nil {
		m.state.mu.Lock()
		if hadPrevious {
			m.state.previousGroups[speakerID] = oldPrevious
		} else {
			delete(m.state.previousGroups, speakerID)
		}
		m.state.mu.Unlock()
	}
	return err
}

func (m *serverMultiroomCoordinator) Snapshot(ctx context.Context) (MultiroomSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snapshot, err := m.state.Snapshot(ctx)
	if err != nil {
		return MultiroomSnapshot{}, err
	}
	m.server.runtimesMu.RLock()
	for id, runtime := range m.server.runtimes {
		group, exists := snapshot.Groups[id]
		if !exists {
			continue
		}
		if positionMS, ok := runtime.positionMS(); ok {
			group.PositionMS = positionMS
		}
		group.OpusBitrateBPS, group.PlayAheadMS, group.CongestionState = runtime.telemetrySnapshot()
		snapshot.Groups[id] = group
	}
	m.server.runtimesMu.RUnlock()

	m.server.clientsMu.RLock()
	for id, client := range m.server.clients {
		speaker, exists := snapshot.Speakers[id]
		if !exists || client == nil {
			continue
		}
		stats := client.NetworkStats()
		speaker.SendQueueFillPct = stats.SendQueueFillPct
		speaker.WriteLatencyP99MS = stats.WriteLatencyP99MS
		speaker.DeliveryDelayP99MS = stats.DeliveryDelayP99MS
		snapshot.Speakers[id] = speaker
	}
	m.server.clientsMu.RUnlock()
	return snapshot, nil
}

func (m *serverMultiroomCoordinator) Subscribe(ctx context.Context, afterRevision uint64) (<-chan MultiroomEvent, error) {
	return m.state.Subscribe(ctx, afterRevision)
}

func (m *serverMultiroomCoordinator) SendSpeakerCommand(ctx context.Context, speakerID string, command protocol.PlayerCommand) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	before, err := m.state.Snapshot(ctx)
	if err != nil {
		return err
	}
	if err := m.sendSpeakerCommandLocked(ctx, speakerID, command); err != nil {
		return err
	}
	if err := m.reflectSpeakerCommandsLocked(ctx, map[string]protocol.PlayerCommand{speakerID: command}); err != nil {
		m.compensateSpeakerCommands(context.WithoutCancel(ctx), before, map[string]protocol.PlayerCommand{speakerID: command})
		return err
	}
	return nil
}

func (m *serverMultiroomCoordinator) SendGroupSpeakerCommand(ctx context.Context, groupID string, command protocol.PlayerCommand) (GroupSpeakerControlResult, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snapshot, err := m.state.Snapshot(ctx)
	if err != nil {
		return GroupSpeakerControlResult{}, 0, err
	}
	group, exists := snapshot.Groups[groupID]
	if !exists {
		return GroupSpeakerControlResult{}, snapshot.Revision, fmt.Errorf("%w: group %q", ErrMultiroomNotFound, groupID)
	}
	result := GroupSpeakerControlResult{GroupID: groupID, Command: command, Targets: []string{}, Failures: []SpeakerControlFailure{}}
	succeeded := make(map[string]protocol.PlayerCommand)
	for _, speakerID := range group.Members {
		speaker, exists := snapshot.Speakers[speakerID]
		if exists && !speakerHasRole(speaker, "player") {
			continue
		}
		if !exists || !speaker.Online {
			result.Failures = append(result.Failures, SpeakerControlFailure{SpeakerID: speakerID, Code: "speaker_offline", Message: fmt.Sprintf("speaker %q is offline", speakerID)})
			continue
		}
		if err := m.sendSpeakerCommandLocked(ctx, speakerID, command); err != nil {
			result.Failures = append(result.Failures, speakerControlFailure(speakerID, err))
			continue
		}
		succeeded[speakerID] = command
		result.Targets = append(result.Targets, speakerID)
	}
	if err := m.reflectSpeakerCommandsLocked(ctx, succeeded); err != nil {
		m.compensateSpeakerCommands(context.WithoutCancel(ctx), snapshot, succeeded)
		return GroupSpeakerControlResult{}, snapshot.Revision, err
	}
	updated, err := m.state.Snapshot(ctx)
	if err != nil {
		return GroupSpeakerControlResult{}, snapshot.Revision, err
	}
	return result, updated.Revision, nil
}

func (m *serverMultiroomCoordinator) sendSpeakerCommandLocked(ctx context.Context, speakerID string, command protocol.PlayerCommand) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	speakerID = strings.TrimSpace(speakerID)
	m.server.clientsMu.RLock()
	client := m.server.clients[speakerID]
	m.server.clientsMu.RUnlock()
	if client == nil || !client.HasRole("player") {
		return ErrSpeakerControlOffline
	}
	if !clientSupportsPlayerCommand(client, command.Command) {
		return ErrSpeakerControlUnsupported
	}
	return client.Send("server/command", protocol.ServerCommandMessage{Player: &command})
}

func (m *serverMultiroomCoordinator) reflectSpeakerCommandsLocked(ctx context.Context, commands map[string]protocol.PlayerCommand) error {
	if len(commands) == 0 {
		return nil
	}
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	beforeSpeakers := make(map[string]MultiroomSpeakerSnapshot, len(commands))
	beforeGroups := make(map[string]multiroomGroupState)
	touchedGroups := make(map[string]struct{})
	for speakerID, command := range commands {
		speaker, exists := m.state.speakers[speakerID]
		if !exists {
			return ErrSpeakerControlOffline
		}
		beforeSpeakers[speakerID] = speaker
		if _, captured := beforeGroups[speaker.GroupID]; !captured {
			beforeGroups[speaker.GroupID] = m.state.groups[speaker.GroupID]
		}
		switch command.Command {
		case "volume":
			speaker.Volume = clampInt(command.Volume, 0, 100)
		case "mute":
			speaker.Muted = command.Mute
		case "set_static_delay":
			speaker.StaticDelayMS = command.StaticDelayMS
		case "set_channel_role":
			if role, ok := protocol.NormalizeChannelRole(command.ChannelRole); ok {
				speaker.ChannelRole = role
				m.server.clientsMu.RLock()
				if client := m.server.clients[speakerID]; client != nil {
					client.SetChannelRole(role)
				}
				m.server.clientsMu.RUnlock()
			}
		default:
			continue
		}
		m.state.speakers[speakerID] = speaker
		touchedGroups[speaker.GroupID] = struct{}{}
	}
	groupID := ""
	for touchedGroupID := range touchedGroups {
		m.state.refreshGroupControlsLocked(touchedGroupID)
		if groupID == "" {
			groupID = touchedGroupID
		}
	}
	snapshot := m.state.snapshotLocked()
	snapshot.Revision = m.state.revision + 1
	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			for speakerID, speaker := range beforeSpeakers {
				m.state.speakers[speakerID] = speaker
			}
			for beforeGroupID, group := range beforeGroups {
				m.state.groups[beforeGroupID] = group
			}
			return fmt.Errorf("persist multiroom state: %w", err)
		}
	}
	m.state.revision = snapshot.Revision
	event := MultiroomEvent{Revision: snapshot.Revision, Type: MultiroomEventSpeakerUpdated, GroupID: groupID, Snapshot: snapshot}
	m.state.appendHistoryLocked(event)
	m.state.publishLocked(event)
	return nil
}

func (m *serverMultiroomCoordinator) compensateSpeakerCommands(ctx context.Context, before MultiroomSnapshot, commands map[string]protocol.PlayerCommand) {
	for speakerID, command := range commands {
		speaker, exists := before.Speakers[speakerID]
		if !exists {
			continue
		}
		compensation := protocol.PlayerCommand{Command: command.Command}
		switch command.Command {
		case "volume":
			compensation.Volume = speaker.Volume
		case "mute":
			compensation.Mute = speaker.Muted
		case "set_static_delay":
			compensation.StaticDelayMS = speaker.StaticDelayMS
		case "set_channel_role":
			role := speaker.ChannelRole
			if role == "" {
				role = protocol.ChannelRoleStereo
			}
			compensation.ChannelRole = role
		default:
			continue
		}
		if err := m.sendSpeakerCommandLocked(ctx, speakerID, compensation); err != nil {
			log.Printf("Compensating %s command to %s failed: %v", command.Command, speakerID, err)
		}
	}
}

func (m *serverMultiroomCoordinator) Apply(ctx context.Context, cmd MultiroomCommand) (MultiroomResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applyLocked(ctx, cmd)
}

func (m *serverMultiroomCoordinator) applyLocked(ctx context.Context, cmd MultiroomCommand) (MultiroomResult, error) {
	cmd.IdempotencyKey = strings.TrimSpace(cmd.IdempotencyKey)
	if cmd.IdempotencyKey != "" {
		m.state.mu.Lock()
		cached, exists := m.state.idempotency[cmd.IdempotencyKey]
		m.state.mu.Unlock()
		if exists {
			if !sameIdempotentCommand(cached.command, cmd) {
				return MultiroomResult{}, fmt.Errorf("%w: idempotency key %q was already used for another command", ErrMultiroomInvalidCommand, cmd.IdempotencyKey)
			}
			result := cached.result
			result.IdempotentReplay = true
			return result, nil
		}
	}
	if cmd.Control == PlaybackControlSeekRelative {
		if cmd.PositionMS == nil {
			return MultiroomResult{}, fmt.Errorf("%w: position_ms is required for %q", ErrMultiroomInvalidCommand, cmd.Control)
		}
		m.server.runtimesMu.RLock()
		runtime := m.server.runtimes[strings.TrimSpace(cmd.GroupID)]
		m.server.runtimesMu.RUnlock()
		if runtime == nil {
			return MultiroomResult{}, fmt.Errorf("%w: group %q", ErrMultiroomNotFound, cmd.GroupID)
		}
		positionMS, ok := runtime.positionMS()
		if !ok {
			return MultiroomResult{}, fmt.Errorf("%w: group source does not support seeking", ErrMultiroomInvalidCommand)
		}
		target := positionMS + *cmd.PositionMS
		if target < 0 {
			target = 0
		}
		cmd.ResolvedPositionMS = &target
	}
	before, err := m.state.Snapshot(ctx)
	if err != nil {
		return MultiroomResult{}, err
	}
	candidate, err := m.preview(ctx, cmd)
	if err != nil {
		return MultiroomResult{}, err
	}

	var prepared AudioSource
	var preparedGroupID string
	var preloadSwapGroupID string
	var preloadSwapSpec SourceSpec
	var preloadSwapRuntime *groupRuntime
	var suppressCrossfadeGroupID string
	reservedPreload := false
	closePrepared := true
	defer func() {
		if reservedPreload && preloadSwapRuntime != nil && prepared != nil {
			_ = preloadSwapRuntime.setPreloadedSource(preloadSwapSpec, prepared)
			prepared = nil
		}
		if closePrepared && prepared != nil {
			_ = prepared.Close()
		}
	}()
	for id, spec := range candidate.Snapshot.Groups {
		m.server.runtimesMu.RLock()
		runtime := m.server.runtimes[id]
		needsSource := runtime == nil || runtime.sourceSpec != spec.Source
		m.server.runtimesMu.RUnlock()
		if id == strings.TrimSpace(cmd.GroupID) {
			switch cmd.Control {
			case PlaybackControlNext, PlaybackControlPrevious:
				needsSource = true
				suppressCrossfadeGroupID = id
			case PlaybackControlPlay:
				needsSource = runtime != nil && runtime.group.PlaybackState() == "stopped"
			case PlaybackControlTrackEnded:
				needsSource = candidate.Snapshot.Groups[id].Playlist != nil && candidate.Snapshot.Groups[id].PlaybackState == "playing"
			case PlaybackControlSeek, PlaybackControlSeekRelative:
				needsSource = true
				suppressCrossfadeGroupID = id
			}
		}
		if !needsSource {
			continue
		}
		if id == strings.TrimSpace(cmd.GroupID) && cmd.Control == PlaybackControlTrackEnded && runtime != nil && spec.PlaybackState == "playing" && runtime.canSwapToPreloaded(spec.Source) {
			preloadSwapGroupID = id
			preloadSwapSpec = spec.Source
			continue
		}
		if preparedGroupID != "" {
			return MultiroomResult{}, fmt.Errorf("%w: one command cannot replace multiple group sources", ErrMultiroomInvalidCommand)
		}
		if m.sourceFactory == nil {
			return MultiroomResult{}, ErrSourceFactoryUnavailable
		}
		prepared, err = m.sourceFactory(ctx, spec.Source)
		if err != nil {
			return MultiroomResult{}, fmt.Errorf("open group source: %w", err)
		}
		preparedGroupID = id
		if suppressCrossfadeGroupID == "" && id == strings.TrimSpace(cmd.GroupID) && cmd.Control != PlaybackControlTrackEnded {
			suppressCrossfadeGroupID = id
		}
		if (cmd.Control == PlaybackControlSeek || cmd.Control == PlaybackControlSeekRelative) && id == strings.TrimSpace(cmd.GroupID) {
			seekable, ok := prepared.(SeekableAudioSource)
			if !ok {
				return MultiroomResult{}, fmt.Errorf("%w: group source does not support seeking", ErrMultiroomInvalidCommand)
			}
			target := cmd.PositionMS
			if cmd.ResolvedPositionMS != nil {
				target = cmd.ResolvedPositionMS
			}
			actual, seekErr := seekable.SeekMS(*target)
			if seekErr != nil {
				return MultiroomResult{}, fmt.Errorf("seek group source: %w", seekErr)
			}
			cmd.ResolvedPositionMS = &actual
			candidate, err = m.preview(ctx, cmd)
			if err != nil {
				return MultiroomResult{}, err
			}
		}
	}
	m.server.topologyMu.Lock()
	defer m.server.topologyMu.Unlock()
	if preloadSwapGroupID != "" {
		m.server.runtimesMu.RLock()
		preloadSwapRuntime = m.server.runtimes[preloadSwapGroupID]
		m.server.runtimesMu.RUnlock()
		if preloadSwapRuntime != nil {
			prepared = preloadSwapRuntime.takePreloadedSource(preloadSwapSpec)
		}
		if prepared == nil {
			if m.sourceFactory == nil {
				return MultiroomResult{}, ErrSourceFactoryUnavailable
			}
			prepared, err = m.sourceFactory(ctx, preloadSwapSpec)
			if err != nil {
				return MultiroomResult{}, fmt.Errorf("open group source: %w", err)
			}
		} else {
			reservedPreload = true
		}
		preparedGroupID = preloadSwapGroupID
	}
	if err := m.validateReconcile(candidate.Snapshot, preparedGroupID, prepared); err != nil {
		return MultiroomResult{}, err
	}
	dispatched, err := m.dispatchGroupSpeakerControls(context.WithoutCancel(ctx), cmd, candidate.Snapshot, before)
	if err != nil {
		return MultiroomResult{}, err
	}
	if m.store != nil {
		if err := m.store.Save(ctx, candidate.Snapshot); err != nil {
			m.compensateGroupSpeakerControls(context.WithoutCancel(ctx), cmd, before, dispatched)
			return MultiroomResult{}, fmt.Errorf("persist multiroom state: %w", err)
		}
	}
	if reservedPreload {
		reservedPreload = false
		if preloadSwapRuntime != nil && preloadSwapRuntime.swapToPreparedSource(preloadSwapSpec, prepared) {
			prepared = nil
			preparedGroupID = ""
		}
	}
	// Once durable state has been replaced, finish the in-memory commit even if
	// the HTTP client disconnects. On restart the same desired state is loaded.
	if m.reconcile(candidate.Snapshot, preparedGroupID, prepared, suppressCrossfadeGroupID) {
		closePrepared = false
	}
	result, err := m.state.Apply(context.WithoutCancel(ctx), cmd)
	if err != nil {
		m.compensateGroupSpeakerControls(context.WithoutCancel(ctx), cmd, before, dispatched)
		return MultiroomResult{}, err
	}
	if cmd.Type == MultiroomCommandSetSpeakerChannelRole {
		speakerID := strings.TrimSpace(cmd.SpeakerID)
		if role, ok := protocol.NormalizeChannelRole(cmd.ChannelRole); ok {
			m.server.clientsMu.RLock()
			client := m.server.clients[speakerID]
			m.server.clientsMu.RUnlock()
			if client != nil {
				client.SetChannelRole(role)
				if client.HasRole("player") {
					_ = client.Send("server/command", protocol.ServerCommandMessage{
						Player: &protocol.PlayerCommand{
							Command:     "set_channel_role",
							ChannelRole: role,
						},
					})
				}
			}
		}
	}
	m.syncPreloads(context.WithoutCancel(ctx), candidate.Snapshot)
	return result, nil
}

func clientSupportsPlayerCommand(client *ServerClient, command string) bool {
	for _, supported := range client.SupportedCommands() {
		if supported == command {
			return true
		}
	}
	return false
}

func (m *serverMultiroomCoordinator) validateReconcile(snapshot MultiroomSnapshot, preparedGroupID string, prepared AudioSource) error {
	m.server.runtimesMu.RLock()
	defer m.server.runtimesMu.RUnlock()
	for id := range snapshot.Groups {
		if m.server.runtimes[id] == nil && (id != preparedGroupID || prepared == nil) {
			return fmt.Errorf("%w: no source prepared for group %q", ErrSourceFactoryUnavailable, id)
		}
	}
	return nil
}

func (m *serverMultiroomCoordinator) dispatchGroupSpeakerControls(ctx context.Context, cmd MultiroomCommand, snapshot, before MultiroomSnapshot) ([]string, error) {
	groupID := strings.TrimSpace(cmd.GroupID)
	group, ok := snapshot.Groups[groupID]
	if !ok {
		return nil, nil
	}
	var commandName string
	switch cmd.Control {
	case PlaybackControlVolume, PlaybackControlVolumeRel:
		commandName = "volume"
	case PlaybackControlMute, PlaybackControlUnmute, PlaybackControlToggleMute:
		commandName = "mute"
	default:
		return nil, nil
	}
	targets := make([]string, 0, len(group.Members))
	for _, speakerID := range group.Members {
		speaker, exists := snapshot.Speakers[speakerID]
		if !exists || !speakerHasRole(speaker, "player") {
			continue
		}
		m.server.clientsMu.RLock()
		client := m.server.clients[speakerID]
		m.server.clientsMu.RUnlock()
		if client == nil || !client.HasRole("player") {
			return nil, fmt.Errorf("group %s speaker %s: %w", groupID, speakerID, ErrSpeakerControlOffline)
		}
		if !clientSupportsPlayerCommand(client, commandName) {
			return nil, fmt.Errorf("group %s speaker %s: %w", groupID, speakerID, ErrSpeakerControlUnsupported)
		}
		targets = append(targets, speakerID)
	}
	dispatched := make([]string, 0, len(targets))
	for _, speakerID := range targets {
		speaker := snapshot.Speakers[speakerID]
		command := protocol.PlayerCommand{Command: commandName, Volume: speaker.Volume, Mute: speaker.Muted}
		if err := m.sendSpeakerCommandLocked(ctx, speakerID, command); err != nil {
			m.compensateGroupSpeakerControls(context.WithoutCancel(ctx), cmd, before, dispatched)
			return nil, fmt.Errorf("group %s speaker %s: %w", groupID, speakerID, err)
		}
		dispatched = append(dispatched, speakerID)
	}
	return dispatched, nil
}

func (m *serverMultiroomCoordinator) compensateGroupSpeakerControls(ctx context.Context, cmd MultiroomCommand, before MultiroomSnapshot, speakerIDs []string) {
	commandName := ""
	switch cmd.Control {
	case PlaybackControlVolume, PlaybackControlVolumeRel:
		commandName = "volume"
	case PlaybackControlMute, PlaybackControlUnmute, PlaybackControlToggleMute:
		commandName = "mute"
	}
	for _, speakerID := range speakerIDs {
		speaker, exists := before.Speakers[speakerID]
		if !exists || commandName == "" {
			continue
		}
		command := protocol.PlayerCommand{Command: commandName, Volume: speaker.Volume, Mute: speaker.Muted}
		if err := m.sendSpeakerCommandLocked(ctx, speakerID, command); err != nil {
			log.Printf("Compensating %s command to %s failed: %v", commandName, speakerID, err)
		}
	}
}

func (m *serverMultiroomCoordinator) preview(ctx context.Context, cmd MultiroomCommand) (MultiroomResult, error) {
	snapshot, err := m.state.Snapshot(ctx)
	if err != nil {
		return MultiroomResult{}, err
	}
	preview := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: snapshot.DefaultGroupID}).(*multiroomCoordinator)
	if err := preview.restoreSnapshot(snapshot); err != nil {
		return MultiroomResult{}, err
	}
	cmd.IdempotencyKey = ""
	return preview.Apply(ctx, cmd)
}

func (m *serverMultiroomCoordinator) syncPreloads(ctx context.Context, snapshot MultiroomSnapshot) {
	if m.sourceFactory == nil {
		return
	}
	for id, spec := range snapshot.Groups {
		m.server.runtimesMu.RLock()
		runtime := m.server.runtimes[id]
		m.server.runtimesMu.RUnlock()
		if runtime == nil {
			continue
		}
		preloadSpec, ok := nextPreloadSourceSpec(spec.Playlist, spec.PlaybackState)
		if !ok {
			runtime.clearPreloadedSource()
			continue
		}
		if runtime.hasPreloadedSource(preloadSpec) {
			continue
		}
		source, err := m.sourceFactory(ctx, preloadSpec)
		if err != nil {
			log.Printf("Group %s failed to preload playlist source %q: %v", id, preloadSpec.URI, err)
			runtime.clearPreloadedSource()
			continue
		}
		if err := runtime.setPreloadedSource(preloadSpec, source); err != nil {
			log.Printf("Group %s failed to store preloaded source %q: %v", id, preloadSpec.URI, err)
		}
	}
}

func nextPreloadSourceSpec(playlist *PlaylistSpec, playbackState string) (SourceSpec, bool) {
	if playbackState != "playing" || playlist == nil || len(playlist.Tracks) == 0 || playlist.CurrentIndex < 0 || playlist.CurrentIndex >= len(playlist.Tracks) {
		return SourceSpec{}, false
	}
	next := clonePlaylist(playlist)
	switch next.Repeat {
	case "one":
	case "all":
		next.CurrentIndex = nextPlaylistIndex(next)
	default:
		if playlistFinished(next) {
			return SourceSpec{}, false
		}
		next.CurrentIndex = nextPlaylistIndex(next)
	}
	source := next.Tracks[next.CurrentIndex]
	source.SinglePass = true
	return source, true
}

func (m *serverMultiroomCoordinator) reconcile(snapshot MultiroomSnapshot, preparedGroupID string, prepared AudioSource, suppressCrossfadeGroupID string) bool {
	m.server.runtimesMu.Lock()
	defer m.server.runtimesMu.Unlock()
	preparedConsumed := false

	for id, spec := range snapshot.Groups {
		runtime := m.server.runtimes[id]
		if runtime == nil {
			runtime = newGroupRuntime(id, spec.Name, spec.Source, prepared, m.server.getClockMicros, m.server.controllerConfig(id, spec.Playlist))
			runtime.slowClientMaxDrops = m.server.slowClientMaxDrops()
			if spec.PlaybackState != "" {
				runtime.group.SetPlaybackState(spec.PlaybackState)
			}
			if id == suppressCrossfadeGroupID {
				runtime.suppressCrossfade = true
			}
			m.server.runtimes[id] = runtime
			preparedConsumed = true
		} else if id == preparedGroupID && prepared != nil {
			members := runtime.group.Clients()
			replacement := newGroupRuntime(id, spec.Name, spec.Source, prepared, m.server.getClockMicros, m.server.controllerConfig(id, spec.Playlist))
			replacement.slowClientMaxDrops = m.server.slowClientMaxDrops()
			replacement.sharedOpus.inheritStateFrom(runtime.sharedOpus)
			if spec.PlaybackState != "" {
				replacement.group.SetPlaybackState(spec.PlaybackState)
			}
			for _, client := range members {
				runtime.group.removeClient(client)
				transitionClientGroup(client, id, client.HasRole("player") && client.Codec() != "")
				replacement.group.addClient(client)
			}
			_ = runtime.Close()
			runtime = replacement
			if id == suppressCrossfadeGroupID {
				runtime.suppressCrossfade = true
			}
			m.server.runtimes[id] = replacement
			preparedConsumed = true
		}
		runtime.mu.Lock()
		runtime.name = spec.Name
		runtime.mu.Unlock()
		runtime.setDSP(spec.DSP)
		runtime.setPlaybackState(spec.PlaybackState)
		if controller, ok := runtime.group.GetRole("controller").(*ControllerGroupRole); ok {
			controller.SetTransportState(spec.Volume, spec.Muted, spec.PositionMS, 0)
			if spec.Playlist != nil {
				controller.SetRepeat(spec.Playlist.Repeat)
				controller.SetShuffle(spec.Playlist.Shuffle)
			}
		}
	}

	for id, runtime := range m.server.runtimes {
		if _, exists := snapshot.Groups[id]; exists {
			continue
		}
		_ = runtime.Close()
		delete(m.server.runtimes, id)
	}

	targets := make(map[string]string)
	for groupID, group := range snapshot.Groups {
		for _, speakerID := range group.Members {
			targets[speakerID] = groupID
		}
	}
	m.server.clientsMu.RLock()
	clients := make([]*ServerClient, 0, len(m.server.clients))
	for _, client := range m.server.clients {
		clients = append(clients, client)
	}
	m.server.clientsMu.RUnlock()
	for _, client := range clients {
		targetID := targets[client.ID()]
		if targetID == "" {
			targetID = snapshot.DefaultGroupID
		}
		if client.GroupID() == targetID {
			continue
		}
		oldRuntime := m.server.runtimes[client.GroupID()]
		newRuntime := m.server.runtimes[targetID]
		if newRuntime == nil {
			continue // validateReconcile proved this cannot occur.
		}
		if oldRuntime != nil {
			oldRuntime.group.removeClient(client)
		}
		transitionClientGroup(client, targetID, true)
		newRuntime.group.addClient(client)
	}
	return preparedConsumed
}

func (m *serverMultiroomCoordinator) connectClient(client *ServerClient) *groupRuntime {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.server.topologyMu.Lock()
	defer m.server.topologyMu.Unlock()

	m.state.mu.Lock()
	speaker := m.state.speakers[client.ID()]
	groupID := speaker.GroupID
	if _, exists := m.state.groups[groupID]; !exists {
		groupID = m.state.defaultGroupID
	}
	speaker.ID = client.ID()
	speaker.Name = client.Name()
	speaker.Roles = client.Roles()
	speaker.GroupID = groupID
	speaker.Online = true
	speaker.State = client.State()
	speaker.Roles = client.Roles()
	speaker.Volume = client.Volume()
	speaker.Muted = client.Muted()
	speaker.Codec = client.Codec()
	speaker.StaticDelayMS = client.StaticDelayMS()
	if speaker.ChannelRole != "" {
		client.SetChannelRole(speaker.ChannelRole)
	} else if role := client.ChannelRole(); role != "" {
		speaker.ChannelRole = role
	}
	speaker.BufferCapacityBytes = client.BufferCapacityBytes()
	speaker.SupportedCommands = client.SupportedCommands()
	m.state.speakers[client.ID()] = speaker
	group := m.state.groups[groupID]
	group.Members[client.ID()] = struct{}{}
	m.state.groups[groupID] = group
	m.state.refreshGroupControlsLocked(groupID)
	m.state.recordEventLocked(MultiroomEventTopologyChanged, groupID)
	m.state.mu.Unlock()

	m.server.runtimesMu.RLock()
	runtime := m.server.runtimes[groupID]
	m.server.runtimesMu.RUnlock()
	return runtime
}

func (m *serverMultiroomCoordinator) disconnectClient(client *ServerClient) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.server.topologyMu.Lock()
	defer m.server.topologyMu.Unlock()
	if runtime := m.server.runtimeForClient(client); runtime != nil {
		runtime.group.removeClient(client)
	}
	m.state.mu.Lock()
	speaker := m.state.speakers[client.ID()]
	speaker.Online = false
	m.state.speakers[client.ID()] = speaker
	m.state.recordEventLocked(MultiroomEventTopologyChanged, speaker.GroupID)
	m.state.mu.Unlock()
}

func (m *serverMultiroomCoordinator) clientStateChanged(client *ServerClient) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	speaker, exists := m.state.speakers[client.ID()]
	if !exists {
		return
	}
	speaker.State = client.State()
	speaker.Volume = client.Volume()
	speaker.Muted = client.Muted()
	speaker.Codec = client.Codec()
	speaker.StaticDelayMS = client.StaticDelayMS()
	speaker.BufferCapacityBytes = client.BufferCapacityBytes()
	speaker.SupportedCommands = client.SupportedCommands()
	m.state.speakers[client.ID()] = speaker
	m.state.refreshGroupControlsLocked(speaker.GroupID)
	m.state.recordEventLocked(MultiroomEventSpeakerUpdated, speaker.GroupID)
}
