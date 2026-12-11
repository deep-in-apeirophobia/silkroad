package ap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ap.env")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigFileSuppliesUnsetValues(t *testing.T) {
	withDefaultTokenFile(t, filepath.Join(t.TempDir(), "nope"))
	p := writeConfig(t, "# laptop\nAP_GATEWAY_URL=https://gw.example/\nexport AP_API_KEY=\"ap_file\"\n\n", 0o600)

	cfg, err := LoadConfig(envFunc(map[string]string{"AP_CONFIG_FILE": p}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GatewayURL != "https://gw.example" || cfg.Token != "ap_file" || cfg.AuthSource != AuthAPIKey {
		t.Errorf("got %+v", cfg)
	}

	// The environment wins over the file, value by value.
	cfg, err = LoadConfig(envFunc(map[string]string{"AP_CONFIG_FILE": p, "AP_API_KEY": "ap_env"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GatewayURL != "https://gw.example" || cfg.Token != "ap_env" {
		t.Errorf("got %+v", cfg)
	}
}

func TestConfigFileDefaultLocation(t *testing.T) {
	withDefaultTokenFile(t, filepath.Join(t.TempDir(), "nope"))
	for _, tc := range []struct{ name, env, sub string }{
		{"XDG_CONFIG_HOME", "XDG_CONFIG_HOME", ""},
		{"HOME", "HOME", ".config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, tc.sub, "agent-platform")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "ap.env"), []byte("AP_API_KEY=ap_home\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(envFunc(map[string]string{tc.env: root}))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Token != "ap_home" || cfg.GatewayURL != DefaultGatewayURL {
				t.Errorf("got %+v", cfg)
			}
		})
	}
}

func TestConfigFileMissing(t *testing.T) {
	withDefaultTokenFile(t, writeFile(t, "sa-token"))

	// No file at the default location: not an error, the ServiceAccount
	// token is used as before.
	cfg, err := LoadConfig(envFunc(map[string]string{"HOME": t.TempDir()}))
	if err != nil || cfg.AuthSource != AuthSAToken {
		t.Fatalf("cfg %+v, err %v", cfg, err)
	}
	// A file the caller named must exist.
	_, err = LoadConfig(envFunc(map[string]string{"AP_CONFIG_FILE": filepath.Join(t.TempDir(), "nope")}))
	if err == nil || !strings.Contains(err.Error(), "cannot read config file") {
		t.Fatalf("err %v", err)
	}
}

func TestConfigFileRefusesLooseModeAndBadLines(t *testing.T) {
	withDefaultTokenFile(t, filepath.Join(t.TempDir(), "nope"))

	p := writeConfig(t, "AP_API_KEY=ap_secret_value\n", 0o644)
	_, err := LoadConfig(envFunc(map[string]string{"AP_CONFIG_FILE": p}))
	if err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("loose mode accepted: %v", err)
	}
	if strings.Contains(err.Error(), "ap_secret_value") {
		t.Fatalf("key in error: %v", err)
	}

	// A file without a key may be world-readable.
	p = writeConfig(t, "AP_GATEWAY_URL=https://gw.example\n", 0o644)
	if _, err := LoadConfig(envFunc(map[string]string{"AP_CONFIG_FILE": p, "AP_API_KEY": "ap_env"})); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"ap_secret_value\n", "AP_SA_TOKEN_FILE=/x\n", "PATH=/tmp\n"} {
		p = writeConfig(t, bad, 0o600)
		_, err := LoadConfig(envFunc(map[string]string{"AP_CONFIG_FILE": p}))
		if err == nil || !strings.Contains(err.Error(), "line 1") {
			t.Errorf("%q accepted: %v", bad, err)
		}
		if err != nil && strings.Contains(err.Error(), "ap_secret_value") {
			t.Errorf("value echoed: %v", err)
		}
	}
}
