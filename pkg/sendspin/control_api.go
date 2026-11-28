// ABOUTME: HTTP/WebSocket adapter for the Android-facing multiroom control API
// ABOUTME: Translates JSON, auth, ETags, and replay streams to MultiroomCoordinator commands
package sendspin

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
	"github.com/gorilla/websocket"
)

var (
	ErrSpeakerControlOffline     = errors.New("speaker offline")
	ErrSpeakerControlUnsupported = errors.New("speaker unsupported command")
)

type controlAPIError struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Revision uint64 `json:"revision,omitempty"`
}

type controlAPIServer struct {
	coordinator MultiroomCoordinator
	library     *Library
	security    TrustedDeviceStore
	token       string
	startedAt   time.Time
	upgrader    websocket.Upgrader
}

type observabilitySnapshot struct {
	Revision       uint64
	SpeakersTotal  int
	SpeakersOnline int
	GroupsTotal    int
	GroupsPlaying  int
	LibraryTracks  int
	Groups         []diagnosticsGroup `json:"groups"`
}

type diagnosticsGroup struct {
	ID            string     `json:"id"`
	PlaybackState string     `json:"playback_state"`
	MemberCount   int        `json:"member_count"`
	CurrentSource SourceSpec `json:"current_source"`
	PositionMS    int64      `json:"position_ms"`
}

type diagnosticsResponse struct {
	Revision       uint64             `json:"revision"`
	SpeakersTotal  int                `json:"speakers_total"`
	SpeakersOnline int                `json:"speakers_online"`
	GroupsTotal    int                `json:"groups_total"`
	GroupsPlaying  int                `json:"groups_playing"`
	LibraryTracks  int                `json:"library_tracks"`
	Groups         []diagnosticsGroup `json:"groups"`
}

type controlMembersRequest struct {
	Members []string `json:"members"`
}

type controlTopologyRequest struct {
	Topology map[string][]string `json:"topology"`
}

type controlPlaybackRequest struct {
	Command        PlaybackControl `json:"command"`
	PositionMS     *int64          `json:"position_ms,omitempty"`
	Volume         *int            `json:"volume,omitempty"`
	VolumeRelative *int            `json:"volume_relative,omitempty"`
}

type controlPlaylistsResponse struct {
	Playlists map[string]PlaylistSpec `json:"playlists"`
}

type controlSpeakerCommandSender interface {
	SendSpeakerCommand(context.Context, string, protocol.PlayerCommand) error
}

type controlSpeakerGroupSwitcher interface {
	SwitchSpeakerGroup(context.Context, string) (MultiroomResult, error)
}

type controlGroupSpeakerCommandSender interface {
	SendGroupSpeakerCommand(context.Context, string, protocol.PlayerCommand) (GroupSpeakerControlResult, uint64, error)
}

type controlSpeakerControlRequest struct {
	Command       string  `json:"command"`
	Volume        *int    `json:"volume,omitempty"`
	Mute          *bool   `json:"mute,omitempty"`
	StaticDelayMS *int    `json:"static_delay_ms,omitempty"`
	ChannelRole   *string `json:"channel_role,omitempty"`
}

type controlSpeakerChannelRoleRequest struct {
	ChannelRole string `json:"channel_role"`
}

type SpeakerControlTarget struct {
	SpeakerID string                 `json:"speaker_id"`
	Command   protocol.PlayerCommand `json:"command"`
}

type SpeakerControlFailure struct {
	SpeakerID string `json:"speaker_id"`
	Code      string `json:"code"`
	Message   string `json:"message"`
}

type GroupSpeakerControlResult struct {
	GroupID  string                  `json:"group_id"`
	Command  protocol.PlayerCommand  `json:"command"`
	Targets  []string                `json:"targets"`
	Failures []SpeakerControlFailure `json:"failures"`
}

func registerControlAPI(mux *http.ServeMux, coordinator MultiroomCoordinator, token string, libraries ...*Library) {
	registerControlAPIWithSecurityStore(mux, coordinator, token, nil, libraries...)
}

func registerControlAPIWithSecurityStore(mux *http.ServeMux, coordinator MultiroomCoordinator, token string, security TrustedDeviceStore, libraries ...*Library) {
	var library *Library
	if len(libraries) != 0 {
		library = libraries[0]
	}
	api := &controlAPIServer{
		coordinator: coordinator,
		library:     library,
		security:    security,
		token:       strings.TrimSpace(token),
		startedAt:   time.Now(),
		upgrader: websocket.Upgrader{
			CheckOrigin: sameOriginOrNativeClient,
		},
	}
	mux.Handle("/healthz", http.HandlerFunc(api.handleHealthz))
	mux.Handle("/api/v1/", api)
}

