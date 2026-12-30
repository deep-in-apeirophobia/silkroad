package ap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// pagesGateway is a fake gateway for the streaming page and artifact
// endpoints. It unpacks published archives and keeps artifacts in memory.
type pagesGateway struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	published map[string]map[string]string // page -> path -> content
	queries   []string
	artifacts map[string][]byte
	putLength []int64 // Content-Length of each artifact PUT (-1 if chunked)
	calls     int
}

func newPagesGateway(t *testing.T) *pagesGateway {
	g := &pagesGateway{t: t, published: map[string]map[string]string{}, artifacts: map[string][]byte{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func writeErr(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	io.WriteString(w, body)
}

func (g *pagesGateway) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.calls++
	g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer ap_test" {
		writeErr(w, 401, `{"error":{"code":"unauthorized","message":"bad token"}}`)
		return
	}
	switch p := r.URL.Path; {
	case r.Method == "PUT" && p == "/v1/pages/taken":
		io.Copy(io.Discard, r.Body)
		writeErr(w, 403, `{"error":{"code":"forbidden","message":"page taken belongs to sa:agents:other"}}`)
	case r.Method == "PUT" && strings.HasPrefix(p, "/v1/pages/"):
		g.publish(w, r, strings.TrimPrefix(p, "/v1/pages/"))
	case r.Method == "POST" && strings.HasSuffix(p, "/pin"):
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/v1/pages/"), "/pin")
		notified := r.URL.Query().Get("notified")
		if notified == "" {
			notified = "true"
		}
		writeErr(w, 403, `{"error":{"code":"grant_required","message":"only the owner can pin pages",`+
			`"owner_command":"ap page pin `+name+`","owner_notified":`+notified+`}}`)
	case r.Method == "PUT" && strings.HasPrefix(p, "/v1/artifacts/"):
		if ct := r.Header.Get("Content-Type"); ct != "application/octet-stream" {
			g.t.Errorf("artifact Content-Type = %q", ct)
		}
		h := sha256.New()
		var buf bytes.Buffer
		n, err := io.Copy(io.MultiWriter(h, &buf), r.Body)
		if err != nil {
			g.t.Errorf("reading artifact: %v", err)
		}
		key := strings.TrimPrefix(p, "/v1/artifacts/")
		g.mu.Lock()
		g.artifacts[key] = buf.Bytes()
		g.putLength = append(g.putLength, r.ContentLength)
		g.mu.Unlock()
		fmt.Fprintf(w, `{"key":%q,"bytes":%d,"sha256":%q,"updated_at":"2026-12-08T10:00:00Z"}`, key, n, hex.EncodeToString(h.Sum(nil)))
	case r.Method == "GET" && strings.HasPrefix(p, "/v1/artifacts/"):
		g.mu.Lock()
		b, ok := g.artifacts[strings.TrimPrefix(p, "/v1/artifacts/")]
		g.mu.Unlock()
		if !ok {
			writeErr(w, 404, `{"error":{"code":"not_found","message":"no such artifact"}}`)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		w.Write(b)
	default:
		writeErr(w, 404, `{"error":{"code":"not_found","message":"no route"}}`)
	}
}

func (g *pagesGateway) publish(w http.ResponseWriter, r *http.Request, name string) {
	if ct := r.Header.Get("Content-Type"); ct != "application/gzip" {
		g.t.Errorf("publish Content-Type = %q", ct)
	}
	gz, err := gzip.NewReader(r.Body)
	if err != nil {
		g.t.Errorf("publish body is not gzip: %v", err)
		writeErr(w, 400, `{"error":{"code":"invalid_request","message":"not gzip"}}`)
		return
	}
	files := map[string]string{}
	var total int64
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			g.t.Errorf("bad tar: %v", err)
			writeErr(w, 400, `{"error":{"code":"invalid_request","message":"bad tar"}}`)
			return
		}
		if h.Typeflag != tar.TypeReg {
			g.t.Errorf("tar entry %s has type %c", h.Name, h.Typeflag)
		}
		if strings.HasPrefix(h.Name, "/") || strings.Contains(h.Name, "..") {
			g.t.Errorf("unsafe tar path %q", h.Name)
		}
		b, _ := io.ReadAll(tr)
		files[h.Name] = string(b)
		total += int64(len(b))
	}
	g.mu.Lock()
	g.published[name] = files
	g.queries = append(g.queries, r.URL.RawQuery)
	g.mu.Unlock()
	fmt.Fprintf(w, `{"name":%q,"url":"https://pages.example.ts.net/%s/","generation":"g1","files":%d,"bytes":%d,`+
		`"published_at":"2026-12-08T10:00:00Z","expires_at":"2027-01-07T10:00:00Z","pinned":false}`, name, name, len(files), total)
}

