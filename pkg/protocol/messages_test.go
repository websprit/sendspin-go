// ABOUTME: Tests for Sendspin Protocol message types
// ABOUTME: Verifies JSON marshaling/unmarshaling of protocol messages
package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestControllerState_RepeatShuffleRoundTrip(t *testing.T) {
	cs := ControllerState{
		SupportedCommands: []string{"repeat_all", "shuffle"},
		Volume:            50,
		Muted:             false,
		PositionMS:        12345,
		SeekMaxMS:         120000,
		Repeat:            "all",
		Shuffle:           true,
	}

	data, err := json.Marshal(cs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// repeat/shuffle are required controller-state fields per spec#81;
	// they must always appear on the wire, even at zero value.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal to map: %v", err)
	}
	if _, ok := raw["repeat"]; !ok {
		t.Errorf("marshaled controller state missing 'repeat' key: %s", data)
	}
	if _, ok := raw["shuffle"]; !ok {
		t.Errorf("marshaled controller state missing 'shuffle' key: %s", data)
	}
	if _, ok := raw["position_ms"]; !ok {
		t.Errorf("marshaled controller state missing 'position_ms' key: %s", data)
	}
	if _, ok := raw["seek_max_ms"]; !ok {
		t.Errorf("marshaled controller state missing 'seek_max_ms' key: %s", data)
	}

	var got ControllerState
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Repeat != "all" {
		t.Errorf("Repeat = %q, want %q", got.Repeat, "all")
	}
	if got.Shuffle != true {
		t.Errorf("Shuffle = %v, want true", got.Shuffle)
	}
	if got.PositionMS != 12345 || got.SeekMaxMS != 120000 {
		t.Errorf("position fields = %d/%d, want 12345/120000", got.PositionMS, got.SeekMaxMS)
	}
}

func TestControllerCommandParameterModelRoundTrip(t *testing.T) {
	raw := []byte(`{"command":"volume_relative","volume_relative":-7,"position_ms":1234}`)
	var cmd ControllerCommand
	if err := json.Unmarshal(raw, &cmd); err != nil {
		t.Fatalf("unmarshal controller command: %v", err)
	}
	if cmd.Command != "volume_relative" || cmd.VolumeRelative == nil || *cmd.VolumeRelative != -7 {
		t.Fatalf("decoded volume_relative = %+v", cmd)
	}
	if cmd.PositionMS == nil || *cmd.PositionMS != 1234 {
		t.Fatalf("decoded position_ms = %+v", cmd.PositionMS)
	}

	data, err := json.Marshal(ControllerCommand{Command: "seek_relative", PositionMS: int64ProtocolPointer(-5000)})
	if err != nil {
		t.Fatalf("marshal controller command: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, `"command":"seek_relative"`) || !strings.Contains(got, `"position_ms":-5000`) {
		t.Fatalf("controller command JSON = %s", data)
	}
}

func TestStreamRequestFormatMarshaling(t *testing.T) {
	// A full request round-trips with all player fields present.
	msg := Message{
		Type: "stream/request-format",
		Payload: StreamRequestFormat{
			Player: &RequestFormatPlayer{
				Codec:      "opus",
				Channels:   2,
				SampleRate: 48000,
				BitDepth:   16,
			},
		},
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(data)
	for _, want := range []string{
		`"type":"stream/request-format"`,
		`"player"`,
		`"codec":"opus"`,
		`"sample_rate":48000`,
		`"bit_depth":16`,
		`"channels":2`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("marshaled message missing %q\n got: %s", want, got)
		}
	}

	// A partial request omits zero-valued fields (server keeps current value).
	partial, err := json.Marshal(StreamRequestFormat{Player: &RequestFormatPlayer{Codec: "pcm"}})
	if err != nil {
		t.Fatalf("marshal partial: %v", err)
	}
	ps := string(partial)
	if !strings.Contains(ps, `"codec":"pcm"`) {
		t.Errorf("partial request missing codec: %s", ps)
	}
	for _, omitted := range []string{"sample_rate", "bit_depth", "channels"} {
		if strings.Contains(ps, omitted) {
			t.Errorf("partial request should omit zero-valued %q, got: %s", omitted, ps)
		}
	}
}

func TestClientHelloMarshaling(t *testing.T) {
	hello := ClientHello{
		ClientID:       "test-id",
		Name:           "Test Player",
		Version:        1,
		SupportedRoles: []string{"player@v1"},
		DeviceInfo: &DeviceInfo{
			ProductName:     "Test Product",
			Manufacturer:    "Test Mfg",
			SoftwareVersion: "0.1.0",
		},
		PlayerV1Support: &PlayerV1Support{
			SupportedFormats: []AudioFormat{
				{Codec: "opus", Channels: 2, SampleRate: 48000, BitDepth: 16},
				{Codec: "flac", Channels: 2, SampleRate: 48000, BitDepth: 16},
				{Codec: "pcm", Channels: 2, SampleRate: 48000, BitDepth: 16},
			},
			BufferCapacity:    1048576,
			SupportedCommands: []string{"volume", "mute"},
		},
	}

	msg := Message{
		Type:    "client/hello",
		Payload: hello,
	}

	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("failed to marshal: %v", err)
	}

	var decoded Message
	err = json.Unmarshal(data, &decoded)
	if err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if decoded.Type != "client/hello" {
		t.Errorf("expected type client/hello, got %s", decoded.Type)
	}
}

