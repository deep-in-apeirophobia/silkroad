package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Fixed wire vector shared with the gateway tests.
const testID = "0123456789abcdef0123456789abcdef"
const testToken = testID + ".1800000000.0d2291ac3f8e5812a542ed08bbf690c0aa49ae78bc4a25bc952518366000a229"
const testRecord = `{"page":"site","generation":"g1","expires_at":"2027-01-15T08:00:00Z"}`

func publicHarness(t *testing.T) *harness {
	h := newHarness(t)
	h.srv = New(Config{Store: h.store, Public: true, ShareKey: strings.Repeat("x", 32), Now: h.clock.now})
	h.store.publish("site", "g1", nil, map[string]string{"index.html": "report", "img/file": "asset"})
	h.store.put("shares/"+testID+".json", testRecord)
	return h
}

// expectPublicOrigin checks that a shared page keeps its real origin, so
// browser storage works, and still cannot register a service worker.
func expectPublicOrigin(t *testing.T, h http.Header) {
	t.Helper()
	if csp := h.Values("Content-Security-Policy"); len(csp) != 1 || csp[0] != "worker-src 'none'" {
		t.Fatalf("Content-Security-Policy = %q", csp)
	}
	if cors := h.Values("Access-Control-Allow-Origin"); len(cors) != 0 {
		t.Fatalf("Access-Control-Allow-Origin = %q", cors)
	}
}

func TestPublicAuthenticationBeforeStorage(t *testing.T) {
	h := publicHarness(t)
	h.expectBody("/healthz", 200, "ok\n")
	for _, p := range []string{"/", "/metrics", "/Site/", "/1" + testToken[1:] + "/", "/" + strings.Replace(testToken, "1800", "1900", 1) + "/", "/" + testToken[:len(testToken)-1] + "8/"} {
		h.expectBody(p, 404, "404 not found\n")
	}
	if w := h.do("POST", "/"+testToken+"/"); w.Code != 404 {
		t.Fatal(w.Code)
	}
	h.clock.t = time.Unix(1800000000, 0)
	h.expectBody("/"+testToken+"/", 404, "404 not found\n")
	if keys := h.store.requested(); len(keys) != 0 {
		t.Fatal(keys)
	}
}

func TestPublicHostsAndRevocation(t *testing.T) {
	h := publicHarness(t)
	root := "/" + testToken + "/"
	for _, host := range []string{"share.atrin.dev", "share.atrin-hojjat.com"} {
		w := h.expectBody("https://"+host+root, 200, "report")
		if w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("X-Robots-Tag") != "noindex" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Header())
		}
		expectPublicOrigin(t, w.Header())
	}
	if w := h.do("GET", "/"+testToken); w.Code != 301 || w.Header().Get("Location") != root {
		t.Fatal(w)
	}
	h.expectBody(root+"img/file", 200, "asset")
	h.expectBody(root+"%2e%2e/other", 404, "404 not found\n")
	if n := h.store.count("shares/" + testID + ".json"); n != 1 {
		t.Fatal(n)
	}
	h.store.del("shares/")
	h.clock.advance(5 * time.Second)
	h.expectBody(root, 404, "404 not found\n")
}

func TestPublicGenerationAndExpiry(t *testing.T) {
	h := publicHarness(t)
	root := "/" + testToken + "/"
	h.expectBody(root, 200, "report")
	h.store.publish("site", "g2", nil, map[string]string{"index.html": "private"})
	h.store.del("sites/site/g1/")
	h.expectBody(root, 404, "404 not found\n")
	h.clock.advance(5 * time.Second)
	h.expectBody(root, 404, "404 not found\n")
	h = publicHarness(t)
	h.store.publish("site", "g1", ptr(h.clock.now().Add(time.Second)), nil)
	h.expectBody(root, 200, "report")
	h.clock.advance(time.Second)
	h.expectBody(root, 404, "404 not found\n")
	h = publicHarness(t)
	h.store.fail = errors.New("offline")
	h.expectBody(root, 404, "404 not found\n")
}

