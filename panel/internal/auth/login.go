package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/indigo/util/ssrf"
)

// Paths on the public listener that the login flow needs before there is a
// session. Nothing else is reachable without one.
const (
	ClientMetadataPath = "/oauth-client-metadata.json"
	CallbackPath       = "/oauth/callback"
)

// Scope: authentication only. The panel never calls the account's PDS.
var scopes = []string{"atproto"}

// ErrWrongAccount means the authorization server vouched for a DID other
// than PANEL_ALLOWED_DID.
var ErrWrongAccount = errors.New("this account is not allowed")

// LoginConfig configures the OAuth client.
type LoginConfig struct {
	// PublicURL is PANEL_PUBLIC_URL: https://host with no port or path, or,
	// for local development only, http://127.0.0.1:<port> or
	// http://[::1]:<port>, which uses the atproto "localhost" client.
	PublicURL string
	// AllowedDID is PANEL_ALLOWED_DID.
	AllowedDID string

	// For tests. HTTPClient is used for every outbound request of the flow
	// (DID documents, metadata, PAR, token, revocation); the default is a
	// client that refuses private addresses, times out after 10 seconds and
	// reads at most 1 MiB per response. PLCURL defaults to
	// https://plc.directory.
	HTTPClient *http.Client
	PLCURL     string
	Logger     *slog.Logger
}

// Login runs the AT Protocol OAuth flow for exactly one DID, with
// github.com/bluesky-social/indigo/atproto/auth/oauth doing PAR, PKCE,
// DPoP, metadata validation and the token exchange.
type Login struct {
	app      *oauth.ClientApp
	dir      identity.Directory
	did      syntax.DID
	store    *memStore
	log      *slog.Logger
	metadata []byte // nil in localhost mode
	// Secure is false only in loopback development mode.
	Secure bool
}

// ParsePublicURL validates PANEL_PUBLIC_URL and reports whether it is the
// loopback development form.
func ParsePublicURL(raw string) (base string, loopback bool, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", false, errors.New("PANEL_PUBLIC_URL must be an origin such as https://panel.example.com, with no path")
	}
	switch u.Scheme {
	case "https":
		// The client_id URL may not carry a port (atproto OAuth, "Clients").
		if u.Port() != "" {
			return "", false, errors.New("PANEL_PUBLIC_URL must not have a port")
		}
		return "https://" + strings.ToLower(u.Host), false, nil
	case "http":
		h := u.Hostname()
		if (h == "127.0.0.1" || h == "::1") && u.Port() != "" {
			return "http://" + u.Host, true, nil
		}
	}
	return "", false, errors.New("PANEL_PUBLIC_URL must be https (or http://127.0.0.1:<port> for local development)")
}

// NewLogin builds the client. It does no network I/O.
func NewLogin(cfg LoginConfig) (*Login, error) {
	did, err := syntax.ParseDID(cfg.AllowedDID)
	if err != nil {
		return nil, fmt.Errorf("PANEL_ALLOWED_DID: %w", err)
	}
	if m := did.Method(); m != "plc" && m != "web" {
		return nil, errors.New("PANEL_ALLOWED_DID must be a did:plc or did:web")
	}
	base, loopback, err := ParsePublicURL(cfg.PublicURL)
	if err != nil {
		return nil, err
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second, Transport: limitTransport{ssrf.PublicOnlyTransport()}}
	}
	if cfg.PLCURL == "" {
		cfg.PLCURL = identity.DefaultPLCURL
	}

	callback := base + CallbackPath
	var config oauth.ClientConfig
	if loopback {
		config = oauth.NewLocalhostConfig(callback, scopes)
	} else {
		config = oauth.NewPublicConfig(base+ClientMetadataPath, callback, scopes)
	}
	config.UserAgent = "agent-platform-panel"

	store := newMemStore()
	app := oauth.NewClientApp(&config, store)
	app.Client = hc
	app.Resolver.Client = hc
	// No cache: lookups happen only at login, and a stale DID document
	// (after a PDS move) must not decide who may log in. Handles are not
	// trusted for anything, so they are not verified either.
	dir := &identity.BaseDirectory{
		PLCURL:                 cfg.PLCURL,
		HTTPClient:             *hc,
		PLCClient:              hc,
		SkipHandleVerification: true,
		UserAgent:              config.UserAgent,
	}
	app.Dir = dir

	l := &Login{app: app, dir: dir, did: did, store: store, log: cfg.Logger, Secure: !loopback}
	if !loopback {
		md := config.ClientMetadata()
		name := "agent-platform panel"
		md.ClientName = &name
		md.ClientURI = &base
		if err := md.Validate(md.ClientID); err != nil {
			return nil, fmt.Errorf("client metadata: %w", err)
		}
		l.metadata, _ = json.Marshal(md)
	}
	return l, nil
}