func TestClientStateMarshaling(t *testing.T) {
	state := ClientStateMessage{
		Player: &PlayerState{
			State:  "synchronized",
			Volume: 80,
			Muted:  false,
		},
	}

	msg := Message{
		Type:    "client/state",
		Payload: state,
	}

	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("failed to marshal: %v", err)
	}

	var decoded Message
	err = json.Unmarshal(data, &decoded)
	if err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if decoded.Type != "client/state" {
		t.Errorf("expected type client/state, got %s", decoded.Type)
	}
}

func TestPlayerStateStaticDelayAndSupportedCommandsRoundTrip(t *testing.T) {
	msg := ClientStateMessage{
		Player: &PlayerState{
			State:             "synchronized",
			Volume:            80,
			Muted:             false,
			StaticDelayMS:     intPointer(250),
			SupportedCommands: []string{"volume", "mute", "set_static_delay"},
		},
	}

	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal client state: %v", err)
	}
	for _, want := range []string{`"static_delay_ms":250`, `"supported_commands":["volume","mute","set_static_delay"]`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("client state JSON = %s, missing %s", data, want)
		}
	}

	var decoded ClientStateMessage
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal client state: %v", err)
	}
	if decoded.Player == nil || decoded.Player.StaticDelayMS == nil || *decoded.Player.StaticDelayMS != 250 {
		t.Fatalf("decoded static_delay_ms = %+v, want 250", decoded.Player)
	}
	if got := strings.Join(decoded.Player.SupportedCommands, ","); got != "volume,mute,set_static_delay" {
		t.Fatalf("decoded supported_commands = %q", got)
	}
}

func TestPlayerCommandMarshaling(t *testing.T) {
	msg := Message{
		Type: "server/command",
		Payload: ServerCommandMessage{
			Player: &PlayerCommand{
				Command:       "set_static_delay",
				StaticDelayMS: 250,
			},
		},
	}

	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal static delay command: %v", err)
	}
	if !strings.Contains(string(data), `"static_delay_ms":250`) {
		t.Fatalf("static delay command JSON = %s, want static_delay_ms", data)
	}

	msg = Message{
		Type: "server/command",
		Payload: ServerCommandMessage{
			Player: &PlayerCommand{
				Command: "mute",
				Mute:    false,
			},
		},
	}
	data, err = json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal mute command: %v", err)
	}
	if !strings.Contains(string(data), `"mute":false`) {
		t.Fatalf("mute command JSON = %s, want explicit false", data)
	}
}

func intPointer(value int) *int { return &value }

func int64ProtocolPointer(value int64) *int64 { return &value }

func TestServerHelloMarshaling(t *testing.T) {
	hello := ServerHello{
		ServerID:         "server-123",
		Name:             "Test Server",
		Version:          1,
		ActiveRoles:      []string{"player@v1", "metadata@v1"},
		ConnectionReason: "playback",
	}

	msg := Message{
		Type:    "server/hello",
		Payload: hello,
	}

	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("failed to marshal: %v", err)
	}

	var decoded Message
	err = json.Unmarshal(data, &decoded)
	if err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if decoded.Type != "server/hello" {
		t.Errorf("expected type server/hello, got %s", decoded.Type)
	}
}

// TestStreamStartArtwork_RoundTrip verifies the StreamStart message can carry
// an artwork channel list alongside (or instead of) the player field. The
// wire format must use width/height (not media_width/media_height, which is
// the hello-message convention).
func TestStreamStartArtwork_RoundTrip(t *testing.T) {
	original := StreamStart{
		Artwork: &StreamStartArtwork{
			Channels: []ArtworkStreamChannel{
				{Source: "album", Format: "jpeg", Width: 256, Height: 256},
			},
		},
	}

	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// Spot-check the wire shape matches what peers expect.
	want := `{"artwork":{"channels":[{"source":"album","format":"jpeg","width":256,"height":256}]}}`
	if string(data) != want {
		t.Errorf("marshal output = %s, want %s", data, want)
	}

	var decoded StreamStart
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Artwork == nil {
		t.Fatal("decoded.Artwork is nil")
	}
	if len(decoded.Artwork.Channels) != 1 {
		t.Fatalf("channels = %d, want 1", len(decoded.Artwork.Channels))
	}
	ch := decoded.Artwork.Channels[0]
	if ch.Source != "album" || ch.Format != "jpeg" || ch.Width != 256 || ch.Height != 256 {
		t.Errorf("decoded channel = %+v", ch)
	}
}

