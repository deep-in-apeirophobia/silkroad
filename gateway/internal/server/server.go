// Package server implements the gateway HTTP API described in
// docs/gateway-api.md, docs/pages-api.md and docs/inbox.md, plus the background sender
// that retries queued messages and the sweep that deletes expired pages.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/kube"
	"agent-platform/gateway/internal/metrics"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/storage"
	"agent-platform/gateway/internal/store"
)

// Config wires the server's dependencies.
type Config struct {
	Store     *store.Store
	Auth      *auth.Authenticator
	Providers provider.Registry
	// Owner maps channel to the owner's provider-native addresses on it.
	// A message to the owner goes to all of them as one delivery, so a
	// channel with several addresses must accept a comma-separated To
	// (email does; Telegram takes one chat).
	Owner map[string][]string
	// DefaultChannel is used when a request omits "channel" for the owner.
	DefaultChannel string
	Logger         *slog.Logger
	// Pages and Artifacts are the object storage buckets. Both nil means
	// storage is not configured: page and artifact calls answer
	// storage_unavailable.
	Pages     storage.Bucket
	Artifacts storage.Bucket
	// PagesBaseURL prefixes page URLs: <PagesBaseURL>/<name>/.
	PagesBaseURL string
	ShareBaseURL string
	ShareKey     string
	// ShareWildcardDomain is the parent of subdomain shares,
	// https://<slug>.<ShareWildcardDomain>/. Empty: they cannot be created.
	ShareWildcardDomain string
	// PDSHandleDomain is the domain of the PDS's own handles. Users with an
	// account there get apps at <app>.<name>.<ShareWildcardDomain>, for the
	// handle <name>.<PDSHandleDomain>. Empty: no one new gets a name.
	PDSHandleDomain string
	// ShareRequesters are the identities whose agents may ask a user to
	// approve a share at <app>.<user>.<ShareWildcardDomain>.
	ShareRequesters []string
	// ShareCertificate holds the names of users' hosts. Nil: something else
	// provides their certificates.
	ShareCertificate kube.CertificateNames
	// TelegramOwner is the owner's Telegram user id when the bot answers
	// the owner's commands and buttons (RunTelegramCommands), else 0.
	TelegramOwner int64
	// InboxIdentity is the identity that runs the Telegram inbox
	// (docs/inbox.md). Empty turns the inbox off. It needs TelegramOwner.
	InboxIdentity string
	// Bluesky looks up handles for the owner's /allow and /people. Nil: only
	// DIDs work there.
	Bluesky BlueskyDirectory
	// ArtifactMaxBytes caps one artifact. Default DefaultArtifactMaxBytes.
	ArtifactMaxBytes int64
	// SweepInterval is how often expired pages are deleted. Default
	// DefaultSweepInterval.
	SweepInterval time.Duration
	// Services configures the service deployment API (docs/deploy-api.md).
	Services ServicesConfig
	// GitHub configures the GitHub App token broker (docs/github-app.md).
	GitHub GitHubConfig
	// PDSLogin configures Telegram sign-in codes for the AT Protocol PDS
	// (docs/pds-login.md).
	PDSLogin PDSLoginConfig
	// AppSource keeps the source of inbox people's apps in Git
	// (docs/app-source.md).
	AppSource AppSourceConfig
	// Now and SendTimeout are overridable for tests.
	Now         func() time.Time
	SendTimeout time.Duration
}

