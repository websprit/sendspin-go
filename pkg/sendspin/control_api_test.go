// ABOUTME: Tests for the Android-facing multiroom control HTTP API seam
// ABOUTME: Verifies JSON commands, revisions, auth, and event replay
package sendspin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
	"github.com/gorilla/websocket"
)

func TestControlAPI_SnapshotAndGroupLifecycle(t *testing.T) {
	handler := newControlAPITestHandler(t, "")

	resp := controlAPIRequest(t, handler, http.MethodGet, "/api/v1/snapshot", "", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("snapshot status = %d, body %s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("ETag"); got != `"0"` {
		t.Fatalf("snapshot ETag = %q, want %q", got, `"0"`)
	}

	createBody := `{"id":"kitchen","name":"Kitchen","source":{"kind":"test-tone","uri":"tone://440"}}`
	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups", createBody, nil)
	if resp.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("ETag"); got != `"1"` {
		t.Fatalf("create ETag = %q, want %q", got, `"1"`)
	}

	var createResult MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &createResult); err != nil {
		t.Fatalf("decode create result: %v", err)
	}
	if group := createResult.Snapshot.Groups["kitchen"]; group.Name != "Kitchen" || group.Source.URI != "tone://440" {
		t.Fatalf("created group = %+v", group)
	}

	resp = controlAPIRequest(t, handler, http.MethodPatch, "/api/v1/groups/kitchen", `{"name":"Kitchen Pair","playback_state":"paused"}`, map[string]string{"If-Match": `"1"`})
	if resp.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", resp.Code, resp.Body.String())
	}

	resp = controlAPIRequest(t, handler, http.MethodPut, "/api/v1/groups/kitchen/members", `{"members":["speaker-b","speaker-a"]}`, map[string]string{"If-Match": `"2"`})
	if resp.Code != http.StatusOK {
		t.Fatalf("members status = %d, body %s", resp.Code, resp.Body.String())
	}
	var membersResult MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &membersResult); err != nil {
		t.Fatalf("decode members result: %v", err)
	}
	if got, want := membersResult.Snapshot.Groups["kitchen"].Members, []string{"speaker-a", "speaker-b"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("members = %v, want %v", got, want)
	}

	resp = controlAPIRequest(t, handler, http.MethodDelete, "/api/v1/groups/kitchen", "", nil)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("delete non-empty status = %d, want 400, body %s", resp.Code, resp.Body.String())
	}
	var apiErr controlAPIError
	if err := json.Unmarshal(resp.Body.Bytes(), &apiErr); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if apiErr.Code != "invalid_command" || apiErr.Revision != 3 {
		t.Fatalf("error = %+v, want invalid_command at revision 3", apiErr)
	}
}

func TestControlAPI_DSPPatchStrictValidation(t *testing.T) {
	handler := newControlAPITestHandler(t, "")

	body := `{"dsp":{"crossfade_ms":1500,"gain_db":-3.5,"loudness_normalization":true,"eq":{"low_db":1.5,"mid_db":-1,"high_db":2}}}`
	resp := controlAPIRequest(t, handler, http.MethodPatch, "/api/v1/groups/default", body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("dsp patch status = %d, body %s", resp.Code, resp.Body.String())
	}
	var result MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	got := result.Snapshot.Groups["default"].DSP
	if got.CrossfadeMS != 1500 || got.GainDB != -3.5 || !got.LoudnessNormalization ||
		got.EQ.LowDB != 1.5 || got.EQ.MidDB != -1 || got.EQ.HighDB != 2 {
		t.Fatalf("snapshot dsp = %#v", got)
	}
	resp = controlAPIRequest(t, handler, http.MethodPatch, "/api/v1/groups/default", `{"dsp":{"gain_db":13}}`, nil)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("invalid gain status = %d, body %s", resp.Code, resp.Body.String())
	}
	resp = controlAPIRequest(t, handler, http.MethodPatch, "/api/v1/groups/default", `{"dsp":{"eq":{"bass_db":1}}}`, nil)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("unknown dsp field status = %d, body %s", resp.Code, resp.Body.String())
	}
}