// TestStreamStart_PlayerOmittedWhenNil confirms that existing callers who
// only set Player (never Artwork) still produce the same wire shape.
func TestStreamStart_PlayerOnlyUnchanged(t *testing.T) {
	msg := StreamStart{
		Player: &StreamStartPlayer{
			Codec: "pcm", SampleRate: 48000, Channels: 2, BitDepth: 24,
		},
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Artwork field must be omitted entirely when nil.
	want := `{"player":{"codec":"pcm","sample_rate":48000,"channels":2,"bit_depth":24}}`
	if string(data) != want {
		t.Errorf("marshal output = %s, want %s", data, want)
	}
}

func TestStreamStartVisualizer_WireShape(t *testing.T) {
	msg := StreamStart{
		Visualizer: &StreamStartVisualizer{
			Types:   []string{"loudness", "f_peak", "spectrum"},
			RateMax: 30,
			Spectrum: &VisualizerSpectrumSupport{
				NDispBins: 16,
				Scale:     "log",
				FMin:      20,
				FMax:      20000,
			},
		},
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"visualizer":{"types":["loudness","f_peak","spectrum"],"rate_max":30,"spectrum":{"n_disp_bins":16,"scale":"log","f_min":20,"f_max":20000}}}`
	if string(data) != want {
		t.Errorf("marshal output = %s, want %s", data, want)
	}
}

func TestServerStateColor_WireShape(t *testing.T) {
	msg := ServerStateMessage{
		Color: &ColorState{
			Timestamp:       123,
			BackgroundDark:  []int{0, 0, 0},
			BackgroundLight: []int{255, 255, 255},
			Primary:         []int{34, 102, 204},
			Accent:          []int{221, 153, 51},
			OnDark:          []int{255, 255, 255},
			OnLight:         []int{0, 0, 0},
		},
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"color":{"timestamp":123,"background_dark":[0,0,0],"background_light":[255,255,255],"primary":[34,102,204],"accent":[221,153,51],"on_dark":[255,255,255],"on_light":[0,0,0]}}`
	if string(data) != want {
		t.Errorf("marshal output = %s, want %s", data, want)
	}
}

// TestMetadataState_TristateUnmarshal verifies the wire-protocol contract:
// an omitted JSON key, an explicit null, and a value must each produce a
// distinguishable receiver-side signal. The merge layer in
// pkg/sendspin.Receiver depends on this.
func TestMetadataState_TristateUnmarshal(t *testing.T) {
	cases := []struct {
		name         string
		json         string
		wantPtrSet   bool   // is Title pointer non-nil?
		wantTitle    string // value if non-nil
		wantHasField bool   // HasField("title")?
	}{
		{"omitted", `{"timestamp": 1}`, false, "", false},
		{"null", `{"timestamp": 1, "title": null}`, false, "", true},
		{"value", `{"timestamp": 1, "title": "Hello"}`, true, "Hello", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var m MetadataState
			if err := json.Unmarshal([]byte(tc.json), &m); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if (m.Title != nil) != tc.wantPtrSet {
				t.Errorf("Title pointer non-nil = %v, want %v", m.Title != nil, tc.wantPtrSet)
			}
			if m.Title != nil && *m.Title != tc.wantTitle {
				t.Errorf("Title value = %q, want %q", *m.Title, tc.wantTitle)
			}
			if got := m.HasField("title"); got != tc.wantHasField {
				t.Errorf("HasField(\"title\") = %v, want %v", got, tc.wantHasField)
			}
			// Timestamp must always decode.
			if m.Timestamp != 1 {
				t.Errorf("Timestamp = %d, want 1", m.Timestamp)
			}
			// HasField("timestamp") should be true in every case
			// because the wire JSON always carries it here.
			if !m.HasField("timestamp") {
				t.Error("HasField(\"timestamp\") = false, want true")
			}
		})
	}
}

// TestMetadataState_HasFieldInGoConstruction confirms that messages built
// in process via field assignment (the conformance adapter and any
// server-side helpers do this) report HasField == true for every field.
// This is the backwards-compat guarantee callers can rely on.
func TestMetadataState_HasFieldInGoConstruction(t *testing.T) {
	title := "T"
	m := MetadataState{Timestamp: 42, Title: &title}
	for _, key := range []string{"title", "artist", "album", "progress", "shuffle", "anything"} {
		if !m.HasField(key) {
			t.Errorf("HasField(%q) = false on Go-constructed value, want true", key)
		}
	}
}

