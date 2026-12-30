package server

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func unzip(t *testing.T, b []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = string(body)
	}
	return out
}

func TestZipDownload(t *testing.T) {
	h := newHarness(t)
	h.store.publish("report", "g1", nil, map[string]string{"index.html": "home", "docs/ü b.html": "doc", "unlinked.json": "{}"})
	h.store.publish("report-2", "g1", nil, map[string]string{"index.html": "other page"})
	want := map[string]string{"report/index.html": "home", "report/docs/ü b.html": "doc", "report/unlinked.json": "{}"}

	for _, target := range []string{"/report/?__zip_download", "/report/?a=b&__zip_download=1", "/report/docs/x.html?__zip_download"} {
		w := h.do("GET", target)
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" ||
			w.Header().Get("Content-Disposition") != `attachment; filename="report.zip"` {
			t.Fatalf("GET %s = %d %v", target, w.Code, w.Header())
		}
		if got := unzip(t, w.Body.Bytes()); !maps.Equal(got, want) {
			t.Fatalf("GET %s: %v", target, got)
		}
	}
	if w := h.do("GET", "/report?__zip_download"); w.Code != 301 || w.Header().Get("Location") != "/report/?__zip_download" {
		t.Fatalf("redirect = %d %v", w.Code, w.Header())
	}
	if w := h.do("HEAD", "/report/?__zip_download"); w.Code != 200 || w.Body.Len() != 0 {
		t.Fatalf("HEAD = %d, %d bytes", w.Code, w.Body.Len())
	}
	h.expectBody("/report/?zip", 200, "home")
}

func TestZipDownloadMissingAndErrors(t *testing.T) {
	h := newHarness(t)
	past := h.clock.now().Add(-time.Second)
	h.store.publish("old", "g1", &past, map[string]string{"index.html": "x"})
	h.expectBody("/nope/?__zip_download", 404, "")
	h.expectBody("/old/?__zip_download", 404, "")

	h.store.publish("report", "g1", nil, map[string]string{"index.html": "x"})
	for range maxZips {
		h.srv.zips <- struct{}{}
	}
	if w := h.expectBody("/report/?__zip_download", 503, ""); w.Header().Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	h.expectBody("/report/", 200, "x")
	for range maxZips {
		<-h.srv.zips
	}
	h.store.fail = errors.New("down")
	h.expectBody("/report/?__zip_download", 503, "")
	if len(h.srv.zips) != 0 {
		t.Fatal("slot not released")
	}
}

// A republish during the listing deletes the listed files.
func TestZipDownloadDuringRepublish(t *testing.T) {
	h := newHarness(t)
	h.store.publish("report", "g1", nil, map[string]string{"index.html": "one"})
	h.expectBody("/report/", 200, "one") // g1 is now cached
	h.store.onList = func(prefix string) {
		if strings.Contains(prefix, "/g1/") {
			h.store.publish("report", "g2", nil, map[string]string{"index.html": "two"})
			h.store.del("sites/report/g1/")
		}
	}
	w := h.do("GET", "/report/?__zip_download")
	if got := unzip(t, w.Body.Bytes()); w.Code != 200 || got["report/index.html"] != "two" {
		t.Fatalf("%d %v", w.Code, got)
	}
}

// A file that goes missing partway must fail the download, not shorten it.
func TestZipDownloadCutShort(t *testing.T) {
	h := newHarness(t)
	h.store.publish("report", "g1", nil, map[string]string{"a": "1", "b": "2"})
	h.store.onList = func(string) { h.store.del("sites/report/g1/b") }
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/report/?__zip_download")
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("download succeeded with a file missing")
	}
	if len(h.srv.zips) != 0 {
		t.Fatal("slot not released")
	}
}

func TestPublicZipDownload(t *testing.T) {
	h := publicHarness(t)
	h.srv = New(Config{Store: h.store, Public: true, ShareKey: strings.Repeat("x", 32), Now: h.clock.now, WildcardDomains: []string{"apps.example"}})
	allow := func(record string) string { return strings.Replace(record, "{", `{"download":true,`, 1) }
	h.store.publish("site", "g0", nil, map[string]string{"index.html": "held"})
	h.store.publish("site", "g1", nil, map[string]string{"index.html": "report", "img/file": "asset"})
	h.store.put("shares/"+testID+".json", allow(testRecord))
	h.store.put("slugs/demo.json", allow(testRecord))
	h.store.put("slugs/held.json", `{"page":"site","generation":"g0","expires_at":null,"holds_generation":true,"download":true}`)
	h.store.put("slugs/app.json", `{"page":"site","generation":"g0","expires_at":null,"holds_generation":true,"subdomain":true,"download":true}`)

	for _, c := range []struct {
		target, label string
		files         map[string]string
	}{
		// A token zip does not give away the page's name.
		{"/" + testToken + "/", "page", map[string]string{"page/index.html": "report", "page/img/file": "asset"}},
		{"/demo/", "demo", map[string]string{"demo/index.html": "report", "demo/img/file": "asset"}},
		{"/held/", "held", map[string]string{"held/index.html": "held"}},
		{"https://app.apps.example/", "app", map[string]string{"app/index.html": "held"}},
	} {
		w := h.do("GET", c.target+"?__zip_download")
		if w.Code != 200 || w.Header().Get("Content-Disposition") != `attachment; filename="`+c.label+`.zip"` ||
			w.Header().Get("X-Robots-Tag") != "noindex" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s = %d %v", c.target, w.Code, w.Header())
		}
		if got := unzip(t, w.Body.Bytes()); !maps.Equal(got, c.files) {
			t.Fatalf("GET %s: %v", c.target, got)
		}
	}

	for range maxPublicZips {
		h.srv.zips <- struct{}{}
	}
	h.expectBody("/demo/?__zip_download", 503, "")
	for range maxPublicZips {
		<-h.srv.zips
	}

	// Records are read past the cache, so a revoked, disallowed or republished
	// share stops at once.
	h.store.put("slugs/demo.json", testRecord)
	h.expectBody("/demo/?__zip_download", 404, "")
	h.store.del("slugs/held.json")
	h.expectBody("/held/?__zip_download", 404, "")
	h.store.publish("site", "g2", nil, map[string]string{"index.html": "new"})
	h.expectBody("/"+testToken+"/?__zip_download", 404, "404 not found\n")
}

func TestPublicIgnoresZipDownload(t *testing.T) {
	h := publicHarness(t)
	h.expectBody("/"+testToken+"/?__zip_download", 200, "report")
	h.store.put("slugs/demo.json", testRecord)
	h.expectBody("/demo/?__zip_download", 200, "report")
}
