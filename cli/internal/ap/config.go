package ap

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultGatewayURL is the gateway's in-cluster Service address.
	DefaultGatewayURL = "http://gateway.agent-platform.svc.cluster.local:8080"
	// DefaultSATokenFile is where the projected ServiceAccount token
	// (audience agent-platform-gateway) is mounted in agent pods.
	DefaultSATokenFile = "/var/run/secrets/agent-platform/token"
)

// defaultSATokenFile is DefaultSATokenFile; tests point it elsewhere.
var defaultSATokenFile = DefaultSATokenFile

// Auth sources, reported by whoami so an agent can tell which one is in use.
const (
	AuthAPIKey  = "api_key"
	AuthSAToken = "serviceaccount_token"
)

// Config is everything the client needs to reach the gateway.
type Config struct {
	GatewayURL string
	Token      string
	AuthSource string // AuthAPIKey or AuthSAToken
	TokenFile  string // set when AuthSource is AuthSAToken
}

// configError means ap could not find usable settings; it maps to the
// authentication exit code because the fix is always about credentials.
type configError struct{ msg string }

func (e *configError) Error() string { return e.msg }

// LoadConfig resolves the gateway URL and credentials from the environment
// and, for values the environment leaves unset, from the config file (see
// configFile).
//
// Credential order:
//  1. AP_API_KEY, if non-empty (environment, then config file).
//  2. The ServiceAccount token file: AP_SA_TOKEN_FILE if set, otherwise
//     DefaultSATokenFile. The file is read on every invocation because the
//     kubelet rotates it.
func LoadConfig(getenv func(string) string) (*Config, error) {
	getenv, err := withConfigFile(getenv)
	if err != nil {
		return nil, err
	}
	cfg := &Config{GatewayURL: strings.TrimRight(getenv("AP_GATEWAY_URL"), "/")}
	if cfg.GatewayURL == "" {
		cfg.GatewayURL = DefaultGatewayURL
	}

	if key := strings.TrimSpace(getenv("AP_API_KEY")); key != "" {
		cfg.Token, cfg.AuthSource = key, AuthAPIKey
		return cfg, nil
	}

	path, explicit := getenv("AP_SA_TOKEN_FILE"), true
	if path == "" {
		path, explicit = defaultSATokenFile, false
	}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		tok := strings.TrimSpace(string(data))
		if tok == "" {
			return nil, &configError{fmt.Sprintf("ServiceAccount token file %s is empty", path)}
		}
		cfg.Token, cfg.AuthSource, cfg.TokenFile = tok, AuthSAToken, path
		return cfg, nil
	case explicit || !errors.Is(err, fs.ErrNotExist):
		return nil, &configError{fmt.Sprintf("cannot read ServiceAccount token file %s: %v", path, err)}
	}

	return nil, &configError{
		"no credentials found. ap authenticates in one of two ways:\n" +
			"  - outside the cluster: set AP_API_KEY to your agent's API key (ap_...),\n" +
			"    or put AP_GATEWAY_URL and AP_API_KEY in ~/.config/agent-platform/ap.env (mode 0600)\n" +
			"  - inside the cluster: mount the projected ServiceAccount token at " + DefaultSATokenFile + "\n" +
			"    (or point AP_SA_TOKEN_FILE at it)\n" +
			"If you have neither, ask the owner for an API key; do not guess one.",
	}
}

// configFileKeys are the settings the config file may hold.
var configFileKeys = map[string]bool{"AP_GATEWAY_URL": true, "AP_API_KEY": true}

// configFile returns the config file path: AP_CONFIG_FILE if set, otherwise
// agent-platform/ap.env under XDG_CONFIG_HOME or ~/.config. explicit reports
// whether the caller named the file, in which case it must exist.
func configFile(getenv func(string) string) (path string, explicit bool) {
	if p := getenv("AP_CONFIG_FILE"); p != "" {
		return p, true
	}
	base := getenv("XDG_CONFIG_HOME")
	if base == "" {
		home := getenv("HOME")
		if home == "" {
			return "", false
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "agent-platform", "ap.env"), false
}

// withConfigFile returns a lookup that falls back to the config file for
// values the environment leaves empty. The file holds KEY=VALUE lines for
// AP_GATEWAY_URL and AP_API_KEY, so that ap works on a workstation without
// the key being exported into every process. A file that holds a key must
// not be readable by group or others.
func withConfigFile(getenv func(string) string) (func(string) string, error) {
	path, explicit := configFile(getenv)
	if path == "" {
		return getenv, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if !explicit && errors.Is(err, fs.ErrNotExist) {
			return getenv, nil
		}
		return nil, &configError{fmt.Sprintf("cannot read config file %s: %v", path, err)}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, &configError{fmt.Sprintf("cannot read config file %s: %v", path, err)}
	}
	data, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return nil, &configError{fmt.Sprintf("cannot read config file %s: %v", path, err)}
	}

	values := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if !ok || !configFileKeys[key] {
			// The value is not echoed: it may be a key on a mistyped line.
			return nil, &configError{fmt.Sprintf("config file %s, line %d: want AP_GATEWAY_URL=... or AP_API_KEY=...", path, i+1)}
		}
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		}
		values[key] = val
	}
	if values["AP_API_KEY"] != "" && info.Mode().Perm()&0o077 != 0 {
		return nil, &configError{fmt.Sprintf("config file %s holds an API key and is readable by others (mode %04o); run: chmod 600 %s", path, info.Mode().Perm(), path)}
	}
	return func(k string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return values[k]
	}, nil
}
