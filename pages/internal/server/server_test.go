package server

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-platform/pages/internal/s3"
)

// ---- fake bucket ----

type fakeStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	keys    []string // every key requested, in order
	fail    error    // returned for every call when set
	block   chan struct{}
	onList  func(prefix string) // called after each listing is taken
}

func newFakeStore() *fakeStore { return &fakeStore{objects: map[string][]byte{}} }

func (f *fakeStore) put(key, body string) {
	f.mu.Lock()
	f.objects[key] = []byte(body)
	f.mu.Unlock()
}

func (f *fakeStore) del(prefix string) {
	f.mu.Lock()
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			delete(f.objects, k)
		}
	}
	f.mu.Unlock()
}

// publish writes files under a generation, then switches current.json, as
// the gateway does.
func (f *fakeStore) publish(name, gen string, expires *time.Time, files map[string]string) {
	for p, body := range files {
		f.put("sites/"+name+"/"+gen+"/"+p, body)
	}
	b, _ := json.Marshal(map[string]any{"generation": gen, "expires_at": expires,
		"published_at": time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	f.put("sites/"+name+"/current.json", string(b))
}

func (f *fakeStore) lookup(key string) ([]byte, error) {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = append(f.keys, key)
	if f.fail != nil {
		return nil, f.fail
	}
	b, ok := f.objects[key]
	if !ok {
		return nil, s3.ErrNotFound
	}
	return b, nil
}

func etagOf(b []byte) string {
	sum := md5.Sum(b)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func (f *fakeStore) Get(ctx context.Context, key string, opt s3.GetOptions) (*s3.Object, error) {
	b, err := f.lookup(key)
	if err != nil {
		return nil, err
	}
	obj := &s3.Object{Size: int64(len(b)), ETag: etagOf(b), LastModified: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	if opt.IfNoneMatch != "" && opt.IfNoneMatch == obj.ETag {
		obj.NotModified = true
		return obj, nil
	}
	obj.Body = io.NopCloser(strings.NewReader(string(b)))
	return obj, nil
}

func (f *fakeStore) Head(ctx context.Context, key string) (*s3.Object, error) {
	b, err := f.lookup(key)
	if err != nil {
		return nil, err
	}
	return &s3.Object{Size: int64(len(b)), ETag: etagOf(b)}, nil
}

func (f *fakeStore) List(ctx context.Context, prefix string) ([]s3.ListedObject, error) {
	f.mu.Lock()
	var out []s3.ListedObject
	for k, b := range f.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, s3.ListedObject{Key: k, Size: int64(len(b)), LastModified: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
		}
	}
	err := f.fail
	f.mu.Unlock()
	slices.SortFunc(out, func(a, b s3.ListedObject) int { return strings.Compare(a.Key, b.Key) })
	if f.onList != nil {
		f.onList(prefix)
	}
	return out, err
}

func (f *fakeStore) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.keys...)
}

func (f *fakeStore) count(key string) int {
	n := 0
	for _, k := range f.requested() {
		if k == key {
			n++
		}
	}
	return n
}

// ---- harness ----

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type harness struct {
	t     *testing.T
	store *fakeStore
	clock *clock
	srv   *Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, store: newFakeStore(), clock: &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}}
	h.srv = New(Config{
		Store:  h.store,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    h.clock.now,
	})
	return h
}

// do sends target to the handler as-is: httptest.NewRequest parses it
// without cleaning, so dot segments and double slashes reach the server.
func (h *harness) do(method, target string, hdr ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.srv.ServeHTTP(w, r)
	return w
}

func (h *harness) expectBody(target string, code int, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	w := h.do("GET", target)
	if w.Code != code || (body != "" && w.Body.String() != body) {
		h.t.Fatalf("GET %s = %d %q, want %d %q", target, w.Code, w.Body.String(), code, body)
	}
	return w
}

func ptr(t time.Time) *time.Time { return &t }

// ---- tests ----