func TestControlAPI_PlaylistTransportControls(t *testing.T) {
	handler := newControlAPITestHandler(t, "")
	createBody := `{"id":"kitchen","playlist":{"tracks":[{"uri":"one.mp3"},{"uri":"two.mp3"}],"current_index":0,"repeat":"all"}}`
	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups", createBody, nil)
	if resp.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %s", resp.Code, resp.Body.String())
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/kitchen/control", `{"command":"next"}`, map[string]string{"If-Match": `"1"`})
	if resp.Code != http.StatusOK {
		t.Fatalf("next status = %d, body %s", resp.Code, resp.Body.String())
	}
	var result MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode next result: %v", err)
	}
	group := result.Snapshot.Groups["kitchen"]
	if group.Source.URI != "two.mp3" || group.Playlist == nil || group.Playlist.CurrentIndex != 1 {
		t.Fatalf("next group = %+v", group)
	}
}

func TestControlAPI_NamedPlaylistsAndQueueCommands(t *testing.T) {
	handler := newControlAPITestHandler(t, "")

	resp := controlAPIRequest(t, handler, http.MethodPut, "/api/v1/playlists/favorites", `{"tracks":[{"uri":"one.mp3"},{"uri":"two.mp3"}],"current_index":0,"repeat":"all"}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("save playlist status = %d, body %s", resp.Code, resp.Body.String())
	}
	var saved MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &saved); err != nil {
		t.Fatalf("decode saved playlist: %v", err)
	}
	if saved.Event.Type != MultiroomEventPlaylistSaved || saved.Snapshot.NamedPlaylists["favorites"].Tracks[1].URI != "two.mp3" {
		t.Fatalf("saved playlist result = %+v", saved)
	}

	resp = controlAPIRequest(t, handler, http.MethodGet, "/api/v1/playlists", "", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("list playlists status = %d, body %s", resp.Code, resp.Body.String())
	}
	var listed struct {
		Playlists map[string]PlaylistSpec `json:"playlists"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode playlists: %v", err)
	}
	if listed.Playlists["favorites"].Repeat != "all" {
		t.Fatalf("listed playlists = %+v", listed.Playlists)
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups", `{"id":"music","source":{"uri":"seed.mp3"}}`, nil)
	if resp.Code != http.StatusCreated {
		t.Fatalf("create group status = %d, body %s", resp.Code, resp.Body.String())
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/music/queue", `{"command":"append","tracks":[{"uri":"one.mp3"},{"uri":"two.mp3"}]}`, map[string]string{"If-Match": `"2"`, "Idempotency-Key": "queue-append-1"})
	if resp.Code != http.StatusOK {
		t.Fatalf("append queue status = %d, body %s", resp.Code, resp.Body.String())
	}
	var appended MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &appended); err != nil {
		t.Fatalf("decode append result: %v", err)
	}
	if appended.Event.Type != MultiroomEventQueueUpdated || appended.Snapshot.Groups["music"].Playlist.Tracks[0].URI != "one.mp3" {
		t.Fatalf("append result = %+v", appended)
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/music/queue", `{"command":"append","tracks":[{"uri":"one.mp3"},{"uri":"two.mp3"}]}`, map[string]string{"Idempotency-Key": "queue-append-1"})
	if resp.Code != http.StatusOK || resp.Header().Get("ETag") != `"3"` {
		t.Fatalf("idempotent append status/header = %d/%q body %s", resp.Code, resp.Header().Get("ETag"), resp.Body.String())
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/music/queue", `{"command":"move","from_index":0,"to_index":1}`, map[string]string{"If-Match": `"2"`})
	if resp.Code != http.StatusConflict {
		t.Fatalf("stale queue status = %d, want 409, body %s", resp.Code, resp.Body.String())
	}

	resp = controlAPIRequest(t, handler, http.MethodDelete, "/api/v1/playlists/favorites", "", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("delete playlist status = %d, body %s", resp.Code, resp.Body.String())
	}
	var deleted MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &deleted); err != nil {
		t.Fatalf("decode deleted playlist: %v", err)
	}
	if deleted.Event.Type != MultiroomEventPlaylistDeleted || deleted.Snapshot.NamedPlaylists["favorites"].Tracks != nil {
		t.Fatalf("deleted playlist result = %+v", deleted)
	}
}

func TestControlAPI_QueueValidatesPayloadStrictly(t *testing.T) {
	handler := newControlAPITestHandler(t, "")
	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups", `{"id":"music","playlist":{"tracks":[{"uri":"one.mp3"}],"current_index":0}}`, nil)
	if resp.Code != http.StatusCreated {
		t.Fatalf("create group status = %d, body %s", resp.Code, resp.Body.String())
	}
	for _, body := range []string{
		`{"command":"append","tracks":[]}`,
		`{"command":"remove","index":1}`,
		`{"command":"move","from_index":0}`,
		`{"command":"clear","tracks":[{"uri":"extra.mp3"}]}`,
		`{"command":"bogus"}`,
	} {
		resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/music/queue", body, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("body %s status = %d, want 400, response %s", body, resp.Code, resp.Body.String())
		}
	}
}

func TestControlAPI_SeekControls(t *testing.T) {
	handler := newControlAPITestHandler(t, "")
	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups", `{"id":"kitchen","source":{"uri":"song.mp3"}}`, nil)
	if resp.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %s", resp.Code, resp.Body.String())
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/kitchen/control", `{"command":"seek","position_ms":45000}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("seek status = %d, body %s", resp.Code, resp.Body.String())
	}
	var result MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode seek result: %v", err)
	}
	if got := result.Snapshot.Groups["kitchen"].PositionMS; got != 45000 {
		t.Fatalf("position_ms = %d, want 45000", got)
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/kitchen/control", `{"command":"seek_relative","position_ms":-10000}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("relative seek status = %d, body %s", resp.Code, resp.Body.String())
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode relative seek result: %v", err)
	}
	if got := result.Snapshot.Groups["kitchen"].PositionMS; got != 35000 {
		t.Fatalf("relative position_ms = %d, want 35000", got)
	}
}

