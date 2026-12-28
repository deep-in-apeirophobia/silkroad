package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newServer(t *testing.T, f *fakes) *Server {
	t.Helper()
	s, err := New(f.config())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func get(t *testing.T, h http.Handler, method, host, target string) (*http.Response, string) {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	r.Host = host
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	res := w.Result()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func mustContain(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("body lacks %q", w)
		}
	}
}

func mustNotContain(t *testing.T, body string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(body, b) {
			t.Errorf("body contains %q", b)
		}
	}
}

func section(t *testing.T, body, id string) string {
	t.Helper()
	i := strings.Index(body, `<section id="`+id+`">`)
	if i < 0 {
		t.Fatalf("no section %s", id)
	}
	rest := body[i:]
	if j := strings.Index(rest, "</section>"); j >= 0 {
		return rest[:j]
	}
	return rest
}

func TestOverviewRendersEverySection(t *testing.T) {
	f := newFakes(t)
	s := newServer(t, f)
	res, body := get(t, s.Tailnet(), "GET", "panel."+testDomain, "/")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	checkHTML(t, body)
	mustNotContain(t, body, "unavailable")

	mustContain(t, section(t, body, "node"), "2.5 GiB / 8.0 GiB", "31%", "800 GiB / 1000 GiB", "80%")

	svc := section(t, body, "services")
	mustContain(t, svc,
		`<a href="/services/thing">thing</a>`, "protected", `class="ok">ready`,
		"32.0 MiB / 64.0 MiB", "50%", "2.50/s", "2%", "sa:agents-main:agent",
		`href="https://svc.`+testDomain+`/thing/"`,
		`class="bad">failed`, "CrashLoopBackOff: exit 1", "17", "2 services, 1 ready, 1 failed")
	// Failed services sort first.
	if strings.Index(svc, "broken-one") > strings.Index(svc, ">thing<") {
		t.Error("failed service not listed first")
	}
	// 60 of 64 MiB is hot.
	mustContain(t, svc, `<span class="bad">60.0 MiB / 64.0 MiB`)

	mustContain(t, section(t, body, "agents"), "cluster-main-0", "2.0 GiB / 3.5 GiB", "cluster-untrusted-0", "700 MiB / 1.5 GiB")
	mustNotContain(t, section(t, body, "agents"), "gateway-")
	mustContain(t, section(t, body, "platform"), "agent-platform/", "gateway-7c9d8f6b5-qwert", "90.0 MiB / 192 MiB")

	pages := section(t, body, "pages")
	mustContain(t, pages, "report-x", "121 KiB", "3 files", `class="warn">`, "in 24h", "pinned",
		`href="https://pages.`+testDomain+`/report-x/"`)
	mustContain(t, pages, "public ×3", "Public links", "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210",
		"signed token, owner only", `href="https://share.example/report/"`, `href="https://share.example/old-kept/"`,
		`href="https://share.example/vanished/"`, `href="https://app.shares.example/"`, `class="ok">current version`, `class="warn">old version (republished)`,
		`class="warn">page expired, still serving`, `<span class="tag">permanent</span>`, `<span class="tag">slug</span>`)
	if strings.Count(pages, `class="tag">public`) != 2 || strings.Count(pages, `class="tag">permanent`) != 4 {
		t.Error("report-x and kept have public links; four are permanent")
	}
	// Token URLs are never shown: the gateway does not give them to viewers.
	mustNotContain(t, pages, "0123456789abcdef0123456789abcdef.")

	ids := section(t, body, "identities")
	mustContain(t, ids, "admin", "ci-bot", "sa:services:thing", "email → email:bob@example.com", "owner only")

	msgs := section(t, body, "messages")
	mustContain(t, msgs, "deploy finished", "…", "telegram → owner", `class="ok">sent`, `class="bad">failed`,
		"provider rejected", "<b>hello</b>", `title="2026-12-08 11:58:00Z"`, "2m")
	if strings.Contains(msgs, strings.Repeat("x", 200)) {
		t.Error("message body not truncated")
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.badMethods) > 0 || f.badAuth > 0 {
		t.Errorf("gateway saw non-GET %v or %d requests without the token", f.badMethods, f.badAuth)
	}
}

