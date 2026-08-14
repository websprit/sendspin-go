// ABOUTME: Tests for the Android-facing multiroom control HTTP API seam
// ABOUTME: Verifies JSON commands, revisions, auth, and event replay
package sendspin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

func TestControlAPI_WriteRequiresJSONContentType(t *testing.T) {
	handler := newControlAPITestHandler(t, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/groups", strings.NewReader(`{"id":"office"}`))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", resp.Code)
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
