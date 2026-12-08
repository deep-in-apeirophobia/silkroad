package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/storage/s3test"
	"agent-platform/gateway/internal/store"
)

const pagesBase = "https://pages.example.ts.net"

// storageEnv is env with a fake S3 behind it.
type storageEnv struct {
	*env
	fake *s3test.Server
}

func newStorageEnv(t *testing.T, opts ...func(*Config)) *storageEnv {
	t.Helper()
	fake := s3test.New("pages", "artifacts")
	t.Cleanup(fake.Close)
	client := fake.Client(5 << 20)
	e := newEnv(t, append([]func(*Config){func(c *Config) {
		c.Pages = client.Bucket("pages")
		c.Artifacts = client.Bucket("artifacts")
		c.PagesBaseURL = pagesBase + "/"
	}}, opts...)...)
	return &storageEnv{env: e, fake: fake}
}

type tarEntry struct {
	name     string
	body     string
	typ      byte
	linkname string
	size     int64 // overrides len(body) in the header when non-zero
}

func file(name, body string) tarEntry { return tarEntry{name: name, body: body, typ: tar.TypeReg} }
func dir(name string) tarEntry        { return tarEntry{name: name, typ: tar.TypeDir} }

func makeTarGz(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, en := range entries {
		hdr := &tar.Header{Name: en.name, Typeflag: en.typ, Mode: 0o644, Linkname: en.linkname, Format: tar.FormatPAX}
		if en.typ == tar.TypeReg {
			hdr.Size = int64(len(en.body))
		}
		if en.typ == tar.TypeDir {
			hdr.Mode = 0o755
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("header %q: %v", en.name, err)
		}
		if en.body != "" {
			tw.Write([]byte(en.body))
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

// rawTarGz builds an archive by hand, for headers archive/tar refuses to
// write (sizes that lie, names it would reject).
func rawTarGz(t *testing.T, write func(tw *tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	write(tw)
	tw.Flush()
	zw.Close()
	return buf.Bytes()
}

func (e *env) doRaw(method, path, token string, body io.Reader, contentLength int64) resp {
	e.t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.ContentLength = contentLength
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/gzip")
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, req)
	r := resp{code: w.Code, raw: w.Body.String()}
	_ = json.Unmarshal(w.Body.Bytes(), &r.body)
	return r
}

func (e *storageEnv) publish(token, name string, archive []byte, query string) resp {
	e.t.Helper()
	path := "/v1/pages/" + name
	if query != "" {
		path += "?" + query
	}
	return e.doRaw("PUT", path, token, bytes.NewReader(archive), int64(len(archive)))
}

func (e *storageEnv) current(name string) currentDoc {
	e.t.Helper()
	b, ok := e.fake.Object("pages", "sites/"+name+"/current.json")
	if !ok {
		e.t.Fatalf("no current.json for %s", name)
	}
	var doc currentDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		e.t.Fatal(err)
	}
	return doc
}

func errCode(r resp) string { return r.str("error", "code") }

func TestStorageUnavailableWithoutS3(t *testing.T) {
	e := newEnv(t)
	agent := e.identity("builder", "agent")
	for _, c := range []struct{ method, path string }{
		{"PUT", "/v1/pages/site"}, {"GET", "/v1/pages"}, {"GET", "/v1/pages/site"},
		{"DELETE", "/v1/pages/site"}, {"POST", "/v1/pages/site/pin"},
		{"PUT", "/v1/artifacts/a.txt"}, {"GET", "/v1/artifacts/a.txt"}, {"GET", "/v1/artifacts"},
		{"DELETE", "/v1/artifacts/a.txt"},
	} {
		r := e.doRaw(c.method, c.path, agent, strings.NewReader("x"), 1)
		if r.code != 400 || errCode(r) != "storage_unavailable" {
			t.Errorf("%s %s: %d %s", c.method, c.path, r.code, r.raw)
		}
	}
	// Messaging is unaffected.
	if r := e.do("POST", "/v1/messages", agent, send("hi")); r.code != 202 {
		t.Fatalf("message: %d %s", r.code, r.raw)
	}
	// Still authenticated first.
	if r := e.doRaw("GET", "/v1/pages", "", nil, 0); r.code != 401 {
		t.Fatalf("unauthenticated: %d", r.code)
	}
}

func TestPublishLifecycle(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")

	archive := makeTarGz(t, dir("./"), file("./index.html", "<h1>hi</h1>"), dir("./css/"),
		file("./css/site.css", "body{}"), file("img//logo.svg", "<svg/>"))
	r := e.publish(agent, "my-site", archive, "")
	if r.code != 200 {
		t.Fatalf("publish: %d %s", r.code, r.raw)
	}
	gen := r.str("generation")
	if r.str("name") != "my-site" || r.str("url") != pagesBase+"/my-site/" || gen == "" {
		t.Fatalf("response %s", r.raw)
	}
	if r.body["files"] != 3.0 || r.body["bytes"] != float64(len("<h1>hi</h1>body{}<svg/>")) || r.body["pinned"] != false {
		t.Fatalf("response %s", r.raw)
	}
	if r.str("published_at") != rfc3339(e.clock) || r.str("expires_at") != rfc3339(e.clock.AddDate(0, 0, 30)) {
		t.Fatalf("times %s", r.raw)
	}
	if _, ok := r.body["owner"]; ok {
		t.Fatalf("publish response has owner: %s", r.raw)
	}
	want := []string{
		"sites/my-site/" + gen + "/css/site.css",
		"sites/my-site/" + gen + "/img/logo.svg",
		"sites/my-site/" + gen + "/index.html",
		"sites/my-site/current.json",
	}
	if got := e.fake.Keys("pages", ""); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("objects\n got %v\nwant %v", got, want)
	}
	if b, _ := e.fake.Object("pages", want[2]); string(b) != "<h1>hi</h1>" {
		t.Fatalf("index.html = %q", b)
	}
	doc := e.current("my-site")
	if doc.Generation != gen || doc.ExpiresAt == nil || *doc.ExpiresAt != r.str("expires_at") || doc.PublishedAt != r.str("published_at") {
		t.Fatalf("current.json %+v", doc)
	}
	// The raw JSON uses the contract's field names.
	raw, _ := e.fake.Object("pages", "sites/my-site/current.json")
	var fields map[string]any
	json.Unmarshal(raw, &fields)
	if len(fields) != 3 || fields["generation"] == nil || fields["expires_at"] == nil || fields["published_at"] == nil {
		t.Fatalf("current.json %s", raw)
	}

	g := e.do("GET", "/v1/pages/my-site", agent, nil)
	if g.code != 200 || g.str("owner") != "builder" || g.str("generation") != gen {
		t.Fatalf("get: %d %s", g.code, g.raw)
	}
	l := e.do("GET", "/v1/pages", agent, nil)
	pages, _ := l.body["pages"].([]any)
	if l.code != 200 || len(pages) != 1 {
		t.Fatalf("list: %s", l.raw)
	}

	// Republish: new generation, old one gone, shorter TTL.
	e.clock = e.clock.Add(time.Hour)
	r2 := e.publish(agent, "my-site", makeTarGz(t, file("index.html", "v2")), "ttl_days=5")
	if r2.code != 200 || r2.str("generation") == gen {
		t.Fatalf("republish: %d %s", r2.code, r2.raw)
	}
	gen2 := r2.str("generation")
	if r2.str("expires_at") != rfc3339(e.clock.AddDate(0, 0, 5)) {
		t.Fatalf("expires_at %s", r2.raw)
	}
	want = []string{"sites/my-site/" + gen2 + "/index.html", "sites/my-site/current.json"}
	if got := e.fake.Keys("pages", ""); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after republish %v", got)
	}
	if e.current("my-site").Generation != gen2 {
		t.Fatal("current.json not switched")
	}

	if r := e.do("DELETE", "/v1/pages/my-site", agent, nil); r.code != 204 {
		t.Fatalf("delete: %d %s", r.code, r.raw)
	}
	if got := e.fake.Keys("pages", ""); len(got) != 0 {
		t.Fatalf("left after delete: %v", got)
	}
	if r := e.do("GET", "/v1/pages/my-site", agent, nil); r.code != 404 {
		t.Fatalf("get after delete: %d", r.code)
	}
	if r := e.do("DELETE", "/v1/pages/my-site", agent, nil); r.code != 404 {
		t.Fatalf("second delete: %d", r.code)
	}
}