func TestControlAPI_GroupVolumeAndMuteControls(t *testing.T) {
	handler := newControlAPITestHandler(t, "")

	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/default/control", `{"command":"volume","volume":64}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("volume status = %d, body %s", resp.Code, resp.Body.String())
	}
	var result MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode volume result: %v", err)
	}
	if got := result.Snapshot.Groups["default"].Volume; got != 64 {
		t.Fatalf("volume = %d, want 64", got)
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/default/control", `{"command":"volume_relative","volume_relative":-9}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("volume_relative status = %d, body %s", resp.Code, resp.Body.String())
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode volume_relative result: %v", err)
	}
	if got := result.Snapshot.Groups["default"].Volume; got != 55 {
		t.Fatalf("relative volume = %d, want 55", got)
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/default/control", `{"command":"mute"}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("mute status = %d, body %s", resp.Code, resp.Body.String())
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode mute result: %v", err)
	}
	if !result.Snapshot.Groups["default"].Muted {
		t.Fatal("group was not muted")
	}

	for _, body := range []string{
		`{"command":"volume"}`,
		`{"command":"volume","volume":101}`,
		`{"command":"volume_relative"}`,
		`{"command":"mute","volume":20}`,
	} {
		resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/default/control", body, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("body %s status = %d, want 400, response %s", body, resp.Code, resp.Body.String())
		}
	}
}

func TestControlAPI_PositionCanOnlyChangeThroughSeekControl(t *testing.T) {
	handler := newControlAPITestHandler(t, "")
	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups", `{"id":"kitchen","source":{"uri":"song.mp3"}}`, nil)
	if resp.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %s", resp.Code, resp.Body.String())
	}
	resp = controlAPIRequest(t, handler, http.MethodPatch, "/api/v1/groups/kitchen", `{"position_ms":10000}`, nil)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("patch position status = %d, want 400, body %s", resp.Code, resp.Body.String())
	}
}

func TestControlAPI_TopologyConflictAndIdempotencyHeaders(t *testing.T) {
	handler := newControlAPITestHandler(t, "")

	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups", `{"id":"living","name":"Living"}`, map[string]string{"Idempotency-Key": "retry-1"})
	if resp.Code != http.StatusCreated {
		t.Fatalf("first create status = %d, body %s", resp.Code, resp.Body.String())
	}
	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups", `{"id":"living","name":"Living"}`, map[string]string{"Idempotency-Key": "retry-1"})
	if resp.Code != http.StatusOK {
		t.Fatalf("retry create status = %d, body %s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("ETag"); got != `"1"` {
		t.Fatalf("retry ETag = %q, want original revision 1", got)
	}

	resp = controlAPIRequest(t, handler, http.MethodPut, "/api/v1/topology", `{"topology":{"living":["speaker-a"]}}`, map[string]string{"If-Match": `"0"`})
	if resp.Code != http.StatusConflict {
		t.Fatalf("stale topology status = %d, body %s", resp.Code, resp.Body.String())
	}
	var apiErr controlAPIError
	if err := json.Unmarshal(resp.Body.Bytes(), &apiErr); err != nil {
		t.Fatalf("decode conflict: %v", err)
	}
	if apiErr.Code != "revision_conflict" || apiErr.Revision != 1 {
		t.Fatalf("conflict error = %+v, want current revision 1", apiErr)
	}

	resp = controlAPIRequest(t, handler, http.MethodPut, "/api/v1/topology", `{"topology":{"living":["speaker-a"]}}`, map[string]string{"If-Match": `"1"`})
	if resp.Code != http.StatusOK {
		t.Fatalf("topology status = %d, body %s", resp.Code, resp.Body.String())
	}
	var result MultiroomResult
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode topology result: %v", err)
	}
	if result.Snapshot.Speakers["speaker-a"].GroupID != "living" {
		t.Fatalf("speaker-a snapshot = %+v", result.Snapshot.Speakers["speaker-a"])
	}
}

