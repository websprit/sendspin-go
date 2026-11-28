// ABOUTME: Server YAML config: typed ServerConfigFile, load, search paths
// ABOUTME: Precedence CLI > env (SENDSPIN_SERVER_*) > file > built-in default
package sendspin

import (
	"os"
	"strconv"
	"strings"
)

// ServerEnvPrefix is the namespace for environment overrides of server
// config values. Env key = ServerEnvPrefix + upper-snake(flag name).
// Example: "-no-mdns" -> SENDSPIN_SERVER_NO_MDNS.
const ServerEnvPrefix = "SENDSPIN_SERVER_"

// ServerConfigFile mirrors the server's CLI flags. Fields with "zero" values
// that could reasonably be meaningful (bool) are pointers so absence in
// the YAML can be distinguished from an explicit false.
type ServerConfigFile struct {
	BindIP                string `yaml:"bind_ip,omitempty"`
	Name                  string `yaml:"name,omitempty"`
	Port                  *int   `yaml:"port,omitempty"`
	UDPSync               *bool  `yaml:"udp_sync,omitempty"`
	UDPSyncPort           *int   `yaml:"udp_sync_port,omitempty"`
	UDPHeartbeatTimeoutMS *int   `yaml:"udp_heartbeat_timeout_ms,omitempty"`
	SlowClientMaxDrops    *int   `yaml:"slow_client_max_drops,omitempty"`
	LogFile               string `yaml:"log_file,omitempty"`
	Debug                 *bool  `yaml:"debug,omitempty"`
	NoMDNS                *bool  `yaml:"no_mdns,omitempty"`
	NoTUI                 *bool  `yaml:"no_tui,omitempty"`
	Audio                 string `yaml:"audio,omitempty"`
	DiscoverClients       *bool  `yaml:"discover_clients,omitempty"`
	Daemon                *bool  `yaml:"daemon,omitempty"`
	ControlToken          string `yaml:"control_token,omitempty"`
	MultiroomState        string `yaml:"multiroom_state,omitempty"`
	// AllowInsecureControl must be true for the CLI to run without a
	// control_token. Library callers may still construct internal handlers
	// without a token for tests or embedded deployments.
	AllowInsecureControl *bool    `yaml:"allow_insecure_control,omitempty"`
	LibraryRoots         []string `yaml:"library_roots,omitempty"`
	LibraryIndex         string   `yaml:"library_index,omitempty"`
	// TrustedDevicesPath persists known native clients for the security API.
	TrustedDevicesPath string `yaml:"trusted_devices_path,omitempty"`
	// SecureIdentityPath persists the Curve25519 server identity used by the
	// opt-in encrypted transport foundation. Empty keeps legacy plaintext
	// behavior unchanged.
	SecureIdentityPath string `yaml:"secure_identity_path,omitempty"`
}

// LoadServerConfig searches for a server.yaml and returns its parsed contents
// along with the path that was loaded (empty if none was found).
//
// Search order (first existing wins):
//  1. explicitPath if non-empty
//  2. $SENDSPIN_SERVER_CONFIG if set
//  3. $XDG_CONFIG_HOME or OS equivalent + /sendspin/server.yaml
//  4. /etc/sendspin/server.yaml
//
// A missing file is not an error; the caller gets (nil, "", nil).
func LoadServerConfig(explicitPath string) (*ServerConfigFile, string, error) {
	var cfg ServerConfigFile
	used, err := loadYAMLConfig(serverConfigSearchPaths(explicitPath), &cfg)
	if err != nil {
		return nil, used, err
	}
	if used == "" {
		return nil, "", nil
	}
	return &cfg, used, nil
}

// DefaultServerConfigPath returns the canonical user-level server.yaml path
// for this OS.
func DefaultServerConfigPath() (string, error) {
	return userConfigPath("server.yaml")
}

func serverConfigSearchPaths(explicit string) []string {
	paths := make([]string, 0, 4)
	if explicit != "" {
		paths = append(paths, explicit)
	}
	if env := os.Getenv("SENDSPIN_SERVER_CONFIG"); env != "" {
		paths = append(paths, env)
	}
	if p, err := userConfigPath("server.yaml"); err == nil {
		paths = append(paths, p)
	}
	paths = append(paths, "/etc/sendspin/server.yaml")
	return paths
}

// AsStringMap returns only the keys the user actually set in the YAML, as
// strings suitable for flag.Set. Absent keys are omitted so the overlay
// correctly falls through to the flag default.
func (c *ServerConfigFile) AsStringMap() map[string]string {
	m := make(map[string]string)
	if c == nil {
		return m
	}
	if c.BindIP != "" {
		m["bind_ip"] = c.BindIP
	}
	if c.Name != "" {
		m["name"] = c.Name
	}
	if c.Port != nil {
		m["port"] = strconv.Itoa(*c.Port)
	}
	if c.UDPSync != nil {
		m["udp_sync"] = strconv.FormatBool(*c.UDPSync)
	}
	if c.UDPSyncPort != nil {
		m["udp_sync_port"] = strconv.Itoa(*c.UDPSyncPort)
	}
	if c.UDPHeartbeatTimeoutMS != nil {
		m["udp_heartbeat_timeout_ms"] = strconv.Itoa(*c.UDPHeartbeatTimeoutMS)
	}
	if c.SlowClientMaxDrops != nil {
		m["slow_client_max_drops"] = strconv.Itoa(*c.SlowClientMaxDrops)
	}
	if c.LogFile != "" {
		m["log_file"] = c.LogFile
	}
	if c.Debug != nil {
		m["debug"] = strconv.FormatBool(*c.Debug)
	}
	if c.NoMDNS != nil {
		m["no_mdns"] = strconv.FormatBool(*c.NoMDNS)
	}
	if c.NoTUI != nil {
		m["no_tui"] = strconv.FormatBool(*c.NoTUI)
	}
	if c.Audio != "" {
		m["audio"] = c.Audio
	}
	if c.DiscoverClients != nil {
		m["discover_clients"] = strconv.FormatBool(*c.DiscoverClients)
	}
	if c.Daemon != nil {
		m["daemon"] = strconv.FormatBool(*c.Daemon)
	}
	if c.ControlToken != "" {
		m["control_token"] = c.ControlToken
	}
	if c.MultiroomState != "" {
		m["multiroom_state"] = c.MultiroomState
	}
	if c.AllowInsecureControl != nil {
		m["allow_insecure_control"] = strconv.FormatBool(*c.AllowInsecureControl)
	}
	if len(c.LibraryRoots) != 0 {
		m["library_root"] = strings.Join(c.LibraryRoots, string(os.PathListSeparator))
	}
	if c.LibraryIndex != "" {
		m["library_index"] = c.LibraryIndex
	}
	if c.TrustedDevicesPath != "" {
		m["trusted_devices_path"] = c.TrustedDevicesPath
	}
	if c.SecureIdentityPath != "" {
		m["secure_identity_path"] = c.SecureIdentityPath
	}
	return m
}

func RequireControlTokenOrExplicitInsecure(controlToken string, allowInsecureControl bool) error {
	if strings.TrimSpace(controlToken) != "" || allowInsecureControl {
		return nil
	}
	return ErrInsecureControlNotAllowed
}