// ClientMetadata is the document served at ClientMetadataPath, or nil in
// loopback mode (the authorization server derives it from the client_id).
func (l *Login) ClientMetadata() []byte { return l.metadata }

// Start resolves the allowed DID to its PDS and that PDS's authorization
// server, sends the pushed authorization request (PKCE S256, DPoP, login
// hint = the DID) and returns the URL to send the browser to, and the state
// to bind to the browser.
func (l *Login) Start(ctx context.Context) (redirect, state string, err error) {
	ident, err := l.dir.LookupDID(ctx, l.did)
	if err != nil {
		return "", "", fmt.Errorf("resolving the allowed DID: %w", err)
	}
	pds := ident.PDSEndpoint()
	if pds == "" {
		return "", "", errors.New("the allowed DID's document names no PDS")
	}
	asURL, err := l.app.Resolver.ResolveAuthServerURL(ctx, pds)
	if err != nil {
		return "", "", fmt.Errorf("resolving the authorization server: %w", err)
	}
	meta, err := l.app.Resolver.ResolveAuthServerMetadata(ctx, asURL)
	if err != nil {
		return "", "", fmt.Errorf("authorization server metadata: %w", err)
	}
	info, err := l.app.SendAuthRequest(ctx, meta, scopes, l.did.String())
	if err != nil {
		return "", "", fmt.Errorf("pushed authorization request: %w", err)
	}
	did := l.did
	info.AccountDID = &did
	if err := l.store.SaveAuthRequestInfo(ctx, *info); err != nil {
		return "", "", err
	}
	q := url.Values{"client_id": {l.app.Config.ClientID}, "request_uri": {info.RequestURI}}
	// AuthorizationEndpoint was validated as an https URL without query.
	return meta.AuthorizationEndpoint + "?" + q.Encode(), info.State, nil
}

// Finish completes the flow from the callback's query and returns the
// verified DID. On top of indigo's checks (one-time state, iss equals the
// issuer the flow started with, PKCE, DPoP, token subject equals the DID the
// flow started with) it requires:
//   - the subject is PANEL_ALLOWED_DID,
//   - the granted scope includes atproto,
//   - a fresh resolution of the DID's document names a PDS whose protected
//     resource metadata names this same authorization server, so the server
//     that vouched for the DID is the one the DID currently delegates to.
//
// The OAuth tokens are revoked in the background and never stored.
func (l *Login) Finish(ctx context.Context, q url.Values) (string, error) {
	sess, err := l.app.ProcessCallback(ctx, q)
	if err != nil {
		return "", err
	}
	go l.revoke(sess.AccountDID, sess.SessionID)

	if sess.AccountDID != l.did {
		return "", ErrWrongAccount
	}
	if !slices.Contains(sess.Scopes, "atproto") {
		return "", errors.New("token response lacks the atproto scope")
	}
	ident, err := l.dir.LookupDID(ctx, l.did)
	if err != nil {
		return "", fmt.Errorf("re-resolving the DID: %w", err)
	}
	if ident.DID != l.did {
		return "", errors.New("DID document is for another DID")
	}
	pds := ident.PDSEndpoint()
	if pds == "" {
		return "", errors.New("the DID document names no PDS")
	}
	asURL, err := l.app.Resolver.ResolveAuthServerURL(ctx, pds)
	if err != nil {
		return "", fmt.Errorf("re-resolving the authorization server: %w", err)
	}
	if !sameOrigin(asURL, sess.AuthServerURL) {
		return "", errors.New("the authorization server does not serve this DID's PDS")
	}
	return sess.AccountDID.String(), nil
}