func TestNormalPage(t *testing.T) {
	h := newHarness(t)
	exp := h.clock.now().Add(30 * 24 * time.Hour)
	h.store.publish("report", "g1", &exp, map[string]string{
		"index.html":          "<h1>hi</h1>",
		"style.css":           "body{}",
		"app.js":              "1",
		"data/x.json":         "{}",
		"img/logo.PNG":        "png",
		"docs/index.html":     "docs",
		"blob.bin":            "raw",
		"notes/readme.md":     "# md",
		"with space/a b.html": "spaced",
	})

	w := h.expectBody("/report/", 200, "<h1>hi</h1>")
	hd := w.Header()
	if hd.Get("Content-Type") != "text/html; charset=utf-8" || hd.Get("X-Content-Type-Options") != "nosniff" ||
		hd.Get("Cache-Control") != "no-cache" || hd.Get("ETag") != etagOf([]byte("<h1>hi</h1>")) ||
		hd.Get("Content-Length") != "11" || hd.Get("Last-Modified") == "" {
		t.Fatalf("headers: %v", hd)
	}
	h.expectBody("/report/index.html", 200, "<h1>hi</h1>")
	h.expectBody("/report/docs/", 200, "docs")
	h.expectBody("/report/with%20space/a%20b.html", 200, "spaced")

	types := map[string]string{
		"/report/style.css":       "text/css; charset=utf-8",
		"/report/app.js":          "text/javascript; charset=utf-8",
		"/report/data/x.json":     "application/json",
		"/report/img/logo.PNG":    "image/png",
		"/report/blob.bin":        "application/octet-stream",
		"/report/notes/readme.md": "text/plain; charset=utf-8",
	}
	for target, ct := range types {
		if got := h.do("GET", target).Header().Get("Content-Type"); got != ct {
			t.Errorf("%s Content-Type = %q, want %q", target, got, ct)
		}
	}
}

func TestRedirects(t *testing.T) {
	h := newHarness(t)
	h.store.publish("report", "g1", nil, map[string]string{"index.html": "i", "docs/index.html": "d"})

	cases := map[string]string{
		"/report":        "/report/",
		"/report?x=1&y":  "/report/?x=1&y",
		"/report/docs":   "/report/docs/",
		"/report/docs?q": "/report/docs/?q",
	}
	for target, loc := range cases {
		w := h.do("GET", target)
		if w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != loc {
			t.Errorf("GET %s = %d Location %q, want 301 %q", target, w.Code, w.Header().Get("Location"), loc)
		}
	}
	// Redirecting /<name> does not depend on the page existing.
	if w := h.do("GET", "/nope"); w.Code != 301 {
		t.Errorf("GET /nope = %d", w.Code)
	}
	// Not a directory: plain 404.
	h.expectBody("/report/missing", 404, "")
}

func TestHead(t *testing.T) {
	h := newHarness(t)
	h.store.publish("p", "g1", nil, map[string]string{"index.html": "hello"})
	w := h.do("HEAD", "/p/")
	if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != "5" ||
		w.Header().Get("ETag") != etagOf([]byte("hello")) || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("HEAD = %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	if w := h.do("HEAD", "/p/missing.css"); w.Code != 404 {
		t.Fatalf("HEAD missing = %d", w.Code)
	}
	if w := h.do("POST", "/p/"); w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST = %d %v", w.Code, w.Header())
	}
}

func TestConditionalGet(t *testing.T) {
	h := newHarness(t)
	h.store.publish("p", "g1", nil, map[string]string{"index.html": "hello"})
	etag := h.do("GET", "/p/").Header().Get("ETag")

	for _, inm := range []string{etag, `"other", ` + etag, "W/" + etag, "*"} {
		w := h.do("GET", "/p/", "If-None-Match", inm)
		if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != etag {
			t.Errorf("If-None-Match %s: %d %q", inm, w.Code, w.Body.String())
		}
	}
	if w := h.do("HEAD", "/p/", "If-None-Match", etag); w.Code != 304 {
		t.Errorf("HEAD conditional = %d", w.Code)
	}
	if w := h.do("GET", "/p/", "If-None-Match", `"stale"`); w.Code != 200 {
		t.Errorf("stale etag = %d", w.Code)
	}
}

