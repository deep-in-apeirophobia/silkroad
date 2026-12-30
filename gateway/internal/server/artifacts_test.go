package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/auth"
)

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (e *env) get(path, token string) (*httptest.ResponseRecorder, []byte) {
	e.t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, req)
	return w, w.Body.Bytes()
}

func TestArtifactRoundTrip(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	data := []byte("hello artifact\n")

	r := e.doRaw("PUT", "/v1/artifacts/reports/2026/run-1.tar.gz", agent, bytes.NewReader(data), int64(len(data)))
	if r.code != 200 || r.str("key") != "reports/2026/run-1.tar.gz" || r.body["bytes"] != float64(len(data)) ||
		r.str("sha256") != sha(data) || r.str("updated_at") != rfc3339(e.clock) {
		t.Fatalf("put: %d %s", r.code, r.raw)
	}
	if got, _ := e.fake.Object("artifacts", "builder/reports/2026/run-1.tar.gz"); !bytes.Equal(got, data) {
		t.Fatalf("stored %q", got)
	}

	w, body := e.get("/v1/artifacts/reports/2026/run-1.tar.gz", agent)
	if w.Code != 200 || !bytes.Equal(body, data) || w.Header().Get("Content-Length") != "15" {
		t.Fatalf("get: %d %q %v", w.Code, body, w.Header())
	}

	req := httptest.NewRequest("HEAD", "/v1/artifacts/reports/2026/run-1.tar.gz", nil)
	req.Header.Set("Authorization", "Bearer "+agent)
	hw := httptest.NewRecorder()
	e.srv.ServeHTTP(hw, req)
	if hw.Code != 200 || hw.Header().Get("Content-Length") != "15" || hw.Body.Len() != 0 {
		t.Fatalf("head: %d %v", hw.Code, hw.Header())
	}

	e.doRaw("PUT", "/v1/artifacts/reports/other.txt", agent, strings.NewReader("abc"), 3)
	e.doRaw("PUT", "/v1/artifacts/notes.md", agent, strings.NewReader("n"), 1)
	l := e.do("GET", "/v1/artifacts", agent, nil)
	arts, _ := l.body["artifacts"].([]any)
	if l.code != 200 || len(arts) != 3 {
		t.Fatalf("list: %s", l.raw)
	}
	first := arts[0].(map[string]any)
	if first["key"] != "notes.md" || first["bytes"] != 1.0 || first["updated_at"] == "" {
		t.Fatalf("list entry %v", first)
	}
	l = e.do("GET", "/v1/artifacts?prefix=reports/", agent, nil)
	if arts, _ := l.body["artifacts"].([]any); len(arts) != 2 {
		t.Fatalf("prefix list: %s", l.raw)
	}

	// Overwrite.
	r = e.doRaw("PUT", "/v1/artifacts/notes.md", agent, strings.NewReader("new"), 3)
	if r.code != 200 || r.body["bytes"] != 3.0 {
		t.Fatalf("overwrite: %s", r.raw)
	}

	if r := e.doRaw("DELETE", "/v1/artifacts/notes.md", agent, nil, 0); r.code != 204 {
		t.Fatalf("delete: %d %s", r.code, r.raw)
	}
	for _, m := range []string{"GET", "DELETE"} {
		if r := e.doRaw(m, "/v1/artifacts/notes.md", agent, nil, 0); r.code != 404 || errCode(r) != "not_found" {
			t.Fatalf("%s after delete: %d %s", m, r.code, r.raw)
		}
	}
	req = httptest.NewRequest("HEAD", "/v1/artifacts/notes.md", nil)
	req.Header.Set("Authorization", "Bearer "+agent)
	hw = httptest.NewRecorder()
	e.srv.ServeHTTP(hw, req)
	if hw.Code != 404 {
		t.Fatalf("head after delete: %d", hw.Code)
	}
}

