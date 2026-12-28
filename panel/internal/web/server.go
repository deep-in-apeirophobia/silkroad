// Package web serves the panel: the tailnet listener (no login) and the
// public listener (Bluesky login for one DID). Both render the same pages;
// neither ever changes anything.
package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	rtmetrics "runtime/metrics"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"agent-platform/panel/internal/auth"
	pmetrics "agent-platform/panel/internal/metrics"
	"agent-platform/panel/internal/source"
)

//go:embed templates/*.html assets/panel.css
var files embed.FS

// Config wires the server.
type Config struct {
	Gateway *source.Gateway
	Metrics *source.Metrics
	Logs    *source.Logs
	// TailnetDomain is PANEL_TAILNET_DOMAIN, e.g. tail1234.ts.net. Links
	// go only to https://svc.<domain>/ and https://pages.<domain>/, and the
	// tailnet listener accepts the Host panel.<domain>. Empty: no links.
	TailnetDomain string
	// ShareHosts are the public share hostnames (PANEL_SHARE_HOSTS), e.g.
	// share.atrin.dev. Slug share URLs on them are rendered as links.
	ShareHosts []string
	// ShareWildcardDomains are the parents of subdomain shares
	// (PANEL_SHARE_WILDCARD_DOMAINS): <slug>.<domain> is rendered as a link.
	ShareWildcardDomains []string
	// Timeout bounds each call to a source. Default 4 seconds.
	Timeout time.Duration
	Logger  *slog.Logger
	Now     func() time.Time

	// Public listener; nil Login disables it.
	Login     *auth.Login
	Cookies   *auth.Cookies
	PublicURL string // as returned by auth.ParsePublicURL
	// LoginRate limits POST /login and the callback together. Default:
	// bursts of 6, then one every 10 seconds.
	LoginRate *rate.Limiter
}

type Server struct {
	gateway            *source.Gateway
	metrics            *source.Metrics
	logs               *source.Logs
	svcHost, pagesHost string
	panelHost          string
	shareHosts         []string
	shareWildcard      []string
	timeout            time.Duration
	log                *slog.Logger
	now                func() time.Time
	login              *auth.Login
	cookies            *auth.Cookies
	publicHost         string
	publicHTTPS        bool
	limiter            *rate.Limiter
	cop                *http.CrossOriginProtection
	tmpl               map[string]*template.Template
	css                []byte
	cssVersion         string

	reg     *pmetrics.Registry
	mHTTP   *pmetrics.CounterVec
	mSource *pmetrics.CounterVec
	mLogin  *pmetrics.CounterVec
}

