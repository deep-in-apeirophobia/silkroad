// Package server implements the gateway HTTP API described in
// docs/gateway-api.md, plus the background sender that retries queued
// messages.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/metrics"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// Config wires the server's dependencies.
type Config struct {
	Store     *store.Store
	Auth      *auth.Authenticator
	Providers provider.Registry
	// Owner maps channel to the owner's provider-native address on it.
	Owner map[string]string
	// DefaultChannel is used when a request omits "channel" for the owner.
	DefaultChannel string
	Logger         *slog.Logger
	// Now and SendTimeout are overridable for tests.
	Now         func() time.Time
	SendTimeout time.Duration
}

type Server struct {
	cfg     Config
	st      *store.Store
	log     *slog.Logger
	now     func() time.Time
	mux     *http.ServeMux
	wake    chan struct{}
	metrics *metrics.Registry

	mHTTP          *metrics.CounterVec
	mAuthFail      *metrics.CounterVec
	mAttempts      *metrics.CounterVec
	mMessages      *metrics.CounterVec
	mOwnerNotices  *metrics.CounterVec
	mGrantRequired *metrics.CounterVec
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
		cfg.Owner = map[string]string{}
	}
	s := &Server{
		cfg:     cfg,
		st:      cfg.Store,
		log:     cfg.Logger,
		now:     cfg.Now,
		mux:     http.NewServeMux(),
		wake:    make(chan struct{}, 1),
		metrics: metrics.NewRegistry(),
	}
	m := s.metrics
	s.mHTTP = m.Counter("ap_gateway_http_requests_total", "HTTP requests by route and status code.", "route", "code")
	s.mAuthFail = m.Counter("ap_gateway_auth_failures_total", "Rejected or failed authentications.", "reason")
	s.mAttempts = m.Counter("ap_gateway_send_attempts_total", "Provider delivery attempts by channel and result.", "channel", "result")
	s.mMessages = m.Counter("ap_gateway_messages_total", "Messages reaching a final status, by channel and status.", "channel", "status")
	s.mOwnerNotices = m.Counter("ap_gateway_owner_notifications_total", "Owner notifications about permission walls.")
	s.mGrantRequired = m.Counter("ap_gateway_grant_required_total", "Messages refused for lack of a grant.")
	m.GaugeFunc("ap_gateway_messages_queued", "Messages waiting for delivery or retry.", func() (float64, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n, err := s.st.CountQueued(ctx)
		return float64(n), err
	})
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)

	s.mux.HandleFunc("POST /v1/messages", s.authed(s.handleSendMessage))
	s.mux.HandleFunc("GET /v1/messages/{id}", s.authed(s.handleGetMessage))
	s.mux.HandleFunc("GET /v1/whoami", s.authed(s.handleWhoami))

	s.mux.HandleFunc("POST /v1/identities", s.admin(s.handleCreateIdentity))
	s.mux.HandleFunc("GET /v1/identities", s.admin(s.handleListIdentities))
	s.mux.HandleFunc("DELETE /v1/identities/{name}", s.admin(s.handleDeleteIdentity))
	s.mux.HandleFunc("POST /v1/grants", s.admin(s.handleAddGrant))
	s.mux.HandleFunc("DELETE /v1/grants", s.admin(s.handleDeleteGrant))
	s.mux.HandleFunc("GET /v1/grants", s.admin(s.handleListGrants))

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
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	}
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
