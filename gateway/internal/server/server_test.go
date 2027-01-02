package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// ---- fakes ----

type fakeProvider struct {
	channel string
	mu      sync.Mutex
	sent    []provider.Message
	fail    []error // returned in order, then success
	onSend  func(ctx context.Context)
	nextID  int // if set, message ids count up from here
	typing  []int64
}

func (f *fakeProvider) Typing(ctx context.Context, chatID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.typing = append(f.typing, chatID)
	return nil
}

func (f *fakeProvider) Channel() string { return f.channel }

func (f *fakeProvider) NormalizeAddress(addr string) (string, error) {
	if f.channel == "email" {
		return provider.NormalizeEmail(addr)
	}
	return provider.NewTelegram("x").NormalizeAddress(addr)
}

func (f *fakeProvider) Send(ctx context.Context, m provider.Message) (string, error) {
	if f.onSend != nil {
		f.onSend(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.fail) > 0 {
		err := f.fail[0]
		f.fail = f.fail[1:]
		return "", err
	}
	f.sent = append(f.sent, m)
	if f.nextID > 0 {
		f.nextID++
		return strconv.Itoa(f.nextID - 1), nil
	}
	return "pid", nil
}

func (f *fakeProvider) messages() []provider.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]provider.Message(nil), f.sent...)
}

type fakeReviewer struct {
	tokens map[string]auth.ServiceAccount
	err    error
}

func (f *fakeReviewer) Review(ctx context.Context, token string) (auth.ServiceAccount, error) {
	if f.err != nil {
		return auth.ServiceAccount{}, f.err
	}
	sa, ok := f.tokens[token]
	if !ok {
		return auth.ServiceAccount{}, auth.ErrUnauthenticated
	}
	return sa, nil
}

// ---- harness ----

const ownerChat = "1000"

type env struct {
	t        *testing.T
	srv      *Server
	st       *store.Store
	dbPath   string
	tg, mail *fakeProvider
	reviewer *fakeReviewer
	adminKey string
	clock    time.Time
}

func newEnv(t *testing.T, opts ...func(*Config)) *env {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "gw.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{
		t:        t,
		st:       st,
		dbPath:   dbPath,
		tg:       &fakeProvider{channel: "telegram"},
		mail:     &fakeProvider{channel: "email"},
		reviewer: &fakeReviewer{tokens: map[string]auth.ServiceAccount{}},
		clock:    time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}
	e.adminKey, _ = auth.NewKey()
	providers := provider.Registry{}
	providers.Add(e.tg)
	providers.Add(e.mail)
	cfg := Config{
		Store:          st,
		Auth:           auth.NewAuthenticator(st, auth.HashKey(e.adminKey), e.reviewer),
		Providers:      providers,
		Owner:          map[string][]string{"telegram": {ownerChat}, "email": {"owner@example.com", "owner@example.org"}},
		DefaultChannel: "telegram",
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:            func() time.Time { return e.clock },
	}
	for _, o := range opts {
		o(&cfg)
	}
	e.srv = New(cfg)
	return e
}

type resp struct {
	code int
	body map[string]any
	raw  string
}

func (r resp) str(path ...string) string {
	var v any = r.body
	for _, p := range path {
		m, _ := v.(map[string]any)
		v = m[p]
	}
	s, _ := v.(string)
	return s
}

func (e *env) do(method, path, token string, body any) resp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, req)
	r := resp{code: w.Code, raw: w.Body.String()}
	_ = json.Unmarshal(w.Body.Bytes(), &r.body)
	return r
}

// identity creates an API-key identity through the admin API.
func (e *env) identity(name, kind string) string {
	e.t.Helper()
	r := e.do("POST", "/v1/identities", e.adminKey, map[string]string{"name": name, "kind": kind})
	if r.code != http.StatusCreated {
		e.t.Fatalf("create identity: %d %s", r.code, r.raw)
	}
	key := r.str("api_key")
	if !strings.HasPrefix(key, "ap_") {
		e.t.Fatalf("api_key %q", key)
	}
	return key
}

func send(body string, extra ...string) map[string]string {
	m := map[string]string{"body": body}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i]] = extra[i+1]
	}
	return m
}

// ---- auth ----