func (api *controlAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if api.token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+api.token)) != 1 {
		api.writeError(w, r, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token", nil)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	if path == "/diagnostics" && r.Method != http.MethodGet {
		api.writeError(w, r, http.StatusNotFound, "not_found", "control API route not found", nil)
		return
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			api.writeError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", "write requests require Content-Type: application/json", err)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	}

	switch {
	case path == "/snapshot" && r.Method == http.MethodGet:
		api.handleSnapshot(w, r)
	case path == "/diagnostics" && r.Method == http.MethodGet:
		api.handleDiagnostics(w, r)
	case path == "/security" && r.Method == http.MethodGet:
		api.handleSecurity(w, r)
	case strings.HasPrefix(path, "/security/trusted-devices/") && r.Method == http.MethodDelete:
		api.handleDeleteTrustedDevice(w, r, strings.TrimPrefix(path, "/security/trusted-devices/"))
	case path == "/library/tracks" && r.Method == http.MethodGet:
		api.handleLibraryTracks(w, r)
	case path == "/library/refresh" && r.Method == http.MethodPost:
		api.handleLibraryRefresh(w, r)
	case strings.HasPrefix(path, "/library/tracks/") && strings.HasSuffix(path, "/artwork") && r.Method == http.MethodGet:
		api.handleLibraryTrackArtwork(w, r, strings.TrimPrefix(path, "/library/tracks/"))
	case path == "/playlists" && r.Method == http.MethodGet:
		api.handleListPlaylists(w, r)
	case strings.HasPrefix(path, "/playlists/"):
		api.handlePlaylistPath(w, r, strings.TrimPrefix(path, "/playlists/"))
	case path == "/groups" && r.Method == http.MethodPost:
		api.handleCreateGroup(w, r)
	case path == "/topology" && r.Method == http.MethodPut:
		api.handleReplaceTopology(w, r)
	case path == "/events" && r.Method == http.MethodGet:
		api.handleEvents(w, r)
	case strings.HasPrefix(path, "/speakers/"):
		api.handleSpeakerPath(w, r, strings.TrimPrefix(path, "/speakers/"))
	case strings.HasPrefix(path, "/groups/"):
		api.handleGroupPath(w, r, strings.TrimPrefix(path, "/groups/"))
	default:
		api.writeError(w, r, http.StatusNotFound, "not_found", "control API route not found", nil)
	}
}

func (api *controlAPIServer) handleSecurity(w http.ResponseWriter, r *http.Request) {
	devices := []TrustedDevice{}
	if api.security != nil {
		var err error
		devices, err = api.security.ListTrustedDevices(r.Context())
		if err != nil {
			api.writeError(w, r, http.StatusInternalServerError, "security_store_failed", err.Error(), err)
			return
		}
	}
	writeControlJSON(w, http.StatusOK, api.currentRevision(r.Context()), struct {
		TrustedDevices []TrustedDevice `json:"trusted_devices"`
	}{
		TrustedDevices: devices,
	})
}

func (api *controlAPIServer) handleDeleteTrustedDevice(w http.ResponseWriter, r *http.Request, suffix string) {
	clientID := strings.Trim(suffix, "/")
	if clientID == "" || strings.Contains(clientID, "/") {
		api.writeError(w, r, http.StatusNotFound, "not_found", "trusted device route not found", nil)
		return
	}
	if api.security != nil {
		if err := api.security.DeleteTrustedDevice(r.Context(), clientID); err != nil {
			api.writeError(w, r, http.StatusInternalServerError, "security_store_failed", err.Error(), err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (api *controlAPIServer) handleListPlaylists(w http.ResponseWriter, r *http.Request) {
	snapshot, err := api.coordinator.Snapshot(r.Context())
	if err != nil {
		api.writeError(w, r, http.StatusInternalServerError, "internal_error", err.Error(), err)
		return
	}
	writeControlJSON(w, http.StatusOK, snapshot.Revision, controlPlaylistsResponse{Playlists: snapshot.NamedPlaylists})
}

func (api *controlAPIServer) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	revision := api.currentRevision(r.Context())
	writeControlJSON(w, http.StatusOK, revision, struct {
		Status        string  `json:"status"`
		UptimeSeconds float64 `json:"uptime_seconds"`
		Revision      uint64  `json:"revision"`
	}{
		Status:        "ok",
		UptimeSeconds: api.uptimeSeconds(),
		Revision:      revision,
	})
}

func (api *controlAPIServer) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	observed, err := api.observabilitySnapshot(r.Context())
	if err != nil {
		api.writeError(w, r, http.StatusInternalServerError, "diagnostics_failed", err.Error(), err)
		return
	}
	writeControlJSON(w, http.StatusOK, observed.Revision, diagnosticsResponse{
		Revision:       observed.Revision,
		SpeakersTotal:  observed.SpeakersTotal,
		SpeakersOnline: observed.SpeakersOnline,
		GroupsTotal:    observed.GroupsTotal,
		GroupsPlaying:  observed.GroupsPlaying,
		LibraryTracks:  observed.LibraryTracks,
		Groups:         observed.Groups,
	})
}

func (api *controlAPIServer) observabilitySnapshot(ctx context.Context) (observabilitySnapshot, error) {
	snapshot, err := api.coordinator.Snapshot(ctx)
	if err != nil {
		return observabilitySnapshot{}, err
	}
	observed := observabilitySnapshot{
		Revision:      snapshot.Revision,
		SpeakersTotal: len(snapshot.Speakers),
		GroupsTotal:   len(snapshot.Groups),
		Groups:        make([]diagnosticsGroup, 0, len(snapshot.Groups)),
	}
	for _, speaker := range snapshot.Speakers {
		if speaker.Online {
			observed.SpeakersOnline++
		}
	}
	for _, group := range snapshot.Groups {
		if group.PlaybackState == "playing" {
			observed.GroupsPlaying++
		}
		observed.Groups = append(observed.Groups, diagnosticsGroup{
			ID:            group.ID,
			PlaybackState: group.PlaybackState,
			MemberCount:   len(group.Members),
			CurrentSource: group.Source,
			PositionMS:    group.PositionMS,
		})
	}
	sort.Slice(observed.Groups, func(i, j int) bool {
		return observed.Groups[i].ID < observed.Groups[j].ID
	})
	if api.library != nil {
		tracks, err := api.library.Tracks("")
		if err != nil {
			return observabilitySnapshot{}, err
		}
		observed.LibraryTracks = len(tracks)
	}
	return observed, nil
}

func (api *controlAPIServer) uptimeSeconds() float64 {
	if api.startedAt.IsZero() {
		return 0
	}
	return time.Since(api.startedAt).Seconds()
}

func (api *controlAPIServer) handleLibraryTracks(w http.ResponseWriter, r *http.Request) {
	query, err := libraryQueryFromRequest(r)
	if err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_request", err.Error(), err)
		return
	}
	if api.library == nil {
		writeControlJSON(w, http.StatusOK, api.currentRevision(r.Context()), LibraryListResult{
			Tracks:  []LibraryTrack{},
			Offset:  query.Offset,
			Limit:   query.Limit,
			Artists: []string{},
			Albums:  []string{},
		})
		return
	}
	result, err := api.library.ListTracks(query)
	if err != nil {
		api.writeError(w, r, http.StatusInternalServerError, "library_scan_failed", err.Error(), err)
		return
	}
	writeControlJSON(w, http.StatusOK, api.currentRevision(r.Context()), result)
}

func (api *controlAPIServer) handleLibraryRefresh(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if err := decodeControlJSON(r, &req); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return
	}
	if api.library == nil {
		writeControlJSON(w, http.StatusOK, api.currentRevision(r.Context()), LibraryRefreshStats{Errors: []LibraryRefreshError{}})
		return
	}
	stats, err := api.library.Refresh()
	if err != nil {
		api.writeError(w, r, http.StatusInternalServerError, "library_refresh_failed", err.Error(), err)
		return
	}
	writeControlJSON(w, http.StatusOK, api.currentRevision(r.Context()), stats)
}

func libraryQueryFromRequest(r *http.Request) (LibraryQuery, error) {
	values := r.URL.Query()
	query := LibraryQuery{
		Query:  values.Get("query"),
		Artist: values.Get("artist"),
		Album:  values.Get("album"),
	}
	if raw := strings.TrimSpace(values.Get("offset")); raw != "" {
		offset, err := strconv.Atoi(raw)
		if err != nil || offset < 0 {
			return LibraryQuery{}, fmt.Errorf("offset must be a non-negative integer")
		}
		query.Offset = offset
	}
	if raw := strings.TrimSpace(values.Get("limit")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 0 {
			return LibraryQuery{}, fmt.Errorf("limit must be a non-negative integer")
		}
		query.Limit = limit
	}
	return query.normalized()
}

func (api *controlAPIServer) handleLibraryTrackArtwork(w http.ResponseWriter, r *http.Request, suffix string) {
	if api.library == nil {
		api.writeError(w, r, http.StatusNotFound, "artwork_not_found", "track artwork was not found", nil)
		return
	}
	id := strings.TrimSuffix(strings.Trim(suffix, "/"), "/artwork")
	if id == "" || strings.Contains(id, "/") {
		api.writeError(w, r, http.StatusNotFound, "artwork_not_found", "track artwork was not found", nil)
		return
	}
	data, contentType, ok, err := api.library.Artwork(id)
	if err != nil {
		api.writeError(w, r, http.StatusInternalServerError, "library_artwork_failed", err.Error(), err)
		return
	}
	if !ok {
		api.writeError(w, r, http.StatusNotFound, "artwork_not_found", "track artwork was not found", nil)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func sameOriginOrNativeClient(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && strings.EqualFold(parsed.Host, r.Host)
}

func (api *controlAPIServer) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	snapshot, err := api.coordinator.Snapshot(r.Context())
	if err != nil {
		api.writeError(w, r, http.StatusInternalServerError, "internal_error", err.Error(), err)
		return
	}
	writeControlJSON(w, http.StatusOK, snapshot.Revision, snapshot)
}

func (api *controlAPIServer) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	var group MultiroomGroupSpec
	if err := decodeControlJSON(r, &group); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return
	}
	result, err := api.apply(r, MultiroomCommand{
		Type:             MultiroomCommandCreateGroup,
		ExpectedRevision: expectedRevisionFromRequest(r),
		IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		Group:            group,
	})
	if err != nil {
		api.writeApplyError(w, r, err)
		return
	}
	status := http.StatusCreated
	if result.IdempotentReplay {
		status = http.StatusOK
	}
	writeControlJSON(w, status, result.Revision, result)
}