type Server struct {
	cfg       Config
	st        *store.Store
	log       *slog.Logger
	now       func() time.Time
	mux       *http.ServeMux
	routeList []Route
	wake      chan struct{}
	metrics   *metrics.Registry

	mHTTP          *metrics.CounterVec
	mAuthFail      *metrics.CounterVec
	mAttempts      *metrics.CounterVec
	mMessages      *metrics.CounterVec
	mOwnerNotices  *metrics.CounterVec
	mGrantRequired *metrics.CounterVec

	siteLimits     siteLimits
	pageLocks      keyedLocks
	mPagePublishes *metrics.CounterVec
	mPageBytes     *metrics.CounterVec
	mPagesRemoved  *metrics.CounterVec
	mSweepErrors   *metrics.CounterVec
	mArtifactOps   *metrics.CounterVec
	mArtifactBytes *metrics.CounterVec
	mStorageErrors *metrics.CounterVec

	mTelegramCommands *metrics.CounterVec
	mTelegramPolls    *metrics.CounterVec
	// tgAnswered holds the duration questions already answered with a
	// link, by message id, so a second press makes no second link.
	tgMu       sync.Mutex
	tgAnswered map[int64]time.Time
	tgAsked    map[int64]time.Time // lists turned into questions, by message id

	// Only RunAppSource uses appSourceFailed.
	appSourceFailed map[string]appSourceFailure
	appSourceWake   chan struct{}
	mAppSources     *metrics.CounterVec

	shareUserMu sync.Mutex // users' shares: quotas and the certificate
	sitemapMu   sync.Mutex
	sitemapLast []byte // last sitemap written, to skip identical rewrites

	svc             ServicesConfig
	serviceLocks    keyedLocks
	bg              sync.WaitGroup
	mDeploys        *metrics.CounterVec
	mServiceDeletes *metrics.CounterVec
	mRepoErrors     *metrics.CounterVec
	mSecretChanges  *metrics.CounterVec
	mDatabaseOps    *metrics.CounterVec
	mFluxPokes      *metrics.CounterVec
	mKubeErrors     *metrics.CounterVec
	mCommitChecks   *metrics.CounterVec

	mGitHubTokens *metrics.CounterVec

	pdsLogins  pdsLogins
	mPDSLogins *metrics.CounterVec
	// stopping ends long polls (BeginShutdown).
	stopping context.Context
	stop     context.CancelFunc
	inboxMu  sync.Mutex
	// inboxNews is closed, and replaced, when a job may have become
	// claimable.
	inboxNews chan struct{}
	// inboxPolled is when the runner last asked for a job, or the start.
	inboxPolled    time.Time
	inboxMenus     map[int64]bool     // people whose command menu is set; the poller's only
	userPicks      map[int32]userPick // pickers the owner has open, by request id; the poller's only
	mInboxMessages *metrics.CounterVec
	mInboxJobs     *metrics.CounterVec
}