func TestAuth(t *testing.T) {
	e := newEnv(t)
	agentKey := e.identity("builder", "agent")
	e.reviewer.tokens["sa-token"] = auth.ServiceAccount{Namespace: "agents", Name: "cluster-main"}

	cases := []struct {
		name, token string
		code        int
		who         string
	}{
		{"no token", "", 401, ""},
		{"unknown api key", "ap_0000", 401, ""},
		{"garbage", "not-a-token", 401, ""},
		{"admin key", e.adminKey, 200, "admin"},
		{"agent key", agentKey, 200, "builder"},
		{"service account", "sa-token", 200, "sa:agents:cluster-main"},
	}
	for _, c := range cases {
		r := e.do("GET", "/v1/whoami", c.token, nil)
		if r.code != c.code {
			t.Errorf("%s: code %d, want %d (%s)", c.name, r.code, c.code, r.raw)
			continue
		}
		if c.code == 401 && r.str("error", "code") != "unauthorized" {
			t.Errorf("%s: error body %s", c.name, r.raw)
		}
		if c.who != "" && r.str("name") != c.who {
			t.Errorf("%s: name %q want %q", c.name, r.str("name"), c.who)
		}
	}
	if r := e.do("GET", "/v1/whoami", "sa-token", nil); r.str("kind") != "agent" {
		t.Errorf("sa kind %q", r.str("kind"))
	}

	// Basic scheme is not accepted.
	req := httptest.NewRequest("GET", "/v1/whoami", nil)
	req.Header.Set("Authorization", "Basic "+e.adminKey)
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Errorf("basic auth: %d", w.Code)
	}

	// TokenReview unavailable: not the caller's fault.
	e.reviewer.err = errors.New("apiserver down")
	if r := e.do("GET", "/v1/whoami", "fresh-sa-token", nil); r.code != 503 {
		t.Errorf("reviewer down: %d %s", r.code, r.raw)
	}
}

func TestAdminEndpointsNeedAdmin(t *testing.T) {
	e := newEnv(t)
	agentKey := e.identity("builder", "agent")
	ciKey := e.identity("ci-repo", "ci")
	e.reviewer.tokens["sa-token"] = auth.ServiceAccount{Namespace: "agents", Name: "x"}
	for _, tok := range []string{agentKey, ciKey, "sa-token"} {
		for _, c := range []struct{ method, path string }{
			{"POST", "/v1/identities"}, {"GET", "/v1/identities"}, {"DELETE", "/v1/identities/builder"},
			{"POST", "/v1/grants"}, {"DELETE", "/v1/grants"}, {"GET", "/v1/grants"},
		} {
			r := e.do(c.method, c.path, tok, map[string]string{"name": "evil", "kind": "admin"})
			if r.code != 403 || r.str("error", "code") != "forbidden" {
				t.Errorf("%s %s: %d %s", c.method, c.path, r.code, r.raw)
			}
		}
	}
}

func TestIdentityLifecycle(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "")
	if r := e.do("POST", "/v1/identities", e.adminKey, map[string]string{"name": "builder", "kind": "agent"}); r.code != 409 {
		t.Errorf("duplicate: %d", r.code)
	}
	for _, bad := range []map[string]string{
		{"name": "Bad Name", "kind": "agent"},
		{"name": "sa:agents:x", "kind": "agent"},
		{"name": "ok", "kind": "root"},
	} {
		if r := e.do("POST", "/v1/identities", e.adminKey, bad); r.code != 400 {
			t.Errorf("%v: %d", bad, r.code)
		}
	}
	if r := e.do("POST", "/v1/identities", e.adminKey, map[string]string{"name": "admin", "kind": "admin"}); r.code != 409 {
		t.Errorf("reserved name: %d", r.code)
	}

	r := e.do("GET", "/v1/identities", e.adminKey, nil)
	ids, _ := r.body["identities"].([]any)
	if r.code != 200 || len(ids) != 2 { // bootstrap admin + builder
		t.Fatalf("list: %d %s", r.code, r.raw)
	}
	if !strings.Contains(r.raw, `"name":"builder","kind":"agent","created_at":"2026-12-01T12:00:00Z"`) {
		t.Errorf("list body %s", r.raw)
	}
	if strings.Contains(r.raw, "api_key") || strings.Contains(r.raw, key) {
		t.Errorf("list leaks key: %s", r.raw)
	}

	// An admin identity created through the API can administer.
	adminKey2 := e.identity("laptop-admin", "admin")
	if r := e.do("GET", "/v1/identities", adminKey2, nil); r.code != 200 {
		t.Errorf("second admin: %d", r.code)
	}

	if r := e.do("DELETE", "/v1/identities/builder", e.adminKey, nil); r.code != 204 {
		t.Fatalf("revoke: %d %s", r.code, r.raw)
	}
	if r := e.do("GET", "/v1/whoami", key, nil); r.code != 401 {
		t.Errorf("revoked key still works: %d", r.code)
	}
	if r := e.do("DELETE", "/v1/identities/builder", e.adminKey, nil); r.code != 404 {
		t.Errorf("second revoke: %d", r.code)
	}
	if r := e.do("DELETE", "/v1/identities/admin", e.adminKey, nil); r.code != 400 {
		t.Errorf("revoke bootstrap: %d", r.code)
	}
}