func (api *controlAPIServer) handleGroupPath(w http.ResponseWriter, r *http.Request, suffix string) {
	parts := strings.Split(strings.Trim(suffix, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		api.writeError(w, r, http.StatusNotFound, "not_found", "group route not found", nil)
		return
	}
	groupID := parts[0]

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodPatch:
			api.handleUpdateGroup(w, r, groupID)
		case http.MethodDelete:
			api.handleDeleteGroup(w, r, groupID)
		default:
			api.writeError(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed for group", nil)
		}
		return
	}

	if len(parts) == 2 && parts[1] == "members" && r.Method == http.MethodPut {
		api.handleReplaceMembers(w, r, groupID)
		return
	}
	if len(parts) == 2 && parts[1] == "control" && r.Method == http.MethodPost {
		api.handlePlaybackControl(w, r, groupID)
		return
	}
	if len(parts) == 2 && parts[1] == "queue" && r.Method == http.MethodPost {
		api.handleQueueCommand(w, r, groupID)
		return
	}
	if len(parts) == 2 && parts[1] == "speaker-control" && r.Method == http.MethodPost {
		api.handleGroupSpeakerControl(w, r, groupID)
		return
	}
	api.writeError(w, r, http.StatusNotFound, "not_found", "group route not found", nil)
}

