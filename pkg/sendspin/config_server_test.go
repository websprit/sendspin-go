// ABOUTME: Tests for YAML config loading and env prefix routing for sendspin-server
package sendspin

import (
	"flag"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadServerConfig_ExplicitPathWithAllKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yaml")
	body := `# Test server
bind_ip: "192.168.166.9"
name: "Living Room Server"
port: 9000
udp_sync: true
udp_sync_port: 8929
udp_heartbeat_timeout_ms: 2500
slow_client_max_drops: 120
log_file: "custom-server.log"
debug: true
no_mdns: true
no_tui: true
audio: "/srv/music/radio.m3u8"
discover_clients: true
daemon: true
control_token: "secret"
multiroom_state: "/var/lib/sendspin/multiroom.json"
secure_identity_path: "/var/lib/sendspin/server.identity"
trusted_devices_path: "/var/lib/sendspin/trusted-devices.json"
allow_insecure_control: true
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cfg, used, err := LoadServerConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if used != path {
		t.Errorf("used = %q, want %q", used, path)
	}
	if cfg == nil {
		t.Fatal("cfg is nil")
	}
	if cfg.BindIP != "192.168.166.9" {
		t.Errorf("bind_ip = %q, want 192.168.166.9", cfg.BindIP)
	}
	if cfg.Name != "Living Room Server" {
		t.Errorf("name = %q", cfg.Name)
	}
	if cfg.Port == nil || *cfg.Port != 9000 {
		t.Errorf("port = %v, want 9000", cfg.Port)
	}
	if cfg.UDPSync == nil || !*cfg.UDPSync {
		t.Errorf("udp_sync = %v, want true", cfg.UDPSync)
	}
	if cfg.UDPSyncPort == nil || *cfg.UDPSyncPort != 8929 {
		t.Errorf("udp_sync_port = %v, want 8929", cfg.UDPSyncPort)
	}
	if cfg.UDPHeartbeatTimeoutMS == nil || *cfg.UDPHeartbeatTimeoutMS != 2500 {
		t.Errorf("udp_heartbeat_timeout_ms = %v, want 2500", cfg.UDPHeartbeatTimeoutMS)
	}
	if cfg.SlowClientMaxDrops == nil || *cfg.SlowClientMaxDrops != 120 {
		t.Errorf("slow_client_max_drops = %v, want 120", cfg.SlowClientMaxDrops)
	}
	if cfg.LogFile != "custom-server.log" {
		t.Errorf("log_file = %q", cfg.LogFile)
	}
	if cfg.Debug == nil || !*cfg.Debug {
		t.Errorf("debug = %v, want true", cfg.Debug)
	}
	if cfg.NoMDNS == nil || !*cfg.NoMDNS {
		t.Errorf("no_mdns = %v, want true", cfg.NoMDNS)
	}
	if cfg.NoTUI == nil || !*cfg.NoTUI {
		t.Errorf("no_tui = %v, want true", cfg.NoTUI)
	}
	if cfg.Audio != "/srv/music/radio.m3u8" {
		t.Errorf("audio = %q", cfg.Audio)
	}
	if cfg.DiscoverClients == nil || !*cfg.DiscoverClients {
		t.Errorf("discover_clients = %v, want true", cfg.DiscoverClients)
	}
	if cfg.Daemon == nil || !*cfg.Daemon {
		t.Errorf("daemon = %v, want true", cfg.Daemon)
	}
	if cfg.ControlToken != "secret" || cfg.MultiroomState != "/var/lib/sendspin/multiroom.json" {
		t.Errorf("control config = token %q state %q", cfg.ControlToken, cfg.MultiroomState)
	}
	if cfg.SecureIdentityPath != "/var/lib/sendspin/server.identity" {
		t.Errorf("secure_identity_path = %q", cfg.SecureIdentityPath)
	}
	if cfg.TrustedDevicesPath != "/var/lib/sendspin/trusted-devices.json" {
		t.Errorf("trusted_devices_path = %q", cfg.TrustedDevicesPath)
	}
	if cfg.AllowInsecureControl == nil || !*cfg.AllowInsecureControl {
		t.Errorf("allow_insecure_control = %v, want true", cfg.AllowInsecureControl)
	}
}

func TestLoadServerConfig_MissingFileIsNotAnError(t *testing.T) {
	cfg, used, err := LoadServerConfig(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg != nil || used != "" {
		t.Errorf("expected nil/empty for missing file, got cfg=%v path=%q", cfg, used)
	}
}

func TestLoadServerConfig_EnvPathHonored(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "from-env-server.yaml")
	if err := os.WriteFile(envPath, []byte("name: EnvServer\n"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Setenv("SENDSPIN_SERVER_CONFIG", envPath)

	cfg, used, err := LoadServerConfig("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if used != envPath {
		t.Errorf("used = %q, want %q", used, envPath)
	}
	if cfg.Name != "EnvServer" {
		t.Errorf("name = %q", cfg.Name)
	}
}

// TestApplyEnvAndFile_ServerEnvPrefix confirms the generalized envPrefix
// parameter routes SENDSPIN_SERVER_* correctly. Precedence rules themselves
// are already covered by the player tests; this is pure plumbing.
func TestApplyEnvAndFile_ServerEnvPrefix(t *testing.T) {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	port := fs.Int("port", 8927, "port")
	audio := fs.String("audio", "", "audio source")
	secureIdentityPath := fs.String("secure-identity-path", "", "secure identity path")
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("parse: %v", err)
	}
	t.Setenv("SENDSPIN_SERVER_PORT", "9999")
	t.Setenv("SENDSPIN_SERVER_AUDIO", "/srv/env.flac")
	t.Setenv("SENDSPIN_SERVER_SECURE_IDENTITY_PATH", "/var/lib/sendspin/env.identity")

	if err := ApplyEnvAndFile(fs, map[string]bool{}, ServerEnvPrefix, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if *port != 9999 {
		t.Errorf("port = %d, want 9999", *port)
	}
	if *audio != "/srv/env.flac" {
		t.Errorf("audio = %q", *audio)
	}
	if *secureIdentityPath != "/var/lib/sendspin/env.identity" {
		t.Errorf("secure identity path = %q", *secureIdentityPath)
	}
}

func TestApplyEnvAndFile_ServerSecureConfigFileKeys(t *testing.T) {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	secureIdentityPath := fs.String("secure-identity-path", "", "secure identity path")
	trustedDevicesPath := fs.String("trusted-devices-path", "", "trusted devices path")
	allowInsecureControl := fs.Bool("allow-insecure-control", false, "allow insecure control")
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("parse: %v", err)
	}
	cfg := (&ServerConfigFile{
		SecureIdentityPath:   "/var/lib/sendspin/file.identity",
		TrustedDevicesPath:   "/var/lib/sendspin/trusted.json",
		AllowInsecureControl: boolPtr(true),
	}).AsStringMap()

	if err := ApplyEnvAndFile(fs, map[string]bool{}, ServerEnvPrefix, cfg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if *secureIdentityPath != "/var/lib/sendspin/file.identity" {
		t.Errorf("secure identity path = %q", *secureIdentityPath)
	}
	if *trustedDevicesPath != "/var/lib/sendspin/trusted.json" {
		t.Errorf("trusted devices path = %q", *trustedDevicesPath)
	}
	if !*allowInsecureControl {
		t.Errorf("allow insecure control = false, want true")
	}
}

func TestRequireControlTokenOrExplicitInsecure(t *testing.T) {
	if err := RequireControlTokenOrExplicitInsecure("secret", false); err != nil {
		t.Fatalf("token configured: %v", err)
	}
	if err := RequireControlTokenOrExplicitInsecure("", true); err != nil {
		t.Fatalf("explicit insecure allowed: %v", err)
	}
	if err := RequireControlTokenOrExplicitInsecure("", false); err == nil {
		t.Fatal("empty token without explicit insecure opt-in succeeded")
	}
}

func boolPtr(v bool) *bool {
	return &v
}
