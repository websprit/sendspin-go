// ABOUTME: Security management primitives for trusted native clients
// ABOUTME: Provides persistent trusted-device storage without retaining secrets
package sendspin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ErrInsecureControlNotAllowed = errors.New("control_token is required unless allow_insecure_control is explicitly enabled")

type TrustedDevice struct {
	ClientID   string    `json:"client_id"`
	Name       string    `json:"name"`
	TrustLevel string    `json:"trust_level"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

func (d *TrustedDevice) UnmarshalJSON(data []byte) error {
	type trustedDeviceWire struct {
		ClientID   string          `json:"client_id"`
		Name       string          `json:"name"`
		TrustLevel string          `json:"trust_level"`
		CreatedAt  json.RawMessage `json:"created_at"`
		LastSeenAt json.RawMessage `json:"last_seen_at"`
	}
	var wire trustedDeviceWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	createdAt, err := parseTrustedTimestamp(wire.CreatedAt)
	if err != nil {
		return fmt.Errorf("created_at: %w", err)
	}
	lastSeenAt, err := parseTrustedTimestamp(wire.LastSeenAt)
	if err != nil {
		return fmt.Errorf("last_seen_at: %w", err)
	}
	*d = TrustedDevice{
		ClientID: wire.ClientID, Name: wire.Name, TrustLevel: wire.TrustLevel,
		CreatedAt: createdAt, LastSeenAt: lastSeenAt,
	}
	return nil
}

func parseTrustedTimestamp(raw json.RawMessage) (time.Time, error) {
	value := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if value == "" || value == "null" {
		return time.Time{}, nil
	}
	if millis, err := strconv.ParseInt(value, 10, 64); err == nil {
		return time.UnixMilli(millis).UTC(), nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC(), nil
}

type TrustedDeviceStore interface {
	ListTrustedDevices(context.Context) ([]TrustedDevice, error)
	TrustDevice(context.Context, TrustedDevice) error
	DeleteTrustedDevice(context.Context, string) error
}

type trustedDeviceStoreFile struct {
	TrustedDevices []TrustedDevice `json:"trusted_devices"`
}

type memoryTrustedDeviceStore struct {
	mu      sync.Mutex
	devices map[string]TrustedDevice
}

func NewMemoryTrustedDeviceStore() TrustedDeviceStore {
	return &memoryTrustedDeviceStore{devices: make(map[string]TrustedDevice)}
}

func (s *memoryTrustedDeviceStore) ListTrustedDevices(context.Context) ([]TrustedDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedTrustedDevices(s.devices), nil
}

func (s *memoryTrustedDeviceStore) TrustDevice(_ context.Context, device TrustedDevice) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	upsertTrustedDevice(s.devices, device)
	return nil
}

func (s *memoryTrustedDeviceStore) DeleteTrustedDevice(_ context.Context, clientID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.devices, clientID)
	return nil
}

type jsonTrustedDeviceStore struct {
	path string
	mu   sync.Mutex
}

func NewJSONTrustedDeviceStore(path string) TrustedDeviceStore {
	return &jsonTrustedDeviceStore{path: path}
}

func (s *jsonTrustedDeviceStore) ListTrustedDevices(context.Context) ([]TrustedDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	devices, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	return sortedTrustedDevices(devices), nil
}

func (s *jsonTrustedDeviceStore) TrustDevice(_ context.Context, device TrustedDevice) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	devices, err := s.loadLocked()
	if err != nil {
		return err
	}
	upsertTrustedDevice(devices, device)
	return s.saveLocked(devices)
}

func (s *jsonTrustedDeviceStore) DeleteTrustedDevice(_ context.Context, clientID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	devices, err := s.loadLocked()
	if err != nil {
		return err
	}
	delete(devices, clientID)
	return s.saveLocked(devices)
}

func (s *jsonTrustedDeviceStore) loadLocked() (map[string]TrustedDevice, error) {
	devices := make(map[string]TrustedDevice)
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return devices, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read trusted devices: %w", err)
	}
	if len(data) == 0 {
		return devices, nil
	}
	var file trustedDeviceStoreFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("decode trusted devices: %w", err)
	}
	for _, device := range file.TrustedDevices {
		if device.ClientID == "" {
			continue
		}
		devices[device.ClientID] = device
	}
	return devices, nil
}

func (s *jsonTrustedDeviceStore) saveLocked(devices map[string]TrustedDevice) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create trusted devices dir: %w", err)
	}
	file := trustedDeviceStoreFile{TrustedDevices: sortedTrustedDevices(devices)}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("encode trusted devices: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(s.path), "."+filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create trusted devices temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod trusted devices temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write trusted devices temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close trusted devices temp file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("replace trusted devices file: %w", err)
	}
	return os.Chmod(s.path, 0o600)
}

func upsertTrustedDevice(devices map[string]TrustedDevice, device TrustedDevice) {
	if device.ClientID == "" {
		return
	}
	now := time.Now().UTC()
	if device.TrustLevel == "" {
		device.TrustLevel = "native"
	}
	if device.LastSeenAt.IsZero() {
		device.LastSeenAt = now
	}
	if existing, ok := devices[device.ClientID]; ok {
		if !existing.CreatedAt.IsZero() {
			device.CreatedAt = existing.CreatedAt
		}
		if device.Name == "" {
			device.Name = existing.Name
		}
		if device.TrustLevel == "" {
			device.TrustLevel = existing.TrustLevel
		}
	} else if device.CreatedAt.IsZero() {
		device.CreatedAt = device.LastSeenAt
	}
	devices[device.ClientID] = device
}

func sortedTrustedDevices(devices map[string]TrustedDevice) []TrustedDevice {
	list := make([]TrustedDevice, 0, len(devices))
	for _, device := range devices {
		list = append(list, device)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].ClientID < list[j].ClientID
	})
	return list
}