func (api *controlAPIServer) handlePlaylistPath(w http.ResponseWriter, r *http.Request, suffix string) {
	name := strings.Trim(strings.TrimSpace(suffix), "/")
	if name == "" || strings.Contains(name, "/") {
		api.writeError(w, r, http.StatusNotFound, "not_found", "playlist route not found", nil)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var playlist PlaylistSpec
		if err := decodeControlJSON(r, &playlist); err != nil {
			api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
			return
		}
		result, err := api.apply(r, MultiroomCommand{
			Type:             MultiroomCommandSavePlaylist,
			ExpectedRevision: expectedRevisionFromRequest(r),
			IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
			PlaylistName:     name,
			Playlist:         &playlist,
		})
		if err != nil {
			api.writeApplyError(w, r, err)
			return
		}
		writeControlJSON(w, http.StatusOK, result.Revision, result)
	case http.MethodDelete:
		result, err := api.apply(r, MultiroomCommand{
			Type:             MultiroomCommandDeletePlaylist,
			ExpectedRevision: expectedRevisionFromRequest(r),
			IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
			PlaylistName:     name,
		})
		if err != nil {
			api.writeApplyError(w, r, err)
			return
		}
		writeControlJSON(w, http.StatusOK, result.Revision, result)
	default:
		api.writeError(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed for playlist", nil)
	}
}

func (api *controlAPIServer) handleSpeakerPath(w http.ResponseWriter, r *http.Request, suffix string) {
	parts := strings.Split(strings.Trim(suffix, "/"), "/")
	if len(parts) != 2 || parts[0] == "" {
		api.writeError(w, r, http.StatusNotFound, "not_found", "speaker route not found", nil)
		return
	}
	switch parts[1] {
	case "channel-role":
		if r.Method != http.MethodPut {
			api.writeError(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed for speaker channel role", nil)
			return
		}
		api.handleSetSpeakerChannelRole(w, r, parts[0])
	case "switch-group":
		if r.Method != http.MethodPost {
			api.writeError(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed for speaker", nil)
			return
		}
		api.handleSwitchSpeakerGroup(w, r, parts[0])
	case "control":
		if r.Method != http.MethodPost {
			api.writeError(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed for speaker", nil)
			return
		}
		api.handleSpeakerControl(w, r, parts[0])
	default:
		api.writeError(w, r, http.StatusNotFound, "not_found", "speaker route not found", nil)
	}
}

func (api *controlAPIServer) handleSetSpeakerChannelRole(w http.ResponseWriter, r *http.Request, speakerID string) {
	var req controlSpeakerChannelRoleRequest
	if err := decodeControlJSON(r, &req); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return
	}
	role, ok := protocol.NormalizeChannelRole(req.ChannelRole)
	if !ok {
		api.writeError(w, r, http.StatusBadRequest, "invalid_command", fmt.Sprintf("unsupported channel_role %q (expected stereo, left, right, or mono)", req.ChannelRole), nil)
		return
	}
	result, err := api.apply(r, MultiroomCommand{
		Type:             MultiroomCommandSetSpeakerChannelRole,
		ExpectedRevision: expectedRevisionFromRequest(r),
		IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		SpeakerID:        speakerID,
		ChannelRole:      role,
	})
	if err != nil {
		api.writeApplyError(w, r, err)
		return
	}
	writeControlJSON(w, http.StatusOK, result.Revision, result)
}

func (api *controlAPIServer) handleSwitchSpeakerGroup(w http.ResponseWriter, r *http.Request, speakerID string) {
	switcher, ok := api.coordinator.(controlSpeakerGroupSwitcher)
	if !ok {
		api.writeError(w, r, http.StatusServiceUnavailable, "speaker_switch_unavailable", "speaker group switching is unavailable", nil)
		return
	}
	result, err := switcher.SwitchSpeakerGroup(r.Context(), speakerID)
	if err != nil {
		api.writeApplyError(w, r, err)
		return
	}
	writeControlJSON(w, http.StatusOK, result.Revision, result)
}

func (api *controlAPIServer) handleSpeakerControl(w http.ResponseWriter, r *http.Request, speakerID string) {
	cmd, ok := api.decodeSpeakerControlCommand(w, r)
	if !ok {
		return
	}
	snapshot, err := api.coordinator.Snapshot(r.Context())
	if err != nil {
		api.writeError(w, r, http.StatusInternalServerError, "internal_error", err.Error(), err)
		return
	}
	speaker, exists := snapshot.Speakers[speakerID]
	if !exists {
		api.writeError(w, r, http.StatusNotFound, "speaker_not_found", fmt.Sprintf("speaker %q was not found", speakerID), nil)
		return
	}
	if !speaker.Online {
		api.writeError(w, r, http.StatusNotFound, "speaker_offline", fmt.Sprintf("speaker %q is offline", speakerID), nil)
		return
	}
	sender, ok := api.coordinator.(controlSpeakerCommandSender)
	if !ok {
		api.writeError(w, r, http.StatusServiceUnavailable, "speaker_control_unavailable", "speaker command dispatch is unavailable", nil)
		return
	}
	if err := sender.SendSpeakerCommand(r.Context(), speakerID, cmd); err != nil {
		api.writeSpeakerControlError(w, r, speakerID, err)
		return
	}
	updated, err := api.coordinator.Snapshot(r.Context())
	if err != nil {
		api.writeError(w, r, http.StatusInternalServerError, "internal_error", err.Error(), err)
		return
	}
	writeControlJSON(w, http.StatusOK, updated.Revision, SpeakerControlTarget{SpeakerID: speakerID, Command: cmd})
}

func (api *controlAPIServer) handleGroupSpeakerControl(w http.ResponseWriter, r *http.Request, groupID string) {
	cmd, ok := api.decodeSpeakerControlCommand(w, r)
	if !ok {
		return
	}
	snapshot, err := api.coordinator.Snapshot(r.Context())
	if err != nil {
		api.writeError(w, r, http.StatusInternalServerError, "internal_error", err.Error(), err)
		return
	}
	group, exists := snapshot.Groups[groupID]
	if !exists {
		api.writeError(w, r, http.StatusNotFound, "not_found", fmt.Sprintf("group %q was not found", groupID), nil)
		return
	}
	if sender, ok := api.coordinator.(controlGroupSpeakerCommandSender); ok {
		result, revision, sendErr := sender.SendGroupSpeakerCommand(r.Context(), groupID, cmd)
		if sendErr != nil {
			api.writeApplyError(w, r, sendErr)
			return
		}
		writeControlJSON(w, http.StatusOK, revision, result)
		return
	}
	sender, ok := api.coordinator.(controlSpeakerCommandSender)
	if !ok {
		api.writeError(w, r, http.StatusServiceUnavailable, "speaker_control_unavailable", "speaker command dispatch is unavailable", nil)
		return
	}
	result := GroupSpeakerControlResult{
		GroupID:  groupID,
		Command:  cmd,
		Targets:  make([]string, 0, len(group.Members)),
		Failures: make([]SpeakerControlFailure, 0),
	}
	for _, speakerID := range group.Members {
		speaker, exists := snapshot.Speakers[speakerID]
		if exists && !speakerHasRole(speaker, "player") {
			continue
		}
		if !exists || !speaker.Online {
			result.Failures = append(result.Failures, SpeakerControlFailure{
				SpeakerID: speakerID,
				Code:      "speaker_offline",
				Message:   fmt.Sprintf("speaker %q is offline", speakerID),
			})
			continue
		}
		if err := sender.SendSpeakerCommand(r.Context(), speakerID, cmd); err != nil {
			result.Failures = append(result.Failures, speakerControlFailure(speakerID, err))
			continue
		}
		result.Targets = append(result.Targets, speakerID)
	}
	writeControlJSON(w, http.StatusOK, snapshot.Revision, result)
}

func (api *controlAPIServer) decodeSpeakerControlCommand(w http.ResponseWriter, r *http.Request) (protocol.PlayerCommand, bool) {
	var req controlSpeakerControlRequest
	if err := decodeControlJSON(r, &req); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return protocol.PlayerCommand{}, false
	}
	cmd, err := req.playerCommand()
	if err != nil {
		api.writeError(w, r, http.StatusBadRequest, "invalid_command", err.Error(), err)
		return protocol.PlayerCommand{}, false
	}
	return cmd, true
}

func (req controlSpeakerControlRequest) playerCommand() (protocol.PlayerCommand, error) {
	switch req.Command {
	case "volume":
		if req.Volume == nil {
			return protocol.PlayerCommand{}, fmt.Errorf("volume is required for volume command")
		}
		if *req.Volume < 0 || *req.Volume > 100 {
			return protocol.PlayerCommand{}, fmt.Errorf("volume must be between 0 and 100")
		}
		if req.Mute != nil || req.StaticDelayMS != nil || req.ChannelRole != nil {
			return protocol.PlayerCommand{}, fmt.Errorf("volume command accepts only volume")
		}
		return protocol.PlayerCommand{Command: req.Command, Volume: *req.Volume}, nil
	case "mute":
		if req.Mute == nil {
			return protocol.PlayerCommand{}, fmt.Errorf("mute is required for mute command")
		}
		if req.Volume != nil || req.StaticDelayMS != nil || req.ChannelRole != nil {
			return protocol.PlayerCommand{}, fmt.Errorf("mute command accepts only mute")
		}
		return protocol.PlayerCommand{Command: req.Command, Mute: *req.Mute}, nil
	case "set_static_delay":
		if req.StaticDelayMS == nil {
			return protocol.PlayerCommand{}, fmt.Errorf("static_delay_ms is required for set_static_delay command")
		}
		if *req.StaticDelayMS < 0 || *req.StaticDelayMS > 5000 {
			return protocol.PlayerCommand{}, fmt.Errorf("static_delay_ms must be between 0 and 5000")
		}
		if req.Volume != nil || req.Mute != nil || req.ChannelRole != nil {
			return protocol.PlayerCommand{}, fmt.Errorf("set_static_delay command accepts only static_delay_ms")
		}
		return protocol.PlayerCommand{Command: req.Command, StaticDelayMS: *req.StaticDelayMS}, nil
	case "set_channel_role":
		if req.ChannelRole == nil {
			return protocol.PlayerCommand{}, fmt.Errorf("channel_role is required for set_channel_role command")
		}
		role, ok := protocol.NormalizeChannelRole(*req.ChannelRole)
		if !ok {
			return protocol.PlayerCommand{}, fmt.Errorf("channel_role must be one of stereo, left, right, mono")
		}
		if req.Volume != nil || req.Mute != nil || req.StaticDelayMS != nil {
			return protocol.PlayerCommand{}, fmt.Errorf("set_channel_role command accepts only channel_role")
		}
		return protocol.PlayerCommand{Command: req.Command, ChannelRole: role}, nil
	default:
		return protocol.PlayerCommand{}, fmt.Errorf("unsupported speaker command %q", req.Command)
	}
}

func (api *controlAPIServer) writeSpeakerControlError(w http.ResponseWriter, r *http.Request, speakerID string, err error) {
	failure := speakerControlFailure(speakerID, err)
	switch failure.Code {
	case "unsupported_command":
		api.writeError(w, r, http.StatusConflict, failure.Code, failure.Message, err)
	case "speaker_offline":
		api.writeError(w, r, http.StatusNotFound, failure.Code, failure.Message, err)
	default:
		api.writeError(w, r, http.StatusServiceUnavailable, failure.Code, failure.Message, err)
	}
}

func speakerControlFailure(speakerID string, err error) SpeakerControlFailure {
	switch {
	case errors.Is(err, ErrSpeakerControlUnsupported):
		return SpeakerControlFailure{SpeakerID: speakerID, Code: "unsupported_command", Message: fmt.Sprintf("speaker %q does not support command", speakerID)}
	case errors.Is(err, ErrSpeakerControlOffline):
		return SpeakerControlFailure{SpeakerID: speakerID, Code: "speaker_offline", Message: fmt.Sprintf("speaker %q is offline", speakerID)}
	default:
		return SpeakerControlFailure{SpeakerID: speakerID, Code: "speaker_command_failed", Message: err.Error()}
	}
}

func (api *controlAPIServer) handlePlaybackControl(w http.ResponseWriter, r *http.Request, groupID string) {
	var req controlPlaybackRequest
	if err := decodeControlJSON(r, &req); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return
	}
	if err := req.validate(); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "invalid_command", err.Error(), err)
		return
	}
	result, err := api.apply(r, MultiroomCommand{
		Type:             MultiroomCommandControlPlayback,
		ExpectedRevision: expectedRevisionFromRequest(r),
		IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		GroupID:          groupID,
		Control:          req.Command,
		PositionMS:       req.PositionMS,
		Volume:           req.Volume,
		VolumeRelative:   req.VolumeRelative,
	})
	if err != nil {
		api.writeApplyError(w, r, err)
		return
	}
	writeControlJSON(w, http.StatusOK, result.Revision, result)
}

