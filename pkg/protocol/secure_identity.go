package protocol

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ServerIdentity is the persisted Curve25519 identity used by the encrypted
// Sendspin transport. ServerID is the raw-url-base64 public key without
// padding, matching the current spec identity shape.
type ServerIdentity struct {
	PrivateKey []byte
	PublicKey  []byte
	ServerID   string
}

type serverIdentityFile struct {
	Version    int    `json:"version"`
	PrivateKey string `json:"private_key"`
	PublicKey  string `json:"public_key"`
}

// LoadOrCreateServerIdentity loads a canonical JSON X25519 identity from path
// or creates one atomically with 0600 permissions when the file does not exist.
// A legacy raw 32-byte private key is still accepted for migration.
func LoadOrCreateServerIdentity(path string) (ServerIdentity, error) {
	if path == "" {
		return ServerIdentity{}, fmt.Errorf("identity path is required")
	}
	if info, err := os.Stat(path); err == nil {
		if mode := info.Mode().Perm(); mode&0o077 != 0 {
			return ServerIdentity{}, fmt.Errorf("identity %q permissions %v are too permissive; require 0600 or stricter", path, mode)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return ServerIdentity{}, fmt.Errorf("read identity %q: %w", path, err)
		}
		return parseServerIdentity(raw)
	} else if !os.IsNotExist(err) {
		return ServerIdentity{}, fmt.Errorf("stat identity %q: %w", path, err)
	}

	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return ServerIdentity{}, fmt.Errorf("generate identity: %w", err)
	}
	raw := priv.Bytes()
	identity, err := identityFromPrivateKey(raw)
	if err != nil {
		return ServerIdentity{}, err
	}
	if err := writeServerIdentityFileAtomic0600(path, identity); err != nil {
		return ServerIdentity{}, err
	}
	return identity, nil
}

func parseServerIdentity(raw []byte) (ServerIdentity, error) {
	if len(raw) == 32 && !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return identityFromPrivateKey(raw)
	}
	var file serverIdentityFile
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return ServerIdentity{}, fmt.Errorf("parse identity JSON: %w", err)
	}
	var trailing struct{}
	if err := decoder.Decode(&trailing); err != io.EOF {
		return ServerIdentity{}, fmt.Errorf("parse identity JSON: trailing data")
	}
	if file.Version != 1 {
		return ServerIdentity{}, fmt.Errorf("unsupported identity version %d", file.Version)
	}
	privateKey, err := base64.RawURLEncoding.DecodeString(file.PrivateKey)
	if err != nil {
		return ServerIdentity{}, fmt.Errorf("decode identity private_key: %w", err)
	}
	storedPublicKey, err := base64.RawURLEncoding.DecodeString(file.PublicKey)
	if err != nil {
		return ServerIdentity{}, fmt.Errorf("decode identity public_key: %w", err)
	}
	identity, err := identityFromPrivateKey(privateKey)
	if err != nil {
		return ServerIdentity{}, err
	}
	if !bytes.Equal(storedPublicKey, identity.PublicKey) {
		return ServerIdentity{}, fmt.Errorf("identity public_key does not match private_key")
	}
	return identity, nil
}

func identityFromPrivateKey(raw []byte) (ServerIdentity, error) {
	priv, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return ServerIdentity{}, fmt.Errorf("invalid X25519 private key: %w", err)
	}
	pub := priv.PublicKey().Bytes()
	return ServerIdentity{
		PrivateKey: append([]byte(nil), raw...),
		PublicKey:  append([]byte(nil), pub...),
		ServerID:   base64.RawURLEncoding.EncodeToString(pub),
	}, nil
}

func writeServerIdentityFileAtomic0600(path string, identity ServerIdentity) error {
	file := serverIdentityFile{
		Version:    1,
		PrivateKey: base64.RawURLEncoding.EncodeToString(identity.PrivateKey),
		PublicKey:  base64.RawURLEncoding.EncodeToString(identity.PublicKey),
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("serialize identity: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic0600(path, data)
}

func writeFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create identity directory %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".identity-*")
	if err != nil {
		return fmt.Errorf("create identity temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod identity temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write identity temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close identity temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace identity %q: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod identity %q: %w", path, err)
	}
	return nil
}