func TestPageOwnership(t *testing.T) {
	e := newStorageEnv(t)
	alice := e.identity("alice", "agent")
	bob := e.identity("bob", "agent")
	e.reviewer.tokens["sa-token"] = auth.ServiceAccount{Namespace: "agents", Name: "cluster-main"}
	site := makeTarGz(t, file("index.html", "x"))

	if r := e.publish(alice, "shared", site, ""); r.code != 200 {
		t.Fatalf("alice: %d %s", r.code, r.raw)
	}
	for _, tok := range []string{bob, "sa-token"} {
		if r := e.publish(tok, "shared", site, ""); r.code != 403 || errCode(r) != "forbidden" {
			t.Fatalf("other publisher: %d %s", r.code, r.raw)
		}
		if r := e.do("GET", "/v1/pages/shared", tok, nil); r.code != 404 {
			t.Fatalf("other get: %d", r.code)
		}
		if r := e.do("DELETE", "/v1/pages/shared", tok, nil); r.code != 404 {
			t.Fatalf("other delete: %d", r.code)
		}
	}
	if r := e.do("GET", "/v1/pages", bob, nil); r.raw != "{\"pages\":[]}\n" {
		t.Fatalf("bob's list: %s", r.raw)
	}
	if r := e.publish("sa-token", "sa-site", site, ""); r.code != 200 {
		t.Fatalf("sa publish: %d %s", r.code, r.raw)
	}

	// Admin may overwrite; the page keeps its owner.
	if r := e.publish(e.adminKey, "shared", makeTarGz(t, file("index.html", "fixed")), ""); r.code != 200 {
		t.Fatalf("admin overwrite: %d %s", r.code, r.raw)
	}
	if r := e.do("GET", "/v1/pages/shared", alice, nil); r.code != 200 || r.str("owner") != "alice" {
		t.Fatalf("after admin overwrite: %d %s", r.code, r.raw)
	}
	l := e.do("GET", "/v1/pages", e.adminKey, nil)
	pages, _ := l.body["pages"].([]any)
	if len(pages) != 2 || pages[0].(map[string]any)["owner"] != "sa:agents:cluster-main" {
		t.Fatalf("admin list: %s", l.raw)
	}
	if r := e.do("DELETE", "/v1/pages/sa-site", e.adminKey, nil); r.code != 204 {
		t.Fatalf("admin delete: %d", r.code)
	}
}