func (req controlPlaybackRequest) validate() error {
	parameters := 0
	if req.PositionMS != nil {
		parameters++
	}
	if req.Volume != nil {
		parameters++
	}
	if req.VolumeRelative != nil {
		parameters++
	}

	switch req.Command {
	case PlaybackControlSeek, PlaybackControlSeekRelative:
		if req.PositionMS == nil || parameters != 1 {
			return fmt.Errorf("position_ms is the only parameter accepted for %q", req.Command)
		}
	case PlaybackControlVolume:
		if req.Volume == nil || parameters != 1 {
			return fmt.Errorf("volume is the only parameter accepted for %q", req.Command)
		}
	case PlaybackControlVolumeRel:
		if req.VolumeRelative == nil || parameters != 1 {
			return fmt.Errorf("volume_relative is the only parameter accepted for %q", req.Command)
		}
	default:
		if parameters != 0 {
			return fmt.Errorf("%q does not accept parameters", req.Command)
		}
	}
	return nil
}

func (api *controlAPIServer) handleQueueCommand(w http.ResponseWriter, r *http.Request, groupID string) {
	var req MultiroomQueueCommand
	if err := decodeControlJSON(r, &req); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return
	}
	result, err := api.apply(r, MultiroomCommand{
		Type:             MultiroomCommandQueue,
		ExpectedRevision: expectedRevisionFromRequest(r),
		IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		GroupID:          groupID,
		Queue:            req,
	})
	if err != nil {
		api.writeApplyError(w, r, err)
		return
	}
	writeControlJSON(w, http.StatusOK, result.Revision, result)
}

