// ABOUTME: Tests for the PlayerGroupRole implementation
// ABOUTME: Verifies codec negotiation, encoder setup, and stream/start on join
package sendspin

import (
	"testing"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

func TestPlayerRole_OnClientJoinSendsStreamStart(t *testing.T) {
	role := NewPlayerRole(PlayerRoleConfig{
		SampleRate: 48000,
		Channels:   2,
		BitDepth:   24,
	})

	sc := &ServerClient{
		id:    "c1",
		roles: []string{"player@v1"},
		capabilities: &protocol.PlayerV1Support{
			SupportedFormats: []protocol.AudioFormat{
				{Codec: "pcm", SampleRate: 48000, Channels: 2, BitDepth: 24},
			},
		},
		sendChan: make(chan interface{}, 10),
	}

	role.OnClientJoin(sc)

	select {
	case <-sc.sendChan:
		// stream/start was sent
	default:
		t.Fatal("OnClientJoin did not send stream/start")
	}

	if sc.Codec() != "pcm" {
		t.Errorf("client codec = %q, want %q", sc.Codec(), "pcm")
	}
}

func TestPlayerRole_OnClientJoinNegotiatesMonoForMonoPlayer(t *testing.T) {
	role := NewPlayerRole(PlayerRoleConfig{SampleRate: 48000, Channels: 2, BitDepth: 24})
	sc := &ServerClient{
		id: "mono", roles: []string{"player@v1"},
		capabilities: &protocol.PlayerV1Support{SupportedFormats: []protocol.AudioFormat{
			{Codec: "pcm", SampleRate: 48000, Channels: 1, BitDepth: 24},
		}},
		sendChan: make(chan interface{}, 1),
	}

	role.OnClientJoin(sc)
	message := (<-sc.sendChan).(protocol.Message)
	start := message.Payload.(protocol.StreamStart)
	if start.Player == nil || start.Player.Channels != 1 {
		t.Fatalf("stream/start = %+v, want mono", start.Player)
	}
	if sc.streamChannels != 1 {
		t.Fatalf("negotiated channels = %d, want 1", sc.streamChannels)
	}
}

func TestConvertChannelsDownmixesStereoWithoutOverflow(t *testing.T) {
	got := convertChannels([]int32{100, 300, 1<<30 - 1, 1<<30 - 1}, 2, 1)
	want := []int32{200, 1<<30 - 1}
	if len(got) != len(want) {
		t.Fatalf("downmix length = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("downmix[%d] = %d, want %d", i, got[i], want[i])
		}
	}
}

func TestPlayerRole_OnClientJoinSkipsNonPlayerClient(t *testing.T) {
	role := NewPlayerRole(PlayerRoleConfig{
		SampleRate: 48000,
		Channels:   2,
		BitDepth:   24,
	})

	sc := &ServerClient{
		id:       "c1",
		roles:    []string{"controller@v1"},
		sendChan: make(chan interface{}, 10),
	}

	role.OnClientJoin(sc)

	select {
	case <-sc.sendChan:
		t.Error("should not send stream/start to non-player client")
	default:
	}
}

func TestPlayerRole_OnClientJoinSkipsUnavailablePlayer(t *testing.T) {
	role := NewPlayerRole(PlayerRoleConfig{SampleRate: 48000, Channels: 2, BitDepth: 24})
	sc := &ServerClient{
		id: "c1", roles: []string{"player@v1"}, unavailable: true,
		capabilities: &protocol.PlayerV1Support{SupportedFormats: []protocol.AudioFormat{
			{Codec: "pcm", SampleRate: 48000, Channels: 2, BitDepth: 24},
		}},
		sendChan: make(chan interface{}, 10),
	}

	role.OnClientJoin(sc)
	select {
	case message := <-sc.sendChan:
		t.Fatalf("unavailable player received %#v", message)
	default:
	}
	if sc.Codec() != "" {
		t.Fatalf("unavailable player codec = %q, want no active stream", sc.Codec())
	}
}

func TestPlayerRole_Role(t *testing.T) {
	role := NewPlayerRole(PlayerRoleConfig{})
	if role.Role() != "player" {
		t.Errorf("Role() = %q, want %q", role.Role(), "player")
	}
}