func TestArtifactNamespaces(t *testing.T) {
	e := newStorageEnv(t)
	alice := e.identity("alice", "agent")
	bob := e.identity("bob", "agent")
	e.reviewer.tokens["sa-token"] = auth.ServiceAccount{Namespace: "agents", Name: "cluster-main"}

	e.doRaw("PUT", "/v1/artifacts/k", alice, strings.NewReader("alice"), 5)
	e.doRaw("PUT", "/v1/artifacts/k", bob, strings.NewReader("bob"), 3)
	e.doRaw("PUT", "/v1/artifacts/k", "sa-token", strings.NewReader("sa"), 2)
	keys := e.fake.Keys("artifacts", "")
	if strings.Join(keys, ",") != "alice/k,bob/k,sa:agents:cluster-main/k" {
		t.Fatalf("objects %v", keys)
	}
	if _, body := e.get("/v1/artifacts/k", bob); string(body) != "bob" {
		t.Fatalf("bob reads %q", body)
	}
	if l := e.do("GET", "/v1/artifacts", alice, nil); strings.Contains(l.raw, "bob") || !strings.Contains(l.raw, `"key":"k"`) {
		t.Fatalf("alice's list: %s", l.raw)
	}

	// Only admin may name another identity.
	if r := e.do("GET", "/v1/artifacts/k?identity=alice", bob, nil); r.code != 403 || errCode(r) != "forbidden" {
		t.Fatalf("bob reading alice's: %d %s", r.code, r.raw)
	}
	if r := e.do("GET", "/v1/artifacts?identity=alice", bob, nil); r.code != 403 {
		t.Fatalf("bob listing alice's: %d", r.code)
	}
	if _, body := e.get("/v1/artifacts/k?identity=bob", bob); string(body) != "bob" {
		t.Fatal("naming yourself should work")
	}
	if _, body := e.get("/v1/artifacts/k?identity=sa:agents:cluster-main", e.adminKey); string(body) != "sa" {
		t.Fatalf("admin read: %q", body)
	}
	if r := e.doRaw("PUT", "/v1/artifacts/k?identity=alice", e.adminKey, strings.NewReader("admin"), 5); r.code != 200 {
		t.Fatalf("admin write: %d", r.code)
	}
	if got, _ := e.fake.Object("artifacts", "alice/k"); string(got) != "admin" {
		t.Fatalf("admin write landed elsewhere: %q", got)
	}
	if r := e.do("GET", "/v1/artifacts?identity=../x", e.adminKey, nil); r.code != 400 {
		t.Fatalf("bad identity: %d", r.code)
	}
	if r := e.doRaw("DELETE", "/v1/artifacts/k?identity=bob", e.adminKey, nil, 0); r.code != 204 {
		t.Fatalf("admin delete: %d", r.code)
	}
	if _, ok := e.fake.Object("artifacts", "bob/k"); ok {
		t.Fatal("not deleted")
	}
}

func TestArtifactKeyValidation(t *testing.T) {
	good := []string{"a", "a/b/c", "A-Z_0.9", "x.tar.gz", "..a", "a..", "...", strings.Repeat("a", 512)}
	for _, k := range good {
		if !validArtifactKey(k) {
			t.Errorf("%q rejected", k)
		}
	}
	bad := []string{"", "/a", "a/", "a//b", ".", "..", "a/./b", "a/../b", "../a", "a b", "a:b", "ü", "a\\b",
		strings.Repeat("a", 513)}
	for _, k := range bad {
		if validArtifactKey(k) {
			t.Errorf("%q accepted", k)
		}
	}

	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	for _, p := range []string{"/v1/artifacts/a%20b", "/v1/artifacts/a%2F%2Fb", "/v1/artifacts/a/%2E%2E%2Fb", "/v1/artifacts/"} {
		if r := e.doRaw("PUT", p, agent, strings.NewReader("x"), 1); r.code != 400 || errCode(r) != "invalid_request" {
			t.Errorf("PUT %s: %d %s", p, r.code, r.raw)
		}
	}
	if keys := e.fake.Keys("artifacts", ""); len(keys) != 0 {
		t.Fatalf("stored %v", keys)
	}
}