// ---- default deny ----

func TestOwnerAlwaysAllowed(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")
	e.reviewer.tokens["sa-token"] = auth.ServiceAccount{Namespace: "agents", Name: "cluster-main"}

	for _, tok := range []string{key, "sa-token"} {
		r := e.do("POST", "/v1/messages", tok, send("deploy finished", "thread_url", "https://t3.example/thread/42"))
		if r.code != 202 || r.str("status") != "sent" || !strings.HasPrefix(r.str("id"), "msg_") {
			t.Fatalf("owner message: %d %s", r.code, r.raw)
		}
	}
	got := e.tg.messages()
	if len(got) != 2 || got[0].To != ownerChat {
		t.Fatalf("telegram sends %+v", got)
	}
	if got[0].Subject != "Message from builder" || got[0].Body != "deploy finished" || got[0].Link != "https://t3.example/thread/42" {
		t.Errorf("rendered %+v", got[0])
	}
	if got[1].Subject != "Message from sa:agents:cluster-main" {
		t.Errorf("sa rendered %+v", got[1])
	}

	// Explicit channel and explicit owner address are still the owner.
	if r := e.do("POST", "/v1/messages", key, send("hi", "channel", "email", "subject", "Report")); r.code != 202 {
		t.Fatalf("owner email: %d %s", r.code, r.raw)
	}
	// Every owner email address gets the one message.
	if m := e.mail.messages(); len(m) != 1 || m[0].To != "owner@example.com,owner@example.org" || m[0].Subject != "[builder] Report" {
		t.Errorf("email sends %+v", m)
	}
	if r := e.do("POST", "/v1/messages", key, send("hi", "to", "telegram:"+ownerChat)); r.code != 202 {
		t.Errorf("explicit owner address: %d %s", r.code, r.raw)
	}
	// Any one of the owner's email addresses is still the owner.
	if r := e.do("POST", "/v1/messages", key, send("hi", "to", "email:Owner@Example.org")); r.code != 202 {
		t.Errorf("explicit second owner email: %d %s", r.code, r.raw)
	}
	if m := e.mail.messages(); len(m) != 2 || m[1].To != "owner@example.org" {
		t.Errorf("email sends %+v", m)
	}
}

