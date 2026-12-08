package web

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"agent-platform/panel/internal/auth"
	"agent-platform/panel/internal/oauthtest"
)

const (
	ownerDID   = "did:plc:ewvi7nxzyoun6zhxrhs64oiz"
	otherDID   = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
	publicHost = "panel.example.com"
	publicURL  = "https://" + publicHost
	sessionKey = "0123456789abcdef0123456789abcdef-test"
)

type publicEnv struct {
	f     *fakes
	world *oauthtest.World
	srv   *Server
	h     http.Handler
}

func newPublic(t *testing.T, allowed, key string) *publicEnv {
	t.Helper()
	f := newFakes(t)
	w := oauthtest.New()
	t.Cleanup(w.Close)
	w.DIDs[ownerDID] = "https://pds.test"
	w.DIDs[otherDID] = "https://pds.test"
	w.PDSAuth["pds.test"] = "https://auth.test"
	w.PDSAuth["pds2.test"] = "https://other-auth.test"
	return newPublicWith(t, f, w, allowed, key)
}

func newPublicWith(t *testing.T, f *fakes, w *oauthtest.World, allowed, key string) *publicEnv {
	t.Helper()
	client := w.Client()
	client.Transport = auth.LimitTransport(client.Transport)
	login, err := auth.NewLogin(auth.LoginConfig{
		PublicURL: publicURL, AllowedDID: allowed, HTTPClient: client, PLCURL: oauthtest.PLCURL,
		Logger: f.config().Logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	cookies, err := auth.NewCookies([]byte(key), allowed, login.Secure, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatal(err)
	}
	cfg := f.config()
	cfg.Login, cfg.Cookies, cfg.PublicURL = login, cookies, publicURL
	cfg.LoginRate = rate.NewLimiter(rate.Inf, 1)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &publicEnv{f: f, world: w, srv: s, h: s.Public()}
}

// browser keeps cookies across requests to the public handler.
type browser struct {
	t       *testing.T
	h       http.Handler
	cookies map[string]*http.Cookie
}

func newBrowser(t *testing.T, h http.Handler) *browser {
	return &browser{t: t, h: h, cookies: map[string]*http.Cookie{}}
}

func (b *browser) do(method, target string, form url.Values, hdr ...string) (*http.Response, string) {
	b.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, target, body)
	r.Host = publicHost
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	for _, c := range b.cookies {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	w := httptest.NewRecorder()
	b.h.ServeHTTP(w, r)
	res := w.Result()
	for _, c := range res.Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	out, _ := io.ReadAll(res.Body)
	return res, string(out)
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (b *browser) csrf(body string) string {
	b.t.Helper()
	m := csrfRe.FindStringSubmatch(body)
	if m == nil {
		b.t.Fatalf("no csrf token in %q", body)
	}
	return m[1]
}

// login runs the whole flow and returns the callback response.
func (b *browser) login(w *oauthtest.World) (*http.Response, string) {
	b.t.Helper()
	_, page := b.do("GET", "/login", nil)
	res, _ := b.do("POST", "/login", url.Values{"csrf": {b.csrf(page)}})
	if res.StatusCode != http.StatusSeeOther {
		b.t.Fatalf("POST /login: %d", res.StatusCode)
	}
	q, err := w.Approve(res.Header.Get("Location"))
	if err != nil {
		b.t.Fatal(err)
	}
	return b.do("GET", auth.CallbackPath+"?"+q.Encode(), nil)
}

// dataMarkers are strings that appear only in panel data, never on the
// login page or in a redirect.
var dataMarkers = []string{"thing", "report-x", "deploy finished", "cluster-main", "sa:services", "GiB", ownerDID}

func TestPublicUnauthenticatedEveryRoute(t *testing.T) {
	e := newPublic(t, ownerDID, sessionKey)
	paths := []string{
		"/", "/services/thing", "/services/nope", "/metrics", "/healthz", "/logout", "/nope",
		"//", "///services/thing", "/./", "/%2e/", "/%2e%2e/", "/login/..", "/login/../", "/login/", "/LOGIN",
		"/login%2f..%2f", "/static/../", "/static/panel.css/..", "/static/panel.css/../../services/thing",
		"/oauth/callback/../../", "/oauth-client-metadata.json/../", "/services/thing?x=/login",
		"/login;/../services/thing", "/services/thing#/login", "/%00", "/\\services\\thing",
	}
	for _, p := range paths {
		for _, m := range []string{"GET", "HEAD", "POST", "PUT", "DELETE", "OPTIONS"} {
			b := newBrowser(t, e.h)
			r := httptest.NewRequest(m, "/", nil)
			r.URL.Path, r.URL.RawQuery = p, ""
			if u, err := url.Parse(p); err == nil {
				r.URL = u
			}
			r.Host = publicHost
			w := httptest.NewRecorder()
			b.h.ServeHTTP(w, r)
			res := w.Result()
			body, _ := io.ReadAll(res.Body)
			allowed := map[string]bool{"/login": true, "/static/panel.css": true}
			if res.StatusCode == 200 && !(allowed[r.URL.Path] && (m == "GET" || m == "HEAD")) {
				t.Errorf("%s %s: 200 without a session", m, p)
			}
			if (m == "GET" || m == "HEAD") && !allowed[r.URL.Path] && r.URL.Path != auth.CallbackPath && r.URL.Path != auth.ClientMetadataPath {
				if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/login" {
					t.Errorf("%s %s: %d %q, want 303 to /login", m, p, res.StatusCode, res.Header.Get("Location"))
				}
			}
			for _, d := range dataMarkers {
				if strings.Contains(string(body), d) {
					t.Errorf("%s %s: body contains %q", m, p, d)
				}
			}
		}
	}
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	if len(e.f.vmQueries) != 0 || len(e.f.vlQueries) != 0 {
		t.Errorf("unauthenticated requests reached the stores: %d %d", len(e.f.vmQueries), len(e.f.vlQueries))
	}
}

// Raw request lines over TCP, so nothing in the test client normalises
// the path.
func TestPublicUnauthenticatedRawRequests(t *testing.T) {
	e := newPublic(t, ownerDID, sessionKey)
	ts := httptest.NewServer(e.h)
	defer ts.Close()
	lines := []string{
		"GET / HTTP/1.1", "GET //services/thing HTTP/1.1", "GET /login/../services/thing HTTP/1.1",
		"GET /static/panel.css/../../ HTTP/1.1", "GET /%2e%2e/%2e%2e/services/thing HTTP/1.1",
		"GET /oauth/callback/..%2f..%2fservices/thing HTTP/1.1", "GET http://" + publicHost + "/services/thing HTTP/1.1",
		"GET http://evil.example/ HTTP/1.1", "GET * HTTP/1.1", "OPTIONS * HTTP/1.1", "GET /metrics HTTP/1.1",
		"GET /services/thing HTTP/1.0", "POST /logout HTTP/1.1",
	}
	for _, line := range lines {
		conn, err := net.Dial("tcp", ts.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "%s\r\nHost: %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", line, publicHost)
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Errorf("%s: %v", line, err)
			conn.Close()
			continue
		}
		body, _ := io.ReadAll(res.Body)
		conn.Close()
		// net/http itself answers "OPTIONS *" with an empty 200; it never
		// reaches the handler.
		if res.StatusCode == 200 && !(line == "OPTIONS * HTTP/1.1" && len(body) == 0) {
			t.Errorf("%s: 200 without a session", line)
		}
		for _, d := range dataMarkers {
			if strings.Contains(string(body), d) {
				t.Errorf("%s: body contains %q", line, d)
			}
		}
	}
	// Wrong Host: refused before anything else, even for the login page.
	b := newBrowser(t, e.h)
	r := httptest.NewRequest("GET", "/login", nil)
	r.Host = "evil.example"
	w := httptest.NewRecorder()
	b.h.ServeHTTP(w, r)
	if w.Code != http.StatusMisdirectedRequest {
		t.Errorf("wrong host: %d", w.Code)
	}
}

func TestPublicLoginAllowedDID(t *testing.T) {
	e := newPublic(t, ownerDID, sessionKey)
	b := newBrowser(t, e.h)

	res, page := b.do("GET", "/login", nil)
	if res.StatusCode != 200 || !strings.Contains(page, "Sign in with Bluesky") {
		t.Fatalf("login page: %d", res.StatusCode)
	}
	checkHTML(t, page)
	if !strings.Contains(res.Header.Get("Content-Security-Policy"), "form-action 'self' https:") {
		t.Errorf("login CSP %q", res.Header.Get("Content-Security-Policy"))
	}
	res, _ = b.do("POST", "/login", url.Values{"csrf": {b.csrf(page)}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /login: %d", res.StatusCode)
	}
	loc, _ := url.Parse(res.Header.Get("Location"))
	if loc.Scheme != "https" || loc.Host != "auth.test" || loc.Path != "/oauth/authorize" ||
		loc.Query().Get("client_id") != publicURL+auth.ClientMetadataPath || loc.Query().Get("request_uri") == "" || len(loc.Query()) != 2 {
		t.Fatalf("redirect to %s", loc)
	}
	if e.world.PARCount != 2 {
		t.Errorf("PAR attempts %d, want 2 (the first gets use_dpop_nonce)", e.world.PARCount)
	}
	lc := b.cookies["__Host-panel_login"]
	if lc == nil || !lc.Secure || !lc.HttpOnly || lc.SameSite != http.SameSiteLaxMode || lc.Path != "/" {
		t.Fatalf("login cookie %+v", lc)
	}
	q, err := e.world.Approve(loc.String())
	if err != nil {
		t.Fatal(err)
	}
	res, _ = b.do("GET", auth.CallbackPath+"?"+q.Encode(), nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("callback: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	sc := b.cookies["__Host-panel_session"]
	if sc == nil || !sc.Secure || !sc.HttpOnly || sc.SameSite != http.SameSiteLaxMode || sc.MaxAge != 12*3600 || sc.Path != "/" || sc.Domain != "" {
		t.Fatalf("session cookie %+v", sc)
	}
	if b.cookies["__Host-panel_login"] != nil {
		t.Error("login cookie not cleared")
	}
	for _, c := range res.Cookies() {
		if strings.Contains(c.Value, "access-secret") || strings.Contains(c.Value, "refresh-secret") {
			t.Error("OAuth token in a cookie")
		}
	}

	res, body := b.do("GET", "/", nil)
	if res.StatusCode != 200 {
		t.Fatalf("overview with session: %d", res.StatusCode)
	}
	checkHTML(t, body)
	mustContain(t, body, `action="/logout"`, "Sign out", ">thing<", "report-x")
	if res.Header.Get("Strict-Transport-Security") == "" {
		t.Error("no HSTS on the public listener")
	}
	if res, _ := b.do("GET", "/services/thing", nil); res.StatusCode != 200 {
		t.Errorf("detail with session: %d", res.StatusCode)
	}
	if res, _ := b.do("GET", "/login", nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("login page while signed in: %d", res.StatusCode)
	}
	if res, _ := b.do("GET", "/metrics", nil); res.StatusCode != 404 {
		t.Errorf("/metrics on the public listener: %d", res.StatusCode)
	}
	if res, _ := b.do("POST", "/", nil); res.StatusCode != 405 {
		t.Errorf("POST / with session: %d", res.StatusCode)
	}

	// The OAuth tokens are revoked, not kept.
	deadline := time.Now().Add(3 * time.Second)
	for {
		e.world.Lock()
		n := len(e.world.Revoked)
		e.world.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("revoked %d tokens, want 2", n)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The same callback cannot be replayed, even with a fresh binding.
	b2 := newBrowser(t, e.h)
	b2.cookies["__Host-panel_login"] = lc
	if res, _ := b2.do("GET", auth.CallbackPath+"?"+q.Encode(), nil); res.StatusCode != http.StatusForbidden || b2.cookies["__Host-panel_session"] != nil {
		t.Errorf("replayed callback: %d", res.StatusCode)
	}

	// Logout: needs the form token, then the session is dead even if the
	// cookie is presented again.
	stolen := *b.cookies["__Host-panel_session"]
	if res, _ := b.do("POST", "/logout", url.Values{"csrf": {"wrong"}}); res.StatusCode != http.StatusForbidden {
		t.Errorf("logout without token: %d", res.StatusCode)
	}
	if res, _ := b.do("POST", "/logout", url.Values{"csrf": {b.csrf(body)}}, "Origin", "https://evil.example", "Sec-Fetch-Site", "cross-site"); res.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site logout: %d", res.StatusCode)
	}
	res, _ = b.do("POST", "/logout", url.Values{"csrf": {b.csrf(body)}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/login" {
		t.Fatalf("logout: %d", res.StatusCode)
	}
	b.cookies["__Host-panel_session"] = &stolen
	if res, _ := b.do("GET", "/", nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("session after logout: %d", res.StatusCode)
	}
}

func TestPublicLoginOtherDID(t *testing.T) {
	e := newPublic(t, ownerDID, sessionKey)
	// The authorization server vouches for a different account than the
	// one the flow started with.
	e.world.Sub = otherDID
	b := newBrowser(t, e.h)
	res, body := b.login(e.world)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("callback: %d", res.StatusCode)
	}
	mustContain(t, body, "Sign-in failed")
	if b.cookies["__Host-panel_session"] != nil {
		t.Fatal("session issued for another DID")
	}
	if res, _ := b.do("GET", "/", nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("overview after failed login: %d", res.StatusCode)
	}
}

func TestPublicLoginAuthServerNotTheDIDs(t *testing.T) {
	// Between the start and the callback the DID moves to a PDS served by
	// another authorization server: the server that issued the token no
	// longer speaks for the DID, so the login is refused.
	e := newPublic(t, ownerDID, sessionKey)
	b := newBrowser(t, e.h)
	_, page := b.do("GET", "/login", nil)
	res, _ := b.do("POST", "/login", url.Values{"csrf": {b.csrf(page)}})
	q, err := e.world.Approve(res.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	e.world.Lock()
	e.world.DIDs[ownerDID] = "https://pds2.test"
	e.world.Unlock()
	res, _ = b.do("GET", auth.CallbackPath+"?"+q.Encode(), nil)
	if res.StatusCode != http.StatusForbidden || b.cookies["__Host-panel_session"] != nil {
		t.Fatalf("callback: %d", res.StatusCode)
	}

	// And a callback whose iss is not the server the flow started with.
	b = newBrowser(t, e.h)
	e.world.Lock()
	e.world.DIDs[ownerDID] = "https://pds.test"
	e.world.Unlock()
	_, page = b.do("GET", "/login", nil)
	res, _ = b.do("POST", "/login", url.Values{"csrf": {b.csrf(page)}})
	q, _ = e.world.Approve(res.Header.Get("Location"))
	q.Set("iss", "https://other-auth.test")
	if res, _ := b.do("GET", auth.CallbackPath+"?"+q.Encode(), nil); res.StatusCode != http.StatusForbidden || b.cookies["__Host-panel_session"] != nil {
		t.Fatalf("callback with foreign iss: %d", res.StatusCode)
	}
}

func TestPublicSessionAfterAllowedDIDChanges(t *testing.T) {
	e := newPublic(t, ownerDID, sessionKey)
	b := newBrowser(t, e.h)
	if res, _ := b.login(e.world); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("login: %d", res.StatusCode)
	}
	session := b.cookies["__Host-panel_session"]

	// Same session key, PANEL_ALLOWED_DID changed: the old cookie is dead.
	e2 := newPublicWith(t, e.f, e.world, otherDID, sessionKey)
	b2 := newBrowser(t, e2.h)
	b2.cookies[session.Name] = session
	if res, body := b2.do("GET", "/", nil); res.StatusCode != http.StatusSeeOther || strings.Contains(body, "thing") {
		t.Errorf("old session after the DID changed: %d", res.StatusCode)
	}
	// Changed back: valid again (it was the DID, not a restart, that
	// invalidated it).
	e3 := newPublicWith(t, e.f, e.world, ownerDID, sessionKey)
	b3 := newBrowser(t, e3.h)
	b3.cookies[session.Name] = session
	if res, _ := b3.do("GET", "/", nil); res.StatusCode != 200 {
		t.Errorf("session with the original DID: %d", res.StatusCode)
	}
	// Session key rotated: dead.
	e4 := newPublicWith(t, e.f, e.world, ownerDID, sessionKey+"-rotated")
	b4 := newBrowser(t, e4.h)
	b4.cookies[session.Name] = session
	if res, _ := b4.do("GET", "/", nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("session after key rotation: %d", res.StatusCode)
	}
	// And the new allowed DID can log in on the new server.
	if res, _ := b2.login(e.world); res.StatusCode != http.StatusSeeOther || b2.cookies["__Host-panel_session"] == nil {
		t.Errorf("login by the newly allowed DID: %d", res.StatusCode)
	}
}

func TestPublicLoginCSRFAndBinding(t *testing.T) {
	e := newPublic(t, ownerDID, sessionKey)
	b := newBrowser(t, e.h)
	_, page := b.do("GET", "/login", nil)
	tok := b.csrf(page)

	if res, _ := b.do("POST", "/login", url.Values{}); res.StatusCode != http.StatusForbidden {
		t.Errorf("no token: %d", res.StatusCode)
	}
	if res, _ := b.do("POST", "/login", url.Values{"csrf": {tok}}, "Origin", "https://evil.example", "Sec-Fetch-Site", "cross-site"); res.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site: %d", res.StatusCode)
	}
	other := newBrowser(t, e.h)
	if res, _ := other.do("POST", "/login", url.Values{"csrf": {tok}}); res.StatusCode != http.StatusForbidden {
		t.Errorf("token without its cookie: %d", res.StatusCode)
	}
	if e.world.PARCount != 0 {
		t.Errorf("refused requests reached the authorization server")
	}

	// A callback in a browser that did not start the login (login CSRF).
	res, _ := b.do("POST", "/login", url.Values{"csrf": {tok}})
	q, _ := e.world.Approve(res.Header.Get("Location"))
	victim := newBrowser(t, e.h)
	if res, body := victim.do("GET", auth.CallbackPath+"?"+q.Encode(), nil); res.StatusCode != http.StatusForbidden || !strings.Contains(body, "not started from this browser") {
		t.Errorf("unbound callback: %d", res.StatusCode)
	}
	if victim.cookies["__Host-panel_session"] != nil {
		t.Error("session issued to an unbound callback")
	}
	// An error from the authorization server (user denied).
	_, page = b.do("GET", "/login", nil)
	res, _ = b.do("POST", "/login", url.Values{"csrf": {b.csrf(page)}})
	q, _ = e.world.Approve(res.Header.Get("Location"))
	deny := url.Values{"state": {q.Get("state")}, "iss": {q.Get("iss")}, "error": {"access_denied"}, "error_description": {"<script>x</script>"}}
	res, body := b.do("GET", auth.CallbackPath+"?"+deny.Encode(), nil)
	if res.StatusCode != http.StatusForbidden || strings.Contains(body, "<script>x") || b.cookies["__Host-panel_session"] != nil {
		t.Errorf("denied: %d", res.StatusCode)
	}
}

func TestPublicLoginRateLimit(t *testing.T) {
	e := newPublic(t, ownerDID, sessionKey)
	e.srv.limiter = rate.NewLimiter(rate.Every(time.Hour), 2)
	b := newBrowser(t, e.h)
	_, page := b.do("GET", "/login", nil)
	tok := b.csrf(page)
	codes := []int{}
	for range 4 {
		res, _ := b.do("POST", "/login", url.Values{"csrf": {tok}})
		codes = append(codes, res.StatusCode)
	}
	if codes[0] != 303 || codes[1] != 303 || codes[2] != 429 || codes[3] != 429 {
		t.Errorf("codes %v", codes)
	}
	if res, _ := b.do("GET", auth.CallbackPath+"?state=x&code=y&iss=z", nil); res.StatusCode != 429 {
		t.Errorf("callback over the limit: %d", res.StatusCode)
	}
}

func TestPublicClientMetadata(t *testing.T) {
	e := newPublic(t, ownerDID, sessionKey)
	b := newBrowser(t, e.h)
	res, body := b.do("GET", auth.ClientMetadataPath, nil)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	var md map[string]any
	if err := json.Unmarshal([]byte(body), &md); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"client_id": publicURL + auth.ClientMetadataPath, "application_type": "web", "scope": "atproto",
		"dpop_bound_access_tokens": true, "token_endpoint_auth_method": "none", "client_uri": publicURL,
	}
	for k, v := range want {
		if md[k] != v {
			t.Errorf("%s = %v, want %v", k, md[k], v)
		}
	}
	if ru, _ := md["redirect_uris"].([]any); len(ru) != 1 || ru[0] != publicURL+auth.CallbackPath {
		t.Errorf("redirect_uris %v", md["redirect_uris"])
	}
	if res, _ := b.do("POST", auth.ClientMetadataPath, nil); res.StatusCode == 200 {
		t.Error("POST to metadata")
	}
}