func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SendTimeout == 0 {
		cfg.SendTimeout = 20 * time.Second
	}
	if cfg.Owner == nil {
		cfg.Owner = map[string][]string{}
	}
	if cfg.ArtifactMaxBytes <= 0 {
		cfg.ArtifactMaxBytes = DefaultArtifactMaxBytes
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = DefaultSweepInterval
	}
	s := &Server{
		cfg:     cfg,
		st:      cfg.Store,
		log:     cfg.Logger,
		now:     cfg.Now,
		mux:     http.NewServeMux(),
		wake:    make(chan struct{}, 1),
		metrics: metrics.NewRegistry(),

		siteLimits: defaultSiteLimits,
		inboxNews:  make(chan struct{}),
		inboxMenus: map[int64]bool{},
		userPicks:  map[int32]userPick{},
	}
	s.stopping, s.stop = context.WithCancel(context.Background())
	s.inboxPolled = s.now()
	m := s.metrics
	s.mHTTP = m.Counter("ap_gateway_http_requests_total", "HTTP requests by route and status code.", "route", "code")
	s.mAuthFail = m.Counter("ap_gateway_auth_failures_total", "Rejected or failed authentications.", "reason")
	s.mAttempts = m.Counter("ap_gateway_send_attempts_total", "Provider delivery attempts by channel and result.", "channel", "result")
	s.mMessages = m.Counter("ap_gateway_messages_total", "Messages reaching a final status, by channel and status.", "channel", "status")
	s.mOwnerNotices = m.Counter("ap_gateway_owner_notifications_total", "Owner notifications about permission walls.")
	s.mGrantRequired = m.Counter("ap_gateway_grant_required_total", "Requests refused with grant_required (messages without a grant, page pin requests).")
	s.mPagePublishes = m.Counter("ap_gateway_page_publishes_total", "Page publish attempts by result (ok, invalid, too_large, forbidden, error).", "result")
	s.mPageBytes = m.Counter("ap_gateway_page_published_bytes_total", "Unpacked bytes of successfully published pages.")
	s.mPagesRemoved = m.Counter("ap_gateway_pages_removed_total", "Pages taken down, by reason (deleted, expired).", "reason")
	s.mSweepErrors = m.Counter("ap_gateway_page_sweep_errors_total", "Errors during the expired-page sweep.")
	s.mArtifactOps = m.Counter("ap_gateway_artifact_requests_total", "Artifact requests by operation and result.", "op", "result")
	s.mArtifactBytes = m.Counter("ap_gateway_artifact_bytes_total", "Artifact bytes transferred, by direction (in, out).", "direction")
	s.mStorageErrors = m.Counter("ap_gateway_storage_errors_total", "Object storage failures by operation.", "op")
	s.mTelegramCommands = m.Counter("ap_gateway_telegram_commands_total",
		"Telegram bot commands and button presses by result (ok, help, invalid, error, stale, refused: not from the owner).", "result")
	s.mTelegramPolls = m.Counter("ap_gateway_telegram_polls_total", "Polls for the Telegram bot's updates by result (ok, error).", "result")
	m.GaugeFunc("ap_gateway_messages_queued", "Messages waiting for delivery or retry.", func() (float64, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n, err := s.st.CountQueued(ctx)
		return float64(n), err
	})
	m.GaugeFunc("ap_gateway_pages", "Published pages, including expired ones not yet swept.", func() (float64, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n, err := s.st.CountPages(ctx)
		return float64(n), err
	})
	s.svc = cfg.Services
	s.mDeploys = m.Counter("ap_gateway_service_deploys_total",
		"Service deploy requests by result (ok, invalid, forbidden, protected, grant_required, unavailable, error).", "result")
	s.mServiceDeletes = m.Counter("ap_gateway_service_deletes_total", "Services deleted, by whether they were purged.", "purge")
	s.mRepoErrors = m.Counter("ap_gateway_services_repo_errors_total", "Services repository failures by operation.", "op")
	s.mSecretChanges = m.Counter("ap_gateway_service_secret_changes_total", "Service secrets set or deleted.", "op")
	s.mDatabaseOps = m.Counter("ap_gateway_service_database_ops_total", "Service database operations by operation and result.", "op", "result")
	s.mFluxPokes = m.Counter("ap_gateway_flux_receiver_pokes_total", "Flux receiver webhook calls by result.", "result")
	s.mKubeErrors = m.Counter("ap_gateway_kube_errors_total", "Kubernetes API failures by operation.", "op")
	s.mCommitChecks = m.Counter("ap_gateway_commit_checks_total",
		"Protected-service commit checks by result (on_default_branch, refused, error).", "result")
	s.mGitHubTokens = m.Counter("ap_gateway_github_tokens_total",
		"GitHub App token requests by result (ok, invalid, forbidden, unavailable, error).", "result")
	s.appSourceFailed, s.appSourceWake = map[string]appSourceFailure{}, make(chan struct{}, 1)
	s.mAppSources = m.Counter("ap_gateway_app_sources_total",
		"Work on the repositories of people's apps by result (pushed, pushed_branch: main had moved, unchanged, access, refused: the archive, exposed: not private, error).", "result")
	s.mPDSLogins = m.Counter("ap_gateway_pds_logins_total",
		"PDS sign-in codes by result (sent, send_failed, unlinked, throttled, ok, wrong).", "result")
	m.GaugeFunc("ap_gateway_services", "Services with an owner on record (deployed, or deleted without purge).", func() (float64, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		v, err := s.st.ListServices(ctx)
		return float64(len(v)), err
	})
	s.mInboxMessages = m.Counter("ap_gateway_inbox_messages_total",
		"Telegram inbox messages by result (accepted, duplicate, limited, unsupported, command, requested: access asked for, refused: not allowed).", "result")
	s.mInboxJobs = m.Counter("ap_gateway_inbox_jobs_total",
		"Inbox job attempts by kind and result (done, retry, failed: given up, expired: lease ran out, cancelled: person denied).", "kind", "result")
	m.GaugeFunc("ap_gateway_inbox_queued", "Inbox messages waiting for a job.", func() (float64, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n, err := s.st.CountInboxQueued(ctx)
		return float64(n), err
	})
	s.routes()
	return s
}

