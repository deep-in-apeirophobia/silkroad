package web

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-platform/panel/internal/source"
)

// hostile is put in every text field in the hostile tests.
const hostile = "<script>alert(1)</script>\"><img src=x onerror=alert(1)>'‮evil​\x1b[31m\x00{{.}}<a href=javascript:alert(1)>x</a>"

var hostileURLs = []string{
	"javascript:alert(1)",
	"https://evil.example/thing/",
	"https://svc.tail1234.ts.net@evil.example/",
	"//evil.example/",
	"https://svc.tail1234.ts.net:444/x/",
	"data:text/html,<script>alert(1)</script>",
	"https://svc.tail1234.ts.net/x/\"><script>alert(1)</script>",
}

const testDomain = "tail1234.ts.net"

var fixedNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// fakes are the gateway, VictoriaMetrics and VictoriaLogs.
type fakes struct {
	gw, vm, vl *httptest.Server
	tokenFile  string

	mu         sync.Mutex
	gwDown     bool
	vmDown     bool
	vlDown     bool
	errQDown   bool // only the error-rate query fails
	noMessages bool // gateway without GET /v1/messages
	noShares   bool // gateway without GET /v1/shares
	hostile    bool
	badMethods []string
	badAuth    int
	vmQueries  []string
	vlQueries  []string
}

func newFakes(t *testing.T) *fakes {
	t.Helper()
	f := &fakes{}
	f.tokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f.tokenFile, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.gw = httptest.NewServer(http.HandlerFunc(f.gateway))
	f.vm = httptest.NewServer(http.HandlerFunc(f.victoriaMetrics))
	f.vl = httptest.NewServer(http.HandlerFunc(f.victoriaLogs))
	t.Cleanup(func() { f.gw.Close(); f.vm.Close(); f.vl.Close() })
	return f
}

func (f *fakes) set(fn func(f *fakes)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakes) state() fakes {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakes{gwDown: f.gwDown, vmDown: f.vmDown, vlDown: f.vlDown, errQDown: f.errQDown, noMessages: f.noMessages, noShares: f.noShares, hostile: f.hostile}
}