func TestGrantRequiredAndOwnerNotice(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")

	r := e.do("POST", "/v1/messages", key, send("hello", "to", "telegram:555"))
	if r.code != 403 || r.str("error", "code") != "grant_required" {
		t.Fatalf("want grant_required, got %d %s", r.code, r.raw)
	}
	wantCmd := "ap grant add builder --channel telegram --to telegram:555"
	if r.str("error", "owner_command") != wantCmd {
		t.Fatalf("owner_command %q", r.str("error", "owner_command"))
	}
	if len(e.tg.messages()) != 0 {
		t.Fatal("nothing should be sent before the background sender runs")
	}

	// The owner notice is queued and delivered by the sender.
	if n := e.srv.ProcessDue(context.Background()); n != 1 {
		t.Fatalf("processed %d", n)
	}
	notes := e.tg.messages()
	if len(notes) != 1 || notes[0].To != ownerChat || !strings.Contains(notes[0].Body, wantCmd) {
		t.Fatalf("owner notice %+v", notes)
	}

	// Rate limit: same identity and command within the hour → no new notice.
	e.clock = e.clock.Add(30 * time.Minute)
	e.do("POST", "/v1/messages", key, send("again", "to", "telegram:555"))
	e.srv.ProcessDue(context.Background())
	if len(e.tg.messages()) != 1 {
		t.Fatalf("notice not rate limited: %d", len(e.tg.messages()))
	}
	// A different command is a different notice.
	r = e.do("POST", "/v1/messages", key, send("x", "to", "email:friend@example.com"))
	if r.str("error", "owner_command") != "ap grant add builder --channel email --to email:friend@example.com" {
		t.Fatalf("email owner_command %s", r.raw)
	}
	e.srv.ProcessDue(context.Background())
	if len(e.tg.messages()) != 2 {
		t.Fatalf("want second notice, have %d", len(e.tg.messages()))
	}
	// After an hour the first command notifies again.
	e.clock = e.clock.Add(31 * time.Minute)
	e.do("POST", "/v1/messages", key, send("again", "to", "telegram:555"))
	e.srv.ProcessDue(context.Background())
	if len(e.tg.messages()) != 3 {
		t.Fatalf("want renewed notice, have %d", len(e.tg.messages()))
	}

	// The owner grants; the message goes through.
	if r := e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "builder", "channel": "telegram", "to": "telegram:555"}); r.code != 201 {
		t.Fatalf("grant: %d %s", r.code, r.raw)
	}
	r = e.do("POST", "/v1/messages", key, send("hello", "to", "telegram:555"))
	if r.code != 202 || r.str("status") != "sent" {
		t.Fatalf("granted send: %d %s", r.code, r.raw)
	}
	last := e.tg.messages()[3]
	if last.To != "555" || last.Subject != "" || last.Body != "hello" {
		t.Errorf("granted message rendered %+v", last)
	}
	// Grant is exact: another chat still needs one.
	if r := e.do("POST", "/v1/messages", key, send("hello", "to", "telegram:556")); r.code != 403 {
		t.Errorf("other chat: %d", r.code)
	}

	// whoami lists the grant.
	r = e.do("GET", "/v1/whoami", key, nil)
	if !strings.Contains(r.raw, `"grants":[{"channel":"telegram","to":"telegram:555"}]`) {
		t.Errorf("whoami %s", r.raw)
	}

	// Revoke the grant: denied again.
	if r := e.do("DELETE", "/v1/grants", e.adminKey, map[string]string{"identity": "builder", "channel": "telegram", "to": "telegram:555"}); r.code != 204 {
		t.Fatalf("delete grant: %d %s", r.code, r.raw)
	}
	if r := e.do("POST", "/v1/messages", key, send("hello", "to", "telegram:555")); r.code != 403 {
		t.Errorf("after revoke: %d", r.code)
	}
	if r := e.do("DELETE", "/v1/grants", e.adminKey, map[string]string{"identity": "builder", "channel": "telegram", "to": "telegram:555"}); r.code != 404 {
		t.Errorf("delete missing grant: %d", r.code)
	}
}

func TestGrantsForServiceAccountsAndAdminBypass(t *testing.T) {
	e := newEnv(t)
	e.reviewer.tokens["sa-token"] = auth.ServiceAccount{Namespace: "agents", Name: "cluster-main"}

	r := e.do("POST", "/v1/messages", "sa-token", send("hi", "to", "email:friend@example.com"))
	if r.code != 403 || r.str("error", "owner_command") != "ap grant add sa:agents:cluster-main --channel email --to email:friend@example.com" {
		t.Fatalf("sa denied: %d %s", r.code, r.raw)
	}
	// Bare address in the grant body is normalised to the prefixed form.
	r = e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "sa:agents:cluster-main", "channel": "email", "to": "friend@example.com"})
	if r.code != 201 || r.str("to") != "email:friend@example.com" {
		t.Fatalf("sa grant: %d %s", r.code, r.raw)
	}
	if r := e.do("POST", "/v1/messages", "sa-token", send("hi", "to", "email:friend@example.com")); r.code != 202 {
		t.Fatalf("sa granted send: %d %s", r.code, r.raw)
	}
	// Channel may be inferred from the prefix in a grant too.
	if r := e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "sa:agents:cluster-main", "to": "telegram:777"}); r.code != 201 || r.str("channel") != "telegram" {
		t.Fatalf("inferred grant: %d %s", r.code, r.raw)
	}

	r = e.do("GET", "/v1/grants?identity=sa:agents:cluster-main", e.adminKey, nil)
	gs, _ := r.body["grants"].([]any)
	if r.code != 200 || len(gs) != 2 {
		t.Fatalf("list grants: %s", r.raw)
	}
	if r := e.do("GET", "/v1/grants?identity=nobody", e.adminKey, nil); r.raw != "{\"grants\":[]}\n" {
		t.Errorf("empty list %q", r.raw)
	}

	// Grants for unknown API-key identities are refused.
	if r := e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "ghost", "channel": "telegram", "to": "telegram:1"}); r.code != 404 {
		t.Errorf("ghost grant: %d", r.code)
	}
	// Bad addresses are refused.
	if r := e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "sa:agents:cluster-main", "channel": "telegram", "to": "telegram:abc"}); r.code != 400 {
		t.Errorf("bad address grant: %d", r.code)
	}
	if r := e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "sa:agents:cluster-main", "channel": "slack", "to": "slack:C1"}); r.code != 400 {
		t.Errorf("unknown channel grant: %d", r.code)
	}

	// Admin may message anyone without a grant.
	if r := e.do("POST", "/v1/messages", e.adminKey, send("hi", "to", "telegram:999")); r.code != 202 {
		t.Errorf("admin send: %d %s", r.code, r.raw)
	}
}

