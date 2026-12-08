// Command gateway runs the agent-platform comms gateway.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/server"
	"agent-platform/gateway/internal/storage"
	"agent-platform/gateway/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hash-key" {
		os.Exit(hashKey(os.Args[2:]))
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}

// hashKey implements `gateway hash-key [KEY]`: with no argument it makes a
// new admin key; either way it prints the key and its AP_ADMIN_KEY_HASH.
func hashKey(args []string) int {
	var key string
	switch len(args) {
	case 0:
		k, err := auth.NewKey()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		key = k
	case 1:
		key = args[0]
		if !strings.HasPrefix(key, auth.KeyPrefix) {
			fmt.Fprintf(os.Stderr, "key must start with %q\n", auth.KeyPrefix)
			return 2
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: gateway hash-key [KEY]")
		return 2
	}
	fmt.Printf("AP_API_KEY=%s\nAP_ADMIN_KEY_HASH=%s\n", key, auth.HashKey(key))
	return 0
}

var telegramToken = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)

type config struct {
	listen         string
	dbPath         string
	adminHash      string
	saAuth         string
	telegramToken  string
	ownerChat      string
	emailProvider  string
	emailToken     string
	emailFrom      string
	ownerEmail     string
	defaultChannel string

	s3Endpoint      string
	s3Region        string
	s3AccessKey     string
	s3SecretKey     string
	pagesBucket     string
	artifactsBucket string
	pagesBaseURL    string
	artifactMax     string
}

func loadConfig() config {
	get := func(k, def string) string {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
		return def
	}
	return config{
		listen:         get("AP_LISTEN_ADDR", ":8080"),
		dbPath:         get("AP_DB_PATH", "gateway.db"),
		adminHash:      strings.ToLower(get("AP_ADMIN_KEY_HASH", "")),
		saAuth:         get("AP_SA_AUTH", "auto"),
		telegramToken:  get("AP_TELEGRAM_BOT_TOKEN", ""),
		ownerChat:      get("AP_OWNER_TELEGRAM_CHAT_ID", ""),
		emailProvider:  get("AP_EMAIL_PROVIDER", "postmark"),
		emailToken:     get("AP_EMAIL_TOKEN", ""),
		emailFrom:      get("AP_EMAIL_FROM", ""),
		ownerEmail:     get("AP_OWNER_EMAIL", ""),
		defaultChannel: get("AP_OWNER_DEFAULT_CHANNEL", ""),

		s3Endpoint:      get("AP_S3_ENDPOINT", ""),
		s3Region:        get("AP_S3_REGION", "garage"),
		s3AccessKey:     get("AP_S3_ACCESS_KEY", ""),
		s3SecretKey:     get("AP_S3_SECRET_KEY", ""),
		pagesBucket:     get("AP_S3_PAGES_BUCKET", "pages"),
		artifactsBucket: get("AP_S3_ARTIFACTS_BUCKET", "artifacts"),
		pagesBaseURL:    get("AP_PAGES_BASE_URL", ""),
		artifactMax:     get("AP_ARTIFACT_MAX_BYTES", ""),
	}
}