func TestPageNameAndTTLValidation(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	site := makeTarGz(t, file("index.html", "x"))
	for _, name := range []string{"Upper", "-dash", "a_b", "a.b", strings.Repeat("a", 64), "healthz", "metrics"} {
		if r := e.publish(agent, name, site, ""); r.code != 400 || errCode(r) != "invalid_request" {
			t.Errorf("name %q: %d %s", name, r.code, r.raw)
		}
	}
	for _, q := range []string{"ttl_days=0", "ttl_days=31", "ttl_days=x", "ttl_days=-1"} {
		if r := e.publish(agent, "ok", site, q); r.code != 400 {
			t.Errorf("%s: %d %s", q, r.code, r.raw)
		}
	}
	if r := e.publish(agent, strings.Repeat("a", 63), site, "ttl_days=1"); r.code != 200 {
		t.Fatalf("63-char name: %d %s", r.code, r.raw)
	}
	if got := e.fake.Keys("pages", "sites/ok/"); len(got) != 0 {
		t.Fatalf("rejected publish left %v", got)
	}
}

func TestArchiveRejections(t *testing.T) {
	e := newStorageEnv(t)
	e.srv.siteLimits = siteLimits{maxBytes: 1000, maxFiles: 3, maxArchive: 1 << 20, maxTar: 64 << 10}
	agent := e.identity("builder", "agent")
	ok := file("index.html", "fine")

	manyDirs := rawTarGz(t, func(tw *tar.Writer) {
		for i := 0; i < 1000; i++ { // 512-byte headers: past the 64 KiB tar cap
			tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("d%d/", i), Typeflag: tar.TypeDir, Mode: 0o755})
		}
	})
	lyingSize := rawTarGz(t, func(tw *tar.Writer) {
		tw.WriteHeader(&tar.Header{Name: "big.bin", Typeflag: tar.TypeReg, Size: 1 << 40, Mode: 0o644})
		tw.Write(make([]byte, 100))
	})
	truncated := makeTarGz(t, ok, file("b.html", strings.Repeat("b", 500)))
	truncated = truncated[:len(truncated)-30]

	cases := []struct {
		name    string
		archive []byte
		code    int
		errCode string
		msg     string
	}{
		{"symlink", makeTarGz(t, ok, tarEntry{name: "evil", typ: tar.TypeSymlink, linkname: "/etc/passwd"}), 400, "invalid_request", "symlink"},
		{"relative symlink", makeTarGz(t, tarEntry{name: "up", typ: tar.TypeSymlink, linkname: "../../"}, ok), 400, "invalid_request", "symlink"},
		{"hard link", makeTarGz(t, ok, tarEntry{name: "copy", typ: tar.TypeLink, linkname: "index.html"}), 400, "invalid_request", "hard link"},
		{"char device", makeTarGz(t, tarEntry{name: "null", typ: tar.TypeChar}), 400, "invalid_request", "device"},
		{"block device", makeTarGz(t, tarEntry{name: "sda", typ: tar.TypeBlock}), 400, "invalid_request", "device"},
		{"fifo", makeTarGz(t, tarEntry{name: "pipe", typ: tar.TypeFifo}), 400, "invalid_request", "FIFO"},
		{"dot dot", makeTarGz(t, file("../escape.html", "x")), 400, "invalid_request", ".."},
		{"nested dot dot", makeTarGz(t, ok, file("a/b/../../../escape.html", "x")), 400, "invalid_request", ".."},
		{"dot dot dir", makeTarGz(t, dir("../up/")), 400, "invalid_request", ".."},
		{"absolute", makeTarGz(t, file("/etc/cron.d/x", "x")), 400, "invalid_request", "absolute"},
		{"backslash", makeTarGz(t, file(`a\b.html`, "x")), 400, "invalid_request", "backslash"},
		{"control char", makeTarGz(t, file("a\nb.html", "x")), 400, "invalid_request", "control"},
		{"not gzip", []byte("this is not gzip"), 400, "invalid_request", "gzip"},
		{"gzip but not tar", gz(t, bytes.Repeat([]byte("nope"), 300)), 400, "invalid_request", ""},
		{"truncated", truncated, 400, "invalid_request", ""},
		{"empty archive", makeTarGz(t), 400, "invalid_request", "no files"},
		{"only directories", makeTarGz(t, dir("a/"), dir("b/")), 400, "invalid_request", "no files"},
		{"too many files", makeTarGz(t, file("1", "x"), file("2", "x"), file("3", "x"), file("4", "x")), 413, "too_large", ""},
		{"too many bytes", makeTarGz(t, file("a", strings.Repeat("a", 600)), file("b", strings.Repeat("b", 600))), 413, "too_large", ""},
		{"header lies about size", lyingSize, 413, "too_large", ""},
		{"expands past the tar cap", manyDirs, 413, "too_large", ""},
		{"trailing gzip bomb", bombAfterTar(t, makeTarGz(t, ok), 1<<20), 413, "too_large", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := e.publish(agent, "site", c.archive, "")
			if r.code != c.code || errCode(r) != c.errCode || !strings.Contains(r.str("error", "message"), c.msg) {
				t.Fatalf("%d %s", r.code, r.raw)
			}
			if got := e.fake.Keys("pages", ""); len(got) != 0 {
				t.Fatalf("rejected archive left objects: %v", got)
			}
		})
	}
	if r := e.do("GET", "/v1/pages/site", agent, nil); r.code != 404 {
		t.Fatalf("a rejected publish created the page: %d", r.code)
	}
	// Body over the compressed limit.
	r := e.doRaw("PUT", "/v1/pages/site", agent, bytes.NewReader(make([]byte, 2<<20)), 2<<20)
	if r.code != 413 {
		t.Fatalf("declared oversize body: %d %s", r.code, r.raw)
	}
	r = e.doRaw("PUT", "/v1/pages/site", agent, io.MultiReader(bytes.NewReader(make([]byte, 2<<20))), -1)
	if r.code != 413 && r.code != 400 {
		t.Fatalf("chunked oversize body: %d %s", r.code, r.raw)
	}
}

