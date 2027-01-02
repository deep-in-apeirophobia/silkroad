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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/bluesky"
	"agent-platform/gateway/internal/github"
	"agent-platform/gateway/internal/knot"
	"agent-platform/gateway/internal/kube"
	"agent-platform/gateway/internal/pgdb"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/server"
	"agent-platform/gateway/internal/service"
	"agent-platform/gateway/internal/servicerepo"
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
	ownerTGUser    string
	tgCommands     string
	inboxIdentity  string
	emailProvider  string
	emailToken     string
	emailFrom      string
	smtpHost       string
	smtpPort       string
	smtpUsername   string
	ownerEmail     string
	defaultChannel string

	s3Endpoint      string
	s3Region        string
	s3AccessKey     string
	s3SecretKey     string
	pagesBucket     string
	artifactsBucket string
	pagesBaseURL    string
	shareBaseURL    string
	shareKey        string
	shareWildcard   string
	shareRequesters string
	shareCert       string
	artifactMax     string

	servicesRepo     string
	servicesBranch   string
	servicesToken    string
	fluxReceiverURL  string
	imageAllow       string
	publicDomains    string
	servicesBaseURL  string
	postgresAdminURL string
	githubToken      string
	viewerIdentities string

	githubAppID    string
	githubAppKey   string
	githubAppRepos string

	telegramAPI      string
	pdsLoginIdentity string
	pdsHandleDomain  string

	sourceKnot, sourcePDS, sourceAccount, sourcePassword, sourceSSH string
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
		ownerTGUser:    get("AP_OWNER_TELEGRAM_USER_ID", ""),
		tgCommands:     get("AP_TELEGRAM_COMMANDS", "on"),
		inboxIdentity:  get("AP_INBOX_IDENTITY", ""),
		emailProvider:  get("AP_EMAIL_PROVIDER", "postmark"),
		emailToken:     get("AP_EMAIL_TOKEN", ""),
		emailFrom:      get("AP_EMAIL_FROM", ""),
		smtpHost:       get("AP_SMTP_HOST", ""),
		smtpPort:       get("AP_SMTP_PORT", "587"),
		smtpUsername:   get("AP_SMTP_USERNAME", ""),
		ownerEmail:     get("AP_OWNER_EMAIL", ""),
		defaultChannel: get("AP_OWNER_DEFAULT_CHANNEL", ""),

		s3Endpoint:      get("AP_S3_ENDPOINT", ""),
		s3Region:        get("AP_S3_REGION", "garage"),
		s3AccessKey:     get("AP_S3_ACCESS_KEY", ""),
		s3SecretKey:     get("AP_S3_SECRET_KEY", ""),
		pagesBucket:     get("AP_S3_PAGES_BUCKET", "pages"),
		artifactsBucket: get("AP_S3_ARTIFACTS_BUCKET", "artifacts"),
		pagesBaseURL:    get("AP_PAGES_BASE_URL", ""),
		shareBaseURL:    get("AP_SHARE_BASE_URL", ""),
		shareKey:        get("AP_SHARE_KEY", ""),
		shareWildcard:   get("AP_SHARE_WILDCARD_DOMAIN", ""),
		shareRequesters: get("AP_SHARE_USER_IDENTITIES", ""),
		shareCert:       get("AP_SHARE_USER_CERTIFICATE", ""),
		artifactMax:     get("AP_ARTIFACT_MAX_BYTES", ""),

		servicesRepo:     get("AP_SERVICES_REPO", ""),
		servicesBranch:   get("AP_SERVICES_REPO_BRANCH", "main"),
		servicesToken:    get("AP_SERVICES_REPO_TOKEN", ""),
		fluxReceiverURL:  get("AP_FLUX_RECEIVER_URL", ""),
		imageAllow:       get("AP_IMAGE_ALLOW", ""),
		publicDomains:    get("AP_PUBLIC_DOMAINS", ""),
		servicesBaseURL:  get("AP_SERVICES_BASE_URL", ""),
		postgresAdminURL: get("AP_POSTGRES_ADMIN_URL", ""),
		githubToken:      get("AP_GITHUB_TOKEN", ""),
		viewerIdentities: get("AP_VIEWER_IDENTITIES", ""),

		githubAppID:    get("AP_GITHUB_APP_ID", ""),
		githubAppKey:   get("AP_GITHUB_APP_PRIVATE_KEY", ""),
		githubAppRepos: get("AP_GITHUB_APP_REPOSITORIES", ""),

		telegramAPI:      get("AP_TELEGRAM_API_URL", ""),
		pdsLoginIdentity: get("AP_PDS_LOGIN_IDENTITY", ""),
		pdsHandleDomain:  get("AP_PDS_HANDLE_DOMAIN", ""),

		sourceKnot:     get("AP_APP_SOURCE_KNOT_URL", ""),
		sourcePDS:      get("AP_APP_SOURCE_PDS_URL", ""),
		sourceAccount:  get("AP_APP_SOURCE_ACCOUNT", ""),
		sourcePassword: get("AP_APP_SOURCE_PASSWORD", ""),
		sourceSSH:      get("AP_APP_SOURCE_SSH_URL", ""),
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
	owner := map[string][]string{}
	var bot *provider.Telegram
	var botOwner int64
	if cfg.telegramToken != "" {
		// Bot tokens look like 123456:ABC-def_789. Reject anything else at
		// startup: a mis-pasted token (stray quotes, whitespace) would be
		// URL-escaped in error text, where redaction can't find it.
		if !telegramToken.MatchString(cfg.telegramToken) {
			return errors.New("AP_TELEGRAM_BOT_TOKEN is malformed: want <digits>:<letters, digits, _ or ->")
		}
		tg := provider.NewTelegram(cfg.telegramToken)
		tg.Log = log
		if cfg.telegramAPI != "" {
			if err := checkTelegramAPI(cfg.telegramAPI); err != nil {
				return err
			}
			tg.BaseURL = cfg.telegramAPI
		}
		providers.Add(tg)
		if cfg.ownerChat != "" {
			addr, err := tg.NormalizeAddress(cfg.ownerChat)
			if err != nil {
				return fmt.Errorf("AP_OWNER_TELEGRAM_CHAT_ID: %w", err)
			}
			owner["telegram"] = []string{addr}
		}
		var err error
		if bot, botOwner, err = telegramCommands(cfg, tg, log); err != nil {
			return err
		}
	}
	if err := checkInbox(cfg.inboxIdentity, bot != nil); err != nil {
		return err
	}
	if cfg.emailToken != "" {
		// A display name is fine here: "Agents <agents@example.com>".
		from, err := mail.ParseAddress(cfg.emailFrom)
		if err != nil {
			return fmt.Errorf("AP_EMAIL_FROM %q: %w", cfg.emailFrom, err)
		}
		switch cfg.emailProvider {
		case "postmark":
			providers.Add(provider.NewPostmark(cfg.emailToken, cfg.emailFrom))
		case "smtp":
			// AP_EMAIL_TOKEN is the SMTP password. Submission servers
			// commonly take the sender address as the user name.
			user := cfg.smtpUsername
			if user == "" {
				user = from.Address
			}
			if cfg.smtpHost == "" {
				return errors.New("AP_EMAIL_PROVIDER=smtp needs AP_SMTP_HOST")
			}
			smtp, err := provider.NewSMTP(cfg.smtpHost, cfg.smtpPort, user, cfg.emailToken, cfg.emailFrom)
			if err != nil {
				return fmt.Errorf("AP_SMTP_HOST/AP_SMTP_PORT: %w", err)
			}
			providers.Add(smtp)
		default:
			return fmt.Errorf("AP_EMAIL_PROVIDER %q is not supported (want postmark or smtp)", cfg.emailProvider)
		}
		if cfg.ownerEmail != "" {
			addrs, err := parseOwnerEmails(cfg.ownerEmail)
			if err != nil {
				return fmt.Errorf("AP_OWNER_EMAIL: %w", err)
			}
			owner["email"] = addrs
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

	var cluster kube.Cluster
	var shareCert kube.CertificateNames
	if auth.InClusterAvailable() {
		c, err := kube.InCluster()
		if err != nil {
			return fmt.Errorf("kubernetes API: %w", err)
		}
		cluster = c
		if cfg.shareCert != "" {
			shareCert = c.Certificate(cfg.shareCert)
		}
	}
	requesters, err := parseIdentities(cfg.shareRequesters)
	if err != nil {
		return fmt.Errorf("AP_SHARE_USER_IDENTITIES: %w", err)
	}
	services, err := servicesConfig(cfg, cluster, log)
	if err != nil {
		return err
	}
	githubApp, err := githubAppConfig(cfg, log)
	if err != nil {
		return err
	}
	viewers, err := parseIdentities(cfg.viewerIdentities)
	if err != nil {
		return fmt.Errorf("AP_VIEWER_IDENTITIES: %w", err)
	}
	pdsLogin, err := pdsLoginConfig(cfg, bot, viewers)
	if err != nil {
		return err
	}
	appSource, err := appSourceConfig(cfg)
	if err != nil {
		return err
	}

	st, err := store.Open(cfg.dbPath)
	if err != nil {
		return fmt.Errorf("open %s: %w", cfg.dbPath, err)
	}
	defer st.Close()

	authn := auth.NewAuthenticator(st, cfg.adminHash, reviewer)
	authn.SetViewers(viewers)
	srv := server.New(server.Config{
		Store:          st,
		Auth:           authn,
		Providers:      providers,
		Owner:          owner,
		DefaultChannel: defaultChannel,
		Logger:         log,

		Pages:               objects.pages,
		Artifacts:           objects.artifacts,
		PagesBaseURL:        cfg.pagesBaseURL,
		ShareBaseURL:        cfg.shareBaseURL,
		ShareKey:            cfg.shareKey,
		ShareWildcardDomain: cfg.shareWildcard,
		PDSHandleDomain:     cfg.pdsHandleDomain,
		ShareRequesters:     requesters,
		ShareCertificate:    shareCert,
		TelegramOwner:       botOwner,
		InboxIdentity:       cfg.inboxIdentity,
		Bluesky:             bluesky.New(),
		ArtifactMaxBytes:    objects.artifactMax,

		Services: services,
		GitHub:   githubApp,
		PDSLogin: pdsLogin,

		AppSource: appSource,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	senderDone := make(chan struct{})
	go func() {
		srv.RunSender(ctx)
		close(senderDone)
	}()
	botDone := make(chan struct{})
	go func() {
		if bot != nil {
			srv.RunTelegramCommands(ctx, bot)
		}
		close(botDone)
	}()
	pdsLoginsDone := make(chan struct{})
	go func() {
		srv.RunPDSLogins(ctx)
		close(pdsLoginsDone)
	}()
	appSourceDone := make(chan struct{})
	go func() {
		srv.RunAppSource(ctx)
		close(appSourceDone)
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
		"default_channel", defaultChannel, "sa_auth", reviewer != nil, "storage", objects.pages != nil,
		"services", services.Repo != nil, "cluster", cluster != nil, "postgres", services.Databases != nil,
		"viewers", len(viewers), "telegram_commands", bot != nil, "inbox", cfg.inboxIdentity != "", "pds_login", pdsLogin.Identity != "",
		"github_app", githubApp.App != nil, "github_app_repositories", len(githubApp.Installations))

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	srv.BeginShutdown()
	shutCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	err = httpSrv.Shutdown(shutCtx)
	<-pdsLoginsDone
	srv.WaitBackground()
	<-senderDone
	<-sweeperDone
	<-appSourceDone
	<-botDone
	return err
}

// checkInbox validates AP_INBOX_IDENTITY. The inbox reads its messages from
// the bot's command poller.
func checkInbox(identity string, commands bool) error {
	switch {
	case identity == "":
		return nil
	case !viewerRE.MatchString(identity) || identity == auth.BootstrapAdminName:
		return fmt.Errorf("AP_INBOX_IDENTITY %q is not an identity name (sa:<namespace>:<serviceaccount> or an API-key identity, not admin)", identity)
	case !commands:
		return errors.New("AP_INBOX_IDENTITY needs the Telegram bot commands: AP_TELEGRAM_BOT_TOKEN, AP_TELEGRAM_COMMANDS=on and the owner's private chat or AP_OWNER_TELEGRAM_USER_ID")
	}
	return nil
}

// telegramCommands decides whether the bot answers the owner's commands and
// who the owner is: AP_OWNER_TELEGRAM_USER_ID, or else the owner's chat when
// it is a private chat (a positive id, which is the user's id).
func telegramCommands(cfg config, tg *provider.Telegram, log *slog.Logger) (*provider.Telegram, int64, error) {
	switch cfg.tgCommands {
	case "off":
		return nil, 0, nil
	case "on":
	default:
		return nil, 0, fmt.Errorf("AP_TELEGRAM_COMMANDS must be on or off, got %q", cfg.tgCommands)
	}
	id := cfg.ownerTGUser
	if id != "" {
		if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
			return nil, 0, errors.New("AP_OWNER_TELEGRAM_USER_ID must be a positive numeric Telegram user id")
		}
	} else {
		id = cfg.ownerChat
	}
	owner, err := strconv.ParseInt(id, 10, 64)
	if err != nil || owner <= 0 {
		log.Info("telegram commands off: AP_OWNER_TELEGRAM_CHAT_ID is not a private chat, so set AP_OWNER_TELEGRAM_USER_ID")
		return nil, 0, nil
	}
	return tg, owner, nil
}

// checkTelegramAPI keeps the bot token on this machine: AP_TELEGRAM_API_URL is
// for a fake or self-hosted Bot API server next to the gateway.
func checkTelegramAPI(v string) error {
	u, err := url.Parse(v)
	if err != nil || !httpURL(v) || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("AP_TELEGRAM_API_URL must be an http(s) URL without query or fragment")
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return errors.New("AP_TELEGRAM_API_URL must use a loopback IP address: requests to it carry the bot token")
	}
	return nil
}

// pdsLoginConfig turns on Telegram sign-in codes for the PDS when
// AP_PDS_LOGIN_IDENTITY names the PDS's identity. They need the command
// poller, which is what sees people open their link.
func pdsLoginConfig(cfg config, bot *provider.Telegram, viewers []string) (server.PDSLoginConfig, error) {
	id := cfg.pdsLoginIdentity
	if id == "" {
		return server.PDSLoginConfig{}, nil
	}
	if !viewerRE.MatchString(id) || id == auth.BootstrapAdminName || slices.Contains(viewers, id) {
		return server.PDSLoginConfig{}, fmt.Errorf("AP_PDS_LOGIN_IDENTITY %q must be sa:<namespace>:<serviceaccount> or an API-key identity, not admin or a viewer", id)
	}
	if bot == nil {
		return server.PDSLoginConfig{}, errors.New("AP_PDS_LOGIN_IDENTITY needs the Telegram bot to answer commands (AP_TELEGRAM_BOT_TOKEN, AP_TELEGRAM_COMMANDS and the owner's user id)")
	}
	return server.PDSLoginConfig{Identity: id, Bot: bot}, nil
}

// appSourceConfig turns on Git repositories for the source of people's apps
// (docs/app-source.md). All of its settings or none.
func appSourceConfig(cfg config) (server.AppSourceConfig, error) {
	set := 0
	for _, v := range []string{cfg.sourceKnot, cfg.sourcePDS, cfg.sourceAccount, cfg.sourcePassword, cfg.sourceSSH} {
		if v != "" {
			set++
		}
	}
	switch {
	case set == 0:
		return server.AppSourceConfig{}, nil
	case set < 5:
		return server.AppSourceConfig{}, errors.New("set all of AP_APP_SOURCE_KNOT_URL, _PDS_URL, _ACCOUNT, _PASSWORD and _SSH_URL, or none")
	case cfg.inboxIdentity == "":
		return server.AppSourceConfig{}, errors.New("AP_APP_SOURCE_* needs the Telegram inbox (AP_INBOX_IDENTITY)")
	}
	pds := strings.TrimRight(cfg.sourcePDS, "/")
	// Without a time limit of its own: knot.Client sets one for each call.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return server.AppSourceConfig{
		SSHURL: cfg.sourceSSH,
		Repos: &knot.Client{KnotURL: strings.TrimRight(cfg.sourceKnot, "/"), PDSURL: pds,
			Account: cfg.sourceAccount, Password: cfg.sourcePassword, HTTP: client},
		// The PDS knows its own accounts' handles and asks Bluesky for the rest.
		ResolveHandle: (&bluesky.Client{BaseURL: pds, HTTP: client}).ResolveHandle,
	}, nil
}

