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
	"strconv"
	"strings"

	"github.com/gorilla/websocket"
)

type controlAPIError struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Revision uint64 `json:"revision,omitempty"`
}

type controlAPIServer struct {
	coordinator MultiroomCoordinator
	token       string
	upgrader    websocket.Upgrader
}

type controlMembersRequest struct {
	Members []string `json:"members"`
}

type controlTopologyRequest struct {
	Topology map[string][]string `json:"topology"`
}

type controlPlaybackRequest struct {
	Command    PlaybackControl `json:"command"`
	PositionMS *int64          `json:"position_ms,omitempty"`
}

func registerControlAPI(mux *http.ServeMux, coordinator MultiroomCoordinator, token string) {
	api := &controlAPIServer{
		coordinator: coordinator,
		token:       strings.TrimSpace(token),
		upgrader: websocket.Upgrader{
			CheckOrigin: sameOriginOrNativeClient,
		},
	}
	mux.Handle("/api/v1/", api)
}

func (api *controlAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if api.token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+api.token)) != 1 {
		api.writeError(w, r, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token", nil)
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

	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	switch {
	case path == "/snapshot" && r.Method == http.MethodGet:
		api.handleSnapshot(w, r)
	case path == "/groups" && r.Method == http.MethodPost:
		api.handleCreateGroup(w, r)
	case path == "/topology" && r.Method == http.MethodPut:
		api.handleReplaceTopology(w, r)
	case path == "/events" && r.Method == http.MethodGet:
		api.handleEvents(w, r)
	case strings.HasPrefix(path, "/groups/"):
		api.handleGroupPath(w, r, strings.TrimPrefix(path, "/groups/"))
	default:
		api.writeError(w, r, http.StatusNotFound, "not_found", "control API route not found", nil)
	}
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
	api.writeError(w, r, http.StatusNotFound, "not_found", "group route not found", nil)
}

func (api *controlAPIServer) handlePlaybackControl(w http.ResponseWriter, r *http.Request, groupID string) {
	var req controlPlaybackRequest
	if err := decodeControlJSON(r, &req); err != nil {
		api.writeError(w, r, http.StatusBadRequest, "bad_json", err.Error(), err)
		return
	}
	result, err := api.apply(r, MultiroomCommand{
		Type:             MultiroomCommandControlPlayback,
		ExpectedRevision: expectedRevisionFromRequest(r),
		IdempotencyKey:   strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		GroupID:          groupID,
		Control:          req.Command,
		PositionMS:       req.PositionMS,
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
