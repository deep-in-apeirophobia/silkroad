package ap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envFunc(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// withDefaultTokenFile points the default ServiceAccount token path at path
// for the duration of the test.
func withDefaultTokenFile(t *testing.T, path string) {
	t.Helper()
	old := defaultSATokenFile
	defaultSATokenFile = path
	t.Cleanup(func() { defaultSATokenFile = old })
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfigGatewayURL(t *testing.T) {
	withDefaultTokenFile(t, writeFile(t, "tok"))

	cfg, err := LoadConfig(envFunc(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GatewayURL != DefaultGatewayURL {
		t.Errorf("default URL = %q", cfg.GatewayURL)
	}

	cfg, err = LoadConfig(envFunc(map[string]string{"AP_GATEWAY_URL": "https://gw.example/"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GatewayURL != "https://gw.example" {
		t.Errorf("URL = %q, want trailing slash trimmed", cfg.GatewayURL)
	}
}

func TestLoadConfigAuthSource(t *testing.T) {
	defaultTok := writeFile(t, "default-sa-token\n")
	otherTok := writeFile(t, "  other-sa-token  \n")
	empty := writeFile(t, "\n")
	missing := filepath.Join(t.TempDir(), "nope")

	tests := []struct {
		name        string
		defaultFile string
		env         map[string]string
		wantToken   string
		wantSource  string
		wantErr     []string // substrings of the error
	}{
		{
			name:        "api key wins over token file",
			defaultFile: defaultTok,
			env:         map[string]string{"AP_API_KEY": "ap_key", "AP_SA_TOKEN_FILE": otherTok},
			wantToken:   "ap_key", wantSource: AuthAPIKey,
		},
		{
			name:        "default token file",
			defaultFile: defaultTok,
			wantToken:   "default-sa-token", wantSource: AuthSAToken,
		},
		{
			name:        "AP_SA_TOKEN_FILE overrides default",
			defaultFile: defaultTok,
			env:         map[string]string{"AP_SA_TOKEN_FILE": otherTok},
			wantToken:   "other-sa-token", wantSource: AuthSAToken,
		},
		{
			name:        "blank api key falls through to token file",
			defaultFile: defaultTok,
			env:         map[string]string{"AP_API_KEY": "  "},
			wantToken:   "default-sa-token", wantSource: AuthSAToken,
		},
		{
			name:        "nothing configured explains both options",
			defaultFile: missing,
			wantErr:     []string{"AP_API_KEY", DefaultSATokenFile, "AP_SA_TOKEN_FILE"},
		},
		{
			name:        "explicit token file missing is an error, not a fallback",
			defaultFile: defaultTok,
			env:         map[string]string{"AP_SA_TOKEN_FILE": missing},
			wantErr:     []string{missing},
		},
		{
			name:        "empty token file",
			defaultFile: missing,
			env:         map[string]string{"AP_SA_TOKEN_FILE": empty},
			wantErr:     []string{"empty"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withDefaultTokenFile(t, tt.defaultFile)
			cfg, err := LoadConfig(envFunc(tt.env))
			if tt.wantErr != nil {
				if err == nil {
					t.Fatalf("want error, got config %+v", cfg)
				}
				for _, s := range tt.wantErr {
					if !strings.Contains(err.Error(), s) {
						t.Errorf("error %q does not mention %q", err, s)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Token != tt.wantToken || cfg.AuthSource != tt.wantSource {
				t.Errorf("got token=%q source=%q, want %q %q", cfg.Token, cfg.AuthSource, tt.wantToken, tt.wantSource)
			}
		})
	}
}