func TestRepublishVisible(t *testing.T) {
	h := newHarness(t)
	h.store.publish("p", "g1", nil, map[string]string{"index.html": "v1", "keep.css": "a"})
	w1 := h.expectBody("/p/", 200, "v1")

	h.store.publish("p", "g2", nil, map[string]string{"index.html": "v2", "keep.css": "a"})
	// Within the cache window the old generation may still be served...
	h.clock.advance(2 * time.Second)
	h.expectBody("/p/", 200, "v1")
	// ...but never past 5 seconds.
	h.clock.advance(3 * time.Second)
	w2 := h.expectBody("/p/", 200, "v2")
	if w1.Header().Get("ETag") == w2.Header().Get("ETag") {
		t.Fatal("ETag did not change across a republish with new content")
	}
	// A client revalidating with the old ETag gets the new page.
	if w := h.do("GET", "/p/", "If-None-Match", w1.Header().Get("ETag")); w.Code != 200 || w.Body.String() != "v2" {
		t.Fatalf("revalidate = %d %q", w.Code, w.Body.String())
	}
}

// The gateway deletes old generations right after switching. A cached
// current.json pointing at a deleted generation must not cause 404s.
func TestRepublishWithOldGenerationDeleted(t *testing.T) {
	h := newHarness(t)
	h.store.publish("p", "g1", nil, map[string]string{"index.html": "v1"})
	h.expectBody("/p/", 200, "v1")

	h.store.publish("p", "g2", nil, map[string]string{"index.html": "v2"})
	h.store.del("sites/p/g1/")
	h.clock.advance(time.Second)
	h.expectBody("/p/", 200, "v2")
	h.expectBody("/p/", 200, "v2") // now from the refreshed cache entry
	if n := h.store.count("sites/p/current.json"); n != 2 {
		t.Fatalf("current.json fetched %d times, want 2", n)
	}
}

func TestExpiredPage(t *testing.T) {
	h := newHarness(t)
	h.store.publish("old", "g1", ptr(h.clock.now().Add(-time.Minute)), map[string]string{"index.html": "x"})
	h.expectBody("/old/", 404, "404 not found\n")
	h.expectBody("/old/index.html", 404, "")

	// Expiry is checked on every request, not only when current.json is
	// fetched: a page cached while live stops being served at expires_at.
	h.store.publish("soon", "g1", ptr(h.clock.now().Add(time.Second)), map[string]string{"index.html": "x"})
	h.expectBody("/soon/", 200, "x")
	h.clock.advance(time.Second)
	h.expectBody("/soon/", 404, "")
	if w := h.do("HEAD", "/soon/"); w.Code != 404 {
		t.Fatalf("HEAD expired = %d", w.Code)
	}
}

func TestPinnedPage(t *testing.T) {
	h := newHarness(t)
	h.store.publish("pinned", "g1", nil, map[string]string{"index.html": "forever"})
	h.expectBody("/pinned/", 200, "forever")
	h.clock.advance(10 * 365 * 24 * time.Hour)
	h.expectBody("/pinned/", 200, "forever")
}

func TestMissing(t *testing.T) {
	h := newHarness(t)
	h.store.publish("p", "g1", nil, map[string]string{"a.html": "a"}) // no index.html
	for _, target := range []string{"/p/", "/p/nope.css", "/p/sub/", "/nosuchpage/", "/nosuchpage/x.html", "/"} {
		h.expectBody(target, 404, "")
	}
	// A page whose current.json points at a generation with no files.
	h.store.put("sites/ghost/current.json", `{"generation":"g9","expires_at":null}`)
	h.expectBody("/ghost/", 404, "")
}