func TestMessageValidation(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")
	cases := []struct {
		req  map[string]string
		code string
	}{
		{send(""), "invalid_request"},
		{send("x", "channel", "slack"), "channel_unavailable"},
		{send("x", "to", "someone"), "invalid_request"},
		{send("x", "to", "telegram:abc"), "invalid_request"},
		{send("x", "to", "email:not-an-address"), "invalid_request"},
		{send("x", "channel", "email", "to", "telegram:5"), "invalid_request"},
		{send("x", "thread_url", "javascript:alert(1)"), "invalid_request"},
		{send("x", "subject", "two\nlines"), "invalid_request"},
		{send(strings.Repeat("a", maxBodyBytes+1)), "invalid_request"},
	}
	for _, c := range cases {
		r := e.do("POST", "/v1/messages", key, c.req)
		if r.code != 400 || r.str("error", "code") != c.code {
			t.Errorf("%v: %d %s", c.req, r.code, r.raw)
		}
	}
	if len(e.tg.messages())+len(e.mail.messages()) != 0 {
		t.Error("invalid requests sent something")
	}
}

// ---- idempotency ----

func TestIdempotency(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")
	other := e.identity("reviewer", "agent")

	req := send("deploy done", "idempotency_key", "deploy-42")
	first := e.do("POST", "/v1/messages", key, req)
	if first.code != 202 {
		t.Fatalf("first: %d %s", first.code, first.raw)
	}
	again := e.do("POST", "/v1/messages", key, req)
	if again.code != 202 || again.raw != first.raw {
		t.Fatalf("replay differs:\n%s\n%s", first.raw, again.raw)
	}
	if n := len(e.tg.messages()); n != 1 {
		t.Fatalf("sent %d times", n)
	}

	// Same key, different request: conflict, nothing sent.
	r := e.do("POST", "/v1/messages", key, send("something else", "idempotency_key", "deploy-42"))
	if r.code != 409 || r.str("error", "code") != "idempotency_conflict" {
		t.Errorf("conflict: %d %s", r.code, r.raw)
	}
	// Keys are per identity.
	r = e.do("POST", "/v1/messages", other, req)
	if r.code != 202 || r.str("id") == first.str("id") {
		t.Errorf("other identity: %d %s", r.code, r.raw)
	}
	if n := len(e.tg.messages()); n != 2 {
		t.Fatalf("sent %d", n)
	}

	// A refused request is not remembered: after a grant, the same key works.
	denied := send("hi", "to", "telegram:555", "idempotency_key", "k2")
	if r := e.do("POST", "/v1/messages", key, denied); r.code != 403 {
		t.Fatalf("denied: %d", r.code)
	}
	e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "builder", "channel": "telegram", "to": "telegram:555"})
	if r := e.do("POST", "/v1/messages", key, denied); r.code != 202 {
		t.Fatalf("after grant: %d %s", r.code, r.raw)
	}

	// A failed delivery replays the same failure without resending.
	e.tg.fail = []error{provider.Permanentf("telegram: HTTP 400: chat not found")}
	f1 := e.do("POST", "/v1/messages", key, send("x", "idempotency_key", "k3"))
	f2 := e.do("POST", "/v1/messages", key, send("x", "idempotency_key", "k3"))
	if f1.code != 422 || f1.raw != f2.raw {
		t.Fatalf("failed replay: %d %s / %s", f1.code, f1.raw, f2.raw)
	}
}

// ---- status and retries ----