// BeginShutdown ends long polls, so http.Server.Shutdown need not wait for
// them.
func (s *Server) BeginShutdown() { s.stop() }

// access says who may call a route.
type access int

const (
	// public routes need no token.
	public access = iota
	// anyone authenticated; handlers apply ownership. Viewers are refused
	// every method but GET and HEAD by the middleware.
	authenticated
	// readers are admin and viewer identities (GET routes only).
	readers
	// adminOnly routes need the owner's admin key.
	adminOnly
	// pdsOnly routes are for the PDS's identity, which may call no other
	// authenticated route.
	pdsOnly
)

// Route is one registered endpoint; Routes lists them for tests.
type Route struct {
	Method, Pattern string
	Access          access
}

func (s *Server) handle(method, path string, a access, h http.HandlerFunc) {
	switch a {
	case authenticated:
		h = s.authed(h)
	case readers:
		if method != http.MethodGet && method != http.MethodHead {
			panic("readers access is for GET and HEAD routes")
		}
		h = s.reader(h)
	case adminOnly:
		h = s.admin(h)
	case pdsOnly:
		h = s.pdsOnly(h)
	}
	s.routeList = append(s.routeList, Route{Method: method, Pattern: path, Access: a})
	s.mux.HandleFunc(method+" "+path, h)
}

// Routes returns every registered route.
func (s *Server) Routes() []Route { return append([]Route(nil), s.routeList...) }

