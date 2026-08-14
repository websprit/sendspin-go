// ABOUTME: Binds the pure multiroom coordinator to live Sendspin group runtimes
// ABOUTME: Opens sources and atomically reconciles connected speakers after commands
package sendspin

import (
	"context"
	"errors"
	"fmt"
	"log"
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

func (m *serverMultiroomCoordinator) Snapshot(ctx context.Context) (MultiroomSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snapshot, err := m.state.Snapshot(ctx)
	if err != nil {
		return MultiroomSnapshot{}, err
	}
	m.server.runtimesMu.RLock()
	defer m.server.runtimesMu.RUnlock()
	for id, runtime := range m.server.runtimes {
		positionMS, ok := runtime.positionMS()
		if !ok {
			continue
		}
		group := snapshot.Groups[id]
		group.PositionMS = positionMS
		snapshot.Groups[id] = group
	}
	return snapshot, nil
}

func (m *serverMultiroomCoordinator) Subscribe(ctx context.Context, afterRevision uint64) (<-chan MultiroomEvent, error) {
	return m.state.Subscribe(ctx, afterRevision)
}

func (m *serverMultiroomCoordinator) SendSpeakerCommand(ctx context.Context, speakerID string, command protocol.PlayerCommand) error {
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

func (m *serverMultiroomCoordinator) Apply(ctx context.Context, cmd MultiroomCommand) (MultiroomResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
	if m.store != nil {
		if err := m.store.Save(ctx, candidate.Snapshot); err != nil {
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
		return MultiroomResult{}, err
	}
	m.syncPreloads(context.WithoutCancel(ctx), candidate.Snapshot)
	return result, nil
}

func clientSupportsPlayerCommand(client *ServerClient, command string) bool {
	if client.capabilities == nil {
		return false
	}
	for _, supported := range client.capabilities.SupportedCommands {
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
			if id == suppressCrossfadeGroupID {
				runtime.suppressCrossfade = true
			}
			m.server.runtimes[id] = runtime
			preparedConsumed = true
		} else if id == preparedGroupID && prepared != nil {
			members := runtime.group.Clients()
			replacement := newGroupRuntime(id, spec.Name, spec.Source, prepared, m.server.getClockMicros, m.server.controllerConfig(id, spec.Playlist))
			for _, client := range members {
				runtime.group.removeClient(client)
				transitionClientGroup(client, id, true)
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
		runtime.group.SetPlaybackState(spec.PlaybackState)
		if controller, ok := runtime.group.GetRole("controller").(*ControllerGroupRole); ok && spec.Playlist != nil {
			controller.SetRepeat(spec.Playlist.Repeat)
			controller.SetShuffle(spec.Playlist.Shuffle)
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
	speaker.GroupID = groupID
	speaker.Online = true
	speaker.State = client.State()
	speaker.Volume = client.Volume()
	speaker.Muted = client.Muted()
	speaker.Codec = client.Codec()
	speaker.StaticDelayMS = client.StaticDelayMS()
	speaker.BufferCapacityBytes = client.BufferCapacityBytes()
	speaker.SupportedCommands = client.SupportedCommands()
	m.state.speakers[client.ID()] = speaker
	group := m.state.groups[groupID]
	group.Members[client.ID()] = struct{}{}
	m.state.groups[groupID] = group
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
	m.state.recordEventLocked(MultiroomEventSpeakerUpdated, speaker.GroupID)
}