func TestMessageStatusAndRetry(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")
	other := e.identity("reviewer", "agent")

	e.tg.fail = []error{provider.Transientf("telegram: HTTP 502"), errors.New("connection reset")}
	r := e.do("POST", "/v1/messages", key, send("retry me"))
	if r.code != 202 || r.str("status") != "queued" {
		t.Fatalf("want queued, got %d %s", r.code, r.raw)
	}
	id := r.str("id")
	path := "/v1/messages/" + id

	g := e.do("GET", path, key, nil)
	if g.code != 200 || g.str("status") != "queued" || g.str("created_at") != "2026-12-01T12:00:00Z" || g.str("id") != id {
		t.Fatalf("get queued: %s", g.raw)
	}
	if !strings.Contains(g.str("error"), "502") {
		t.Errorf("queued message should carry the last error: %s", g.raw)
	}
	// Not due yet.
	if n := e.srv.ProcessDue(context.Background()); n != 0 {
		t.Fatalf("retried early: %d", n)
	}
	e.clock = e.clock.Add(31 * time.Second)
	e.srv.ProcessDue(context.Background()) // second failure
	e.clock = e.clock.Add(61 * time.Second)
	if n := e.srv.ProcessDue(context.Background()); n != 1 {
		t.Fatalf("third attempt: %d", n)
	}
	g = e.do("GET", path, key, nil)
	if g.str("status") != "sent" || g.str("error") != "" {
		t.Fatalf("get sent: %s", g.raw)
	}
	if _, ok := g.body["error"]; ok {
		t.Errorf("error should be omitted when empty: %s", g.raw)
	}

	// Visibility: other agents get 404, admin sees everything.
	if r := e.do("GET", path, other, nil); r.code != 404 {
		t.Errorf("other identity: %d", r.code)
	}
	if r := e.do("GET", path, e.adminKey, nil); r.code != 200 {
		t.Errorf("admin: %d", r.code)
	}
	if r := e.do("GET", "/v1/messages/msg_nope", key, nil); r.code != 404 {
		t.Errorf("missing: %d", r.code)
	}

	// Permanent failure: 422 now (not retryable), failed in GET.
	e.tg.fail = []error{provider.Permanentf("telegram: HTTP 403: bot was blocked by the user")}
	r = e.do("POST", "/v1/messages", key, send("doomed"))
	if r.code != 422 || r.str("error", "code") != "delivery_failed" {
		t.Fatalf("permanent: %d %s", r.code, r.raw)
	}
	var failedID string
	if i := strings.Index(r.str("error", "message"), "msg_"); i >= 0 {
		failedID = strings.TrimSuffix(r.str("error", "message")[i:], ")")
	}
	g = e.do("GET", "/v1/messages/"+failedID, key, nil)
	if g.str("status") != "failed" || !strings.Contains(g.str("error"), "blocked") {
		t.Fatalf("failed status: %s", g.raw)
	}
}

func TestRetryGivesUp(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")
	for i := 0; i < maxAttempts; i++ {
		e.tg.fail = append(e.tg.fail, provider.Transientf("telegram: HTTP 500"))
	}
	r := e.do("POST", "/v1/messages", key, send("never"))
	id := r.str("id")
	for i := 0; i < maxAttempts; i++ {
		e.clock = e.clock.Add(maxBackoff + time.Second)
		e.srv.ProcessDue(context.Background())
	}
	g := e.do("GET", "/v1/messages/"+id, key, nil)
	if g.str("status") != "failed" || !strings.Contains(g.str("error"), "gave up after 6 attempts") {
		t.Fatalf("%s", g.raw)
	}
}

// ---- end to end through a real provider and a fake Telegram ----

