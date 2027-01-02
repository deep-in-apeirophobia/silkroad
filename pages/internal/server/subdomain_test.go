package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const appRecord = `{"page":"site","generation":"g1","expires_at":null,"holds_generation":true,"subdomain":true}`

func subdomainHarness(t *testing.T) *harness {
	h := publicHarness(t)
	h.srv = New(Config{Store: h.store, Public: true, ShareKey: strings.Repeat("x", 32), Now: h.clock.now,
		WildcardDomains: []string{"shares.example.com", "old.example"}})
	h.store.put("sites/site/g1/sw.js", "worker")
	h.store.put("sites/site/g1/healthz", "mine")
	h.store.put("sites/site/g1/docs/index.html", "docs")
	h.store.put("slugs/app.json", appRecord)
	h.store.put("slugs/report.json", testRecord)
	return h
}

// workerRequest is the request a browser makes for a service worker script.
func (h *harness) workerRequest(url string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", url, nil)
	r.Header.Set("Service-Worker", "script")
	w := httptest.NewRecorder()
	h.srv.ServeHTTP(w, r)
	return w
}

func TestSubdomainShare(t *testing.T) {
	h := subdomainHarness(t)
	for _, host := range []string{"app.shares.example.com", "APP.shares.example.com:443", "app.shares.example.com.", "app.old.example"} {
		w := h.do("GET", "https://"+host+"/")
		if w.Code != 200 || w.Body.String() != "report" || w.Header().Get("X-Robots-Tag") != "" ||
			w.Header().Get("Cache-Control") != "no-store" || len(w.Header().Values("Content-Security-Policy")) != 0 {
			t.Fatal(host, w.Code, w.Header())
		}
	}
	const base = "https://app.shares.example.com"
	h.expectBody(base+"/img/file", 200, "asset")
	h.expectBody(base+"/healthz", 200, "mine")
	if w := h.do("GET", base+"/docs"); w.Code != 301 || w.Header().Get("Location") != "/docs/" {
		t.Fatal(w.Code, w.Header())
	}
	for _, p := range []string{"/missing", "/robots.txt", "/metrics", "/%2e%2e/x", "//evil.example", "/app/", "/" + testToken + "/"} {
		h.expectBody(base+p, 404, "404 not found\n")
	}
	if w := h.do("POST", base+"/"); w.Code != 404 {
		t.Fatal(w.Code)
	}
	// The two forms never answer for each other, nor do deeper or bare names.
	h.expectBody("https://share.example.com/app/", 404, "404 not found\n")
	h.expectBody("https://report.shares.example.com/", 404, "404 not found\n")
	h.expectBody("https://share.example.com/report/", 200, "report")
	h.expectBody("https://a.app.shares.example.com/", 404, "404 not found\n")
	h.expectBody("https://appshares.example.com/", 404, "404 not found\n")
}

func TestSubdomainRetiresWorkers(t *testing.T) {
	h := subdomainHarness(t)
	const base = "https://app.shares.example.com"
	if w := h.workerRequest(base + "/sw.js"); w.Body.String() != "worker" {
		t.Fatal(w.Body)
	}
	retired := func(url string) {
		t.Helper()
		w := h.workerRequest(url)
		if w.Code != 200 || w.Body.String() != retiredWorker || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") {
			t.Fatal(w.Code, w.Header(), w.Body)
		}
	}
	retired(base + "/old-sw.js") // the page now here has no such worker
	// An outage is not a revocation.
	h.clock.advance(5 * time.Second)
	h.store.fail = errors.New("offline")
	if w := h.workerRequest(base + "/sw.js"); w.Code != 404 {
		t.Fatal(w.Code)
	}
	h.store.fail = nil
	h.store.put("slugs/app.json", strings.Replace(appRecord, "null", `"2020-01-01T00:00:00Z"`, 1))
	h.clock.advance(5 * time.Second)
	retired(base + "/sw.js")
	h.store.del("slugs/")
	h.clock.advance(5 * time.Second)
	retired(base + "/sw.js")
	h.expectBody(base+"/sw.js", 404, "404 not found\n")
	// Never on the share host.
	if w := h.workerRequest("https://share.example.com/app/sw.js"); w.Code != http.StatusNotFound {
		t.Fatal(w.Code)
	}
}

func TestParseDomains(t *testing.T) {
	if got, err := ParseDomains(" a.example, b.example ,"); err != nil || strings.Join(got, ",") != "a.example,b.example" {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"*.a.example", "https://a.example", "localhost", "A.example"} {
		if _, err := ParseDomains(bad); err == nil {
			t.Error(bad)
		}
	}
}

func TestUserShare(t *testing.T) {
	h := subdomainHarness(t)
	const did = "ewvi7nxzyoun6zhxrhs64oiz"
	h.store.put("slugs/test.123456.json", appRecord)
	h.store.put("slugs/test."+did+".json", appRecord)
	// Never served even if such a record existed.
	h.store.put("slugs/test.alice.json", appRecord)
	h.store.put("slugs/a.b.123456.json", appRecord)
	for _, label := range []string{"123456", did} {
		h.expectBody("https://test."+label+".shares.example.com/", 200, "report")
		// A user's app is never a path, and the user's own level is empty.
		h.expectBody("https://share.example.com/test."+label+"/", 404, "404 not found\n")
		h.expectBody("https://"+label+".shares.example.com/", 404, "404 not found\n")
	}
	for _, host := range []string{"test.alice", "a.b.123456", "test.0123", ".123456", "test..123456"} {
		h.expectBody("https://"+host+".shares.example.com/", 404, "404 not found\n")
	}
	for _, k := range h.store.requested() {
		if strings.Contains(k, "test.alice") || strings.Contains(k, "a.b") {
			t.Fatal("looked up", k)
		}
	}
	// Revoked: an installed app is retired like any other.
	h.store.del("slugs/test.123456")
	h.clock.advance(5 * time.Second)
	if w := h.workerRequest("https://test.123456.shares.example.com/sw.js"); w.Body.String() != retiredWorker {
		t.Fatal(w.Code, w.Body)
	}
}

func TestUserShareByName(t *testing.T) {
	h := subdomainHarness(t)
	h.store.put("slugs/test.123456.json", appRecord)
	h.store.put("people/alice.json", `{"user":"123456","generation":"1"}`)
	h.store.put("people/mallory.json", `{"user":"../x","generation":"1"}`)
	h.store.put("people/ewvi7nxzyoun6zhxrhs64oiz.json", `{"user":"123456","generation":"1"}`)
	h.expectBody("https://test.alice.shares.example.com/", 200, "report")
	h.expectBody("https://test.123456.shares.example.com/", 200, "report") // still
	for _, host := range []string{"alice", "other.alice", "test.bob", "test.mallory", "test.ali--", "a.test.alice",
		"test.ewvi7nxzyoun6zhxrhs64oiz"} { // looks like a label, so it is one
		h.expectBody("https://"+host+".shares.example.com/", 404, "404 not found\n")
	}
	h.expectBody("https://share.example.com/test.alice/", 404, "404 not found\n")
	// An outage of the name's record is not a revocation either.
	h.clock.advance(5 * time.Second)
	h.store.fail = errors.New("offline")
	if w := h.workerRequest("https://test.alice.shares.example.com/sw.js"); w.Code != 404 {
		t.Fatal(w.Code)
	}
	h.store.fail = nil
	h.store.del("slugs/test.123456")
	if w := h.workerRequest("https://test.alice.shares.example.com/sw.js"); w.Body.String() != retiredWorker {
		t.Fatal(w.Code, w.Body)
	}
}