func (g *pagesGateway) run(t *testing.T, stdin io.Reader, args ...string) result {
	t.Helper()
	withDefaultTokenFile(t, filepath.Join(t.TempDir(), "absent"))
	var out, errb bytes.Buffer
	env := envFunc(map[string]string{"AP_GATEWAY_URL": g.srv.URL, "AP_API_KEY": "ap_test"})
	code := Run(args, stdin, &out, &errb, env)
	return result{code, out.String(), errb.String()}
}

func mkfiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPublishDirectoryRoundTrip(t *testing.T) {
	g := newPagesGateway(t)
	root := filepath.Join(t.TempDir(), "My_Report v2")
	want := map[string]string{
		"index.html":          `<link rel="stylesheet" href="css/site.css">`,
		"css/site.css":        "body{}",
		"img/deep/a.svg":      "<svg/>",
		".well-known/x.txt":   "dotfiles are published too",
		"data/empty.json":     "",
		"data/spaces in.json": "{}",
	}
	mkfiles(t, root, want)
	if err := os.MkdirAll(filepath.Join(root, "empty-dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	r := g.run(t, nil, "publish", root, "--ttl-days", "7")
	if r.code != ExitOK {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if r.stdout != "https://pages.example.ts.net/my-report-v2/\n" {
		t.Errorf("stdout = %q", r.stdout)
	}
	if !strings.Contains(r.stderr, "6 files") || !strings.Contains(r.stderr, "2027-01-07") {
		t.Errorf("stderr = %q", r.stderr)
	}
	got := g.published["my-report-v2"]
	if len(got) != len(want) {
		t.Errorf("published %d files, want %d: %v", len(got), len(want), got)
	}
	for name, content := range want {
		if got[name] != content {
			t.Errorf("%s = %q, want %q", name, got[name], content)
		}
	}
	if g.queries[0] != "ttl_days=7" {
		t.Errorf("query = %q", g.queries[0])
	}

	// --name overrides the default; no --ttl-days sends no query.
	r = g.run(t, nil, "publish", "--json", "--name", "site-2", root)
	if r.code != ExitOK {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	out := decodeJSON(t, r.stdout)
	if out["url"] != "https://pages.example.ts.net/site-2/" || out["files"] != float64(6) {
		t.Errorf("json = %v", out)
	}
	if g.queries[1] != "" {
		t.Errorf("query = %q", g.queries[1])
	}
}

func TestPublishSingleFile(t *testing.T) {
	g := newPagesGateway(t)
	dir := t.TempDir()
	mkfiles(t, dir, map[string]string{"Weekly Summary.HTML": "<h1>hi</h1>", "chart.svg": "<svg/>"})

	r := g.run(t, nil, "publish", filepath.Join(dir, "Weekly Summary.HTML"))
	if r.code != ExitOK {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if r.stdout != "https://pages.example.ts.net/weekly-summary/\n" {
		t.Errorf("stdout = %q", r.stdout)
	}
	if got := g.published["weekly-summary"]; len(got) != 1 || got["index.html"] != "<h1>hi</h1>" {
		t.Errorf("published = %v", got)
	}

	// A non-HTML file keeps its name, and the printed URL points at it.
	r = g.run(t, nil, "publish", filepath.Join(dir, "chart.svg"))
	if r.code != ExitOK {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if r.stdout != "https://pages.example.ts.net/chart/chart.svg\n" {
		t.Errorf("stdout = %q", r.stdout)
	}
	if got := g.published["chart"]; got["chart.svg"] != "<svg/>" {
		t.Errorf("published = %v", got)
	}
}

func TestPublishRefusedBeforeUpload(t *testing.T) {
	g := newPagesGateway(t)
	tmp := t.TempDir()

	ok := filepath.Join(tmp, "ok")
	mkfiles(t, ok, map[string]string{"index.html": "x"})

	withLink := filepath.Join(tmp, "withlink")
	mkfiles(t, withLink, map[string]string{"index.html": "x"})
	if err := os.Symlink("/etc/passwd", filepath.Join(withLink, "passwd")); err != nil {
		t.Fatal(err)
	}

	withFifo := filepath.Join(tmp, "withfifo")
	mkfiles(t, withFifo, map[string]string{"index.html": "x"})
	if err := syscall.Mkfifo(filepath.Join(withFifo, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}

	tooMany := filepath.Join(tmp, "toomany")
	if err := os.MkdirAll(tooMany, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= maxPageFiles; i++ {
		if err := os.WriteFile(filepath.Join(tooMany, fmt.Sprintf("f%d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	tooBig := filepath.Join(tmp, "toobig")
	mkfiles(t, tooBig, map[string]string{"index.html": "x"})
	f, err := os.Create(filepath.Join(tooBig, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	// Sparse: the size counts, the disk does not.
	if err := f.Truncate(maxPageBytes); err != nil {
		t.Fatal(err)
	}
	f.Close()

	empty := filepath.Join(tmp, "empty")
	if err := os.MkdirAll(filepath.Join(empty, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"publish", withLink}, "passwd (symlink)"},
		{[]string{"publish", withFifo}, "pipe (not a regular file)"},
		{[]string{"publish", tooMany}, "more than 5000 files"},
		{[]string{"publish", tooBig}, "over the 100.0 MiB page limit"},
		{[]string{"publish", empty}, "no files"},
		{[]string{"publish", filepath.Join(tmp, "missing")}, "no such file"},
		{[]string{"publish", ok, "--name", "Bad_Name"}, "invalid page name"},
		{[]string{"publish", ok, "--name", "healthz"}, "reserved"},
		{[]string{"publish", ok, "--ttl-days", "31"}, "between 1 and 30"},
		{[]string{"publish", ok, "--ttl-days", "-1"}, "between 1 and 30"},
		{[]string{"publish"}, "usage"},
	} {
		r := g.run(t, nil, tc.args...)
		if r.code != ExitUsage {
			t.Errorf("%v: exit %d, want %d", tc.args, r.code, ExitUsage)
		}
		if !strings.Contains(r.stderr, tc.want) {
			t.Errorf("%v: stderr %q missing %q", tc.args, r.stderr, tc.want)
		}
	}
	if g.calls != 0 {
		t.Errorf("refused publishes reached the gateway %d times", g.calls)
	}

	// Exactly at the limits is fine.
	if err := os.Remove(filepath.Join(tooMany, "f0")); err != nil {
		t.Fatal(err)
	}
	if r := g.run(t, nil, "publish", tooMany); r.code != ExitOK {
		t.Errorf("5000 files: exit %d: %s", r.code, r.stderr)
	}
}

func TestPublishGatewayError(t *testing.T) {
	g := newPagesGateway(t)
	dir := filepath.Join(t.TempDir(), "taken")
	mkfiles(t, dir, map[string]string{"index.html": "x"})
	r := g.run(t, nil, "publish", dir)
	if r.code != ExitForbidden || !strings.Contains(r.stderr, "belongs to") || r.stdout != "" {
		t.Errorf("%+v", r)
	}
}

func TestPagePinNeedsOwner(t *testing.T) {
	g := newPagesGateway(t)
	r := g.run(t, nil, "page", "pin", "my-site")
	if r.code != ExitForbidden {
		t.Fatalf("exit %d, want %d", r.code, ExitForbidden)
	}
	for _, s := range []string{"grant_required", "ap page pin my-site", "owner must run"} {
		if !strings.Contains(r.stderr, s) {
			t.Errorf("stderr missing %q:\n%s", s, r.stderr)
		}
	}

	r = g.run(t, nil, "page", "pin", "my-site", "--json")
	e := decodeJSON(t, r.stdout)["error"].(map[string]any)
	if r.code != ExitForbidden || e["code"] != "grant_required" || e["owner_command"] != "ap page pin my-site" || e["retryable"] != false {
		t.Errorf("exit %d, json %v", r.code, e)
	}

	if r := g.run(t, nil, "page", "pin", "-x"); r.code != ExitUsage {
		t.Errorf("bad flag: exit %d", r.code)
	}
}

func TestOwnerNotNotified(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"POST /v1/pages/a/pin": {403,
		`{"error":{"code":"grant_required","message":"owner only","owner_command":"ap page pin a","owner_notified":false}}`}})
	r := g.run(t, "", "page", "pin", "a")
	if r.code != ExitForbidden || !strings.Contains(r.stderr, "NOT been notified") || strings.Contains(r.stderr, "has been notified") {
		t.Errorf("exit %d, stderr %q", r.code, r.stderr)
	}
	r = g.run(t, "", "page", "pin", "a", "--json")
	if e := decodeJSON(t, r.stdout)["error"].(map[string]any); e["owner_notified"] != false {
		t.Errorf("json = %v", e)
	}
}

func TestPageCommands(t *testing.T) {
	one := `{"name":"a","url":"https://pages.example.ts.net/a/","files":3,"bytes":2048,"published_at":"2026-12-08T10:00:00Z","expires_at":null,"pinned":true,"owner":"admin"}`
	g := newFakeGateway(t, map[string]response{
		"GET /v1/pages":          {200, `{"pages":[` + one + `]}`},
		"GET /v1/pages/a":        {200, one},
		"DELETE /v1/pages/a":     {204, ""},
		"DELETE /v1/pages/a/pin": {200, strings.Replace(one, `"expires_at":null,"pinned":true`, `"expires_at":"2027-01-07T10:00:00Z","pinned":false`, 1)},
	})
	r := g.run(t, "", "page", "list")
	if r.code != ExitOK || !strings.Contains(r.stdout, "pinned") || !strings.Contains(r.stdout, "2.0 KiB") {
		t.Errorf("list: %+v", r)
	}
	r = g.run(t, "", "page", "show", "a")
	if r.code != ExitOK || !strings.Contains(r.stdout, "https://pages.example.ts.net/a/") {
		t.Errorf("show: %+v", r)
	}
	r = g.run(t, "", "page", "unpin", "a")
	if r.code != ExitOK || !strings.Contains(r.stdout, "2027-01-07") {
		t.Errorf("unpin: %+v", r)
	}
	r = g.run(t, "", "page", "rm", "a", "--json")
	if r.code != ExitOK || decodeJSON(t, r.stdout)["ok"] != true {
		t.Errorf("rm: %+v", r)
	}
	if r := g.run(t, "", "page", "show", "b"); r.code != ExitError {
		t.Errorf("missing page: exit %d", r.code)
	}
	if r := g.run(t, "", "page", "rm", "../x"); r.code != ExitUsage {
		t.Errorf("bad name: exit %d", r.code)
	}
	if n := len(g.requests); n != 5 {
		t.Errorf("%d requests, want 5", n)
	}
}

// genReader yields n deterministic pseudo-random bytes without holding them.
type genReader struct {
	n, off int64
}

func (g *genReader) Read(p []byte) (int, error) {
	if g.off >= g.n {
		return 0, io.EOF
	}
	if int64(len(p)) > g.n-g.off {
		p = p[:g.n-g.off]
	}
	for i := range p {
		x := uint64(g.off + int64(i))
		x ^= x >> 7
		x *= 0x9e3779b97f4a7c15
		p[i] = byte(x >> 56)
	}
	g.off += int64(len(p))
	return len(p), nil
}

func TestArtifactPutGetStream(t *testing.T) {
	g := newPagesGateway(t)
	const size = 24<<20 + 13
	data, _ := io.ReadAll(&genReader{n: size})
	sum := sha256.Sum256(data)
	src := filepath.Join(t.TempDir(), "build.tar")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}

	// From a file: key defaults to the base name; Content-Length is sent.
	r := g.run(t, nil, "artifact", "put", src, "--json")
	if r.code != ExitOK {
		t.Fatalf("put: exit %d: %s", r.code, r.stderr)
	}
	out := decodeJSON(t, r.stdout)
	if out["key"] != "build.tar" || out["bytes"] != float64(size) || out["sha256"] != hex.EncodeToString(sum[:]) {
		t.Errorf("put json = %v", out)
	}
	if g.putLength[0] != size {
		t.Errorf("Content-Length = %d, want %d", g.putLength[0], size)
	}

	// From stdin, chunked, to a nested key.
	r = g.run(t, &genReader{n: size}, "artifact", "put", "-", "runs/42/build.tar")
	if r.code != ExitOK {
		t.Fatalf("put -: exit %d: %s", r.code, r.stderr)
	}
	if !strings.HasPrefix(r.stdout, "runs/42/build.tar 25165837 sha256:"+hex.EncodeToString(sum[:])) {
		t.Errorf("put - stdout = %q", r.stdout)
	}
	if g.putLength[1] != -1 {
		t.Errorf("stdin Content-Length = %d, want chunked", g.putLength[1])
	}
	if !bytes.Equal(g.artifacts["runs/42/build.tar"], data) {
		t.Error("stdin upload content differs")
	}

	// Get to stdout.
	r = g.run(t, nil, "artifact", "get", "runs/42/build.tar", "-o", "-")
	if r.code != ExitOK {
		t.Fatalf("get -: exit %d: %s", r.code, r.stderr)
	}
	if len(r.stdout) != size || sha256.Sum256([]byte(r.stdout)) != sum {
		t.Errorf("get - returned %d bytes, want %d with the same hash", len(r.stdout), size)
	}

	// Get to a file, in a directory with no file of that name yet.
	dir := t.TempDir()
	t.Chdir(dir)
	r = g.run(t, nil, "artifact", "get", "runs/42/build.tar")
	if r.code != ExitOK || r.stdout != "build.tar\n" {
		t.Fatalf("get: %+v", r)
	}
	got, err := os.ReadFile(filepath.Join(dir, "build.tar"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("downloaded file differs (err %v, %d bytes)", err, len(got))
	}
	// A second get will not clobber it without -o.
	if r := g.run(t, nil, "artifact", "get", "runs/42/build.tar"); r.code != ExitUsage || !strings.Contains(r.stderr, "already exists") {
		t.Errorf("clobber: %+v", r)
	}
	if r := g.run(t, nil, "artifact", "get", "runs/42/build.tar", "-o", "build.tar", "--json"); r.code != ExitOK ||
		decodeJSON(t, r.stdout)["bytes"] != float64(size) {
		t.Errorf("get -o: %+v", r)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("temp files left behind: %v", entries)
	}
}

func TestArtifactGetErrors(t *testing.T) {
	g := newPagesGateway(t)
	t.Chdir(t.TempDir())

	// With -o -, a --json error must not be mixed into the data on stdout.
	r := g.run(t, nil, "artifact", "get", "nope", "-o", "-", "--json")
	if r.code != ExitError || r.stdout != "" || !strings.Contains(r.stderr, `"not_found"`) {
		t.Errorf("get - missing: %+v", r)
	}
	r = g.run(t, nil, "artifact", "get", "nope")
	if r.code != ExitError {
		t.Errorf("get missing: %+v", r)
	}
	if _, err := os.Stat("nope"); err == nil {
		t.Error("failed get created a file")
	}
}

func TestArtifactKeyAndUsage(t *testing.T) {
	g := newPagesGateway(t)
	src := filepath.Join(t.TempDir(), "notes.txt")
	mkfiles(t, filepath.Dir(src), map[string]string{"notes.txt": "x"})
	for _, args := range [][]string{
		{"artifact", "put", "-"},           // stdin needs a key
		{"artifact", "put", src, "a//b"},   // empty segment
		{"artifact", "put", src, "a/../b"}, // .. segment
		{"artifact", "put", src, "/abs"},   // leading slash
		{"artifact", "put", src, "sp ace"}, // bad character
		{"artifact", "put", src, strings.Repeat("a", 513)},
		{"artifact", "put", filepath.Dir(src), "dir"}, // a directory
		{"artifact", "put", "/does/not/exist", "k"},
		{"artifact", "get"},
		{"artifact", "get", "a/./b"},
		{"artifact", "rm", "a", "b"},
		{"artifact", "ls", "a", "b"},
		{"artifact", "frob"},
	} {
		if r := g.run(t, nil, args...); r.code != ExitUsage {
			t.Errorf("%v: exit %d, want %d (%s)", args, r.code, ExitUsage, r.stderr)
		}
	}
	if g.calls != 0 {
		t.Errorf("usage errors reached the gateway %d times", g.calls)
	}
}

func TestArtifactLsRm(t *testing.T) {
	g := newFakeGateway(t, map[string]response{
		"GET /v1/artifacts":        {200, `{"artifacts":[{"key":"runs/1/log.txt","bytes":12,"updated_at":"2026-12-08T10:00:00Z"}]}`},
		"DELETE /v1/artifacts/a/b": {204, ""},
	})
	r := g.run(t, "", "artifact", "ls", "runs/")
	if r.code != ExitOK || !strings.Contains(r.stdout, "runs/1/log.txt") {
		t.Errorf("ls: %+v", r)
	}
	if q := g.requests[0].Query; q != "prefix=runs%2F" {
		t.Errorf("ls query = %q", q)
	}
	r = g.run(t, "", "artifact", "rm", "a/b")
	if r.code != ExitOK || g.requests[1].Path != "/v1/artifacts/a/b" {
		t.Errorf("rm: %+v %+v", r, g.requests[1])
	}
}

func TestDefaultPageName(t *testing.T) {
	for in, want := range map[string]string{
		"site":                  "site",
		"My Site/":              "my-site",
		"--weird__name--":       "weird-name",
		"Ünïcode":               "n-code",
		strings.Repeat("a", 70): strings.Repeat("a", 63),
	} {
		if got := defaultPageName(in, false); got != want {
			t.Errorf("defaultPageName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := defaultPageName("report.final.html", true); got != "report-final" {
		t.Errorf("file name = %q", got)
	}
}

func TestArtifactPutTooLargeEarly(t *testing.T) {
	// The gateway refuses mid-upload; the agent must see too_large, not a
	// broken-pipe error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.CopyN(io.Discard, r.Body, 1<<20)
		writeErr(w, 413, `{"error":{"code":"too_large","message":"artifact over 1 GiB"}}`)
	}))
	defer srv.Close()
	g := &pagesGateway{t: t, srv: srv}
	r := g.run(t, &genReader{n: 200 << 20}, "artifact", "put", "-", "big", "--json")
	e := decodeJSON(t, r.stdout)["error"].(map[string]any)
	if r.code != ExitError || e["code"] != "too_large" || e["retryable"] != false {
		t.Errorf("exit %d, json %v", r.code, e)
	}
}

func TestPublishFileVanishes(t *testing.T) {
	dir := t.TempDir()
	mkfiles(t, dir, map[string]string{"index.html": "x", "gone.css": "y"})
	s, err := collectSite(dir)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "gone.css"))
	err = s.writeTarGz(io.Discard)
	var lErr *localError
	if !errors.As(err, &lErr) || !strings.Contains(err.Error(), "gone.css") {
		t.Errorf("err = %v (%T), want a *localError naming gone.css", err, err)
	}
}

func TestPublishUnreadableFileRefusedBeforeUpload(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read files with mode 0")
	}
	g := newPagesGateway(t)
	site := filepath.Join(t.TempDir(), "notes")
	mkfiles(t, site, map[string]string{"index.html": "x", "private/key.pem": "k"})
	if err := os.Chmod(filepath.Join(site, "private/key.pem"), 0); err != nil {
		t.Fatal(err)
	}
	r := g.run(t, nil, "publish", site, "--json")
	e := decodeJSON(t, r.stdout)["error"].(map[string]any)
	if r.code != ExitUsage || e["retryable"] != false || !strings.Contains(e["message"].(string), "private/key.pem (cannot read: permission denied)") {
		t.Errorf("exit %d, json %v", r.code, e)
	}
	if g.calls != 0 {
		t.Errorf("reached the gateway %d times", g.calls)
	}
}

func TestPublishGenericDefaultName(t *testing.T) {
	g := newPagesGateway(t)
	tmp := t.TempDir()
	mkfiles(t, filepath.Join(tmp, "dist"), map[string]string{"index.html": "x"})
	mkfiles(t, tmp, map[string]string{"report.html": "x"})
	for _, arg := range []string{filepath.Join(tmp, "dist"), filepath.Join(tmp, "report.html")} {
		r := g.run(t, nil, "publish", arg)
		if r.code != ExitUsage || !strings.Contains(r.stderr, "too generic") || !strings.Contains(r.stderr, "--name") {
			t.Errorf("%s: %+v", arg, r)
		}
	}
	if g.calls != 0 {
		t.Errorf("reached the gateway %d times", g.calls)
	}
	// An explicit --name may be anything valid, generic or not.
	if r := g.run(t, nil, "publish", filepath.Join(tmp, "dist"), "--name", "dist"); r.code != ExitOK {
		t.Errorf("--name dist: %+v", r)
	}
	if r := g.run(t, nil, "publish", filepath.Join(tmp, "dist"), "--name", "perf-dist"); r.code != ExitOK {
		t.Errorf("--name perf-dist: %+v", r)
	}
}

func TestArtifactGetDestination(t *testing.T) {
	g := newPagesGateway(t)
	g.artifacts["runs/1/out.bin"] = []byte(strings.Repeat("z", 3<<20))
	dir := t.TempDir()

	// -o <dir> writes into it, like cp.
	r := g.run(t, nil, "artifact", "get", "runs/1/out.bin", "-o", dir)
	if want := filepath.Join(dir, "out.bin") + "\n"; r.code != ExitOK || r.stdout != want {
		t.Fatalf("-o dir: %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "out.bin")); len(b) != 3<<20 {
		t.Errorf("wrote %d bytes", len(b))
	}

	// A destination that cannot be written fails before the request.
	calls := g.calls
	if err := os.Mkdir(filepath.Join(dir, "out2.bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "out2.bin", "out.bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dest := range []string{filepath.Join(dir, "missing", "x.bin"), filepath.Join(dir, "out2.bin")} {
		r := g.run(t, nil, "artifact", "get", "runs/1/out.bin", "-o", dest, "--json")
		e := decodeJSON(t, r.stdout)["error"].(map[string]any)
		if r.code != ExitUsage || e["retryable"] != false {
			t.Errorf("-o %s: exit %d, json %v", dest, r.code, e)
		}
	}
	if g.calls != calls {
		t.Errorf("bad destinations reached the gateway %d times", g.calls-calls)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, syscall.EPIPE }

func TestArtifactGetStdoutClosedIsNotRetryable(t *testing.T) {
	g := newPagesGateway(t)
	g.artifacts["k"] = []byte("data")
	withDefaultTokenFile(t, filepath.Join(t.TempDir(), "absent"))
	var errb bytes.Buffer
	code := Run([]string{"artifact", "get", "k", "-o", "-", "--json"}, nil, failWriter{}, &errb,
		envFunc(map[string]string{"AP_GATEWAY_URL": g.srv.URL, "AP_API_KEY": "ap_test"}))
	e := decodeJSON(t, errb.String())["error"].(map[string]any)
	if code != ExitError || e["code"] != "local_error" || e["retryable"] != false ||
		!strings.Contains(e["message"].(string), "writing stdout") {
		t.Errorf("exit %d, json %v", code, e)
	}
}

func TestPublishWarnsAboutUnintendedFiles(t *testing.T) {
	g := newPagesGateway(t)
	root := t.TempDir()
	mkfiles(t, root, map[string]string{
		"index.html": "x", "site.map": "x", ".well-known/a": "x",
		".git/config": "x", ".git/HEAD": "x", "api/.env": "x", "js/app.js.map": "x",
	})
	r := g.run(t, nil, "publish", root, "--name", "warned", "--json")
	if r.code != ExitOK || len(g.published["warned"]) != 7 {
		t.Fatalf("exit %d, published %v: %s", r.code, g.published["warned"], r.stderr)
	}
	if !strings.Contains(r.stderr, `source maps: ".git/", "api/.env", "js/app.js.map"`+"\n") {
		t.Errorf("stderr = %q", r.stderr)
	}
	decodeJSON(t, r.stdout) // the warning stays out of stdout

	clean := t.TempDir()
	mkfiles(t, clean, map[string]string{"index.html": "x", ".well-known/a": "x"})
	if r := g.run(t, nil, "publish", clean, "--name", "clean"); strings.Contains(r.stderr, "warning") {
		t.Errorf("stderr = %q", r.stderr)
	}
}