func TestArtifactSizeLimit(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) { c.ArtifactMaxBytes = 1000 })
	agent := e.identity("builder", "agent")
	e.doRaw("PUT", "/v1/artifacts/k", agent, strings.NewReader("old"), 3)

	big := bytes.Repeat([]byte("x"), 1001)
	if r := e.doRaw("PUT", "/v1/artifacts/k", agent, bytes.NewReader(big), 1001); r.code != 413 || errCode(r) != "too_large" {
		t.Fatalf("declared oversize: %d %s", r.code, r.raw)
	}
	// Chunked: the size is only discovered while streaming.
	if r := e.doRaw("PUT", "/v1/artifacts/k", agent, io.MultiReader(bytes.NewReader(big)), -1); r.code != 413 || errCode(r) != "too_large" {
		t.Fatalf("chunked oversize: %d %s", r.code, r.raw)
	}
	if got, _ := e.fake.Object("artifacts", "builder/k"); string(got) != "old" {
		t.Fatalf("oversize upload replaced the object: %d bytes", len(got))
	}
	exact := big[:1000]
	if r := e.doRaw("PUT", "/v1/artifacts/k", agent, io.MultiReader(bytes.NewReader(exact)), -1); r.code != 200 || r.str("sha256") != sha(exact) {
		t.Fatalf("exactly at the limit: %d %s", r.code, r.raw)
	}
}

// Over a real HTTP connection: a chunked upload larger than one part goes
// up as a multipart upload, and the download streams back intact.
func TestArtifactStreamingOverHTTP(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	ts := httptest.NewServer(e.srv)
	defer ts.Close()

	data := make([]byte, 12<<20+321) // three parts at 5 MiB
	for i := range data {
		data[i] = byte(i*31 + i>>11)
	}
	pr, pw := io.Pipe()
	go func() {
		for off := 0; off < len(data); off += 64 << 10 {
			pw.Write(data[off:min(off+64<<10, len(data))])
		}
		pw.Close()
	}()
	req, _ := http.NewRequest("PUT", ts.URL+"/v1/artifacts/big.bin", pr)
	req.Header.Set("Authorization", "Bearer "+agent)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), sha(data)) {
		t.Fatalf("put: %d %s", res.StatusCode, body)
	}
	if got, _ := e.fake.Object("artifacts", "builder/big.bin"); !bytes.Equal(got, data) {
		t.Fatalf("stored %d bytes", len(got))
	}
	if e.fake.OpenUploads() != 0 {
		t.Fatal("multipart upload left open")
	}

	req, _ = http.NewRequest("GET", ts.URL+"/v1/artifacts/big.bin", nil)
	req.Header.Set("Authorization", "Bearer "+agent)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || res.ContentLength != int64(len(data)) || !bytes.Equal(got, data) {
		t.Fatalf("get: %d, length %d, %d bytes", res.StatusCode, res.ContentLength, len(got))
	}
}

func TestArtifactStorageFailure(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	e.fake.Fail = func(method, key string) bool { return true }
	for _, m := range []string{"PUT", "GET", "DELETE"} {
		r := e.doRaw(m, "/v1/artifacts/k", agent, strings.NewReader("x"), 1)
		if r.code != 503 || errCode(r) != "unavailable" {
			t.Errorf("%s: %d %s", m, r.code, r.raw)
		}
	}
	if r := e.do("GET", "/v1/artifacts", agent, nil); r.code != 503 {
		t.Errorf("list: %d", r.code)
	}
	if v := e.srv.mArtifactOps.Value("put", "error"); v != 1 {
		t.Errorf("metric %v", v)
	}
}

// pausedReader waits before its last read, like a slow upload.
type pausedReader struct {
	parts []string
	pause time.Duration
}

func (p *pausedReader) Read(b []byte) (int, error) {
	if len(p.parts) == 0 {
		return 0, io.EOF
	}
	if len(p.parts) == 1 {
		time.Sleep(p.pause)
	}
	n := copy(b, p.parts[0])
	p.parts = p.parts[1:]
	return n, nil
}

// An upload may take longer than the HTTP server's own timeouts.
func TestUploadOutlivesServerTimeouts(t *testing.T) {
	e := newStorageEnv(t)
	agent := e.identity("builder", "agent")
	ts := httptest.NewUnstartedServer(e.srv)
	ts.Config.ReadTimeout = 300 * time.Millisecond
	ts.Config.WriteTimeout = 300 * time.Millisecond
	ts.Start()
	defer ts.Close()

	site := string(makeTarGz(t, file("index.html", "hello")))
	for path, body := range map[string]string{"/v1/artifacts/slow.txt": "hello", "/v1/pages/slow": site} {
		half := len(body) / 2
		req, err := http.NewRequest("PUT", ts.URL+path, &pausedReader{[]string{body[:half], body[half:]}, 900 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+agent)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("PUT %s: %v", path, err)
			continue
		}
		msg, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("PUT %s = %d %s", path, resp.StatusCode, msg)
		}
	}
}