func TestTelegramEndToEnd(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]any
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botBOT:TOKEN/sendMessage" {
			http.Error(w, `{"ok":false,"description":"Not Found"}`, 404)
			return
		}
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		got = append(got, m)
		mu.Unlock()
		io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	defer fake.Close()

	dbPath := filepath.Join(t.TempDir(), "gw.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tg := provider.NewTelegram("BOT:TOKEN")
	tg.BaseURL = fake.URL
	adminKey, _ := auth.NewKey()
	srv := New(Config{
		Store:          st,
		Auth:           auth.NewAuthenticator(st, auth.HashKey(adminKey), nil),
		Providers:      provider.Registry{"telegram": tg},
		Owner:          map[string][]string{"telegram": {"42"}},
		DefaultChannel: "telegram",
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	hs := httptest.NewServer(srv)
	defer hs.Close()

	body := `{"body":"hello owner","thread_url":"https://t3.example/t/1","idempotency_key":"a"}`
	req, _ := http.NewRequest("POST", hs.URL+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+adminKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 202 || !strings.Contains(string(b), `"status":"sent"`) {
		t.Fatalf("%d %s", res.StatusCode, b)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0]["chat_id"] != "42" ||
		got[0]["text"] != "Message from admin\n\nhello owner\n\nThread: https://t3.example/t/1" {
		t.Fatalf("telegram got %v", got)
	}
}

// ---- health and metrics ----

func TestHealthAndMetrics(t *testing.T) {
	e := newEnv(t)
	if r := e.do("GET", "/healthz", "", nil); r.code != 200 || r.str("status") != "ok" {
		t.Fatalf("healthz %d %s", r.code, r.raw)
	}
	key := e.identity("builder", "agent")
	e.do("POST", "/v1/messages", key, send("hi"))
	e.do("POST", "/v1/messages", key, send("hi", "to", "telegram:9"))
	e.do("GET", "/v1/whoami", "ap_bad", nil)

	r := e.do("GET", "/metrics", "", nil)
	if r.code != 200 {
		t.Fatalf("metrics %d", r.code)
	}
	for _, want := range []string{
		`ap_gateway_http_requests_total{route="POST /v1/messages",code="202"} 1`,
		`ap_gateway_http_requests_total{route="POST /v1/messages",code="403"} 1`,
		`ap_gateway_messages_total{channel="telegram",status="sent"} 1`,
		`ap_gateway_send_attempts_total{channel="telegram",result="ok"} 1`,
		`ap_gateway_auth_failures_total{reason="rejected"} 1`,
		`ap_gateway_grant_required_total 1`,
		`ap_gateway_owner_notifications_total 1`,
		`ap_gateway_messages_queued 1`, // the owner notice, not yet sent
		"# TYPE ap_gateway_messages_queued gauge",
	} {
		if !strings.Contains(r.raw, want) {
			t.Errorf("metrics missing %q\n%s", want, r.raw)
		}
	}
	if r := e.do("GET", "/v1/nope", key, nil); r.code != 404 || r.str("error", "code") != "not_found" {
		t.Errorf("unknown path %d %s", r.code, r.raw)
	}
}

// ---- council round 1 fixes ----

func TestServiceAccountRevokeIsRefused(t *testing.T) {
	e := newEnv(t)
	e.reviewer.tokens["sa-token"] = auth.ServiceAccount{Namespace: "agents", Name: "cluster-main"}
	e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "sa:agents:cluster-main", "to": "telegram:777"})
	r := e.do("DELETE", "/v1/identities/sa:agents:cluster-main", e.adminKey, nil)
	if r.code != 400 || !strings.Contains(r.str("error", "message"), "DELETE /v1/grants") {
		t.Fatalf("sa revoke: %d %s", r.code, r.raw)
	}
	// Nothing changed: the grant still works.
	if r := e.do("POST", "/v1/messages", "sa-token", send("hi", "to", "telegram:777")); r.code != 202 {
		t.Fatalf("grant lost: %d %s", r.code, r.raw)
	}
}

func TestEmailAddressesIgnoreCase(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")
	// The owner's address in any case is still the owner.
	if r := e.do("POST", "/v1/messages", key, send("hi", "to", "email:Owner@Example.com")); r.code != 202 {
		t.Fatalf("owner, other case: %d %s", r.code, r.raw)
	}
	// Grants are stored lowercased and match any case.
	r := e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "builder", "to": "email:Bob@Example.com"})
	if r.code != 201 || r.str("to") != "email:bob@example.com" {
		t.Fatalf("grant: %d %s", r.code, r.raw)
	}
	if r := e.do("POST", "/v1/messages", key, send("hi", "to", "email:BOB@example.com")); r.code != 202 {
		t.Fatalf("granted, other case: %d %s", r.code, r.raw)
	}
	if m := e.mail.messages(); m[len(m)-1].To != "bob@example.com" {
		t.Errorf("sent to %q", m[len(m)-1].To)
	}
	// owner_command carries the normalised address.
	r = e.do("POST", "/v1/messages", key, send("hi", "to", "email:Carol@Example.com"))
	if r.str("error", "owner_command") != "ap grant add builder --channel email --to email:carol@example.com" {
		t.Errorf("owner_command %s", r.raw)
	}
}

func TestGrantRequiredSaysWhetherOwnerWasNotified(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")
	r := e.do("POST", "/v1/messages", key, send("hi", "to", "telegram:555"))
	if !strings.Contains(r.str("error", "message"), "the owner has been notified") ||
		!strings.Contains(r.raw, `"owner_notified":true`) {
		t.Errorf("notified: %s", r.raw)
	}
	// Rate limited: the earlier notice still counts as notified.
	r = e.do("POST", "/v1/messages", key, send("hi", "to", "telegram:555"))
	if !strings.Contains(r.str("error", "message"), "the owner has been notified") ||
		!strings.Contains(r.raw, `"owner_notified":true`) {
		t.Errorf("rate limited: %s", r.raw)
	}
	// No owner channel: say so instead of claiming a notice.
	e.srv.cfg.DefaultChannel = ""
	r = e.do("POST", "/v1/messages", key, send("hi", "to", "telegram:556"))
	if r.code != 403 || !strings.Contains(r.str("error", "message"), "could not notify the owner") ||
		!strings.Contains(r.raw, `"owner_notified":false`) || r.str("error", "owner_command") == "" {
		t.Errorf("not notified: %d %s", r.code, r.raw)
	}
	if notices, _ := e.st.CountQueued(context.Background()); notices != 1 {
		t.Errorf("queued notices %d, want 1", notices)
	}
}