func TestPublicSlug(t *testing.T) {
	h := publicHarness(t)
	h.store.put("slugs/report.json", testRecord)
	for _, p := range []string{"/report/", "/report/img/file"} {
		w := h.do("GET", p)
		if w.Code != 200 || w.Header().Get("X-Robots-Tag") != "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(p, w.Code, w.Header())
		}
		expectPublicOrigin(t, w.Header())
	}
	if w := h.do("GET", "/report"); w.Code != 301 || w.Header().Get("Location") != "/report/" {
		t.Fatal(w)
	}
	// A page name is not a slug unless the owner made it one.
	h.expectBody("/site/", 404, "404 not found\n")
	if w := h.expectBody("/report/missing", 404, "404 not found\n"); w.Header().Get("X-Robots-Tag") != "noindex" {
		t.Fatal(w.Header())
	}
	h.expectBody("/healthz/", 404, "404 not found\n")
	h.store.del("slugs/")
	h.clock.advance(5 * time.Second)
	h.expectBody("/report/", 404, "404 not found\n")

	h = publicHarness(t)
	h.store.put("slugs/report.json", testRecord)
	h.store.publish("site", "g2", nil, map[string]string{"index.html": "private"})
	h.expectBody("/report/", 404, "404 not found\n")

	h = publicHarness(t)
	h.store.put("slugs/report.json", testRecord)
	h.clock.t = time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC)
	h.expectBody("/report/", 404, "404 not found\n")
}

func TestPublicHeldGeneration(t *testing.T) {
	h := publicHarness(t)
	h.store.put("slugs/home.json", `{"page":"site","generation":"g1","expires_at":null,"holds_generation":true}`)
	h.store.put("slugs/plain.json", `{"page":"site","generation":"g1","expires_at":null}`)
	h.clock.t = time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)
	h.expectBody("/home/", 200, "report")
	h.expectBody("/plain/", 200, "report")
	// Republished, and later gone entirely: the held link still serves g1.
	h.store.publish("site", "g2", nil, map[string]string{"index.html": "new"})
	h.clock.advance(5 * time.Second)
	h.expectBody("/home/", 200, "report")
	h.expectBody("/home/img/file", 200, "asset")
	h.expectBody("/plain/", 404, "404 not found\n")
	h.store.del("sites/site/current.json")
	h.clock.advance(5 * time.Second)
	h.expectBody("/home/", 200, "report")
	// A token record cannot claim to hold its generation.
	h = publicHarness(t)
	h.store.put("shares/"+testID+".json", `{"page":"site","generation":"g1","expires_at":"2027-01-15T08:00:00Z","holds_generation":true}`)
	h.store.publish("site", "g2", nil, map[string]string{"index.html": "new"})
	h.expectBody("/"+testToken+"/", 404, "404 not found\n")
}

func TestPublicRobotsAndSitemap(t *testing.T) {
	h := publicHarness(t)
	h.expectBody("https://share.atrin.dev/robots.txt", 200, "User-agent: *\nAllow: /\nSitemap: https://share.atrin.dev/sitemap.xml\n")
	h.expectBody("/sitemap.xml", 404, "404 not found\n")
	const sitemap = `<urlset><url><loc>https://share.atrin.dev/home/</loc></url></urlset>`
	h.store.put("sitemap.xml", sitemap)
	if w := h.expectBody("/sitemap.xml", 200, sitemap); w.Header().Get("Content-Type") != "application/xml" {
		t.Fatal(w.Header())
	}
	// The tailnet server has neither.
	h.srv = New(Config{Store: h.store, Now: h.clock.now})
	h.expectBody("/robots.txt", 404, "404 not found\n")
	h.expectBody("/sitemap.xml", 404, "404 not found\n")
}

// Every public response needs the policy: one without it would be a document
// on the shared origin that could register a service worker.
func TestPublicHeadersOnEveryResponse(t *testing.T) {
	h := publicHarness(t)
	h.store.put("slugs/report.json", testRecord)
	h.store.put("sitemap.xml", "<urlset></urlset>")
	for _, c := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/healthz", 200},
		{"GET", "/robots.txt", 200},
		{"GET", "/sitemap.xml", 200},
		{"GET", "/metrics", 404},
		{"GET", "/", 404},
		{"GET", "/unknown/", 404},
		{"GET", "/report/missing", 404},
		{"POST", "/report/", 404},
		{"GET", "/report", 301},
		{"GET", "/" + testToken, 301},
		{"HEAD", "/report/", 200},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			w := h.do(c.method, c.path)
			if w.Code != c.code {
				t.Fatalf("code = %d, want %d", w.Code, c.code)
			}
			expectPublicOrigin(t, w.Header())
		})
	}
}
