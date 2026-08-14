package protocol

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrCreateServerIdentityPersistsCurve25519Key(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.identity")

	first, err := LoadOrCreateServerIdentity(path)
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}
	if len(first.PrivateKey) != 32 {
		t.Fatalf("private key length = %d, want 32", len(first.PrivateKey))
	}
	if len(first.PublicKey) != 32 {
		t.Fatalf("public key length = %d, want 32", len(first.PublicKey))
	}
	if len(first.ServerID) != 43 {
		t.Fatalf("server_id length = %d, want 43 (%q)", len(first.ServerID), first.ServerID)
	}
	decodedPub, err := base64.RawURLEncoding.DecodeString(first.ServerID)
	if err != nil {
		t.Fatalf("server_id is not raw base64url: %v", err)
	}
	if string(decodedPub) != string(first.PublicKey) {
		t.Fatalf("server_id does not encode public key")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat identity: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("identity mode = %v, want 0600", got)
	}
	var persisted struct {
		Version    int    `json:"version"`
		PrivateKey string `json:"private_key"`
		PublicKey  string `json:"public_key"`
	}
	if err := json.Unmarshal(mustReadFile(t, path), &persisted); err != nil {
		t.Fatalf("identity file is not canonical JSON: %v", err)
	}
	if persisted.Version != 1 {
		t.Fatalf("identity version = %d, want 1", persisted.Version)
	}
	if persisted.PrivateKey != base64.RawURLEncoding.EncodeToString(first.PrivateKey) {
		t.Fatalf("private_key field does not encode generated private key")
	}
	if persisted.PublicKey != base64.RawURLEncoding.EncodeToString(first.PublicKey) {
		t.Fatalf("public_key field does not encode generated public key")
	}

	second, err := LoadOrCreateServerIdentity(path)
	if err != nil {
		t.Fatalf("load identity: %v", err)
	}
	if second.ServerID != first.ServerID {
		t.Fatalf("server_id changed after reload: %q -> %q", first.ServerID, second.ServerID)
	}
	if string(second.PrivateKey) != string(first.PrivateKey) {
		t.Fatalf("private key changed after reload")
	}
}

func TestLoadOrCreateServerIdentityReadsCanonicalRustIdentityFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.identity")
	fixture := `{
  "version": 1,
  "private_key": "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA",
  "public_key": "B6N8vBQgk8i3VdwbEOhstCY3StFqqFPtC9_AsrhtHHw"
}
`
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatalf("seed canonical identity: %v", err)
	}

	identity, err := LoadOrCreateServerIdentity(path)
	if err != nil {
		t.Fatalf("load canonical identity: %v", err)
	}
	if identity.ServerID != "B6N8vBQgk8i3VdwbEOhstCY3StFqqFPtC9_AsrhtHHw" {
		t.Fatalf("server_id = %q", identity.ServerID)
	}
	if got := base64.RawURLEncoding.EncodeToString(identity.PrivateKey); got != "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA" {
		t.Fatalf("private key = %q", got)
	}
}

func TestLoadOrCreateServerIdentityReadsLegacyRawPrivateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.identity")
	raw := []byte{
		1, 2, 3, 4, 5, 6, 7, 8,
		9, 10, 11, 12, 13, 14, 15, 16,
		17, 18, 19, 20, 21, 22, 23, 24,
		25, 26, 27, 28, 29, 30, 31, 32,
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("seed legacy identity: %v", err)
	}

	identity, err := LoadOrCreateServerIdentity(path)
	if err != nil {
		t.Fatalf("load legacy identity: %v", err)
	}
	if identity.ServerID != "B6N8vBQgk8i3VdwbEOhstCY3StFqqFPtC9_AsrhtHHw" {
		t.Fatalf("server_id = %q", identity.ServerID)
	}
	if string(mustReadFile(t, path)) != string(raw) {
		t.Fatalf("legacy raw identity was unexpectedly rewritten")
	}
}

func TestLoadOrCreateServerIdentityRejectsCanonicalIdentityWithMismatchedPublicKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.identity")
	fixture := `{"version":1,"private_key":"AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA","public_key":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc"}`
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatalf("seed mismatched identity: %v", err)
	}

	_, err := LoadOrCreateServerIdentity(path)
	if err == nil {
		t.Fatal("LoadOrCreateServerIdentity succeeded with mismatched public_key")
	}
	if !strings.Contains(err.Error(), "public_key does not match private_key") {
		t.Fatalf("error = %v, want public/private mismatch", err)
	}
}

func TestLoadOrCreateServerIdentityRejectsNonCanonicalJSONShape(t *testing.T) {
	for name, fixture := range map[string]string{
		"unknown field": `{"version":1,"private_key":"AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA","public_key":"B6N8vBQgk8i3VdwbEOhstCY3StFqqFPtC9_AsrhtHHw","extra":true}`,
		"trailing data": `{"version":1,"private_key":"AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA","public_key":"B6N8vBQgk8i3VdwbEOhstCY3StFqqFPtC9_AsrhtHHw"} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "server.identity")
			if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
				t.Fatalf("seed identity: %v", err)
			}
			if _, err := LoadOrCreateServerIdentity(path); err == nil {
				t.Fatalf("LoadOrCreateServerIdentity succeeded with %s", name)
			}
		})
	}
}

func TestLoadOrCreateServerIdentityRejectsInvalidKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.identity")
	if err := os.WriteFile(path, []byte("not-a-32-byte-key"), 0o600); err != nil {
		t.Fatalf("seed invalid key: %v", err)
	}

	if _, err := LoadOrCreateServerIdentity(path); err == nil {
		t.Fatal("LoadOrCreateServerIdentity succeeded with invalid key")
	}
}

func TestLoadOrCreateServerIdentityRejectsPermissiveExistingKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.identity")
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	if err := os.WriteFile(path, priv.Bytes(), 0o644); err != nil {
		t.Fatalf("seed permissive key: %v", err)
	}

	_, err = LoadOrCreateServerIdentity(path)
	if err == nil {
		t.Fatal("LoadOrCreateServerIdentity succeeded with 0644 identity file")
	}
	if !strings.Contains(err.Error(), "too permissive") {
		t.Fatalf("error = %v, want permissive permissions error", err)
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		t.Fatalf("stat identity: %v", statErr)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("identity mode changed to %v; load must not silently chmod leaked keys", got)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}