func (s *Server) routes() {
	s.handle("GET", "/healthz", public, s.handleHealthz)
	s.handle("GET", "/metrics", public, s.handleMetrics)

	s.handle("POST", "/v1/messages", authenticated, s.handleSendMessage)
	s.handle("GET", "/v1/messages", authenticated, s.handleListMessages)
	s.handle("GET", "/v1/messages/{id}", authenticated, s.handleGetMessage)
	s.handle("GET", "/v1/whoami", authenticated, s.handleWhoami)

	s.handle("POST", "/v1/identities", adminOnly, s.handleCreateIdentity)
	s.handle("GET", "/v1/identities", readers, s.handleListIdentities)
	s.handle("DELETE", "/v1/identities/{name}", adminOnly, s.handleDeleteIdentity)
	s.handle("POST", "/v1/grants", adminOnly, s.handleAddGrant)
	s.handle("DELETE", "/v1/grants", adminOnly, s.handleDeleteGrant)
	s.handle("GET", "/v1/grants", readers, s.handleListGrants)

	s.handle("PUT", "/v1/pages/{name}", authenticated, s.handlePublishPage)
	s.handle("GET", "/v1/pages", authenticated, s.handleListPages)
	s.handle("GET", "/v1/pages/{name}", authenticated, s.handleGetPage)
	s.handle("DELETE", "/v1/pages/{name}", authenticated, s.handleDeletePage)
	s.handle("POST", "/v1/pages/{name}/pin", authenticated, s.handlePinPage)
	s.handle("DELETE", "/v1/pages/{name}/pin", authenticated, s.handleUnpinPage)
	s.handle("POST", "/v1/pages/{name}/shares", authenticated, s.handleCreateShare)
	s.handle("GET", "/v1/shares", readers, s.handleListShares)
	s.handle("DELETE", "/v1/shares/{id}", authenticated, s.handleRevokeShare)

	s.handle("GET", "/v1/share-users", adminOnly, s.handleListShareUsers)
	s.handle("PUT", "/v1/share-users/{subject}", adminOnly, s.handlePutShareUser)
	s.handle("DELETE", "/v1/share-users/{subject}", adminOnly, s.handleDeleteShareUser)

	s.handle("GET", "/v1/artifacts", authenticated, s.handleListArtifacts)
	s.handle("PUT", "/v1/artifacts/{key...}", authenticated, s.handlePutArtifact)
	s.handle("GET", "/v1/artifacts/{key...}", authenticated, s.handleGetArtifact)
	s.handle("HEAD", "/v1/artifacts/{key...}", authenticated, s.handleHeadArtifact)
	s.handle("DELETE", "/v1/artifacts/{key...}", authenticated, s.handleDeleteArtifact)

	s.handle("GET", "/v1/services", authenticated, s.handleListServices)
	s.handle("PUT", "/v1/services/{name}", authenticated, s.handlePutService)
	s.handle("GET", "/v1/services/{name}", authenticated, s.handleGetService)
	s.handle("DELETE", "/v1/services/{name}", authenticated, s.handleDeleteService)
	s.handle("GET", "/v1/services/{name}/logs", authenticated, s.handleServiceLogs)
	s.handle("POST", "/v1/services/{name}/protect", adminOnly, s.handleProtect)
	s.handle("DELETE", "/v1/services/{name}/protect", adminOnly, s.handleUnprotect)
	s.handle("PUT", "/v1/services/{name}/repo", adminOnly, s.handleSetServiceRepo)
	s.handle("PUT", "/v1/services/{name}/public", adminOnly, s.handleExpose)
	s.handle("DELETE", "/v1/services/{name}/public", adminOnly, s.handleUnexpose)
	s.handle("GET", "/v1/services/{name}/secrets", authenticated, s.handleListSecrets)
	s.handle("PUT", "/v1/services/{name}/secrets/{key}", adminOnly, s.handleSetSecret)
	s.handle("DELETE", "/v1/services/{name}/secrets/{key}", adminOnly, s.handleDeleteSecret)

	s.handle("POST", "/v1/github/token", authenticated, s.handleGitHubToken)

	s.handle("GET", "/v1/pds/users", readers, s.handleListPDSUsers)
	s.handle("POST", "/v1/pds/users", adminOnly, s.handleCreatePDSUser)
	s.handle("PUT", "/v1/pds/users/{handle}/did", adminOnly, s.handleSetPDSUserDID)
	s.handle("DELETE", "/v1/pds/users/{handle}", adminOnly, s.handleDeletePDSUser)
	s.handle("POST", "/v1/pds/login/start", pdsOnly, s.handlePDSLoginStart)
	s.handle("POST", "/v1/pds/login/verify", pdsOnly, s.handlePDSLoginVerify)
	s.handle("POST", "/v1/inbox/claim", authenticated, s.inboxRunner(s.handleInboxClaim))
	s.handle("POST", "/v1/inbox/jobs/{id}/heartbeat", authenticated, s.inboxRunner(s.handleInboxHeartbeat))
	s.handle("POST", "/v1/inbox/jobs/{id}/route", authenticated, s.inboxRunner(s.handleInboxRoute))
	s.handle("POST", "/v1/inbox/jobs/{id}/thread", authenticated, s.inboxRunner(s.handleInboxThread))
	s.handle("POST", "/v1/inbox/jobs/{id}/complete", authenticated, s.inboxRunner(s.handleInboxComplete))
	s.handle("POST", "/v1/inbox/jobs/{id}/fail", authenticated, s.inboxRunner(s.handleInboxFail))
	s.handle("POST", "/v1/inbox/conversations/{id}/shares", authenticated, s.inboxRunner(s.handleInboxShare))
	s.handle("GET", "/v1/inbox/people", adminOnly, s.inboxOn(s.handleInboxPeople))
	s.handle("PUT", "/v1/inbox/pause", adminOnly, s.inboxOn(s.handleInboxPause))
	s.handle("DELETE", "/v1/inbox/pause", adminOnly, s.inboxOn(s.handleInboxPause))

	s.mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint", "")
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the real writer. Without it
// extendDeadlines fails and long uploads are cut off by the server's timeouts.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
	start := time.Now()
	s.mux.ServeHTTP(rec, r)
	route := r.Pattern // set by ServeMux on match
	if route == "" {
		route = "unmatched"
	}
	s.mHTTP.Inc(route, strconv.Itoa(rec.code))
	if r.URL.Path != "/healthz" && r.URL.Path != "/metrics" {
		s.log.Info("request", "method", r.Method, "route", route, "code", rec.code,
			"duration_ms", time.Since(start).Milliseconds())
	}
}