func TestConcurrentSameIdempotencyKey(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")
	const n = 12
	ids := make([]string, n)
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := e.do("POST", "/v1/messages", key, send("once", "idempotency_key", "race"))
			ids[i], codes[i] = r.str("id"), r.code
		}(i)
	}
	wg.Wait()
	for i := range ids {
		if codes[i] != 202 || ids[i] != ids[0] || ids[0] == "" {
			t.Fatalf("request %d: code %d id %q (first id %q)", i, codes[i], ids[i], ids[0])
		}
	}
	if got := len(e.tg.messages()); got != 1 {
		t.Fatalf("sent %d times", got)
	}
}

func TestLeaseExpiryRecoversCrashedSend(t *testing.T) {
	e := newEnv(t)
	// A message whose request crashed mid-send: queued, leased into the future.
	m := store.Message{
		ID: "msg_crashed", Identity: "builder", Channel: "telegram", Recipient: "owner",
		Address: ownerChat, ToOwner: true, Body: "lost?", Status: store.StatusQueued,
		NextAttemptAt: e.clock.Add(sendLease),
	}
	if err := e.st.InsertMessage(context.Background(), m, e.clock); err != nil {
		t.Fatal(err)
	}
	if n := e.srv.ProcessDue(context.Background()); n != 0 {
		t.Fatalf("sent while leased: %d", n)
	}
	e.clock = e.clock.Add(sendLease + time.Second)
	if n := e.srv.ProcessDue(context.Background()); n != 1 {
		t.Fatalf("not recovered: %d", n)
	}
	got, _ := e.st.GetMessage(context.Background(), "msg_crashed")
	if got.Status != store.StatusSent {
		t.Fatalf("status %q", got.Status)
	}
}

func TestShutdownDoesNotAbortInFlightSend(t *testing.T) {
	e := newEnv(t)
	key := e.identity("builder", "agent")
	e.tg.fail = []error{provider.Transientf("telegram: HTTP 502")}
	r := e.do("POST", "/v1/messages", key, send("retry me"))
	e.clock = e.clock.Add(time.Minute)

	ctx, cancel := context.WithCancel(context.Background())
	var sendCtxErr error
	e.tg.onSend = func(sendCtx context.Context) {
		cancel() // SIGTERM arrives while the provider call is in flight
		sendCtxErr = sendCtx.Err()
	}
	e.srv.ProcessDue(ctx)
	if sendCtxErr != nil {
		t.Fatalf("send context cancelled by shutdown: %v", sendCtxErr)
	}
	if g := e.do("GET", "/v1/messages/"+r.str("id"), key, nil); g.str("status") != "sent" {
		t.Fatalf("status after shutdown: %s", g.raw)
	}
	// Once shut down, nothing new is claimed.
	e.tg.onSend = nil
	e.do("POST", "/v1/messages", key, send("x", "to", "telegram:9"))
	if n := e.srv.ProcessDue(ctx); n != 0 {
		t.Fatalf("processed %d after shutdown", n)
	}
}

// ---- council round 2 fixes ----

func TestReplayAfterCrashReportsFailure(t *testing.T) {
	e := newEnv(t)
	builderKey := e.identity("builder", "agent")
	req := messageRequest{Body: "important", IdempotencyKey: "deploy-7"}
	// The first request stored the message and died mid-send: no response.
	m := store.Message{
		ID: "msg_crashed", Identity: "builder", Channel: "telegram", Recipient: "owner",
		Address: ownerChat, ToOwner: true, Body: req.Body, Status: store.StatusQueued,
		NextAttemptAt: e.clock, IdempotencyKey: req.IdempotencyKey, RequestHash: requestHash(req),
	}
	if err := e.st.InsertMessage(context.Background(), m, e.clock); err != nil {
		t.Fatal(err)
	}
	// The background sender takes over and the provider refuses for good.
	e.tg.fail = []error{provider.Permanentf("telegram: HTTP 403: bot was blocked by the user")}
	e.srv.ProcessDue(context.Background())

	r := e.do("POST", "/v1/messages", builderKey, send("important", "idempotency_key", "deploy-7"))
	if r.code != 422 || r.str("error", "code") != "delivery_failed" || !strings.Contains(r.str("error", "message"), "blocked") {
		t.Fatalf("replay of failed message: %d %s", r.code, r.raw)
	}
	if len(e.tg.messages()) != 0 {
		t.Fatal("replay resent the message")
	}
}
