package auth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"agent-platform/panel/internal/oauthtest"
)

const (
	did   = "did:plc:ewvi7nxzyoun6zhxrhs64oiz"
	other = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
	key   = "0123456789abcdef0123456789abcdef"
)

func issue(t *testing.T, c *Cookies) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	if err := c.Issue(w, did); err != nil {
		t.Fatal(err)
	}
	return w.Result().Cookies()[0]
}

func withCookie(ck *http.Cookie) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
	return r
}

func TestCookies(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	c, err := NewCookies([]byte(key), did, true, clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewCookies([]byte("short"), did, true, clock); err == nil {
		t.Error("short key accepted")
	}
	if err := c.Issue(httptest.NewRecorder(), other); err == nil {
		t.Error("issued a session for another DID")
	}
	ck := issue(t, c)
	if ck.Name != "__Host-panel_session" || !ck.Secure || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie %+v", ck)
	}
	s, ok := c.Current(withCookie(ck))
	if !ok || s.DID != did {
		t.Fatal("fresh session rejected")
	}

	// Tampering with any byte fails.
	for i := range ck.Value {
		v := []byte(ck.Value)
		v[i] ^= 1
		if _, ok := c.Current(withCookie(&http.Cookie{Name: ck.Name, Value: string(v)})); ok {
			t.Fatalf("tampered byte %d accepted", i)
		}
	}
	for _, v := range []string{"", ".", "a.b", ck.Value + "x", strings.Split(ck.Value, ".")[0]} {
		if _, ok := c.Current(withCookie(&http.Cookie{Name: ck.Name, Value: v})); ok {
			t.Errorf("value %q accepted", v)
		}
	}
	// Non-prefixed name is not read in secure mode.
	if _, ok := c.Current(withCookie(&http.Cookie{Name: "panel_session", Value: ck.Value})); ok {
		t.Error("cookie without __Host- prefix accepted")
	}
	// Other DID or other key: rejected.
	c2, _ := NewCookies([]byte(key), other, true, clock)
	if _, ok := c2.Current(withCookie(ck)); ok {
		t.Error("session accepted after the allowed DID changed")
	}
	c3, _ := NewCookies([]byte(key+"x"), did, true, clock)
	if _, ok := c3.Current(withCookie(ck)); ok {
		t.Error("session accepted with another key")
	}
	// Expiry at 12 hours.
	now = now.Add(SessionTTL - time.Second)
	if _, ok := c.Current(withCookie(ck)); !ok {
		t.Error("session expired early")
	}
	now = now.Add(time.Second)
	if _, ok := c.Current(withCookie(ck)); ok {
		t.Error("session valid after 12 hours")
	}
	// Logout revokes.
	ck = issue(t, c)
	s, _ = c.Current(withCookie(ck))
	if !c.CheckLogoutToken(s, c.LogoutToken(s)) || c.CheckLogoutToken(s, "x") {
		t.Error("logout token")
	}
	c.Logout(httptest.NewRecorder(), s)
	if _, ok := c.Current(withCookie(ck)); ok {
		t.Error("session valid after logout")
	}
}

func TestLoginCSRFAndBinding(t *testing.T) {
	c, _ := NewCookies([]byte(key), did, false, nil)
	w := httptest.NewRecorder()
	tok := c.LoginCSRF(w, httptest.NewRequest("GET", "/login", nil))
	ck := w.Result().Cookies()[0]
	if ck.Name != "panel_csrf" || ck.Secure {
		t.Fatalf("loopback cookie %+v", ck)
	}
	if !c.CheckLoginCSRF(withCookie(ck), tok) {
		t.Error("valid token rejected")
	}
	if c.CheckLoginCSRF(httptest.NewRequest("POST", "/", nil), tok) || c.CheckLoginCSRF(withCookie(ck), "") {
		t.Error("token accepted without its cookie or empty")
	}
	w = httptest.NewRecorder()
	c.BindLogin(w, "state-1")
	lc := w.Result().Cookies()[0]
	if !c.CheckLogin(withCookie(lc), "state-1") || c.CheckLogin(withCookie(lc), "state-2") || c.CheckLogin(withCookie(lc), "") {
		t.Error("login binding")
	}
}