type ctxKey struct{}

func identityFrom(ctx context.Context) auth.Identity {
	id, _ := ctx.Value(ctxKey{}).(auth.Identity)
	return id
}

func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	return s.authenticated(func(w http.ResponseWriter, r *http.Request) {
		if s.isPDS(identityFrom(r.Context())) {
			writeError(w, http.StatusForbidden, "forbidden", "the PDS identity may only use the PDS login endpoints", "")
			return
		}
		next(w, r)
	})
}

// authenticated checks the bearer token and puts the identity in the context.
func (s *Server) authenticated(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearer(r)
		if !ok {
			s.mAuthFail.Inc("missing")
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing bearer token", "")
			return
		}
		id, err := s.cfg.Auth.Authenticate(r.Context(), token)
		if errors.Is(err, auth.ErrUnauthenticated) {
			s.mAuthFail.Inc("rejected")
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid credentials", "")
			return
		}
		if err != nil {
			// TokenReview or the database is unavailable. The token was not
			// rejected, so answer 503 and let the caller retry.
			s.mAuthFail.Inc("error")
			s.log.Error("authentication failed", "err", err)
			writeError(w, http.StatusServiceUnavailable, "unavailable", "could not verify credentials right now; retry later", "")
			return
		}
		// Viewers read and never write, whatever the route; the routes
		// themselves decide what a viewer may read.
		if id.IsViewer() && r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeError(w, http.StatusForbidden, "forbidden", "viewer identities are read-only", "")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	}
}

// reader allows admin and viewer identities.
func (s *Server) reader(next http.HandlerFunc) http.HandlerFunc {
	return s.authed(func(w http.ResponseWriter, r *http.Request) {
		if !identityFrom(r.Context()).CanReadAll() {
			writeError(w, http.StatusForbidden, "forbidden", "this endpoint needs the owner's admin key or a viewer identity", "")
			return
		}
		next(w, r)
	})
}

func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return s.authed(func(w http.ResponseWriter, r *http.Request) {
		if !identityFrom(r.Context()).IsAdmin() {
			writeError(w, http.StatusForbidden, "forbidden", "this endpoint needs the owner's admin key", "")
			return
		}
		next(w, r)
	})
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	scheme, token, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.st.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy", "error": "database unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_ = s.metrics.Write(w)
}

// ---- JSON helpers ----

type apiError struct {
	Code         string `json:"code"`
	Message      string `json:"message"`
	OwnerCommand string `json:"owner_command,omitempty"`
	// OwnerNotified accompanies owner_command: whether a notice with the
	// command was queued for the owner (now or within the last hour).
	OwnerNotified *bool `json:"owner_notified,omitempty"`
}

func errorBody(code, msg, ownerCmd string) []byte {
	b, _ := json.Marshal(map[string]apiError{"error": {Code: code, Message: msg, OwnerCommand: ownerCmd}})
	return b
}

func writeOwnerCommandError(w http.ResponseWriter, status int, code, msg, ownerCmd string, notified bool) {
	b, _ := json.Marshal(map[string]apiError{"error": {
		Code: code, Message: msg, OwnerCommand: ownerCmd, OwnerNotified: &notified,
	}})
	writeRaw(w, status, b)
}

func writeError(w http.ResponseWriter, status int, code, msg, ownerCmd string) {
	writeRaw(w, status, errorBody(code, msg, ownerCmd))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "encode response", "")
		return
	}
	writeRaw(w, status, b)
}

func writeRaw(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
	w.Write([]byte("\n"))
}

const maxRequestBody = 1 << 20

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error(), "")
		return false
	}
	return true
}

func (s *Server) internalError(w http.ResponseWriter, what string, err error) {
	s.log.Error(what, "err", err)
	writeError(w, http.StatusInternalServerError, "internal", "internal error", "")
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }
