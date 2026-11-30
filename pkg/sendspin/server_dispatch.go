// ABOUTME: Message dispatch for incoming client control frames
// ABOUTME: Routes client/time, client/state, client/goodbye, client/command to handlers
package sendspin

import (
	"context"
	"encoding/json"
	"log"
	"strings"

	"github.com/Sendspin/sendspin-go/pkg/protocol"
)

// goodbyeReasonRestart is the client/goodbye reason that, per spec, means the
// client intends to reconnect. Only this reason warrants re-dialing a
// server-dialed client; "shutdown", "another_server", and "user_request" do not.
const goodbyeReasonRestart = "restart"

func (s *Server) handleClientMessage(c *ServerClient, data []byte) {
	var msg protocol.Message
	if err := json.Unmarshal(data, &msg); err != nil {
		log.Printf("Error unmarshaling message: %v", err)
		return
	}

	switch msg.Type {
	case "client/time":
		s.handleTimeSync(c, msg.Payload)
	case "client/state":
		s.handleClientState(c, msg.Payload)
	case "client/goodbye":
		s.handleClientGoodbye(c, msg.Payload)
	case "client/command":
		s.handleClientCommand(c, msg.Payload)
	default:
		if s.config.Debug {
			log.Printf("Unknown message type: %s", msg.Type)
		}
	}
}

func (s *Server) handleTimeSync(c *ServerClient, payload interface{}) {
	serverRecv := s.getClockMicros()

	timeData, err := json.Marshal(payload)
	if err != nil {
		return
	}

	var clientTime protocol.ClientTime
	if err := json.Unmarshal(timeData, &clientTime); err != nil {
		return
	}

	serverSend := s.getClockMicros()

	response := protocol.ServerTime{
		ClientTransmitted: clientTime.ClientTransmitted,
		ServerReceived:    serverRecv,
		ServerTransmitted: serverSend,
	}

	if err := c.Send("server/time", response); err != nil {
		if s.config.Debug {
			log.Printf("Error sending server/time to %s: %v", c.name, err)
		}
	}
}

// handleClientState applies a client's player state update per spec.
func (s *Server) handleClientState(c *ServerClient, payload interface{}) {
	stateData, err := json.Marshal(payload)
	if err != nil {
		return
	}

	var stateMsg protocol.ClientStateMessage
	if err := json.Unmarshal(stateData, &stateMsg); err != nil {
		return
	}

	if stateMsg.Player != nil {
		c.mu.Lock()
		prevState := c.state
		c.state = stateMsg.Player.State
		c.volume = stateMsg.Player.Volume
		c.muted = stateMsg.Player.Muted
		if stateMsg.Player.StaticDelayMS != nil {
			c.staticDelayMS = *stateMsg.Player.StaticDelayMS
		}
		if stateMsg.Player.SupportedCommands != nil {
			c.supportedCommands = append(c.supportedCommands[:0], stateMsg.Player.SupportedCommands...)
		}
		c.mu.Unlock()

		if stateMsg.Player.State == "error" && prevState != "error" {
			c.RecordSyncError()
		} else if stateMsg.Player.State == "synchronized" {
			c.ClearSyncError()
		}

		if s.config.Debug {
			log.Printf("Client %s state: %s (vol: %d, muted: %v)", c.name, stateMsg.Player.State, stateMsg.Player.Volume, stateMsg.Player.Muted)
		}

		group := s.defaultGroup
		if runtime := s.runtimeForClient(c); runtime != nil {
			group = runtime.group
		}
		group.publish(ClientStateChangedEvent{
			Client: c,
			State:  stateMsg.Player.State,
			Volume: stateMsg.Player.Volume,
			Muted:  stateMsg.Player.Muted,
		})
		s.multiroom.clientStateChanged(c)
	}

	available := stateMsg.Available
	if available == nil && stateMsg.Player != nil && stateMsg.Player.State == "external_source" {
		legacyUnavailable := false
		available = &legacyUnavailable
	}
	if available != nil {
		wasAvailable := c.Available()
		c.setAvailable(*available)
		if wasAvailable && !*available {
			_ = c.Send("stream/end", protocol.StreamEnd{Roles: []string{"player"}})
			resetClientStream(c)
			if err := s.multiroom.MarkSpeakerUnavailable(context.Background(), c.ID()); err != nil && s.config.Debug {
				log.Printf("Client %s unavailable transition failed: %v", c.ID(), err)
			}
		} else if !wasAvailable && *available {
			s.topologyMu.Lock()
			if runtime := s.runtimeForClient(c); runtime != nil {
				runtime.group.removeClient(c)
				runtime.group.addClient(c)
			}
			s.topologyMu.Unlock()
		}
		s.multiroom.clientStateChanged(c)
	}
}

func mergeSupportedCommands(commandSets ...[]string) []string {
	seen := make(map[string]struct{})
	merged := make([]string, 0)
	for _, commands := range commandSets {
		for _, command := range commands {
			command = strings.TrimSpace(command)
			if command == "" {
				continue
			}
			if _, exists := seen[command]; exists {
				continue
			}
			seen[command] = struct{}{}
			merged = append(merged, command)
		}
	}
	return merged
}

func (s *Server) handleClientCommand(c *ServerClient, payload interface{}) {
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("Error marshaling client/command payload: %v", err)
		return
	}

	// client/command payloads are role-keyed: {"controller": {...}, "player": {...}}
	var rolePayloads map[string]json.RawMessage
	if err := json.Unmarshal(data, &rolePayloads); err != nil {
		log.Printf("Error unmarshaling client/command: %v", err)
		return
	}

	for roleFamily, roleData := range rolePayloads {
		group := s.defaultGroup
		if runtime := s.runtimeForClient(c); runtime != nil {
			group = runtime.group
		}
		if err := group.RouteMessage(c, roleFamily, roleData); err != nil {
			if s.config.Debug {
				log.Printf("client/command routing error for role %s: %v", roleFamily, err)
			}
		}
	}
}

func (s *Server) handleClientGoodbye(c *ServerClient, payload interface{}) {
	goodbyeData, err := json.Marshal(payload)
	if err != nil {
		return
	}

	var goodbye protocol.ClientGoodbye
	if err := json.Unmarshal(goodbyeData, &goodbye); err != nil {
		return
	}

	log.Printf("Client %s goodbye: %s", c.name, goodbye.Reason)

	// Record the reason so handleConnection can decide, once the connection
	// closes, whether a server-dialed client should be re-dialed. Per spec
	// only "restart" implies the client will return; "shutdown",
	// "another_server", and "user_request" do not.
	c.setGoodbyeReason(goodbye.Reason)
	// Connection close happens in handleConnection's read loop once this returns.
}