func TestControlAPI_RequiresBearerTokenWhenConfigured(t *testing.T) {
	handler := newControlAPITestHandler(t, "secret-token")

	resp := controlAPIRequest(t, handler, http.MethodGet, "/api/v1/snapshot", "", nil)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, body %s", resp.Code, resp.Body.String())
	}

	resp = controlAPIRequest(t, handler, http.MethodGet, "/api/v1/snapshot", "", map[string]string{"Authorization": "Bearer secret-token"})
	if resp.Code != http.StatusOK {
		t.Fatalf("authorized status = %d, body %s", resp.Code, resp.Body.String())
	}
}

func TestControlAPI_SecurityRequiresBearerTokenAndListsTrustedDevices(t *testing.T) {
	store := NewMemoryTrustedDeviceStore()
	now := time.Now().UTC()
	if err := store.TrustDevice(context.Background(), TrustedDevice{
		ClientID:   "speaker-a",
		Name:       "Kitchen",
		TrustLevel: "native",
		CreatedAt:  now,
		LastSeenAt: now,
	}); err != nil {
		t.Fatalf("trust device: %v", err)
	}

	mux := http.NewServeMux()
	registerControlAPIWithSecurityStore(mux, NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"}), "secret-token", store)

	resp := controlAPIRequest(t, mux, http.MethodGet, "/api/v1/security", "", nil)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized security status = %d, body %s", resp.Code, resp.Body.String())
	}

	resp = controlAPIRequest(t, mux, http.MethodGet, "/api/v1/security", "", map[string]string{"Authorization": "Bearer secret-token"})
	if resp.Code != http.StatusOK {
		t.Fatalf("security status = %d, body %s", resp.Code, resp.Body.String())
	}
	var body struct {
		TrustedDevices []TrustedDevice `json:"trusted_devices"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode security response: %v", err)
	}
	if len(body.TrustedDevices) != 1 || body.TrustedDevices[0].ClientID != "speaker-a" || body.TrustedDevices[0].Name != "Kitchen" {
		t.Fatalf("trusted devices = %+v", body.TrustedDevices)
	}
}

func TestControlAPI_SecurityDeletesTrustedDevice(t *testing.T) {
	store := NewMemoryTrustedDeviceStore()
	now := time.Now().UTC()
	if err := store.TrustDevice(context.Background(), TrustedDevice{ClientID: "speaker-a", Name: "Kitchen", TrustLevel: "native", CreatedAt: now, LastSeenAt: now}); err != nil {
		t.Fatalf("trust device: %v", err)
	}

	mux := http.NewServeMux()
	registerControlAPIWithSecurityStore(mux, NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"}), "secret-token", store)

	resp := controlAPIRequest(t, mux, http.MethodDelete, "/api/v1/security/trusted-devices/speaker-a", "", map[string]string{"Authorization": "Bearer secret-token"})
	if resp.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, body %s", resp.Code, resp.Body.String())
	}
	devices, err := store.ListTrustedDevices(context.Background())
	if err != nil {
		t.Fatalf("list after delete: %v", err)
	}
	if len(devices) != 0 {
		t.Fatalf("devices after delete = %+v", devices)
	}
}

func TestControlAPI_HealthIsUnauthenticatedAndMetricsAreNotExposed(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "one.mp3"))
	handler := newObservabilityAPITestHandler(t, "secret-token", MultiroomSnapshot{
		Revision:       9,
		DefaultGroupID: "default",
		Groups: map[string]MultiroomGroupSnapshot{
			"default": {ID: "default", PlaybackState: "playing", Members: []string{"speaker-a"}},
			"office":  {ID: "office", PlaybackState: "paused"},
		},
		Speakers: map[string]MultiroomSpeakerSnapshot{
			"speaker-a": {ID: "speaker-a", Online: true, GroupID: "default"},
			"speaker-b": {ID: "speaker-b", Online: false, GroupID: "office"},
		},
	}, NewLibrary([]string{root}))

	resp := controlAPIRequest(t, handler, http.MethodGet, "/healthz", "", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("health status = %d, body %s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("health content-type = %q, want application/json", got)
	}
	var health struct {
		Status        string  `json:"status"`
		UptimeSeconds float64 `json:"uptime_seconds"`
		Revision      uint64  `json:"revision"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if health.Status != "ok" || health.UptimeSeconds < 0 || health.Revision != 9 {
		t.Fatalf("health = %+v", health)
	}

	resp = controlAPIRequest(t, handler, http.MethodGet, "/metrics", "", nil)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("metrics status = %d, want 404", resp.Code)
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/healthz", "", nil)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("health POST status = %d, want 404", resp.Code)
	}
}

func TestControlAPI_DiagnosticsUsesBearerAuthAndSnapshot(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "one.mp3"))
	handler := newObservabilityAPITestHandler(t, "secret-token", MultiroomSnapshot{
		Revision:       12,
		DefaultGroupID: "default",
		Groups: map[string]MultiroomGroupSnapshot{
			"default": {
				ID:            "default",
				PlaybackState: "playing",
				PositionMS:    4500,
				Source:        SourceSpec{Kind: "file", URI: "song.mp3"},
				Members:       []string{"speaker-a", "speaker-b"},
			},
		},
		Speakers: map[string]MultiroomSpeakerSnapshot{
			"speaker-a": {ID: "speaker-a", Online: true, GroupID: "default"},
			"speaker-b": {ID: "speaker-b", Online: false, GroupID: "default"},
		},
	}, NewLibrary([]string{root}))

	resp := controlAPIRequest(t, handler, http.MethodGet, "/api/v1/diagnostics", "", nil)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized diagnostics status = %d, want 401", resp.Code)
	}

	resp = controlAPIRequest(t, handler, http.MethodGet, "/api/v1/diagnostics", "", map[string]string{"Authorization": "Bearer secret-token"})
	if resp.Code != http.StatusOK {
		t.Fatalf("diagnostics status = %d, body %s", resp.Code, resp.Body.String())
	}
	var body struct {
		Revision       uint64 `json:"revision"`
		SpeakersTotal  int    `json:"speakers_total"`
		SpeakersOnline int    `json:"speakers_online"`
		GroupsTotal    int    `json:"groups_total"`
		GroupsPlaying  int    `json:"groups_playing"`
		LibraryTracks  int    `json:"library_tracks"`
		Groups         []struct {
			ID            string     `json:"id"`
			PlaybackState string     `json:"playback_state"`
			MemberCount   int        `json:"member_count"`
			CurrentSource SourceSpec `json:"current_source"`
			PositionMS    int64      `json:"position_ms"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode diagnostics: %v", err)
	}
	if body.Revision != 12 || body.SpeakersTotal != 2 || body.SpeakersOnline != 1 || body.GroupsTotal != 1 || body.GroupsPlaying != 1 || body.LibraryTracks != 1 {
		t.Fatalf("diagnostics counts = %+v", body)
	}
	if len(body.Groups) != 1 || body.Groups[0].ID != "default" || body.Groups[0].MemberCount != 2 || body.Groups[0].CurrentSource.URI != "song.mp3" || body.Groups[0].PositionMS != 4500 {
		t.Fatalf("diagnostics groups = %+v", body.Groups)
	}

	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/diagnostics", "", map[string]string{"Authorization": "Bearer secret-token"})
	if resp.Code != http.StatusNotFound {
		t.Fatalf("diagnostics POST status = %d, want 404", resp.Code)
	}
}

func TestControlAPI_WriteRequiresJSONContentType(t *testing.T) {
	handler := newControlAPITestHandler(t, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/groups", strings.NewReader(`{"id":"office"}`))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", resp.Code)
	}
}

func TestControlAPI_SpeakerControlDispatchesSupportedCommand(t *testing.T) {
	handler, coordinator := newSpeakerControlAPITestHandler(t, MultiroomSnapshot{
		Revision:       7,
		DefaultGroupID: "default",
		Groups: map[string]MultiroomGroupSnapshot{
			"default": {ID: "default", Members: []string{"speaker-a"}},
		},
		Speakers: map[string]MultiroomSpeakerSnapshot{
			"speaker-a": {ID: "speaker-a", Online: true, GroupID: "default"},
		},
	})

	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/speakers/speaker-a/control", `{"command":"volume","volume":42}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("speaker control status = %d, body %s", resp.Code, resp.Body.String())
	}
	if len(coordinator.sent) != 1 {
		t.Fatalf("sent commands = %d, want 1", len(coordinator.sent))
	}
	if got := coordinator.sent[0]; got.speakerID != "speaker-a" || got.command.Command != "volume" || got.command.Volume != 42 {
		t.Fatalf("sent command = %+v, want volume 42 for speaker-a", got)
	}
}