func gz(t *testing.T, data []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write(data)
	zw.Close()
	return buf.Bytes()
}

// bombAfterTar appends a second gzip member of n zero bytes: archive/tar
// stops at the end-of-archive marker, but the decompressor keeps going.
func bombAfterTar(t *testing.T, archive []byte, n int) []byte {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	zw.Write(make([]byte, n))
	zw.Close()
	return append(append([]byte(nil), archive...), buf.Bytes()...)
}

// Real gzip bombs against the real limits: a few hundred KiB that inflate
// to 256 MiB. Both must be refused without being inflated.
func TestGzipBombWithDefaultLimits(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")

	const inflated = 256 << 20
	// One file whose header is honest about its size.
	honest := gzipStream(t, func(w io.Writer) {
		tw := tar.NewWriter(w)
		tw.WriteHeader(&tar.Header{Name: "zeros.bin", Typeflag: tar.TypeReg, Size: inflated, Mode: 0o644})
		writeZeros(w, inflated)
	})
	// A tiny valid site followed, inside the same gzip stream, by zeros
	// past the end-of-archive marker, which tar never looks at.
	padded := gzipStream(t, func(w io.Writer) {
		tw := tar.NewWriter(w)
		tw.WriteHeader(&tar.Header{Name: "index.html", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644})
		tw.Write([]byte("x"))
		tw.Close()
		writeZeros(w, inflated)
	})
	for name, archive := range map[string][]byte{"honest header": honest, "padded stream": padded} {
		if len(archive) > 2<<20 {
			t.Fatalf("%s: bomb is %d bytes compressed", name, len(archive))
		}
		start := time.Now()
		r := e.publish(agent, "bomb", archive, "")
		if r.code != 413 || errCode(r) != "too_large" {
			t.Fatalf("%s: %d %s", name, r.code, r.raw)
		}
		t.Logf("%s: %d bytes compressed, refused in %v", name, len(archive), time.Since(start))
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("%s: took %v; the bomb was inflated", name, d)
		}
	}
	if got := e.fake.Keys("pages", ""); len(got) != 0 {
		t.Fatalf("bombs left objects: %v", got)
	}
}

