// Command panel serves the owner's read-only web panel on two listeners:
// the tailnet one without login and the public one behind a Bluesky login.
// See docs/panel-observability.md ("Panel").
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"agent-platform/panel/internal/auth"
	"agent-platform/panel/internal/source"
	"agent-platform/panel/internal/web"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("panel stopped", "err", err)
		os.Exit(1)
	}
}

// Config is the panel's environment.
type Config struct {
	GatewayURL, TokenFile, MetricsURL, LogsURL string
	TailnetAddr, PublicAddr                    string
	PublicURL, AllowedDID                      string
	SessionKey                                 []byte
	TailnetDomain                              string
	ShareHosts                                 []string
	ShareWildcardDomains                       []string
}

// loadConfig reads the environment through lookupEnv (os.LookupEnv in
// main). A variable that is set but empty counts as set: an empty
// PANEL_PUBLIC_ADDR disables the public listener.
func loadConfig(lookupEnv func(string) (string, bool)) (Config, error) {
	get := func(k, def string) string {
		if v, ok := lookupEnv(k); ok {
			return strings.TrimSpace(v)
		}
		return def
	}
	c := Config{
		GatewayURL:           get("PANEL_GATEWAY_URL", "http://gateway.agent-platform.svc.cluster.local:8080"),
		TokenFile:            get("PANEL_GATEWAY_TOKEN_FILE", "/var/run/secrets/agent-platform/token"),
		MetricsURL:           get("PANEL_METRICS_URL", "http://victoria-metrics.observability.svc.cluster.local:8428"),
		LogsURL:              get("PANEL_LOGS_URL", "http://victoria-logs.observability.svc.cluster.local:9428"),
		TailnetAddr:          get("PANEL_TAILNET_ADDR", ":8080"),
		PublicAddr:           get("PANEL_PUBLIC_ADDR", ":8081"),
		PublicURL:            get("PANEL_PUBLIC_URL", ""),
		AllowedDID:           get("PANEL_ALLOWED_DID", ""),
		SessionKey:           []byte(get("PANEL_SESSION_KEY", "")),
		TailnetDomain:        get("PANEL_TAILNET_DOMAIN", ""),
		ShareHosts:           strings.FieldsFunc(get("PANEL_SHARE_HOSTS", ""), func(r rune) bool { return r == ',' || r == ' ' }),
		ShareWildcardDomains: strings.FieldsFunc(get("PANEL_SHARE_WILDCARD_DOMAINS", ""), func(r rune) bool { return r == ',' || r == ' ' }),
	}
	for k, v := range map[string]string{"PANEL_GATEWAY_URL": c.GatewayURL, "PANEL_METRICS_URL": c.MetricsURL, "PANEL_LOGS_URL": c.LogsURL} {
		if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
			return c, fmt.Errorf("%s must be an http(s) URL", k)
		}
	}
	if c.TailnetAddr == "" {
		return c, errors.New("PANEL_TAILNET_ADDR must not be empty")
	}
	if c.PublicAddr != "" {
		var missing []string
		if c.PublicURL == "" {
			missing = append(missing, "PANEL_PUBLIC_URL")
		}
		if c.AllowedDID == "" {
			missing = append(missing, "PANEL_ALLOWED_DID")
		}
		if len(c.SessionKey) == 0 {
			missing = append(missing, "PANEL_SESSION_KEY")
		}
		if len(missing) > 0 {
			return c, fmt.Errorf("the public listener (PANEL_PUBLIC_ADDR=%s) needs %s; set PANEL_PUBLIC_ADDR to an empty value to run without it",
				c.PublicAddr, strings.Join(missing, ", "))
		}
	}
	return c, nil
}

func run(log *slog.Logger) error {
	cfg, err := loadConfig(os.LookupEnv)
	if err != nil {
		return err
	}
	// In-cluster sources only; plain timeouts, no redirects followed.
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	wcfg := web.Config{
		Gateway:              &source.Gateway{BaseURL: cfg.GatewayURL, TokenFile: cfg.TokenFile, Client: client},
		Metrics:              &source.Metrics{BaseURL: cfg.MetricsURL, Client: client},
		Logs:                 &source.Logs{BaseURL: cfg.LogsURL, Client: client},
		TailnetDomain:        cfg.TailnetDomain,
		ShareHosts:           cfg.ShareHosts,
		ShareWildcardDomains: cfg.ShareWildcardDomains,
		Logger:               log,
	}
	if cfg.TailnetDomain == "" {
		log.Warn("PANEL_TAILNET_DOMAIN is not set: no links are rendered and the tailnet listener accepts only in-cluster host names")
	}
	if cfg.PublicAddr != "" {
		login, err := auth.NewLogin(auth.LoginConfig{PublicURL: cfg.PublicURL, AllowedDID: cfg.AllowedDID, Logger: log})
		if err != nil {
			return err
		}
		cookies, err := auth.NewCookies(cfg.SessionKey, cfg.AllowedDID, login.Secure, nil)
		if err != nil {
			return err
		}
		base, _, _ := auth.ParsePublicURL(cfg.PublicURL)
		wcfg.Login, wcfg.Cookies, wcfg.PublicURL = login, cookies, base
	}
	srv, err := web.New(wcfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	type listener struct {
		name string
		addr string
		h    http.Handler
	}
	ls := []listener{{"tailnet", cfg.TailnetAddr, srv.Tailnet()}}
	if cfg.PublicAddr != "" {
		ls = append(ls, listener{"public", cfg.PublicAddr, srv.Public()})
	}
	errc := make(chan error, len(ls))
	var servers []*http.Server
	for _, l := range ls {
		hs := &http.Server{
			Handler:           l.h,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    32 << 10,
			ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		}
		ln, err := net.Listen("tcp", l.addr)
		if err != nil {
			return err
		}
		servers = append(servers, hs)
		go func() { errc <- hs.Serve(ln) }()
		log.Info("panel listening", "listener", l.name, "addr", ln.Addr().String())
	}

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var errs []error
	for _, hs := range servers {
		errs = append(errs, hs.Shutdown(shutCtx))
	}
	return errors.Join(errs...)
}