func TestServiceDetail(t *testing.T) {
	f := newFakes(t)
	s := newServer(t, f)
	res, body := get(t, s.Tailnet(), "GET", "panel."+testDomain, "/services/thing")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	checkHTML(t, body)
	mustContain(t, body, "<h1>thing</h1>", "ghcr.io/o/thing:abc", "STRIPE_KEY", "32.0 MiB / 64.0 MiB",
		"thing-6d4f9c7b8-x2x9z", "logs store, last 24 hours", "listening on :8080", "started")
	// Oldest first.
	if strings.Index(body, "started") > strings.Index(body, "listening on") {
		t.Error("log lines not in time order")
	}
	f.mu.Lock()
	q := f.vlQueries[len(f.vlQueries)-1]
	f.mu.Unlock()
	if !strings.Contains(q, `service:="thing"`) || !strings.Contains(q, `namespace:="services"`) {
		t.Errorf("LogsQL query %q", q)
	}

	// Unknown service: 404 from the gateway.
	res, _ = get(t, s.Tailnet(), "GET", "panel."+testDomain, "/services/nope")
	if res.StatusCode != 404 {
		t.Errorf("unknown service: %d", res.StatusCode)
	}
	// Invalid names never reach a source.
	f.set(func(f *fakes) { f.vlQueries = nil })
	for _, p := range []string{"/services/", "/services/Thing", "/services/a%22b", "/services/a/b", "/services/" + strings.Repeat("a", 41), "/services/thing%0a"} {
		res, _ := get(t, s.Tailnet(), "GET", "panel."+testDomain, p)
		if res.StatusCode != 404 {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
	if len(f.vlQueries) != 0 {
		t.Errorf("invalid names were queried: %v", f.vlQueries)
	}
}

func TestServiceLogsFallBackToGateway(t *testing.T) {
	f := newFakes(t)
	f.set(func(f *fakes) { f.vlDown = true })
	s := newServer(t, f)
	_, body := get(t, s.Tailnet(), "GET", "localhost", "/services/thing")
	mustContain(t, body, "gateway, current pod (logs store unavailable", "gateway log line one", "gateway log line two", "32.0 MiB")

	f.set(func(f *fakes) { f.gwDown = true })
	_, body = get(t, s.Tailnet(), "GET", "localhost", "/services/thing")
	mustContain(t, body, "unavailable: logs store:", "gateway:", "HTTP 503")
	checkHTML(t, body)
}

func TestEachSourceDown(t *testing.T) {
	t.Run("gateway", func(t *testing.T) {
		f := newFakes(t)
		f.set(func(f *fakes) { f.gwDown = true })
		_, body := get(t, newServer(t, f).Tailnet(), "GET", "localhost", "/")
		checkHTML(t, body)
		for _, id := range []string{"services", "pages", "identities", "messages"} {
			mustContain(t, section(t, body, id), "unavailable: gateway: HTTP 503: unavailable")
		}
		// The gateway's message is escaped, not rendered.
		mustContain(t, body, "down &lt;b&gt;for&lt;/b&gt; maintenance")
		mustContain(t, section(t, body, "node"), "2.5 GiB / 8.0 GiB")
		mustContain(t, section(t, body, "agents"), "cluster-main-0")
	})
	t.Run("gateway unreachable", func(t *testing.T) {
		f := newFakes(t)
		f.gw.Close()
		_, body := get(t, newServer(t, f).Tailnet(), "GET", "localhost", "/")
		mustContain(t, section(t, body, "services"), "unavailable: gateway unreachable")
		mustContain(t, section(t, body, "platform"), "gateway-7c9d8f6b5-qwert")
	})
	t.Run("gateway token missing", func(t *testing.T) {
		f := newFakes(t)
		cfg := f.config()
		cfg.Gateway.TokenFile = "/nonexistent/token"
		s, _ := New(cfg)
		_, body := get(t, s.Tailnet(), "GET", "localhost", "/")
		mustContain(t, section(t, body, "services"), "unavailable: gateway: cannot read token file")
	})
	t.Run("messages endpoint missing", func(t *testing.T) {
		f := newFakes(t)
		f.set(func(f *fakes) { f.noMessages = true })
		_, body := get(t, newServer(t, f).Tailnet(), "GET", "localhost", "/")
		mustContain(t, section(t, body, "messages"), "this gateway has no GET /v1/messages yet")
		mustContain(t, section(t, body, "services"), ">thing<")
	})
	t.Run("metrics", func(t *testing.T) {
		f := newFakes(t)
		f.set(func(f *fakes) { f.vmDown = true })
		_, body := get(t, newServer(t, f).Tailnet(), "GET", "localhost", "/")
		checkHTML(t, body)
		for _, id := range []string{"node", "agents", "platform"} {
			mustContain(t, section(t, body, id), "unavailable: metrics store: HTTP 502")
		}
		svc := section(t, body, "services")
		mustContain(t, svc, "metrics unavailable", ">thing<", "ready")
		mustContain(t, section(t, body, "pages"), "report-x")
		mustContain(t, section(t, body, "messages"), "deploy finished")
	})
	t.Run("error-rate query only", func(t *testing.T) {
		f := newFakes(t)
		f.set(func(f *fakes) { f.errQDown = true })
		_, body := get(t, newServer(t, f).Tailnet(), "GET", "localhost", "/")
		svc := section(t, body, "services")
		// A failed error query must not show as a request rate with 0% errors.
		mustContain(t, svc, ">thing<", "32.0 MiB / 64.0 MiB")
		mustNotContain(t, svc, "2.50/s")
	})
	t.Run("everything", func(t *testing.T) {
		f := newFakes(t)
		f.set(func(f *fakes) { f.gwDown, f.vmDown, f.vlDown = true, true, true })
		s := newServer(t, f)
		res, body := get(t, s.Tailnet(), "GET", "localhost", "/")
		if res.StatusCode != 200 {
			t.Fatalf("status %d", res.StatusCode)
		}
		for _, id := range []string{"node", "services", "agents", "platform", "pages", "identities", "messages"} {
			mustContain(t, section(t, body, id), "unavailable")
		}
		res, body = get(t, s.Tailnet(), "GET", "localhost", "/services/thing")
		if res.StatusCode != 200 {
			t.Fatalf("detail status %d", res.StatusCode)
		}
		mustContain(t, body, "unavailable: gateway", "unavailable: logs store")
	})
	t.Run("store without node or restart series", func(t *testing.T) {
		f := newFakes(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("query")
			if strings.Contains(q, "container_memory_working_set_bytes{namespace") {
				writeJSON(w, 200, vec(smp(10*mib, "namespace", "agents-main", "pod", "cluster-main-0")))
				return
			}
			writeJSON(w, 200, vec())
		}))
		defer srv.Close()
		cfg := f.config()
		cfg.Metrics.BaseURL = srv.URL
		s, _ := New(cfg)
		_, body := get(t, s.Tailnet(), "GET", "localhost", "/")
		mustContain(t, section(t, body, "node"), "no node series")
		mustContain(t, section(t, body, "agents"), "10.0 MiB / no limit", "—")
	})
}