func gzipStream(t *testing.T, write func(w io.Writer)) []byte {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	write(zw)
	zw.Close()
	return buf.Bytes()
}

func writeZeros(w io.Writer, n int64) {
	chunk := make([]byte, 1<<20)
	for n > 0 {
		k := min(n, int64(len(chunk)))
		w.Write(chunk[:k])
		n -= k
	}
}

func TestPinRules(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	other := e.identity("other", "agent")
	site := makeTarGz(t, file("index.html", "x"))
	if r := e.publish(agent, "keep", site, "ttl_days=7"); r.code != 200 {
		t.Fatal(r.raw)
	}

	// An agent asking to pin gets grant_required, and the owner hears once.
	for i := 0; i < 2; i++ {
		r := e.do("POST", "/v1/pages/keep/pin", agent, nil)
		if r.code != 403 || errCode(r) != "grant_required" || r.str("error", "owner_command") != "ap page pin keep" ||
			r.body["error"].(map[string]any)["owner_notified"] != true {
			t.Fatalf("agent pin: %d %s", r.code, r.raw)
		}
	}
	e.srv.ProcessDue(t.Context())
	msgs := e.tg.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "ap page pin keep") {
		t.Fatalf("owner notices: %+v", msgs)
	}
	if r := e.do("POST", "/v1/pages/keep/pin", other, nil); r.code != 404 {
		t.Fatalf("pin of an invisible page: %d %s", r.code, r.raw)
	}
	if r := e.do("POST", "/v1/pages/nope/pin", e.adminKey, nil); r.code != 404 {
		t.Fatalf("admin pin of a missing page: %d", r.code)
	}

	r := e.do("POST", "/v1/pages/keep/pin", e.adminKey, nil)
	if r.code != 200 || r.body["pinned"] != true || r.body["expires_at"] != nil {
		t.Fatalf("admin pin: %d %s", r.code, r.raw)
	}
	if doc := e.current("keep"); doc.ExpiresAt != nil {
		t.Fatalf("current.json after pin: %+v", doc)
	}
	// Pinned already: an agent asking again just gets the page.
	if r := e.do("POST", "/v1/pages/keep/pin", agent, nil); r.code != 200 || r.body["pinned"] != true {
		t.Fatalf("agent pin of pinned page: %d %s", r.code, r.raw)
	}

	// Republishing keeps the pin.
	e.clock = e.clock.AddDate(0, 0, 60)
	r = e.publish(agent, "keep", site, "")
	if r.code != 200 || r.body["pinned"] != true || r.body["expires_at"] != nil || e.current("keep").ExpiresAt != nil {
		t.Fatalf("republish pinned: %d %s", r.code, r.raw)
	}
	if e.srv.SweepPages(t.Context()) != 0 {
		t.Fatal("sweep removed a pinned page")
	}

	if r := e.do("DELETE", "/v1/pages/keep/pin", agent, nil); r.code != 403 || errCode(r) != "forbidden" {
		t.Fatalf("agent unpin: %d %s", r.code, r.raw)
	}
	r = e.do("DELETE", "/v1/pages/keep/pin", e.adminKey, nil)
	want := rfc3339(e.clock.AddDate(0, 0, 30)) // the last publish used the default TTL
	if r.code != 200 || r.body["pinned"] != false || r.str("expires_at") != want {
		t.Fatalf("admin unpin: %d %s", r.code, r.raw)
	}
	if doc := e.current("keep"); doc.ExpiresAt == nil || *doc.ExpiresAt != want {
		t.Fatalf("current.json after unpin: %+v", doc)
	}
	// Republishing an unpinned page resets the expiry.
	e.clock = e.clock.Add(48 * time.Hour)
	if r := e.publish(agent, "keep", site, "ttl_days=2"); r.str("expires_at") != rfc3339(e.clock.AddDate(0, 0, 2)) {
		t.Fatalf("republish: %s", r.raw)
	}
}