func New(cfg Config) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 4 * time.Second
	}
	if cfg.LoginRate == nil {
		cfg.LoginRate = rate.NewLimiter(rate.Every(10*time.Second), 6)
	}
	s := &Server{
		gateway: cfg.Gateway, metrics: cfg.Metrics, logs: cfg.Logs,
		timeout: cfg.Timeout, log: cfg.Logger, now: cfg.Now,
		login: cfg.Login, cookies: cfg.Cookies, limiter: cfg.LoginRate,
		cop: http.NewCrossOriginProtection(),
		reg: pmetrics.NewRegistry(),
	}
	for _, h := range cfg.ShareHosts {
		if h = strings.ToLower(strings.Trim(strings.TrimSpace(h), ".")); h != "" {
			s.shareHosts = append(s.shareHosts, h)
		}
	}
	for _, d := range cfg.ShareWildcardDomains {
		if d = strings.ToLower(strings.Trim(strings.TrimSpace(d), ".")); d != "" {
			s.shareWildcard = append(s.shareWildcard, d)
		}
	}
	if d := strings.ToLower(strings.Trim(cfg.TailnetDomain, ".")); d != "" {
		s.svcHost, s.pagesHost, s.panelHost = "svc."+d, "pages."+d, "panel."+d
	}
	if s.login != nil {
		if s.cookies == nil {
			return nil, errors.New("public listener needs cookies")
		}
		pu := strings.ToLower(cfg.PublicURL)
		s.publicHTTPS = strings.HasPrefix(pu, "https://")
		s.publicHost = strings.TrimPrefix(strings.TrimPrefix(pu, "https://"), "http://")
	}
	s.mHTTP = s.reg.Counter("ap_panel_http_requests_total", "HTTP requests by listener, route and status code.", "listener", "route", "code")
	s.mSource = s.reg.Counter("ap_panel_source_errors_total", "Failed calls to a data source.", "source")
	s.mLogin = s.reg.Counter("ap_panel_logins_total", "Login attempts on the public listener by result.", "result")
	runtimeGauge(s.reg, "ap_panel_go_memory_bytes", "Memory mapped by the Go runtime.", "/memory/classes/total:bytes")
	runtimeGauge(s.reg, "ap_panel_go_heap_objects_bytes", "Heap memory occupied by live and unswept objects.", "/memory/classes/heap/objects:bytes")
	runtimeGauge(s.reg, "ap_panel_go_goroutines", "Live goroutines.", "/sched/goroutines:goroutines")

	funcs := template.FuncMap{
		"add": func(a, b int) int { return a + b },
	}
	s.tmpl = map[string]*template.Template{}
	for _, name := range []string{"overview", "service", "login", "notice"} {
		t, err := template.New("").Funcs(funcs).ParseFS(files, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, err
		}
		s.tmpl[name] = t
	}
	css, err := fs.ReadFile(files, "assets/panel.css")
	if err != nil {
		return nil, err
	}
	s.css = css
	sum := sha256.Sum256(css)
	s.cssVersion = hex.EncodeToString(sum[:6])
	return s, nil
}

func runtimeGauge(m *pmetrics.Registry, name, help, metric string) {
	m.GaugeFunc(name, help, func() (float64, error) {
		sample := []rtmetrics.Sample{{Name: metric}}
		rtmetrics.Read(sample)
		if sample[0].Value.Kind() != rtmetrics.KindUint64 {
			return 0, errors.New("unsupported runtime metric")
		}
		return float64(sample[0].Value.Uint64()), nil
	})
}

// chrome is what the layout needs besides the page's own data.
type chrome struct {
	CSSVersion  string
	Title       string
	Public      bool
	LogoutToken string
	Generated   string
	Page        any
}

type recorder struct {
	http.ResponseWriter
	code int
}

func (r *recorder) WriteHeader(c int) {
	if r.code == 0 {
		r.code = c
	}
	r.ResponseWriter.WriteHeader(c)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// securityHeaders: no scripts, no frames, styles only from the panel,
// forms only where given.
func securityHeaders(h http.Header, formAction string) {
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action "+formAction+"; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
	h.Set("Cache-Control", "no-store")
}

func (s *Server) finish(listener, route string, rec *recorder, r *http.Request, start time.Time) {
	code := rec.code
	if code == 0 {
		code = http.StatusOK
	}
	s.mHTTP.Inc(listener, route, strconv.Itoa(code))
	// The path only; queries (OAuth code and state) are never logged.
	s.log.Info("request", "listener", listener, "method", text(r.Method, 16), "path", text(r.URL.Path, 200),
		"route", route, "code", code, "ms", time.Since(start).Milliseconds())
}

// Tailnet is the handler for the tailnet listener: no login, GET and HEAD
// only, and only for Host names that are the panel's own, so a DNS
// rebinding page on the owner's browser cannot read it.
func (s *Server) Tailnet() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w}
		route := "denied"
		defer func() { s.finish("tailnet", route, rec, r, start) }()
		securityHeaders(rec.Header(), "'none'")
		if !s.tailnetHostOK(r.Host) {
			http.Error(rec, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			rec.Header().Set("Allow", "GET, HEAD")
			http.Error(rec, "read-only", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/healthz":
			route = "healthz"
			rec.Header().Set("Content-Type", "text/plain; charset=utf-8")
			rec.Write([]byte("ok\n"))
			return
		case "/metrics":
			route = "metrics"
			rec.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			s.reg.Write(rec)
			return
		}
		route = s.app(rec, r, nil)
	})
}