func TestParsePublicURL(t *testing.T) {
	good := map[string]bool{
		"https://panel.example.com": false, "https://Panel.Example.com/": false,
		"http://127.0.0.1:8081": true, "http://[::1]:8081": true,
	}
	for in, loop := range good {
		if _, l, err := ParsePublicURL(in); err != nil || l != loop {
			t.Errorf("%s: %v %v", in, l, err)
		}
	}
	for _, in := range []string{"", "panel.example.com", "http://panel.example.com", "https://panel.example.com:8443",
		"https://panel.example.com/sub", "https://u@panel.example.com", "https://panel.example.com?x", "http://localhost:8081", "http://127.0.0.1", "http://10.0.0.1:8081"} {
		if _, _, err := ParsePublicURL(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestNewLogin(t *testing.T) {
	for _, d := range []string{"", "alice.bsky.social", "did:key:z6Mk", "did:plc:"} {
		if _, err := NewLogin(LoginConfig{PublicURL: "https://p.example", AllowedDID: d}); err == nil {
			t.Errorf("DID %q accepted", d)
		}
	}
	l, err := NewLogin(LoginConfig{PublicURL: "http://127.0.0.1:8081", AllowedDID: did})
	if err != nil {
		t.Fatal(err)
	}
	if l.Secure || l.ClientMetadata() != nil || !strings.HasPrefix(l.app.Config.ClientID, "http://localhost?") {
		t.Errorf("loopback mode: secure=%v client_id=%s", l.Secure, l.app.Config.ClientID)
	}
	q, _ := url.ParseQuery(strings.TrimPrefix(l.app.Config.ClientID, "http://localhost?"))
	if q.Get("redirect_uri") != "http://127.0.0.1:8081/oauth/callback" || q.Get("scope") != "atproto" {
		t.Errorf("localhost client_id %s", l.app.Config.ClientID)
	}
}

// Finish's own checks, past indigo's: the authorization server must still
// be the one the DID's PDS names.
func TestStartUsesTheDIDsAuthServer(t *testing.T) {
	w := oauthtest.New()
	defer w.Close()
	w.DIDs[did] = "https://pds.test"
	w.PDSAuth["pds.test"] = "https://auth.test"
	l, err := NewLogin(LoginConfig{PublicURL: "https://p.example", AllowedDID: did, HTTPClient: w.Client(), PLCURL: oauthtest.PLCURL})
	if err != nil {
		t.Fatal(err)
	}
	redirect, state, err := l.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(redirect, "https://auth.test/oauth/authorize?") || state == "" {
		t.Fatalf("redirect %s", redirect)
	}
	q, err := w.Approve(redirect)
	if err != nil {
		t.Fatal(err)
	}
	got, err := l.Finish(t.Context(), q)
	if err != nil || got != did {
		t.Fatalf("Finish: %q %v", got, err)
	}
	// Second use of the same state fails.
	if _, err := l.Finish(t.Context(), q); err == nil {
		t.Error("state reused")
	}

	// A DID whose document names no PDS cannot start a login.
	w.Lock()
	w.DIDs[did] = ""
	w.Unlock()
	if _, _, err := l.Start(t.Context()); err == nil {
		t.Error("started without a PDS")
	}
	// A PDS on a private address is refused by the default client.
	l2, _ := NewLogin(LoginConfig{PublicURL: "https://p.example", AllowedDID: did, PLCURL: w.Server.URL})
	if _, _, err := l2.Start(t.Context()); err == nil {
		t.Error("the default client reached a loopback address")
	}
}

func TestLimitTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := maxOAuthBody
		if r.URL.Path == "/big" {
			n++
		}
		w.Write([]byte(strings.Repeat("a", n)))
	}))
	defer srv.Close()
	c := &http.Client{Transport: LimitTransport(http.DefaultTransport)}
	for path, wantErr := range map[string]bool{"/ok": false, "/big": true} {
		res, err := c.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.ReadAll(res.Body)
		res.Body.Close()
		if (err != nil) != wantErr {
			t.Errorf("%s: err=%v", path, err)
		}
	}
}