func TestSweepDeletesExpiredPages(t *testing.T) {
	e := newStorageEnv(t)
	alice := e.identity("alice", "agent")
	bob := e.identity("bob", "agent")
	site := makeTarGz(t, file("index.html", "x"), file("a/b.txt", "y"))
	e.publish(alice, "short", site, "ttl_days=1")
	e.publish(alice, "long", site, "ttl_days=30")
	e.publish(alice, "taken", site, "ttl_days=1")

	e.clock = e.clock.Add(25 * time.Hour)
	// Expired but not yet swept: gone from the API, and the name is free.
	if r := e.do("GET", "/v1/pages/short", alice, nil); r.code != 404 {
		t.Fatalf("expired get: %d", r.code)
	}
	if r := e.do("GET", "/v1/pages", alice, nil); strings.Contains(r.raw, "short") || !strings.Contains(r.raw, "long") {
		t.Fatalf("list: %s", r.raw)
	}
	if r := e.publish(bob, "taken", site, ""); r.code != 200 {
		t.Fatalf("bob taking an expired name: %d %s", r.code, r.raw)
	}
	if r := e.do("GET", "/v1/pages/taken", bob, nil); r.str("owner") != "bob" {
		t.Fatalf("taken: %s", r.raw)
	}

	if n := e.srv.SweepPages(t.Context()); n != 1 {
		t.Fatalf("swept %d pages, want 1", n)
	}
	if got := e.fake.Keys("pages", "sites/short/"); len(got) != 0 {
		t.Fatalf("expired page files left: %v", got)
	}
	if _, err := e.st.GetPage(t.Context(), "short"); err != store.ErrNotFound {
		t.Fatalf("expired page metadata: %v", err)
	}
	if got := e.fake.Keys("pages", "sites/long/"); len(got) != 3 {
		t.Fatalf("live page touched: %v", got)
	}
	if v := e.srv.mPagesRemoved.Value("expired"); v != 1 {
		t.Fatalf("expired metric %v", v)
	}
}

