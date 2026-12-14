package server

import (
	"errors"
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
		csp := w.Header().Get("Content-Security-Policy")
		if !strings.HasPrefix(csp, "sandbox ") || strings.Contains(csp, "allow-same-origin") || w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatal(w.Header())
		}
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
		if w.Code != 200 || w.Header().Get("X-Robots-Tag") != "" || w.Header().Get("Content-Security-Policy") != publicCSP || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(p, w.Code, w.Header())
		}
	}
	if w := h.do("GET", "/report"); w.Code != 301 || w.Header().Get("Location") != "/report/" {
		t.Fatal(w)
	}
	// A page name is not a slug unless the owner made it one.
	h.expectBody("/site/", 404, "404 not found\n")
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