func TestHostileTextEverywhere(t *testing.T) {
	f := newFakes(t)
	f.set(func(f *fakes) { f.hostile = true })
	s := newServer(t, f)
	for _, p := range []string{"/", "/services/thing"} {
		res, body := get(t, s.Tailnet(), "GET", "localhost", p)
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d", p, res.StatusCode)
		}
		checkHTML(t, body)
		mustNotContain(t, body, "<script", "<img", "‮", "​", "\x1b", "\x00", "javascript:alert(1)\"", "evil.example/\"")
		// html/template writes "+" as "&#43;".
		mustContain(t, body, "&lt;script&gt;alert(1)&lt;/script&gt;", "‹U&#43;202E›", "‹U&#43;200B›")
		if p == "/" {
			mustContain(t, body, "‹U&#43;001B›", "‹U&#43;0000›")
			// Hostile URLs are shown as text, never as links.
			for _, u := range []string{"evil.example", "javascript:alert(1)"} {
				for _, tag := range tagRe.FindAllString(body, -1) {
					if strings.Contains(tag, u) {
						t.Errorf("hostile URL in a tag: %s", tag)
					}
				}
			}
			// Only the known-good services and pages are links, plus one
			// hostile URL on the allowed host, whose path is escaped.
			if n := strings.Count(body, `href="https://`); n != 9 {
				t.Errorf("%d external links, want 9", n)
			}
			mustContain(t, body, `href="https://svc.`+testDomain+`/x/%22%3E%3Cscript%3Ealert%281%29%3C/script%3E"`)
		} else {
			// ANSI colour codes are stripped from log lines.
			logs := body[strings.Index(body, `<pre class="logs">`):]
			mustNotContain(t, logs, "[31m", "[0m")
			mustContain(t, body, "&lt;/pre&gt;&lt;script&gt;")
		}
	}
}