func TestControlAPI_SwitchSpeakerGroupUsesDedicatedEndpoint(t *testing.T) {
	handler, coordinator := newSpeakerControlAPITestHandler(t, MultiroomSnapshot{
		Revision: 7, DefaultGroupID: "default",
		Groups:   map[string]MultiroomGroupSnapshot{"default": {ID: "default", Members: []string{"speaker-a"}}},
		Speakers: map[string]MultiroomSpeakerSnapshot{"speaker-a": {ID: "speaker-a", Online: true, GroupID: "default", Roles: []string{"player@v1"}}},
	})

	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/speakers/speaker-a/switch-group", `{}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("switch status = %d, body %s", resp.Code, resp.Body.String())
	}
	if coordinator.switched != "speaker-a" {
		t.Fatalf("switched speaker = %q, want speaker-a", coordinator.switched)
	}
}

func TestControlAPI_SpeakerControlRejectsOfflineAndUnsupported(t *testing.T) {
	handler, _ := newSpeakerControlAPITestHandler(t, MultiroomSnapshot{
		Revision:       3,
		DefaultGroupID: "default",
		Groups:         map[string]MultiroomGroupSnapshot{"default": {ID: "default"}},
		Speakers: map[string]MultiroomSpeakerSnapshot{
			"offline":     {ID: "offline", Online: false, GroupID: "default"},
			"unsupported": {ID: "unsupported", Online: true, GroupID: "default"},
		},
	})

	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/speakers/missing/control", `{"command":"mute","mute":true}`, nil)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("missing speaker status = %d, want 404, body %s", resp.Code, resp.Body.String())
	}
	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/speakers/offline/control", `{"command":"mute","mute":true}`, nil)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("offline speaker status = %d, want 404, body %s", resp.Code, resp.Body.String())
	}
	resp = controlAPIRequest(t, handler, http.MethodPost, "/api/v1/speakers/unsupported/control", `{"command":"mute","mute":true}`, nil)
	if resp.Code != http.StatusConflict {
		t.Fatalf("unsupported speaker status = %d, want 409, body %s", resp.Code, resp.Body.String())
	}
}

func TestControlAPI_GroupSpeakerControlReportsTargetsAndFailures(t *testing.T) {
	handler, coordinator := newSpeakerControlAPITestHandler(t, MultiroomSnapshot{
		Revision:       11,
		DefaultGroupID: "default",
		Groups: map[string]MultiroomGroupSnapshot{
			"living": {ID: "living", Members: []string{"speaker-a", "speaker-b", "speaker-c"}},
		},
		Speakers: map[string]MultiroomSpeakerSnapshot{
			"speaker-a": {ID: "speaker-a", Online: true, GroupID: "living"},
			"speaker-b": {ID: "speaker-b", Online: true, GroupID: "living"},
			"speaker-c": {ID: "speaker-c", Online: false, GroupID: "living"},
		},
	})

	resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/groups/living/speaker-control", `{"command":"set_static_delay","static_delay_ms":250}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("group speaker control status = %d, body %s", resp.Code, resp.Body.String())
	}
	var result GroupSpeakerControlResult
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if result.GroupID != "living" {
		t.Fatalf("group_id = %q, want living", result.GroupID)
	}
	if got, want := len(result.Targets), 1; got != want {
		t.Fatalf("targets = %+v, want %d target", result.Targets, want)
	}
	if result.Command.Command != "set_static_delay" || result.Command.StaticDelayMS != 250 {
		t.Fatalf("command = %+v, want static delay", result.Command)
	}
	if result.Targets[0] != "speaker-a" {
		t.Fatalf("target = %q, want speaker-a", result.Targets[0])
	}
	if got, want := len(result.Failures), 2; got != want {
		t.Fatalf("failures = %+v, want %d failures", result.Failures, want)
	}
	if result.Failures[0].SpeakerID != "speaker-b" || result.Failures[0].Code != "unsupported_command" {
		t.Fatalf("first failure = %+v, want speaker-b unsupported", result.Failures[0])
	}
	if result.Failures[1].SpeakerID != "speaker-c" || result.Failures[1].Code != "speaker_offline" {
		t.Fatalf("second failure = %+v, want speaker-c offline", result.Failures[1])
	}
	if len(coordinator.sent) != 1 || coordinator.sent[0].speakerID != "speaker-a" {
		t.Fatalf("sent commands = %+v, want only speaker-a", coordinator.sent)
	}
}