type objectStorage struct {
	pages, artifacts storage.Bucket
	artifactMax      int64
}

// checkShareWildcard refuses a wildcard domain whose names could collide with
// the share host or with services' public hosts.
func checkShareWildcard(cfg config) error {
	if d := cfg.pdsHandleDomain; d != "" && !service.ValidDomain(d) {
		return fmt.Errorf("AP_PDS_HANDLE_DOMAIN %q must be a lowercase domain such as pds.example.com", d)
	}
	d := cfg.shareWildcard
	if d == "" {
		return nil
	}
	if !service.ValidDomain(d) {
		return fmt.Errorf("AP_SHARE_WILDCARD_DOMAIN %q must be a lowercase domain such as shares.example.com", d)
	}
	if u, err := url.Parse(cfg.shareBaseURL); err == nil {
		if h := strings.ToLower(u.Hostname()); h == d || strings.HasSuffix(h, "."+d) {
			return fmt.Errorf("AP_SHARE_WILDCARD_DOMAIN %q covers the host of AP_SHARE_BASE_URL", d)
		}
	}
	domains, err := service.ParsePublicDomains(cfg.publicDomains)
	if err != nil {
		return err
	}
	if slices.Contains(domains, d) {
		return fmt.Errorf("AP_SHARE_WILDCARD_DOMAIN %q is in AP_PUBLIC_DOMAINS: a share could take a service's host", d)
	}
	return nil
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
	if cfg.shareBaseURL != "" {
		u, err := url.Parse(cfg.shareBaseURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || strings.ContainsAny(cfg.shareBaseURL, "?#") {
			return out, errors.New("AP_SHARE_BASE_URL must be an HTTPS origin")
		}
	}
	if err := checkShareWildcard(cfg); err != nil {
		return out, err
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

var (
	ghRepo   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	gitRef   = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
	viewerRE = regexp.MustCompile(`^(sa:[a-z0-9][a-z0-9.-]*:[a-z0-9][a-z0-9.-]*|[a-z0-9][a-z0-9._-]{0,62})$`)
)

func httpURL(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// servicesConfig builds the service API from AP_SERVICES_* and friends.
// Without AP_SERVICES_REPO there is no service API (storage_unavailable);
// the other settings each switch off one part, as docs/deploy-api.md says.
func servicesConfig(cfg config, cluster kube.Cluster, log *slog.Logger) (server.ServicesConfig, error) {
	var out server.ServicesConfig
	if cfg.servicesRepo == "" {
		log.Warn("AP_SERVICES_REPO is not set: services are unavailable")
		return out, nil
	}
	if !ghRepo.MatchString(cfg.servicesRepo) {
		return out, fmt.Errorf("AP_SERVICES_REPO %q must be owner/name", cfg.servicesRepo)
	}
	if !gitRef.MatchString(cfg.servicesBranch) || strings.Contains(cfg.servicesBranch, "..") {
		return out, fmt.Errorf("AP_SERVICES_REPO_BRANCH %q is not a valid branch name", cfg.servicesBranch)
	}
	if cfg.servicesToken == "" {
		return out, errors.New("AP_SERVICES_REPO is set, so AP_SERVICES_REPO_TOKEN is required")
	}
	out.Repo = servicerepo.NewGitHub(github.New("", cfg.servicesToken), cfg.servicesRepo, cfg.servicesBranch)

	if cfg.fluxReceiverURL != "" {
		if !httpURL(cfg.fluxReceiverURL) {
			return out, errors.New("AP_FLUX_RECEIVER_URL must be an http(s) URL")
		}
		out.Receiver = servicerepo.NewReceiver(cfg.fluxReceiverURL)
	} else {
		log.Info("AP_FLUX_RECEIVER_URL is not set: Flux picks up service changes on its interval")
	}

	allow, err := service.ParseImageAllow(cfg.imageAllow)
	if err != nil {
		return out, err
	}
	if len(allow) == 0 {
		log.Warn("AP_IMAGE_ALLOW is not set: every image is refused")
	}
	out.ImageAllow = allow

	if out.PublicDomains, err = service.ParsePublicDomains(cfg.publicDomains); err != nil {
		return out, err
	}

	if cfg.servicesBaseURL != "" {
		if u, err := url.Parse(cfg.servicesBaseURL); err != nil || !httpURL(cfg.servicesBaseURL) || u.RawQuery != "" || u.Fragment != "" {
			return out, fmt.Errorf("AP_SERVICES_BASE_URL %q must be an http(s) URL without query or fragment", cfg.servicesBaseURL)
		}
		out.BaseURL = cfg.servicesBaseURL
	} else {
		log.Warn("AP_SERVICES_BASE_URL is not set: service objects carry no url")
	}

	if cfg.postgresAdminURL != "" {
		pg, err := pgdb.Open(cfg.postgresAdminURL)
		if err != nil {
			return out, err
		}
		out.Databases = pg
	} else {
		log.Warn("AP_POSTGRES_ADMIN_URL is not set: database: true is refused")
	}

	if cfg.githubToken == "" {
		log.Warn("AP_GITHUB_TOKEN is not set: protected deploys are checked without a token, so only public repositories work")
	}
	out.Commits = github.New("", cfg.githubToken)

	if cluster == nil {
		log.Warn("not in a cluster: service status is always pending; secrets, logs and databases are unavailable")
	} else {
		out.Cluster = cluster
	}
	return out, nil
}

// githubAppConfig builds the GitHub App token broker from AP_GITHUB_APP_*.
// With neither the App id nor its key there is no broker.
func githubAppConfig(cfg config, log *slog.Logger) (server.GitHubConfig, error) {
	var out server.GitHubConfig
	repos, err := github.ParseInstallations(cfg.githubAppRepos)
	if err != nil {
		return out, fmt.Errorf("AP_GITHUB_APP_REPOSITORIES: %w", err)
	}
	if cfg.githubAppID == "" && cfg.githubAppKey == "" {
		log.Info("AP_GITHUB_APP_ID and AP_GITHUB_APP_PRIVATE_KEY are not set: agents get no GitHub tokens")
		return out, nil
	}
	if cfg.githubAppID == "" || cfg.githubAppKey == "" {
		return out, errors.New("AP_GITHUB_APP_ID and AP_GITHUB_APP_PRIVATE_KEY must be set together")
	}
	// A push to the services repository deploys without the gateway's checks.
	// Listing it by name is a mistake; an owner/* entry that covers it is
	// fine, and the repository is refused at request time.
	// The services name is compared without ".git", as GitHub names it.
	services := strings.TrimSuffix(strings.ToLower(cfg.servicesRepo), ".git")
	if _, ok := repos[services]; ok {
		return out, errors.New("AP_GITHUB_APP_REPOSITORIES must not list AP_SERVICES_REPO: only the gateway writes to it")
	}
	// Flux follows the services repository whether or not the gateway knows
	// its name, so without the name an owner/* entry could cover it.
	if cfg.servicesRepo == "" {
		for key := range repos {
			if strings.HasSuffix(key, "/*") {
				return out, fmt.Errorf("AP_GITHUB_APP_REPOSITORIES entry %s needs AP_SERVICES_REPO, so that the services repository stays refused", key)
			}
		}
	} else {
		out.Excluded = map[string]bool{services: true}
	}
	app, err := github.NewApp("", cfg.githubAppID, cfg.githubAppKey)
	if err != nil {
		return out, fmt.Errorf("AP_GITHUB_APP_ID/AP_GITHUB_APP_PRIVATE_KEY: %w", err)
	}
	if len(repos) == 0 {
		log.Warn("AP_GITHUB_APP_REPOSITORIES is not set: every repository is refused")
	}
	out.App, out.Installations = app, repos
	return out, nil
}

// parseIdentities parses a list of identity names (AP_VIEWER_IDENTITIES,
// AP_SHARE_USER_IDENTITIES).
func parseIdentities(v string) ([]string, error) {
	var out []string
	for _, n := range strings.Split(v, ",") {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if !viewerRE.MatchString(n) || n == auth.BootstrapAdminName {
			return nil, fmt.Errorf("%q is not an identity name (sa:<namespace>:<serviceaccount> or an API-key identity, not admin)", n)
		}
		out = append(out, n)
	}
	return out, nil
}

// parseOwnerEmails reads AP_OWNER_EMAIL: one address, or several separated by
// commas. Messages to the owner by email go to all of them at once.
func parseOwnerEmails(v string) ([]string, error) {
	var addrs []string
	seen := map[string]bool{}
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		addr, err := provider.NormalizeEmail(part)
		if err != nil {
			return nil, err
		}
		if !seen[addr] {
			seen[addr] = true
			addrs = append(addrs, addr)
		}
	}
	if len(addrs) == 0 {
		return nil, errors.New("no address given")
	}
	return addrs, nil
}