func (api *controlAPIServer) handleUpdateGroup(w http.ResponseWriter, r *http.Request, groupID string) {
	var group MultiroomGroupSpec
	if err := decodeControlJSON(r, &group); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return
	}
	result, err := api.apply(r, MultiroomCommand{
		Type:             MultiroomCommandUpdateGroup,
		ExpectedRevision: expectedRevisionFromRequest(r),
		IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		GroupID:          groupID,
		Group:            group,
	})
	if err != nil {
		api.writeApplyError(w, r, err)
		return
	}
	writeControlJSON(w, http.StatusOK, result.Revision, result)
}

func (api *controlAPIServer) handleDeleteGroup(w http.ResponseWriter, r *http.Request, groupID string) {
	result, err := api.apply(r, MultiroomCommand{
		Type:             MultiroomCommandDeleteGroup,
		ExpectedRevision: expectedRevisionFromRequest(r),
		IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		GroupID:          groupID,
	})
	if err != nil {
		api.writeApplyError(w, r, err)
		return
	}
	writeControlJSON(w, http.StatusOK, result.Revision, result)
}

func (api *controlAPIServer) handleReplaceMembers(w http.ResponseWriter, r *http.Request, groupID string) {
	var req controlMembersRequest
	if err := decodeControlJSON(r, &req); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return
	}
	result, err := api.apply(r, MultiroomCommand{
		Type:             MultiroomCommandReplaceMembers,
		ExpectedRevision: expectedRevisionFromRequest(r),
		IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		GroupID:          groupID,
		Members:          req.Members,
	})
	if err != nil {
		api.writeApplyError(w, r, err)
		return
	}
	writeControlJSON(w, http.StatusOK, result.Revision, result)
}

