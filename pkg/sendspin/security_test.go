// ABOUTME: Tests for persisted trusted-device security state
// ABOUTME: Verifies atomic JSON behavior without storing shared secrets
package sendspin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJSONTrustedDeviceStorePersistsDevicesWithPrivateMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trusted-devices.json")
	store := NewJSONTrustedDeviceStore(path)
	now := time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC)

	if err := store.TrustDevice(context.Background(), TrustedDevice{
		ClientID:   "speaker-a",
		Name:       "Kitchen",
		TrustLevel: "native",
		CreatedAt:  now,
		LastSeenAt: now,
	}); err != nil {
		t.Fatalf("trust device: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat store: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %v, want 0600", got)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	if string(data) == "" {
		t.Fatal("store is empty")
	}
	if json.Valid(data) == false {
		t.Fatalf("store is not valid JSON: %s", data)
	}

	reloaded := NewJSONTrustedDeviceStore(path)
	devices, err := reloaded.ListTrustedDevices(context.Background())
	if err != nil {
		t.Fatalf("list reloaded: %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("devices = %+v, want one", devices)
	}
	device := devices[0]
	if device.ClientID != "speaker-a" || device.Name != "Kitchen" || device.TrustLevel != "native" {
		t.Fatalf("device = %+v", device)
	}

	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode raw store: %v", err)
	}
	if _, ok := raw["psk"]; ok {
		t.Fatalf("store persisted psk field: %s", data)
	}
	if _, ok := raw["pre_shared_key"]; ok {
		t.Fatalf("store persisted pre_shared_key field: %s", data)
	}
}

func TestTrustedDeviceStorePreservesCreatedTimeWhenClientReturns(t *testing.T) {
	store := NewMemoryTrustedDeviceStore()
	created := time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC)
	later := created.Add(time.Hour)
	for _, device := range []TrustedDevice{
		{ClientID: "speaker-a", Name: "Kitchen", TrustLevel: "native", CreatedAt: created, LastSeenAt: created},
		{ClientID: "speaker-a", Name: "Kitchen renamed", TrustLevel: "native", CreatedAt: later, LastSeenAt: later},
	} {
		if err := store.TrustDevice(context.Background(), device); err != nil {
			t.Fatalf("trust device: %v", err)
		}
	}
	devices, err := store.ListTrustedDevices(context.Background())
	if err != nil {
		t.Fatalf("list devices: %v", err)
	}
	if len(devices) != 1 || !devices[0].CreatedAt.Equal(created) || !devices[0].LastSeenAt.Equal(later) || devices[0].Name != "Kitchen renamed" {
		t.Fatalf("returning device = %+v", devices)
	}
}

func TestJSONTrustedDeviceStoreMigratesEpochMillisecondStrings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trusted-devices.json")
	data := []byte(`{"trusted_devices":[{"client_id":"speaker-a","name":"Kitchen","trust_level":"native","created_at":"1786933005085","last_seen_at":"1786942289274"}]}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	store := NewJSONTrustedDeviceStore(path)
	devices, err := store.ListTrustedDevices(context.Background())
	if err != nil {
		t.Fatalf("ListTrustedDevices: %v", err)
	}
	if len(devices) != 1 || devices[0].CreatedAt.UnixMilli() != 1786933005085 || devices[0].LastSeenAt.UnixMilli() != 1786942289274 {
		t.Fatalf("migrated devices = %+v", devices)
	}
	if err := store.TrustDevice(context.Background(), devices[0]); err != nil {
		t.Fatalf("TrustDevice rewrite: %v", err)
	}
	rewritten, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(rewritten), `"1786933005085"`) {
		t.Fatalf("legacy timestamp was not rewritten: %s", rewritten)
	}
}
