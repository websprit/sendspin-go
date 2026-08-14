package protocol

import "fmt"

const (
	// SecureJSONMessageType carries a complete encrypted-transport JSON
	// message as a binary frame payload.
	SecureJSONMessageType byte = 0
	// SecureFragmentMessageType carries a non-final JSON fragment.
	SecureFragmentMessageType byte = 2
	// SecureFragmentFinalMessageType carries the final JSON fragment.
	SecureFragmentFinalMessageType byte = 3

	// SecureMaxFramePayload is the maximum application payload per binary
	// frame defined by the current Sendspin spec.
	SecureMaxFramePayload = 65518
	// SecureMaxJSONPayload bounds reassembly memory. It is deliberately much
	// larger than one frame but finite so malformed peers cannot grow buffers
	// without limit.
	SecureMaxJSONPayload = 16 * 1024 * 1024
)

// EncodeSecureJSON converts one JSON message into encrypted-transport binary
// frame payloads. Unfragmented JSON is encoded as [0][json]. Fragmented JSON
// follows the Sendspin fragmentation format: first frame [2][0][json...],
// continuation frames [2][json...], final frame [3][json...].
func EncodeSecureJSON(payload []byte) ([][]byte, error) {
	if len(payload) == 0 {
		return nil, fmt.Errorf("secure JSON payload is empty")
	}
	if len(payload) > SecureMaxJSONPayload {
		return nil, fmt.Errorf("secure JSON payload length %d exceeds %d", len(payload), SecureMaxJSONPayload)
	}
	if len(payload) <= SecureMaxFramePayload {
		return [][]byte{append([]byte{SecureJSONMessageType}, payload...)}, nil
	}

	frames := make([][]byte, 0, (len(payload)+SecureMaxFramePayload-1)/SecureMaxFramePayload)
	offset := 0
	firstPayloadMax := SecureMaxFramePayload - 1 // first fragment body includes original message type.
	firstEnd := firstPayloadMax
	if firstEnd > len(payload) {
		firstEnd = len(payload)
	}
	first := make([]byte, 2+firstEnd)
	first[0] = SecureFragmentMessageType
	first[1] = SecureJSONMessageType
	copy(first[2:], payload[:firstEnd])
	frames = append(frames, first)
	offset = firstEnd
	for offset < len(payload) {
		end := offset + SecureMaxFramePayload
		if end > len(payload) {
			end = len(payload)
		}
		msgType := SecureFragmentMessageType
		if end == len(payload) {
			msgType = SecureFragmentFinalMessageType
		}
		frame := make([]byte, 1+end-offset)
		frame[0] = msgType
		copy(frame[1:], payload[offset:end])
		frames = append(frames, frame)
		offset = end
	}
	return frames, nil
}

// SecureFrameDecoder reassembles encrypted-transport binary JSON frames.
// It is stateful and must be used on frames from one ordered connection.
type SecureFrameDecoder struct {
	fragment     []byte
	fragmentType byte
}

func NewSecureFrameDecoder() *SecureFrameDecoder {
	return &SecureFrameDecoder{}
}

// Push accepts one binary frame. When a complete JSON message is available,
// complete is true and payload contains the raw JSON bytes.
func (d *SecureFrameDecoder) Push(frame []byte) (payload []byte, complete bool, err error) {
	if len(frame) == 0 {
		return nil, false, fmt.Errorf("empty secure frame")
	}
	if len(frame)-1 > SecureMaxFramePayload {
		return nil, false, fmt.Errorf("secure frame payload length %d exceeds %d", len(frame)-1, SecureMaxFramePayload)
	}
	msgType := frame[0]
	body := frame[1:]
	switch msgType {
	case SecureJSONMessageType:
		if d.fragment != nil {
			return nil, false, fmt.Errorf("complete JSON frame received while fragmented message is active")
		}
		if len(body) == 0 {
			return nil, false, fmt.Errorf("empty secure JSON frame")
		}
		return append([]byte(nil), body...), true, nil
	case SecureFragmentMessageType:
		if d.fragment == nil {
			if len(body) < 2 {
				return nil, false, fmt.Errorf("first secure fragment missing original type or payload")
			}
			if body[0] != SecureJSONMessageType {
				return nil, false, fmt.Errorf("unsupported fragmented original type %d", body[0])
			}
			d.fragmentType = body[0]
			body = body[1:]
		}
		if len(body) == 0 {
			return nil, false, fmt.Errorf("empty secure continuation fragment")
		}
		if len(d.fragment)+len(body) > SecureMaxJSONPayload {
			return nil, false, fmt.Errorf("fragmented JSON length exceeds %d", SecureMaxJSONPayload)
		}
		d.fragment = append(d.fragment, body...)
		return nil, false, nil
	case SecureFragmentFinalMessageType:
		if len(body) == 0 {
			return nil, false, fmt.Errorf("empty final secure fragment")
		}
		if d.fragment == nil {
			return nil, false, fmt.Errorf("final secure fragment received without prior fragment")
		}
		if len(d.fragment)+len(body) > SecureMaxJSONPayload {
			return nil, false, fmt.Errorf("fragmented JSON length exceeds %d", SecureMaxJSONPayload)
		}
		out := append(d.fragment, body...)
		d.fragment = nil
		d.fragmentType = 0
		return out, true, nil
	default:
		return nil, false, fmt.Errorf("unknown secure frame type %d", msgType)
	}
}