func (api *controlAPIServer) handleReplaceTopology(w http.ResponseWriter, r *http.Request) {
	var req controlTopologyRequest
	if err := decodeControlJSON(r, &req); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return
	}
	result, err := api.apply(r, MultiroomCommand{
		Type:             MultiroomCommandReplaceTopology,
		ExpectedRevision: expectedRevisionFromRequest(r),
		IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		Topology:         req.Topology,
	})
	if err != nil {
		api.writeApplyError(w, r, err)
		return
	}
	writeControlJSON(w, http.StatusOK, result.Revision, result)
}

func (api *controlAPIServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	afterRevision, err := parseOptionalUint(r.URL.Query().Get("after_revision"))
	if err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_request", "after_revision must be an unsigned integer", err)
		return
	}

	conn, err := api.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	events, err := api.coordinator.Subscribe(ctx, afterRevision)
	if err != nil {
		_ = conn.WriteJSON(controlAPIError{Code: "internal_error", Message: err.Error(), Revision: api.currentRevision(r.Context())})
		return
	}
	for evt := range events {
		if err := conn.WriteJSON(evt); err != nil {
			return
		}
	}
}

func (api *controlAPIServer) apply(r *http.Request, cmd MultiroomCommand) (MultiroomResult, error) {
	if cmd.ExpectedRevision == nil {
		var err error
		cmd.ExpectedRevision, err = parseIfMatch(r.Header.Get("If-Match"))
		if err != nil {
			return MultiroomResult{}, err
		}
	}
	return api.coordinator.Apply(r.Context(), cmd)
}

