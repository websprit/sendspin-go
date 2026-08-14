package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestSecureFramerEncodesSmallJSONAsBinaryTypeZero(t *testing.T) {
	payload := json.RawMessage(`{"type":"server/hello","payload":{"name":"NAS"}}`)

	frames, err := EncodeSecureJSON(payload)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(frames) != 1 {
		t.Fatalf("frame count = %d, want 1", len(frames))
	}
	if frames[0][0] != SecureJSONMessageType {
		t.Fatalf("frame type = %d, want %d", frames[0][0], SecureJSONMessageType)
	}

	decoder := NewSecureFrameDecoder()
	got, complete, err := decoder.Push(frames[0])
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !complete {
		t.Fatal("small JSON frame did not complete")
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("decoded payload = %s, want %s", got, payload)
	}
}

func TestSecureFramerFragmentsLargeJSONWithOriginalTypeAndReassemblesInOrder(t *testing.T) {
	payload := json.RawMessage(`{"type":"artwork/test","payload":"` + strings.Repeat("x", SecureMaxFramePayload+123) + `"}`)

	frames, err := EncodeSecureJSON(payload)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(frames) < 2 {
		t.Fatalf("frame count = %d, want fragmentation", len(frames))
	}
	for i, frame := range frames {
		if len(frame)-1 > SecureMaxFramePayload {
			t.Fatalf("frame %d payload length = %d, exceeds %d", i, len(frame)-1, SecureMaxFramePayload)
		}
		wantType := SecureFragmentMessageType
		if i == len(frames)-1 {
			wantType = SecureFragmentFinalMessageType
		}
		if frame[0] != wantType {
			t.Fatalf("frame %d type = %d, want %d", i, frame[0], wantType)
		}
		if i == 0 && frame[1] != SecureJSONMessageType {
			t.Fatalf("first fragment original type = %d, want %d", frame[1], SecureJSONMessageType)
		}
	}

	decoder := NewSecureFrameDecoder()
	for i, frame := range frames {
		got, complete, err := decoder.Push(frame)
		if err != nil {
			t.Fatalf("decode frame %d: %v", i, err)
		}
		if i < len(frames)-1 && complete {
			t.Fatalf("frame %d completed before final fragment", i)
		}
		if i == len(frames)-1 {
			if !complete {
				t.Fatal("final fragment did not complete")
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("decoded payload length = %d, want %d", len(got), len(payload))
			}
		}
	}
}

func TestSecureFrameDecoderRejectsMalformedFragmentSequences(t *testing.T) {
	tests := []struct {
		name   string
		frames [][]byte
	}{
		{name: "empty frame", frames: [][]byte{{}}},
		{name: "oversize single frame", frames: [][]byte{append([]byte{SecureJSONMessageType}, bytes.Repeat([]byte("x"), SecureMaxFramePayload+1)...)}},
		{name: "first fragment missing original type", frames: [][]byte{{SecureFragmentMessageType}}},
		{name: "first fragment only original type", frames: [][]byte{{SecureFragmentMessageType, SecureJSONMessageType}}},
		{name: "final without fragment", frames: [][]byte{{SecureFragmentFinalMessageType, 'x'}}},
		{name: "json while fragment active", frames: [][]byte{{SecureFragmentMessageType, SecureJSONMessageType, 'x'}, {SecureJSONMessageType, 'y'}}},
		{name: "empty continuation fragment", frames: [][]byte{{SecureFragmentMessageType, SecureJSONMessageType, 'x'}, {SecureFragmentMessageType}}},
		{name: "unknown type", frames: [][]byte{{99, 'x'}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decoder := NewSecureFrameDecoder()
			var err error
			for _, frame := range tt.frames {
				_, _, err = decoder.Push(frame)
				if err != nil {
					break
				}
			}
			if err == nil {
				t.Fatalf("decoder accepted malformed sequence")
			}
		})
	}
}