func TestBadCurrentJSON(t *testing.T) {
	h := newHarness(t)
	h.store.put("sites/a/current.json", `not json`)
	h.store.put("sites/b/current.json", `{"generation":"../b2","expires_at":null}`)
	h.store.put("sites/c/current.json", `{"generation":"","expires_at":null}`)
	h.store.put("sites/b2/x/index.html", "leak")
	for _, target := range []string{"/a/", "/b/", "/c/"} {
		h.expectBody(target, 500, "")
	}
	for _, k := range h.store.requested() {
		if !strings.HasSuffix(k, "/current.json") {
			t.Fatalf("requested %q after an invalid current.json", k)
		}
	}
}

func TestStorageError(t *testing.T) {
	h := newHarness(t)
	h.store.fail = errors.New("connection refused")
	h.expectBody("/p/", 503, "")
	h.store.fail = nil
	h.store.publish("p", "g1", nil, map[string]string{"index.html": "ok"})
	// Errors are not cached.
	h.expectBody("/p/", 200, "ok")
}

func TestCurrentCached(t *testing.T) {
	h := newHarness(t)
	h.store.publish("p", "g1", nil, map[string]string{"index.html": "x", "a.css": "y"})
	for range 5 {
		h.expectBody("/p/", 200, "x")
		h.expectBody("/p/a.css", 200, "y")
	}
	if n := h.store.count("sites/p/current.json"); n != 1 {
		t.Fatalf("current.json fetched %d times within the TTL, want 1", n)
	}
	// Missing pages are cached too.
	for range 5 {
		h.expectBody("/absent/", 404, "")
	}
	if n := h.store.count("sites/absent/current.json"); n != 1 {
		t.Fatalf("absent current.json fetched %d times, want 1", n)
	}
	h.clock.advance(5 * time.Second)
	h.expectBody("/p/", 200, "x")
	if n := h.store.count("sites/p/current.json"); n != 2 {
		t.Fatalf("current.json fetched %d times after the TTL, want 2", n)
	}
}

func TestConcurrentLookupsCoalesce(t *testing.T) {
	h := newHarness(t)
	h.store.publish("p", "g1", nil, map[string]string{"index.html": "x"})
	h.store.block = make(chan struct{})
	var wg sync.WaitGroup
	codes := make(chan int, 20)
	for range 20 {
		wg.Go(func() { codes <- h.do("GET", "/p/").Code })
	}
	time.Sleep(50 * time.Millisecond)
	close(h.store.block)
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != 200 {
			t.Fatalf("code %d", c)
		}
	}
	if n := h.store.count("sites/p/current.json"); n != 1 {
		t.Fatalf("current.json fetched %d times by concurrent requests, want 1", n)
	}
}

func TestCacheBounded(t *testing.T) {
	h := newHarness(t)
	h.srv.cache.maxEntries = 10
	for i := range 50 {
		h.expectBody(fmt.Sprintf("/n%d/", i), 404, "")
	}
	if n := len(h.srv.cache.entries); n > 10 {
		t.Fatalf("cache has %d entries, max 10", n)
	}
	h.clock.advance(5 * time.Second)
	h.expectBody("/fresh/", 404, "")
	if n := len(h.srv.cache.entries); n != 1 {
		t.Fatalf("stale entries not swept: %d", n)
	}
}

// traversalTargets are request paths that try to leave
// sites/<name>/<generation>/ or use names that are not page names.
var traversalTargets = []string{
	"/site/../other/g1/secret.html",
	"/site/../../secret.txt",
	"/site/g1/../../other/current.json",
	"/site/%2e%2e/other/g1/secret.html",
	"/site/%2E%2E/%2E%2E/secret.txt",
	"/site/%2e%2e%2fother%2fg1%2fsecret.html",
	"/site/..%2f..%2fsecret.txt",
	"/site/a/%2e%2e/%2e%2e/%2e%2e/secret.txt",
	"/site/.%2e/other/g1/secret.html",
	"/site/./index.html",
	"/site/%2e/index.html",
	"/site//index.html",
	"/site//../secret.txt",
	"/site/a//b.html",
	"/site/%2F%2Fsecret.txt",
	"/site/..",
	"/site/..%5c..%5csecret.txt",
	"/site/..\\..\\secret.txt",
	"/site/%00",
	"/site/index.html%00.png",
	"/site/%0d%0aSet-Cookie:x",
	"/site/%ff%fe.html",
	"/site%2f..%2fother/g1/secret.html",
	"/..%2fother/g1/secret.html",
	"/../other/g1/secret.html",
	"//other/g1/secret.html",
	"//site/index.html",
	"/./site/index.html",
	"/%2e%2e/secret.txt",
	"/SITE/index.html",
	"/Site/",
	"/-site/",
	"/site.com/",
	"/site_1/",
	"/sité/",
	"/" + strings.Repeat("a", 64) + "/",
	"/healthz/",
	"/metrics/",
	"/current.json",
	"/site/current.json/../index.html",
	"/sites/site/g1/index.html",
	"/\\evil.example/",
	"/%5cevil.example/",
	"/site/" + strings.Repeat("a/", 600) + "x.html",
}

func traversalHarness(t *testing.T) *harness {
	h := newHarness(t)
	h.store.publish("site", "g1", nil, map[string]string{"index.html": "site"})
	h.store.publish("other", "g1", nil, map[string]string{"secret.html": "OTHER-SECRET"})
	h.store.put("secret.txt", "ROOT-SECRET")
	h.store.put("sites/secret.txt", "SITES-SECRET")
	return h
}

// checkKeys fails if any key outside a page's current.json or its current
// generation's directory was requested.
func checkKeys(t *testing.T, h *harness, target string) {
	t.Helper()
	for _, k := range h.store.requested() {
		n, isCurrent := strings.CutSuffix(strings.TrimPrefix(k, "sites/"), "/current.json")
		ok := (strings.HasPrefix(k, "sites/") && isCurrent && validName(n)) ||
			(strings.HasPrefix(k, "sites/site/g1/") && !strings.Contains(k[len("sites/site/g1/"):], "..")) ||
			(strings.HasPrefix(k, "sites/other/g1/") && !strings.Contains(k[len("sites/other/g1/"):], ".."))
		if !ok {
			t.Errorf("%s: requested key %q", target, k)
		}
	}
}

func TestTraversal(t *testing.T) {
	for _, target := range traversalTargets {
		h := traversalHarness(t)
		w := h.do("GET", target)
		body := w.Body.String()
		if strings.Contains(body, "SECRET") {
			t.Errorf("GET %s leaked: %d %q", target, w.Code, body)
		}
		if w.Code != 404 {
			t.Errorf("GET %s = %d %q, want 404", target, w.Code, body)
		}
		checkKeys(t, h, target)
	}
	// Sanity: the setup does serve the real files.
	h := traversalHarness(t)
	h.expectBody("/site/", 200, "site")
	h.expectBody("/other/secret.html", 200, "OTHER-SECRET")
}

// The same attacks over a real TCP connection, with the raw request line
// written by hand so no client library normalises the path first.
func TestTraversalOverTCP(t *testing.T) {
	h := traversalHarness(t)
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	for _, target := range traversalTargets {
		if strings.ContainsAny(target, "\\") {
			continue // not a valid request-target on the wire
		}
		code, body := rawGet(t, ts.Listener.Addr().String(), target)
		if strings.Contains(body, "SECRET") || (code != 404 && code != 400) {
			t.Errorf("GET %s over TCP = %d %q", target, code, body)
		}
	}
	checkKeys(t, h, "tcp")
	if code, body := rawGet(t, ts.Listener.Addr().String(), "/site/"); code != 200 || body != "site" {
		t.Fatalf("GET /site/ over TCP = %d %q", code, body)
	}
}