func TestControlAPI_SpeakerControlValidatesPayloadStrictly(t *testing.T) {
	handler, _ := newSpeakerControlAPITestHandler(t, MultiroomSnapshot{
		Revision:       1,
		DefaultGroupID: "default",
		Groups:         map[string]MultiroomGroupSnapshot{"default": {ID: "default", Members: []string{"speaker-a"}}},
		Speakers:       map[string]MultiroomSpeakerSnapshot{"speaker-a": {ID: "speaker-a", Online: true, GroupID: "default"}},
	})

	cases := []struct {
		name string
		body string
	}{
		{name: "unknown field", body: `{"command":"volume","volume":10,"extra":true}`},
		{name: "missing volume", body: `{"command":"volume"}`},
		{name: "volume range", body: `{"command":"volume","volume":101}`},
		{name: "missing mute", body: `{"command":"mute"}`},
		{name: "static delay range", body: `{"command":"set_static_delay","static_delay_ms":5001}`},
		{name: "unknown command", body: `{"command":"balance"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := controlAPIRequest(t, handler, http.MethodPost, "/api/v1/speakers/speaker-a/control", tc.body, nil)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, body %s", resp.Code, resp.Body.String())
			}
		})
	}
}

func TestControlAPI_SpeakerControlSendsServerCommandToConnectedPlayer(t *testing.T) {
	server, err := NewServer(ServerConfig{
		Port:         0,
		Name:         "Control API Test Server",
		Source:       NewTestTone(48000, 2),
		ControlToken: "secret",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	errChan := make(chan error, 1)
	go func() {
		errChan <- server.Start()
	}()
	t.Cleanup(func() {
		server.Stop()
		if err := <-errChan; err != nil {
			t.Errorf("server shutdown: %v", err)
		}
	})

	port := waitForServerPort(t, server)
	conn, _, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://localhost:%d/sendspin", port), nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	defer conn.Close()

	hello := protocol.Message{
		Type: "client/hello",
		Payload: protocol.ClientHello{
			ClientID:       "speaker-live",
			Name:           "Live Speaker",
			Version:        1,
			SupportedRoles: []string{"player@v1"},
			PlayerV1Support: &protocol.PlayerV1Support{
				SupportedFormats: []protocol.AudioFormat{{Codec: "pcm", Channels: 2, SampleRate: 48000, BitDepth: 24}},
				BufferCapacity:   1048576,
				SupportedCommands: []string{
					"volume",
					"set_static_delay",
				},
			},
		},
	}
	if err := conn.WriteJSON(hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if _, err := readControlAPITestMessage(t, conn, "server/hello"); err != nil {
		t.Fatalf("read server/hello: %v", err)
	}

	waitForControlAPIServerClient(t, server, "speaker-live")

	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://localhost:%d/api/v1/speakers/speaker-live/control", port), strings.NewReader(`{"command":"set_static_delay","static_delay_ms":375}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post speaker control: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("speaker control status = %d, body %s", resp.StatusCode, body)
	}

	msg, err := readControlAPITestMessage(t, conn, "server/command")
	if err != nil {
		t.Fatalf("read server/command: %v", err)
	}
	payload, _ := json.Marshal(msg.Payload)
	var command protocol.ServerCommandMessage
	if err := json.Unmarshal(payload, &command); err != nil {
		t.Fatalf("decode server/command: %v", err)
	}
	if command.Player == nil || command.Player.Command != "set_static_delay" || command.Player.StaticDelayMS != 375 {
		t.Fatalf("server/command = %+v, want set_static_delay 375", command.Player)
	}
}

func TestServerWebSocketRejectsCrossOriginBrowser(t *testing.T) {
	server, err := NewServer(ServerConfig{
		Port:   0,
		Name:   "Origin Test Server",
		Source: NewTestTone(48000, 2),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	errChan := make(chan error, 1)
	go func() {
		errChan <- server.Start()
	}()
	t.Cleanup(func() {
		server.Stop()
		if err := <-errChan; err != nil {
			t.Errorf("server shutdown: %v", err)
		}
	})

	port := waitForServerPort(t, server)
	headers := http.Header{"Origin": []string{"http://evil.example"}}
	conn, resp, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://localhost:%d/sendspin", port), headers)
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil {
		t.Fatal("cross-origin websocket dial succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin response = %#v, err = %v; want 403", resp, err)
	}
}

func TestControlAPI_WebSocketReplaysEventsAfterRevision(t *testing.T) {
	mux := http.NewServeMux()
	coordinator := NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"})
	registerControlAPI(mux, coordinator, "")

	resp := controlAPIRequest(t, mux, http.MethodPost, "/api/v1/groups", `{"id":"office","name":"Office"}`, nil)
	if resp.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %s", resp.Code, resp.Body.String())
	}

	server := httptest.NewServer(mux)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/v1/events?after_revision=0"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial events websocket: %v", err)
	}
	defer conn.Close()

	if err := conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	var evt MultiroomEvent
	if err := conn.ReadJSON(&evt); err != nil {
		t.Fatalf("read replay event: %v", err)
	}
	if evt.Revision != 1 || evt.Type != MultiroomEventGroupCreated || evt.GroupID != "office" {
		t.Fatalf("replay event = %+v", evt)
	}
}