func (l *Login) revoke(did syntax.DID, sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := l.app.Logout(ctx, did, sessionID); err != nil {
		l.log.Warn("revoking the OAuth tokens failed; they expire on their own", "err", err)
	}
}

func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Scheme == "https" && ua.Scheme == ub.Scheme &&
		strings.EqualFold(ua.Host, ub.Host)
}

// memStore keeps pending logins (one-time, ten minutes, at most 32) and
// the OAuth session only until its tokens are revoked.
type memStore struct {
	mu       sync.Mutex
	requests map[string]pending
	sessions map[string]oauth.ClientSessionData
}

type pending struct {
	info    oauth.AuthRequestData
	expires time.Time
}

const maxPending = 32

func newMemStore() *memStore {
	return &memStore{requests: map[string]pending{}, sessions: map[string]oauth.ClientSessionData{}}
}

func sessKey(did syntax.DID, id string) string { return did.String() + "\x00" + id }

func (m *memStore) GetSession(_ context.Context, did syntax.DID, id string) (*oauth.ClientSessionData, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessKey(did, id)]
	if !ok {
		return nil, errors.New("no such session")
	}
	return &s, nil
}

func (m *memStore) SaveSession(_ context.Context, s oauth.ClientSessionData) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sessions) >= maxPending {
		return errors.New("too many OAuth sessions pending revocation")
	}
	m.sessions[sessKey(s.AccountDID, s.SessionID)] = s
	return nil
}

func (m *memStore) DeleteSession(_ context.Context, did syntax.DID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, sessKey(did, id))
	return nil
}

// GetAuthRequestInfo consumes the request: a state works once.
func (m *memStore) GetAuthRequestInfo(_ context.Context, state string) (*oauth.AuthRequestData, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.requests[state]
	delete(m.requests, state)
	if !ok || time.Now().After(p.expires) {
		return nil, errors.New("unknown or expired login")
	}
	return &p.info, nil
}

func (m *memStore) SaveAuthRequestInfo(_ context.Context, info oauth.AuthRequestData) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for k, p := range m.requests {
		if now.After(p.expires) {
			delete(m.requests, k)
		}
	}
	if len(m.requests) >= maxPending {
		return errors.New("too many logins in progress")
	}
	if _, dup := m.requests[info.State]; dup {
		return errors.New("duplicate state")
	}
	m.requests[info.State] = pending{info: info, expires: now.Add(LoginStateTTL)}
	return nil
}

func (m *memStore) DeleteAuthRequestInfo(_ context.Context, state string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.requests, state)
	return nil
}

// limitTransport caps every response body at 1 MiB: indigo decodes
// metadata and token responses without a limit.
type limitTransport struct{ rt http.RoundTripper }

const maxOAuthBody = 1 << 20

func (t limitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.rt.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = &limitedBody{rc: resp.Body, n: maxOAuthBody}
	return resp, nil
}

type limitedBody struct {
	rc io.ReadCloser
	n  int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.n <= 0 {
		// At the limit: fine if the body ends here, an error otherwise.
		var one [1]byte
		if n, err := b.rc.Read(one[:]); n == 0 && err == io.EOF {
			return 0, io.EOF
		}
		return 0, errors.New("response too large")
	}
	if int64(len(p)) > b.n {
		p = p[:b.n]
	}
	n, err := b.rc.Read(p)
	b.n -= int64(n)
	return n, err
}

func (b *limitedBody) Close() error { return b.rc.Close() }

// LimitTransport wraps rt with the same 1 MiB response cap; for tests that
// supply their own client.
func LimitTransport(rt http.RoundTripper) http.RoundTripper { return limitTransport{rt} }
