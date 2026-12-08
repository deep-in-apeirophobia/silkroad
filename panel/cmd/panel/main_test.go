package main

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestLoadConfig(t *testing.T) {
	// Defaults: the public listener is on and needs its three settings.
	if _, err := loadConfig(env(nil)); err == nil || !strings.Contains(err.Error(), "PANEL_PUBLIC_URL, PANEL_ALLOWED_DID, PANEL_SESSION_KEY") {
		t.Errorf("defaults: %v", err)
	}
	// An empty PANEL_PUBLIC_ADDR disables it.
	c, err := loadConfig(env(map[string]string{"PANEL_PUBLIC_ADDR": ""}))
	if err != nil || c.PublicAddr != "" || c.TailnetAddr != ":8080" ||
		c.GatewayURL != "http://gateway.agent-platform.svc.cluster.local:8080" ||
		c.MetricsURL != "http://victoria-metrics.observability.svc.cluster.local:8428" ||
		c.LogsURL != "http://victoria-logs.observability.svc.cluster.local:9428" ||
		c.TokenFile != "/var/run/secrets/agent-platform/token" {
		t.Errorf("%+v %v", c, err)
	}
	c, err = loadConfig(env(map[string]string{
		"PANEL_PUBLIC_URL": "https://p.example", "PANEL_ALLOWED_DID": "did:plc:x", "PANEL_SESSION_KEY": "k",
	}))
	if err != nil || c.PublicAddr != ":8081" {
		t.Errorf("%+v %v", c, err)
	}
	if _, err := loadConfig(env(map[string]string{"PANEL_PUBLIC_ADDR": "", "PANEL_GATEWAY_URL": "gateway:8080"})); err == nil {
		t.Error("gateway URL without scheme accepted")
	}
}