func (s *Server) tailnetHostOK(host string) bool {
	h := hostOnly(host)
	if net.ParseIP(h) != nil {
		return true
	}
	switch h {
	case "localhost", "panel", "panel.agent-platform", "panel.agent-platform.svc", "panel.agent-platform.svc.cluster.local":
		return true
	}
	return s.panelHost != "" && h == s.panelHost
}

// Public is the handler for the public listener. Before anything else it
// checks the Host. Then exactly four paths (compared as exact strings, with
// no cleaning or prefix matching) are served without a session: the login
// page, the OAuth callback, the client metadata document and the
// stylesheet. Every other request needs a valid session cookie first and is
// only then routed.
func (s *Server) Public() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w}
		route := "denied"
		defer func() { s.finish("public", route, rec, r, start) }()
		h := rec.Header()
		securityHeaders(h, "'self'")
		if s.publicHTTPS {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if s.login == nil || strings.ToLower(r.Host) != s.publicHost {
			http.Error(rec, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		get := r.Method == http.MethodGet || r.Method == http.MethodHead

		switch r.URL.Path {
		case "/login":
			route = "login"
			switch {
			case get:
				if _, ok := s.cookies.Current(r); ok {
					http.Redirect(rec, r, "/", http.StatusSeeOther)
					return
				}
				s.loginPage(rec, r, "", http.StatusOK)
			case r.Method == http.MethodPost:
				s.startLogin(rec, r)
			default:
				methodNotAllowed(rec, "GET, HEAD, POST")
			}
			return
		case auth.CallbackPath:
			route = "callback"
			if !get {
				methodNotAllowed(rec, "GET, HEAD")
				return
			}
			s.callback(rec, r)
			return
		case auth.ClientMetadataPath:
			route = "client_metadata"
			md := s.login.ClientMetadata()
			if !get || md == nil {
				http.NotFound(rec, r)
				return
			}
			h.Set("Content-Type", "application/json")
			h.Set("Cache-Control", "max-age=300")
			rec.Write(md)
			return
		case "/static/panel.css":
			if get {
				route = "static"
				s.serveCSS(rec)
				return
			}
		}

		sess, ok := s.cookies.Current(r)
		if !ok {
			if get {
				http.Redirect(rec, r, "/login", http.StatusSeeOther)
			} else {
				http.Error(rec, "sign in first", http.StatusForbidden)
			}
			return
		}
		if r.URL.Path == "/logout" {
			route = "logout"
			if r.Method != http.MethodPost {
				methodNotAllowed(rec, "POST")
				return
			}
			s.logout(rec, r, sess)
			return
		}
		if !get {
			methodNotAllowed(rec, "GET, HEAD")
			return
		}
		route = s.app(rec, r, &sess)
	})
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

func (s *Server) serveCSS(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	// The pages link it as /static/panel.css?v=<hash>, so a new build is
	// fetched at once.
	w.Header().Set("Cache-Control", "max-age=86400")
	w.Write(s.css)
}

// app serves the read-only pages for either listener; the caller has
// already established that the request may see data. It returns the route
// label for metrics.
func (s *Server) app(w http.ResponseWriter, r *http.Request, sess *auth.Session) string {
	p := r.URL.Path
	switch {
	case p == "/":
		ov := s.overview(r.Context())
		s.render(w, "overview", http.StatusOK, s.chrome("agent-platform", sess, ov))
		return "overview"
	case p == "/static/panel.css":
		s.serveCSS(w)
		return "static"
	case strings.HasPrefix(p, "/services/"):
		name := strings.TrimPrefix(p, "/services/")
		if !validServiceName(name) {
			s.notFound(w, sess)
			return "not_found"
		}
		d, ok := s.serviceDetail(r.Context(), name)
		if !ok {
			s.notFound(w, sess)
			return "not_found"
		}
		s.render(w, "service", http.StatusOK, s.chrome(name, sess, d))
		return "service"
	}
	s.notFound(w, sess)
	return "not_found"
}

func (s *Server) chrome(title string, sess *auth.Session, page any) chrome {
	c := chrome{Title: title, Page: page, Generated: s.now().UTC().Format("15:04:05Z"), CSSVersion: s.cssVersion}
	if sess != nil {
		c.Public = true
		c.LogoutToken = s.cookies.LogoutToken(*sess)
	}
	return c
}

type notice struct {
	Heading, Text string
	Form          bool   // show the sign-in form
	CSRF          string // for the sign-in form
}

func (s *Server) notFound(w http.ResponseWriter, sess *auth.Session) {
	s.render(w, "notice", http.StatusNotFound, s.chrome("not found", sess, notice{Heading: "Not found"}))
}

func (s *Server) render(w http.ResponseWriter, name string, code int, data chrome) {
	var b strings.Builder
	if err := s.tmpl[name].ExecuteTemplate(&b, "layout", data); err != nil {
		s.log.Error("render failed", "template", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	w.Write([]byte(b.String()))
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request, msg string, code int) {
	// The page posts to /login, which redirects to the authorization
	// server; browsers apply form-action to that redirect too.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self' https:; frame-ancestors 'none'; base-uri 'none'")
	tok := s.cookies.LoginCSRF(w, r)
	s.render(w, "login", code, chrome{CSSVersion: s.cssVersion, Title: "sign in", Page: notice{Heading: "Sign in", Text: msg, Form: true, CSRF: tok}})
}

func (s *Server) startLogin(w http.ResponseWriter, r *http.Request) {
	if err := s.cop.Check(r); err != nil {
		s.mLogin.Inc("csrf")
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if !s.limiter.Allow() {
		s.mLogin.Inc("rate_limited")
		w.Header().Set("Retry-After", "10")
		http.Error(w, "too many sign-in attempts; wait a minute", http.StatusTooManyRequests)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil || !s.cookies.CheckLoginCSRF(r, r.PostForm.Get("csrf")) {
		s.mLogin.Inc("csrf")
		s.loginPage(w, r, "The sign-in form expired. Try again.", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	redirect, state, err := s.login.Start(ctx)
	if err != nil {
		s.mLogin.Inc("failed")
		s.log.Warn("starting the login failed", "err", text(err.Error(), 500))
		s.loginPage(w, r, "Could not reach the account's authorization server.", http.StatusBadGateway)
		return
	}
	s.cookies.BindLogin(w, state)
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.Allow() {
		s.mLogin.Inc("rate_limited")
		w.Header().Set("Retry-After", "10")
		http.Error(w, "too many sign-in attempts; wait a minute", http.StatusTooManyRequests)
		return
	}
	q := r.URL.Query()
	bound := s.cookies.CheckLogin(r, q.Get("state"))
	s.cookies.ClearLogin(w)
	if !bound {
		s.mLogin.Inc("unbound")
		s.loginPage(w, r, "This sign-in was not started from this browser. Start again.", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	did, err := s.login.Finish(ctx, q)
	if err != nil {
		if errors.Is(err, auth.ErrWrongAccount) {
			s.mLogin.Inc("wrong_account")
			s.log.Warn("login by an account that is not allowed")
			s.loginPage(w, r, "This account is not allowed.", http.StatusForbidden)
			return
		}
		s.mLogin.Inc("failed")
		s.log.Warn("login failed", "err", text(err.Error(), 500))
		s.loginPage(w, r, "Sign-in failed.", http.StatusForbidden)
		return
	}
	if err := s.cookies.Issue(w, did); err != nil {
		s.mLogin.Inc("wrong_account")
		s.loginPage(w, r, "This account is not allowed.", http.StatusForbidden)
		return
	}
	s.mLogin.Inc("ok")
	s.log.Info("login", "did", did)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, sess auth.Session) {
	if err := s.cop.Check(r); err != nil {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil || !s.cookies.CheckLogoutToken(sess, r.PostForm.Get("csrf")) {
		http.Error(w, "invalid form", http.StatusForbidden)
		return
	}
	s.cookies.Logout(w, sess)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