func run(log *slog.Logger) error {
	cfg := loadConfig()

	if cfg.adminHash != "" {
		if b, err := hex.DecodeString(cfg.adminHash); err != nil || len(b) != 32 {
			return errors.New("AP_ADMIN_KEY_HASH must be 64 hex characters (SHA-256); see `gateway hash-key`")
		}
	} else {
		log.Warn("AP_ADMIN_KEY_HASH is not set: no bootstrap admin key")
	}

	providers := provider.Registry{}
	owner := map[string]string{}
	if cfg.telegramToken != "" {
		// Bot tokens look like 123456:ABC-def_789. Reject anything else at
		// startup: a mis-pasted token (stray quotes, whitespace) would be
		// URL-escaped in error text, where redaction can't find it.
		if !telegramToken.MatchString(cfg.telegramToken) {
			return errors.New("AP_TELEGRAM_BOT_TOKEN is malformed: want <digits>:<letters, digits, _ or ->")
		}
		tg := provider.NewTelegram(cfg.telegramToken)
		providers.Add(tg)
		if cfg.ownerChat != "" {
			addr, err := tg.NormalizeAddress(cfg.ownerChat)
			if err != nil {
				return fmt.Errorf("AP_OWNER_TELEGRAM_CHAT_ID: %w", err)
			}
			owner["telegram"] = addr
		}
	}
	if cfg.emailToken != "" {
		switch cfg.emailProvider {
		case "postmark":
			// A display name is fine here: "Agents <agents@example.com>".
			if _, err := mail.ParseAddress(cfg.emailFrom); err != nil {
				return fmt.Errorf("AP_EMAIL_FROM %q: %w", cfg.emailFrom, err)
			}
			providers.Add(provider.NewPostmark(cfg.emailToken, cfg.emailFrom))
		default:
			return fmt.Errorf("AP_EMAIL_PROVIDER %q is not supported (want postmark)", cfg.emailProvider)
		}
		if cfg.ownerEmail != "" {
			addr, err := provider.NormalizeEmail(cfg.ownerEmail)
			if err != nil {
				return fmt.Errorf("AP_OWNER_EMAIL: %w", err)
			}
			owner["email"] = addr
		}
	}
	defaultChannel := cfg.defaultChannel
	if defaultChannel != "" {
		if _, ok := owner[defaultChannel]; !ok {
			return fmt.Errorf("AP_OWNER_DEFAULT_CHANNEL=%s, but that channel or the owner's address on it is not configured", defaultChannel)
		}
	} else {
		for _, ch := range []string{"telegram", "email"} {
			if _, ok := owner[ch]; ok {
				defaultChannel = ch
				break
			}
		}
	}
	if defaultChannel == "" {
		log.Warn("no owner channel configured: messages to the owner will be refused")
	}

	var reviewer auth.TokenReviewer
	switch cfg.saAuth {
	case "off":
	case "on", "auto":
		if cfg.saAuth == "auto" && !auth.InClusterAvailable() {
			log.Info("not in a cluster: ServiceAccount auth disabled")
			break
		}
		r, err := auth.NewInClusterTokenReviewer()
		if err != nil {
			return fmt.Errorf("ServiceAccount auth: %w", err)
		}
		reviewer = r
	default:
		return fmt.Errorf("AP_SA_AUTH must be auto, on or off, got %q", cfg.saAuth)
	}

	objects, err := storageConfig(cfg)
	if err != nil {
		return err
	}
	if objects.pages == nil {
		log.Warn("AP_S3_ENDPOINT is not set: pages and artifacts are unavailable")
	}

	st, err := store.Open(cfg.dbPath)
	if err != nil {
		return fmt.Errorf("open %s: %w", cfg.dbPath, err)
	}
	defer st.Close()

	srv := server.New(server.Config{
		Store:          st,
		Auth:           auth.NewAuthenticator(st, cfg.adminHash, reviewer),
		Providers:      providers,
		Owner:          owner,
		DefaultChannel: defaultChannel,
		Logger:         log,

		Pages:            objects.pages,
		Artifacts:        objects.artifacts,
		PagesBaseURL:     cfg.pagesBaseURL,
		ArtifactMaxBytes: objects.artifactMax,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	senderDone := make(chan struct{})
	go func() {
		srv.RunSender(ctx)
		close(senderDone)
	}()
	sweeperDone := make(chan struct{})
	go func() {
		srv.RunSweeper(ctx)
		close(sweeperDone)
	}()

	httpSrv := &http.Server{
		Addr:              cfg.listen,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.Serve(ln) }()
	channels := make([]string, 0, len(providers))
	for ch := range providers {
		channels = append(channels, ch)
	}
	log.Info("gateway listening", "addr", ln.Addr().String(), "db", cfg.dbPath, "channels", channels,
		"default_channel", defaultChannel, "sa_auth", reviewer != nil, "storage", objects.pages != nil)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	err = httpSrv.Shutdown(shutCtx)
	<-senderDone
	<-sweeperDone
	return err
}

type objectStorage struct {
	pages, artifacts storage.Bucket
	artifactMax      int64
}

// storageConfig builds the S3 buckets from AP_S3_*. Without
// AP_S3_ENDPOINT it returns no buckets and the gateway runs without pages
// and artifacts.
func storageConfig(cfg config) (objectStorage, error) {
	out := objectStorage{artifactMax: server.DefaultArtifactMaxBytes}
	if cfg.artifactMax != "" {
		n, err := strconv.ParseInt(cfg.artifactMax, 10, 64)
		if err != nil || n < 1 {
			return out, fmt.Errorf("AP_ARTIFACT_MAX_BYTES must be a positive number of bytes, got %q", cfg.artifactMax)
		}
		out.artifactMax = n
	}
	if cfg.s3Endpoint == "" {
		return out, nil
	}
	if cfg.s3AccessKey == "" || cfg.s3SecretKey == "" {
		return out, errors.New("AP_S3_ENDPOINT is set, so AP_S3_ACCESS_KEY and AP_S3_SECRET_KEY are required")
	}
	if cfg.pagesBaseURL == "" {
		return out, errors.New("AP_S3_ENDPOINT is set, so AP_PAGES_BASE_URL is required (e.g. https://pages.<tailnet>.ts.net)")
	}
	if u, err := url.Parse(cfg.pagesBaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.RawQuery != "" || u.Fragment != "" {
		return out, fmt.Errorf("AP_PAGES_BASE_URL %q must be an http(s) URL without query or fragment", cfg.pagesBaseURL)
	}
	if cfg.pagesBucket == cfg.artifactsBucket {
		return out, errors.New("AP_S3_PAGES_BUCKET and AP_S3_ARTIFACTS_BUCKET must differ: the pages server can read the whole pages bucket")
	}
	c, err := storage.NewS3(storage.S3Config{
		Endpoint:  cfg.s3Endpoint,
		Region:    cfg.s3Region,
		AccessKey: cfg.s3AccessKey,
		SecretKey: cfg.s3SecretKey,
	})
	if err != nil {
		return out, fmt.Errorf("AP_S3_ENDPOINT: %w", err)
	}
	out.pages = c.Bucket(cfg.pagesBucket)
	out.artifacts = c.Bucket(cfg.artifactsBucket)
	return out, nil
}