func (f *fakes) config() Config {
	client := &http.Client{Timeout: 2 * time.Second}
	return Config{
		Gateway:              &source.Gateway{BaseURL: f.gw.URL, TokenFile: f.tokenFile, Client: client},
		Metrics:              &source.Metrics{BaseURL: f.vm.URL, Client: client},
		Logs:                 &source.Logs{BaseURL: f.vl.URL, Client: client},
		TailnetDomain:        testDomain,
		ShareHosts:           []string{" Share.Example. "},
		ShareWildcardDomains: []string{"Shares.Example"},
		Timeout:              2 * time.Second,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:                  func() time.Time { return fixedNow },
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (f *fakes) gateway(w http.ResponseWriter, r *http.Request) {
	st := f.state()
	f.mu.Lock()
	if r.Method != http.MethodGet {
		f.badMethods = append(f.badMethods, r.Method+" "+r.URL.Path)
	}
	if r.Header.Get("Authorization") != "Bearer test-token" {
		f.badAuth++
	}
	f.mu.Unlock()
	if st.gwDown {
		writeJSON(w, 503, map[string]any{"error": map[string]string{"code": "unavailable", "message": "down <b>for</b> maintenance"}})
		return
	}
	s := func(normal string) string {
		if st.hostile {
			return normal + hostile
		}
		return normal
	}
	svcURL := "https://svc." + testDomain + "/thing/"
	pageURL := "https://pages." + testDomain + "/report-x/"
	services := []map[string]any{{
		"name": "thing", "owner": s("sa:agents-main:agent"), "protected": true, "public": false,
		"spec": map[string]any{"image": s("ghcr.io/o/thing:abc"), "port": 8080, "size": "small", "metrics": true, "secrets": []string{s("STRIPE_KEY")}},
		"url":  svcURL, "internal_url": s("http://thing.services.svc.cluster.local:8080"),
		"status": "ready", "message": s(""), "updated_at": "2026-12-08T11:00:00Z",
	}, {
		"name": "broken-one", "owner": "sa:agents-main:agent", "spec": map[string]any{"image": "ghcr.io/o/b:1", "port": 8080},
		"url": "https://svc." + testDomain + "/broken-one/", "status": "failed", "message": s("CrashLoopBackOff: exit 1"), "updated_at": "2026-12-08T10:00:00Z",
	}}
	if st.hostile {
		for i, u := range hostileURLs {
			services = append(services, map[string]any{
				"name": hostile + fmt.Sprint(i), "owner": hostile, "status": hostile, "message": hostile,
				"url": u, "updated_at": hostile, "spec": map[string]any{"image": hostile, "size": hostile},
			})
		}
	}
	exp := "2026-12-09T12:00:00Z"
	pages := []map[string]any{
		{"name": "report-x", "url": pageURL, "generation": "g1", "owner": s("sa:agents-main:agent"), "files": 3, "bytes": 123456, "published_at": "2026-12-01T00:00:00Z", "expires_at": exp, "pinned": false},
		{"name": "kept", "url": "https://pages." + testDomain + "/kept/", "generation": "k2", "owner": "admin", "files": 1, "bytes": 10, "published_at": "2026-11-01T00:00:00Z", "expires_at": nil, "pinned": true},
	}
	if st.hostile {
		for _, u := range hostileURLs {
			pages = append(pages, map[string]any{"name": hostile, "url": u, "owner": hostile, "expires_at": hostile, "published_at": hostile})
		}
	}
	switch r.URL.Path {
	case "/v1/services":
		writeJSON(w, 200, map[string]any{"services": services})
	case "/v1/services/thing":
		writeJSON(w, 200, services[0])
	case "/v1/services/thing/logs":
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "gateway log line one\n%s\n", s("gateway log line two"))
	case "/v1/pages":
		writeJSON(w, 200, map[string]any{"pages": pages})
	case "/v1/shares":
		if st.noShares {
			writeJSON(w, 404, map[string]any{"error": map[string]string{"code": "not_found", "message": "no route"}})
			return
		}
		shares := []map[string]any{
			{"id": "0123456789abcdef0123456789abcdef", "page": "report-x", "generation": "g1", "expires_at": "2026-12-09T12:00:00Z"},
			{"id": "fedcba9876543210fedcba9876543210", "page": "report-x", "generation": "g1", "expires_at": "2026-12-20T12:00:00Z"},
			{"id": "11111111111111111111111111111111", "page": "report-x", "generation": "g1", "expires_at": nil, "slug": "report",
				"url": "https://share.example/report/", "holds_generation": true},
			{"id": "22222222222222222222222222222222", "page": "kept", "generation": "k1", "expires_at": "2026-12-12T12:00:00Z", "slug": "old-kept",
				"url": "https://share.example/old-kept/", "holds_generation": true},
			{"id": "33333333333333333333333333333333", "page": "vanished", "generation": "v1", "expires_at": nil, "slug": "vanished",
				"url": "https://share.example/vanished/", "holds_generation": true},
			{"id": "44444444444444444444444444444444", "page": "vanished", "generation": "v1", "expires_at": nil, "slug": "app",
				"url": "https://app.shares.example/", "holds_generation": true, "subdomain": true},
			{"id": "55555555555555555555555555555555", "page": "vanished", "generation": "v1", "expires_at": nil, "slug": "app",
				"url": "https://other.shares.example/", "holds_generation": true, "subdomain": true},
		}
		if st.hostile {
			shares = append(shares, map[string]any{"id": hostile, "page": hostile, "expires_at": hostile, "slug": hostile, "url": "https://evil.example/x/"})
		}
		writeJSON(w, 200, map[string]any{"shares": shares})
	case "/v1/identities":
		writeJSON(w, 200, map[string]any{"identities": []map[string]any{
			{"name": "admin", "kind": "admin", "created_at": "2026-01-01T00:00:00Z"},
			{"name": s("ci-bot"), "kind": s("ci"), "created_at": "2026-02-01T00:00:00Z"},
		}})
	case "/v1/grants":
		writeJSON(w, 200, map[string]any{"grants": []map[string]any{
			{"identity": "sa:services:thing", "channel": "email", "to": s("email:bob@example.com")},
		}})
	case "/v1/messages":
		if st.noMessages {
			writeJSON(w, 404, map[string]any{"error": map[string]string{"code": "not_found", "message": "no route"}})
			return
		}
		writeJSON(w, 200, map[string]any{"messages": []map[string]any{
			{"id": "msg_1", "identity": s("sa:agents-main:agent"), "channel": "telegram", "to": "owner",
				"body": s("deploy finished") + strings.Repeat("x", 400), "body_truncated": true, "status": "sent", "created_at": "2026-12-08T11:58:00Z"},
			{"id": "msg_2", "identity": "sa:services:thing", "channel": "email", "to": s("email:bob@example.com"), "subject": s("hello"),
				"body": s("hi bob"), "status": "failed", "error": s("provider rejected"), "created_at": "2026-12-08T11:00:00Z"},
		}})
	default:
		writeJSON(w, 404, map[string]any{"error": map[string]string{"code": "not_found", "message": "no"}})
	}
}

func vec(samples ...map[string]any) map[string]any {
	return map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": samples}}
}

func smp(v float64, labels ...string) map[string]any {
	m := map[string]string{}
	for i := 0; i+1 < len(labels); i += 2 {
		m[labels[i]] = labels[i+1]
	}
	return map[string]any{"metric": m, "value": []any{1765195200, fmt.Sprint(v)}}
}

const mib = 1 << 20

func (f *fakes) victoriaMetrics(w http.ResponseWriter, r *http.Request) {
	st := f.state()
	q := r.URL.Query().Get("query")
	f.mu.Lock()
	f.vmQueries = append(f.vmQueries, q)
	f.mu.Unlock()
	if st.vmDown {
		http.Error(w, "connection refused <b>", 502)
		return
	}
	if r.URL.Path != "/api/v1/query" {
		http.NotFound(w, r)
		return
	}
	pods := func(vals ...float64) map[string]any {
		var out []map[string]any
		names := [][2]string{
			{"services", "thing-6d4f9c7b8-x2x9z"},
			{"services", "broken-one-5f6d7c8b9-abcde"},
			{"agents-main", "cluster-main-0"},
			{"agents-untrusted", "cluster-untrusted-0"},
			{"agent-platform", "gateway-7c9d8f6b5-qwert"},
		}
		for i, n := range names {
			if i < len(vals) {
				out = append(out, smp(vals[i], "namespace", n[0], "pod", n[1]))
			}
		}
		if st.hostile {
			out = append(out, smp(5*mib, "namespace", "agents-main", "pod", hostile))
		}
		return vec(out...)
	}
	switch {
	case strings.Contains(q, "node_memory_MemAvailable_bytes"):
		writeJSON(w, 200, vec(smp(2.5*1024*mib)))
	case strings.Contains(q, "node_memory_MemTotal_bytes"):
		writeJSON(w, 200, vec(smp(8*1024*mib)))
	case strings.Contains(q, "node_filesystem_avail_bytes"):
		writeJSON(w, 200, vec(smp(800*1024*mib)))
	case strings.Contains(q, "node_filesystem_size_bytes"):
		writeJSON(w, 200, vec(smp(1000*1024*mib)))
	case strings.Contains(q, "container_memory_working_set_bytes"):
		writeJSON(w, 200, pods(32*mib, 60*mib, 2000*mib, 700*mib, 90*mib))
	case strings.Contains(q, "container_spec_memory_limit_bytes"):
		writeJSON(w, 200, pods(64*mib, 64*mib, 3584*mib, 1536*mib, 192*mib))
	case strings.Contains(q, "kube_pod_container_status_restarts_total"):
		writeJSON(w, 200, pods(0, 17, 1, 0, 0))
	case strings.Contains(q, `code=~"5.."`):
		if st.errQDown {
			http.Error(w, "query timed out", 502)
			return
		}
		writeJSON(w, 200, vec(smp(0.05, "namespace", "services", "pod", "thing-6d4f9c7b8-x2x9z")))
	case strings.Contains(q, "http_requests_total"):
		writeJSON(w, 200, vec(smp(2.5, "namespace", "services", "pod", "thing-6d4f9c7b8-x2x9z")))
	default:
		writeJSON(w, 200, vec())
	}
}

func (f *fakes) victoriaLogs(w http.ResponseWriter, r *http.Request) {
	st := f.state()
	r.ParseForm()
	f.mu.Lock()
	f.vlQueries = append(f.vlQueries, r.PostForm.Get("query"))
	f.mu.Unlock()
	if st.vlDown {
		http.Error(w, "logs store down", 503)
		return
	}
	if r.URL.Path != "/select/logsql/query" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	enc := json.NewEncoder(w)
	// Newest first, as the query asks.
	enc.Encode(map[string]string{"_time": "2026-12-08T11:59:30Z", "_msg": "listening on :8080", "pod": "thing-6d4f9c7b8-x2x9z", "service": "thing"})
	msg := "started"
	if st.hostile {
		msg = "\x1b[31m</pre><script>alert(1)</script>\x1b[0m" + hostile
	}
	enc.Encode(map[string]string{"_time": "2026-12-08T11:59:00Z", "_msg": msg, "pod": "thing-6d4f9c7b8-x2x9z", "service": "thing"})
}

// --- assertions on rendered HTML ---

var (
	// html/template escapes < and > in text and attribute values, so every
	// raw "<...>" in the output is a real tag.
	tagRe  = regexp.MustCompile(`<(/?)([a-zA-Z!][a-zA-Z0-9-]*)([^<>]*)>`)
	attrRe = regexp.MustCompile(`\s(href|src|action|formaction|style|on[a-z]+)\s*=\s*("[^"]*"|'[^']*'|[^\s>]+)`)
)

// The tags the templates use; an injected tag would show up as another.
var allowedTags = map[string]bool{
	"html": true, "head": true, "meta": true, "title": true, "link": true, "body": true, "header": true,
	"main": true, "nav": true, "section": true, "h1": true, "h2": true, "h3": true, "p": true, "a": true, "span": true,
	"div": true, "table": true, "thead": true, "tbody": true, "tr": true, "th": true, "td": true,
	"small": true, "time": true, "b": true, "form": true, "input": true, "button": true, "dl": true,
	"dt": true, "dd": true, "pre": true, "!doctype": true,
}

func checkHTML(t *testing.T, body string) {
	t.Helper()
	b := strings.Replace(body, "<!doctype html>", "", 1)
	if strings.Count(b, "<") != len(tagRe.FindAllString(b, -1)) {
		t.Errorf("a raw < outside a well-formed tag")
	}
	var attrs [][]string
	for _, m := range tagRe.FindAllStringSubmatch(b, -1) {
		if !allowedTags[strings.ToLower(m[2])] {
			t.Errorf("unexpected tag <%s> in output", m[2])
		}
		attrs = append(attrs, attrRe.FindAllStringSubmatch(m[3], -1)...)
	}
	for _, m := range attrs {
		name, val := strings.ToLower(m[1]), strings.Trim(m[2], `"'`)
		switch name {
		case "href":
			if !(strings.HasPrefix(val, "/static/panel.css?v=") || strings.HasPrefix(val, "/") && !strings.HasPrefix(val, "//") ||
				strings.HasPrefix(val, "#") ||
				strings.HasPrefix(val, "https://svc."+testDomain+"/") || strings.HasPrefix(val, "https://pages."+testDomain+"/") ||
				strings.HasPrefix(val, "https://share.example/") || val == "https://app.shares.example/") {
				t.Errorf("link to a disallowed target: href=%q", val)
			}
		case "action":
			if val != "/login" && val != "/logout" {
				t.Errorf("form action %q", val)
			}
		default:
			t.Errorf("attribute %s=%q must not appear", name, val)
		}
	}
}