func (api *controlAPIServer) writeApplyError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrMultiroomRevisionConflict):
		api.writeError(w, r, http.StatusConflict, "revision_conflict", err.Error(), err)
	case errors.Is(err, ErrMultiroomInvalidCommand):
		api.writeError(w, r, http.StatusBadRequest, "invalid_command", err.Error(), err)
	case errors.Is(err, ErrMultiroomAlreadyExists):
		api.writeError(w, r, http.StatusConflict, "already_exists", err.Error(), err)
	case errors.Is(err, ErrMultiroomNotFound):
		api.writeError(w, r, http.StatusNotFound, "not_found", err.Error(), err)
	case errors.Is(err, ErrSourceFactoryUnavailable):
		api.writeError(w, r, http.StatusServiceUnavailable, "source_factory_unavailable", err.Error(), err)
	default:
		api.writeError(w, r, http.StatusInternalServerError, "internal_error", err.Error(), err)
	}
}

func (api *controlAPIServer) writeError(w http.ResponseWriter, r *http.Request, status int, code, message string, _ error) {
	revision := api.currentRevision(r.Context())
	writeControlJSON(w, status, revision, controlAPIError{
		Code:     code,
		Message:  message,
		Revision: revision,
	})
}

func (api *controlAPIServer) currentRevision(ctx context.Context) uint64 {
	snapshot, err := api.coordinator.Snapshot(ctx)
	if err != nil {
		return 0
	}
	return snapshot.Revision
}

func decodeControlJSON(r *http.Request, out any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("request body must contain one JSON value")
		}
		return err
	}
	return nil
}

func writeControlJSON(w http.ResponseWriter, status int, revision uint64, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", strconv.Quote(strconv.FormatUint(revision, 10)))
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func expectedRevisionFromRequest(r *http.Request) *uint64 {
	revision, err := parseIfMatch(r.Header.Get("If-Match"))
	if err != nil {
		return nil
	}
	return revision
}

func parseIfMatch(value string) (*uint64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	unquoted, err := strconv.Unquote(value)
	if err == nil {
		value = unquoted
	}
	revision, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid If-Match revision %q", ErrMultiroomInvalidCommand, value)
	}
	return &revision, nil
}

func parseOptionalUint(value string) (uint64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	return strconv.ParseUint(value, 10, 64)
}