func TestSweepRemovesOrphans(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	r := e.publish(agent, "live", makeTarGz(t, file("index.html", "x")), "")
	gen := r.str("generation")
	e.fake.PutObject("pages", "sites/live/20200101T000000Z-dead/index.html", []byte("old"))
	e.fake.PutObject("pages", "sites/ghost/20200101T000000Z-dead/index.html", []byte("old"))
	e.fake.PutObject("pages", "sites/ghost/current.json", []byte("{}"))

	e.srv.SweepPages(t.Context())
	want := []string{"sites/live/" + gen + "/index.html", "sites/live/current.json"}
	if got := e.fake.Keys("pages", ""); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after sweep %v", got)
	}

	// If a crash left current.json and the metadata disagreeing, both
	// generations survive: current.json's is the one being served.
	e.fake.PutObject("pages", "sites/live/other/index.html", []byte("served"))
	e.fake.PutObject("pages", "sites/live/current.json", []byte(`{"generation":"other","expires_at":null,"published_at":"2026-12-01T12:00:00Z"}`))
	e.srv.SweepPages(t.Context())
	if got := e.fake.Keys("pages", ""); len(got) != 3 {
		t.Fatalf("sweep deleted a served generation: %v", got)
	}
}

func TestPublishStorageFailure(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	r := e.publish(agent, "site", makeTarGz(t, file("index.html", "v1")), "")
	gen := r.str("generation")

	e.fake.Fail = func(method, key string) bool { return method == "PUT" && strings.HasSuffix(key, "/b.html") }
	r = e.publish(agent, "site", makeTarGz(t, file("a.html", "a"), file("b.html", "b"), file("c.html", "c")), "")
	if r.code != 503 || errCode(r) != "unavailable" {
		t.Fatalf("storage failure: %d %s", r.code, r.raw)
	}
	// The old version is untouched and the partial generation is gone.
	want := []string{"sites/site/" + gen + "/index.html", "sites/site/current.json"}
	if got := e.fake.Keys("pages", ""); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after failed publish %v", got)
	}
	if e.current("site").Generation != gen {
		t.Fatal("current.json switched by a failed publish")
	}

	// current.json write failing: same outcome.
	e.fake.Fail = func(method, key string) bool { return method == "PUT" && strings.HasSuffix(key, "current.json") }
	if r := e.publish(agent, "site", makeTarGz(t, file("x.html", "x")), ""); r.code != 503 {
		t.Fatalf("switch failure: %d %s", r.code, r.raw)
	}
	if got := e.fake.Keys("pages", ""); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after failed switch %v", got)
	}
	if v := e.srv.mStorageErrors.Value("page_put"); v != 1 {
		t.Fatalf("storage error metric %v", v)
	}
}