// TestMetadataState_TristateAcrossAllFields exercises every tristate field
// at once to make sure the alias-based decoder did not accidentally drop a
// field type (pointer-to-int, pointer-to-bool, pointer-to-struct).
func TestMetadataState_TristateAcrossAllFields(t *testing.T) {
	raw := `{
		"timestamp": 100,
		"title": "T",
		"artist": null,
		"album": "A",
		"album_artist": null,
		"artwork_url": "http://x",
		"year": 2020,
		"track": null,
		"progress": {"track_progress": 1000, "track_duration": 5000, "playback_speed": 1000},
		"shuffle": true
	}`
	var m MetadataState
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// Set fields decode to non-nil pointers.
	if m.Title == nil || *m.Title != "T" {
		t.Errorf("Title = %v, want pointer to \"T\"", m.Title)
	}
	if m.Album == nil || *m.Album != "A" {
		t.Errorf("Album = %v, want pointer to \"A\"", m.Album)
	}
	if m.ArtworkURL == nil || *m.ArtworkURL != "http://x" {
		t.Errorf("ArtworkURL = %v", m.ArtworkURL)
	}
	if m.Year == nil || *m.Year != 2020 {
		t.Errorf("Year = %v, want pointer to 2020", m.Year)
	}
	if m.Shuffle == nil || *m.Shuffle != true {
		t.Errorf("Shuffle = %v, want pointer to true", m.Shuffle)
	}
	if m.Progress == nil {
		t.Error("Progress = nil, want non-nil")
	} else if m.Progress.TrackDuration != 5000 {
		t.Errorf("Progress.TrackDuration = %d, want 5000", m.Progress.TrackDuration)
	}
	// Null fields decode to nil pointers but HasField is true.
	for _, key := range []string{"artist", "album_artist", "track"} {
		if !m.HasField(key) {
			t.Errorf("HasField(%q) = false, want true (null is present)", key)
		}
	}
	if m.Artist != nil {
		t.Errorf("Artist = %v, want nil (null on wire)", m.Artist)
	}
	if m.AlbumArtist != nil {
		t.Errorf("AlbumArtist = %v, want nil (null on wire)", m.AlbumArtist)
	}
	if m.Track != nil {
		t.Errorf("Track = %v, want nil (null on wire)", m.Track)
	}
	// Omitted fields: HasField false.
	if m.HasField("repeat") {
		t.Error("HasField(\"repeat\") = true, want false (omitted)")
	}
	if m.Repeat != nil {
		t.Errorf("Repeat = %v, want nil (omitted)", m.Repeat)
	}
}

// TestMetadataState_RoundTripPreservesValues ensures encoding then
// decoding a populated MetadataState preserves every value. The wire
// shape must be unchanged by the new decoder.
func TestMetadataState_RoundTripPreservesValues(t *testing.T) {
	title := "Song"
	artist := "Artist"
	album := "Album"
	original := MetadataState{
		Timestamp: 12345,
		Title:     &title,
		Artist:    &artist,
		Album:     &album,
		Progress: &ProgressState{
			TrackProgress: 1000, TrackDuration: 60000, PlaybackSpeed: 1000,
		},
	}
	data, err := json.Marshal(&original)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded MetadataState
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Timestamp != original.Timestamp {
		t.Errorf("Timestamp = %d, want %d", decoded.Timestamp, original.Timestamp)
	}
	if decoded.Title == nil || *decoded.Title != title {
		t.Errorf("Title = %v", decoded.Title)
	}
	if decoded.Progress == nil || decoded.Progress.TrackDuration != 60000 {
		t.Errorf("Progress = %+v", decoded.Progress)
	}
	// Round-trip preserves presence: the original was constructed in Go
	// (presentKeys nil → HasField always true), then re-marshaled (omitempty
	// drops nil pointers), then re-decoded (presentKeys captures only the
	// fields that survived omitempty). HasField must report present for the
	// fields we set.
	if !decoded.HasField("title") || !decoded.HasField("progress") {
		t.Error("decoded.HasField missed a set field after round-trip")
	}
}

func TestClientStateAvailabilityDecodesAtPayloadTopLevel(t *testing.T) {
	var message Message
	if err := json.Unmarshal([]byte(`{"type":"client/state","payload":{"available":false}}`), &message); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	data, err := json.Marshal(message.Payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var state ClientStateMessage
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if state.Available == nil || *state.Available {
		t.Fatalf("available = %v, want false", state.Available)
	}
	if state.Player != nil {
		t.Fatalf("player = %+v, want nil for availability-only message", state.Player)
	}
}