func newControlAPITestHandler(t *testing.T, token string) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	registerControlAPI(mux, NewMultiroomCoordinator(MultiroomConfig{DefaultGroupID: "default"}), token)
	return mux
}

func newObservabilityAPITestHandler(t *testing.T, token string, snapshot MultiroomSnapshot, library *Library) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	registerControlAPI(mux, &fakeSnapshotCoordinator{snapshot: snapshot}, token, library)
	return mux
}

func controlAPIRequest(t *testing.T, handler http.Handler, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	return resp
}

type fakeSpeakerControlCoordinator struct {
	snapshot MultiroomSnapshot
	sent     []fakeSpeakerControlSend
	switched string
}

func (f *fakeSpeakerControlCoordinator) SwitchSpeakerGroup(_ context.Context, speakerID string) (MultiroomResult, error) {
	f.switched = speakerID
	return MultiroomResult{Revision: f.snapshot.Revision, Snapshot: f.snapshot}, nil
}

type fakeSnapshotCoordinator struct {
	snapshot MultiroomSnapshot
}

func (f *fakeSnapshotCoordinator) Snapshot(context.Context) (MultiroomSnapshot, error) {
	return f.snapshot, nil
}

func (f *fakeSnapshotCoordinator) Apply(context.Context, MultiroomCommand) (MultiroomResult, error) {
	return MultiroomResult{}, errors.New("not used")
}

func (f *fakeSnapshotCoordinator) Subscribe(context.Context, uint64) (<-chan MultiroomEvent, error) {
	return nil, errors.New("not used")
}

type fakeSpeakerControlSend struct {
	speakerID string
	command   protocol.PlayerCommand
}

func newSpeakerControlAPITestHandler(t *testing.T, snapshot MultiroomSnapshot) (http.Handler, *fakeSpeakerControlCoordinator) {
	t.Helper()
	coordinator := &fakeSpeakerControlCoordinator{snapshot: snapshot}
	mux := http.NewServeMux()
	registerControlAPI(mux, coordinator, "")
	return mux, coordinator
}

func (f *fakeSpeakerControlCoordinator) Snapshot(context.Context) (MultiroomSnapshot, error) {
	return f.snapshot, nil
}

func (f *fakeSpeakerControlCoordinator) Apply(context.Context, MultiroomCommand) (MultiroomResult, error) {
	return MultiroomResult{}, errors.New("not used")
}

func (f *fakeSpeakerControlCoordinator) Subscribe(context.Context, uint64) (<-chan MultiroomEvent, error) {
	return nil, errors.New("not used")
}

func (f *fakeSpeakerControlCoordinator) SendSpeakerCommand(_ context.Context, speakerID string, command protocol.PlayerCommand) error {
	switch speakerID {
	case "speaker-a":
		f.sent = append(f.sent, fakeSpeakerControlSend{speakerID: speakerID, command: command})
		return nil
	case "speaker-b", "unsupported":
		return ErrSpeakerControlUnsupported
	default:
		return ErrSpeakerControlOffline
	}
}

func waitForControlAPIServerClient(t *testing.T, server *Server, speakerID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, client := range server.Clients() {
			if client.ID == speakerID {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("speaker %q did not connect", speakerID)
}

func readControlAPITestMessage(t *testing.T, conn *websocket.Conn, wantType string) (protocol.Message, error) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
			return protocol.Message{}, err
		}
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			continue
		}
		if messageType != websocket.TextMessage {
			continue
		}
		var msg protocol.Message
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.Type == wantType {
			return msg, nil
		}
	}
	return protocol.Message{}, fmt.Errorf("timed out waiting for %s", wantType)
}