func TestTailnetListener(t *testing.T) {
	f := newFakes(t)
	s := newServer(t, f)
	h := s.Tailnet()
	for _, host := range []string{"evil.example", "panel.evil.ts.net", "panel.tail1234.ts.net.evil.example", "svc." + testDomain, ""} {
		res, body := get(t, h, "GET", host, "/")
		if res.StatusCode != http.StatusMisdirectedRequest || strings.Contains(body, "thing") {
			t.Errorf("host %q: %d", host, res.StatusCode)
		}
	}
	for _, host := range []string{"panel." + testDomain, "PANEL." + strings.ToUpper(testDomain) + ".", "panel", "panel.agent-platform.svc.cluster.local:8080", "10.42.0.7:8080", "[::1]:8080", "localhost:8080"} {
		if res, _ := get(t, h, "GET", host, "/healthz"); res.StatusCode != 200 {
			t.Errorf("host %q: %d", host, res.StatusCode)
		}
	}
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH", "OPTIONS"} {
		res, _ := get(t, h, m, "localhost", "/")
		if res.StatusCode != 405 || res.Header.Get("Allow") != "GET, HEAD" {
			t.Errorf("%s: %d", m, res.StatusCode)
		}
	}
	res, body := get(t, h, "GET", "localhost", "/metrics")
	if res.StatusCode != 200 || !strings.Contains(body, "ap_panel_http_requests_total") || !strings.Contains(body, "ap_panel_go_memory_bytes") {
		t.Errorf("metrics: %d", res.StatusCode)
	}
	res, _ = get(t, h, "HEAD", "localhost", "/")
	if res.StatusCode != 200 {
		t.Errorf("HEAD: %d", res.StatusCode)
	}
	for _, p := range []string{"/nope", "/login", "/oauth/callback", "/static/", "/services"} {
		if res, _ := get(t, h, "GET", "localhost", p); res.StatusCode != 404 {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
	res, body = get(t, h, "GET", "localhost", "/static/panel.css")
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/css") || !strings.Contains(body, "prefers-color-scheme:dark") {
		t.Errorf("css: %d", res.StatusCode)
	}
}

func TestSecurityHeaders(t *testing.T) {
	f := newFakes(t)
	s := newServer(t, f)
	res, _ := get(t, s.Tailnet(), "GET", "localhost", "/")
	h := res.Header
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "style-src 'self'", "form-action 'none'", "frame-ancestors 'none'", "base-uri 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "script-src") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP allows scripts: %q", csp)
	}
	for k, v := range map[string]string{
		"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "no-referrer",
		"Cache-Control": "no-store", "Content-Type": "text/html; charset=utf-8", "Cross-Origin-Opener-Policy": "same-origin",
	} {
		if h.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, h.Get(k), v)
		}
	}
}

func TestCleanText(t *testing.T) {
	cases := map[string]string{
		"plain":       "plain",
		"a\nb\tc":     "a b c",
		"‮abc":        "‹U+202E›abc",
		"bad\xffutf8": "bad‹?›utf8",
		"ź́́́":       "ź́",
		" ":           "‹U+2028›",
	}
	for in, want := range cases {
		if got := text(in, 100); got != want {
			t.Errorf("text(%q) = %q, want %q", in, got, want)
		}
	}
	if got := text(strings.Repeat("é", 300), 10); got != strings.Repeat("é", 10)+"…" {
		t.Errorf("truncation: %q", got)
	}
	if got := logText("\x1b[1;31mred\x1b[0m\tx\x07"); got != "red    x‹U+0007›" {
		t.Errorf("logText: %q", got)
	}
}

func TestTailnetLink(t *testing.T) {
	svc := "svc." + testDomain
	ok := map[string]string{
		"https://" + svc + "/thing/":         "https://" + svc + "/thing/",
		"HTTPS://SVC.TAIL1234.TS.NET/thing/": "https://" + svc + "/thing/",
	}
	for in, want := range ok {
		if l := tailnetLink(in, svc); l.Href != want {
			t.Errorf("%q: href %q", in, l.Href)
		}
	}
	for _, in := range append(hostileURLs, "http://"+svc+"/x/", "https://"+svc, "https://"+svc+"/x?y=1", "https://"+svc+"/x#f", "https://user@"+svc+"/") {
		if l := tailnetLink(in, svc); l.Href != "" && in != hostileURLs[len(hostileURLs)-1] {
			t.Errorf("%q linked as %q", in, l.Href)
		}
	}
	if l := tailnetLink("https://"+svc+"/x/", ""); l.Href != "" {
		t.Error("linked with no configured domain")
	}
}

func TestOverviewWithoutSharing(t *testing.T) {
	f := newFakes(t)
	f.set(func(f *fakes) { f.noShares = true })
	s := newServer(t, f)
	_, body := get(t, s.Tailnet(), "GET", "panel."+testDomain, "/")
	pages := section(t, body, "pages")
	mustContain(t, pages, "report-x", "no public links")
	mustNotContain(t, pages, "unavailable", `class="tag">public`)
}
