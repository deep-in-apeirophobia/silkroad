package ap

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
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

// LoadConfig resolves the gateway URL and credentials from the environment.
//
// Credential order:
//  1. AP_API_KEY, if non-empty.
//  2. The ServiceAccount token file: AP_SA_TOKEN_FILE if set, otherwise
//     DefaultSATokenFile. The file is read on every invocation because the
//     kubelet rotates it.
func LoadConfig(getenv func(string) string) (*Config, error) {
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
			"  - outside the cluster: set AP_API_KEY to your agent's API key (ap_...)\n" +
			"  - inside the cluster: mount the projected ServiceAccount token at " + DefaultSATokenFile + "\n" +
			"    (or point AP_SA_TOKEN_FILE at it)\n" +
			"If you have neither, ask the owner for an API key; do not guess one.",
	}
}