func TestConcurrentPublishesLeaveOneGeneration(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			archive := makeTarGz(t, file("index.html", fmt.Sprint(i)), file("x/y.css", "y"))
			req := httptest.NewRequest("PUT", "/v1/pages/race", bytes.NewReader(archive))
			req.Header.Set("Authorization", "Bearer "+agent)
			w := httptest.NewRecorder()
			e.srv.ServeHTTP(w, req)
			if w.Code != 200 {
				t.Errorf("publish %d: %d %s", i, w.Code, w.Body)
			}
		}()
	}
	wg.Wait()
	p, err := e.st.GetPage(t.Context(), "race")
	if err != nil {
		t.Fatal(err)
	}
	keys := e.fake.Keys("pages", "")
	want := []string{"sites/race/" + p.Generation + "/index.html", "sites/race/" + p.Generation + "/x/y.css", "sites/race/current.json"}
	if strings.Join(keys, ",") != strings.Join(want, ",") || e.current("race").Generation != p.Generation {
		t.Fatalf("objects %v, metadata generation %s", keys, p.Generation)
	}
}

func TestPublishMetrics(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	e.publish(agent, "m", makeTarGz(t, file("index.html", "12345")), "")
	e.publish(agent, "m", []byte("junk"), "")
	r := httptest.NewRecorder()
	e.srv.ServeHTTP(r, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{
		`ap_gateway_page_publishes_total{result="ok"} 1`,
		`ap_gateway_page_publishes_total{result="invalid"} 1`,
		`ap_gateway_page_published_bytes_total 5`,
		`ap_gateway_pages 1`,
		`ap_gateway_http_requests_total{route="PUT /v1/pages/{name}",code="200"} 1`,
	} {
		if !strings.Contains(r.Body.String(), want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

func TestCleanSitePath(t *testing.T) {
	good := map[string]string{
		"index.html": "index.html", "./index.html": "index.html", "a//b/./c.js": "a/b/c.js",
		"./": "", ".": "", "dir/": "dir", "ünïcode.html": "ünïcode.html", "a b.html": "a b.html",
		// ".." inside a name is not a ".." segment (docs/pages-api.md).
		"app..min.js": "app..min.js", "a..b": "a..b", "js/app..min.js": "js/app..min.js", "...": "...",
		"..a/b..": "..a/b..",
	}
	for in, want := range good {
		got, err := cleanSitePath(in)
		if err != nil || got != want {
			t.Errorf("cleanSitePath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"..", "../a", "a/..", "a/../b", "./..", "a//../b", "/a", "//a", `a\b`, "a\x00b", "a\x7fb", "\xff",
		strings.Repeat("a", maxSitePathBytes+1)} {
		if _, err := cleanSitePath(in); err == nil {
			t.Errorf("cleanSitePath(%q) accepted", in)
		}
	}
}

// A file name containing ".." is not a ".." segment and publishes fine;
// only a whole ".." segment is refused (docs/pages-api.md).
func TestPublishAllowsDotDotInsideNames(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	r := e.publish(agent, "dots", makeTarGz(t, file("index.html", "x"), file("js/app..min.js", "y"), file("..hidden..", "z")), "")
	if r.code != 200 {
		t.Fatalf("publish: %d %s", r.code, r.raw)
	}
	gen := r.str("generation")
	keys := strings.Join(e.fake.Keys("pages", ""), ",")
	for _, k := range []string{"sites/dots/" + gen + "/js/app..min.js", "sites/dots/" + gen + "/..hidden.."} {
		if !strings.Contains(keys, k) {
			t.Fatalf("missing %s in %s", k, keys)
		}
	}
	r = e.publish(agent, "dots", makeTarGz(t, file("index.html", "x"), file("js/../../up.js", "y")), "")
	if r.code != 400 || errCode(r) != "invalid_request" {
		t.Fatalf("'..' segment: %d %s", r.code, r.raw)
	}
}