func rawGet(t *testing.T, addr, target string) (int, string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: pages\r\nConnection: close\r\n\r\n", target)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("%s: %v", target, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestHealthzAndMetrics(t *testing.T) {
	h := newHarness(t)
	h.store.publish("p", "g1", nil, map[string]string{"index.html": "x"})
	h.store.fail = errors.New("down")
	if w := h.do("GET", "/healthz"); w.Code != 200 || w.Body.String() != "ok\n" {
		t.Fatalf("healthz = %d %q", w.Code, w.Body.String())
	}
	h.store.fail = nil
	h.expectBody("/p/", 200, "x")
	w := h.do("GET", "/metrics")
	body := w.Body.String()
	for _, want := range []string{
		`ap_pages_http_requests_total{route="page",code="200"} 1`,
		`ap_pages_http_requests_total{route="healthz",code="200"} 1`,
		`ap_pages_s3_requests_total{op="get",result="ok"} 2`,
		`ap_pages_current_lookups_total{result="miss"} 1`,
		`ap_pages_response_bytes_total 1`,
		`ap_pages_go_memory_bytes `,
		`ap_pages_go_goroutines `,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("metrics content type %q", w.Header().Get("Content-Type"))
	}
}

// Large files stream through without the server holding them whole.
func TestStreaming(t *testing.T) {
	h := newHarness(t)
	big := strings.Repeat("0123456789abcdef", 1<<16) // 1 MiB
	h.store.publish("p", "g1", nil, map[string]string{"big.bin": big})
	w := h.do("GET", "/p/big.bin")
	if w.Code != 200 || w.Body.Len() != len(big) || w.Header().Get("Content-Length") != fmt.Sprint(len(big)) {
		t.Fatalf("big file: %d len=%d", w.Code, w.Body.Len())
	}
}

// End to end: the real S3 client against an in-process S3 endpoint that
// serves the fake bucket over HTTP, path-style.
func TestWithS3Client(t *testing.T) {
	store := newFakeStore()
	store.publish("site", "g1", nil, map[string]string{"index.html": "home", "a b/ü.txt": "unicode"})
	store.put("secret.txt", "ROOT-SECRET")
	var paths []string
	var mu sync.Mutex
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.EscapedPath())
		mu.Unlock()
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=key/") {
			w.WriteHeader(403)
			return
		}
		key, ok := strings.CutPrefix(r.URL.Path, "/pages/")
		if !ok {
			w.WriteHeader(404)
			return
		}
		obj, err := store.Get(r.Context(), key, s3.GetOptions{IfNoneMatch: r.Header.Get("If-None-Match")})
		if err != nil {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", obj.ETag)
		if obj.NotModified {
			w.WriteHeader(304)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(obj.Size))
		if r.Method == "HEAD" {
			return
		}
		io.Copy(w, obj.Body)
	}))
	defer fake.Close()
	client, err := s3.New(s3.Config{Endpoint: fake.URL, Region: "garage", AccessKey: "key", SecretKey: "secret", Bucket: "pages"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{Store: client, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}))
	defer srv.Close()

	get := func(target string, hdr ...string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", srv.URL+target, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	if resp, body := get("/site/"); resp.StatusCode != 200 || body != "home" {
		t.Fatalf("/site/ = %d %q", resp.StatusCode, body)
	} else if resp, _ := get("/site/", "If-None-Match", resp.Header.Get("ETag")); resp.StatusCode != 304 {
		t.Fatalf("conditional = %d", resp.StatusCode)
	}
	if resp, body := get("/site/a%20b/%C3%BC.txt"); resp.StatusCode != 200 || body != "unicode" {
		t.Fatalf("encoded path = %d %q", resp.StatusCode, body)
	}
	if resp, _ := get("/site/missing"); resp.StatusCode != 404 {
		t.Fatalf("missing = %d", resp.StatusCode)
	}
	if resp, body := get("/site/%2e%2e/%2e%2e/secret.txt"); resp.StatusCode != 404 || strings.Contains(body, "SECRET") {
		t.Fatalf("traversal = %d %q", resp.StatusCode, body)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		if !strings.HasPrefix(p, "/pages/sites/site/") || strings.Contains(p, "..") {
			t.Errorf("S3 saw path %q", p)
		}
	}
	if !slices.Contains(paths, "/pages/sites/site/g1/a%20b/%C3%BC.txt") {
		t.Errorf("encoded key not seen; paths: %v", paths)
	}
}
