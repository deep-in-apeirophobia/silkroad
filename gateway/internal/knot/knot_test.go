package knot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	platform = "did:plc:platform"
	knotDID  = "did:web:knot.test"
	repoDID  = "did:plc:repo"
)

// fakeKnot is a PDS that signs tokens and a knot that checks them, with real
// Git behind it. A token is "<audience> <method>", good for one call.
type fakeKnot struct {
	t        *testing.T
	dir      string
	sessions int
	expired  bool // the PDS refuses the first session
	public   bool
	indexers []string // who added them
	records  []string
	tokens   map[string]string
}

func newFakeKnot(t *testing.T) (*fakeKnot, *Client) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	f := &fakeKnot{t: t, dir: t.TempDir(), tokens: map[string]string{}}
	out, err := exec.Command(git, "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: filepath.Join(strings.TrimSpace(string(out)), "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + f.dir, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + f.dir}}
	reply := func(w http.ResponseWriter, code int, v any) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(v)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		granted := f.tokens[auth]
		method := strings.TrimPrefix(r.URL.Path, "/xrpc/")
		want := knotDID + " " + method
		var in struct {
			Identifier, Password, Name, Repo, Collection, Rkey string
			Private                                            bool
		}
		if r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/xrpc/") {
			json.NewDecoder(r.Body).Decode(&in)
		}
		switch method {
		case "com.atproto.server.createSession":
			if in.Identifier != "apps.test" || in.Password != "pw" {
				reply(w, 401, map[string]string{"error": "AuthenticationRequired"})
				return
			}
			f.sessions++
			reply(w, 200, map[string]string{"accessJwt": "session", "did": platform})
			return
		case "com.atproto.server.getServiceAuth":
			if auth != "session" || (f.expired && f.sessions == 1) {
				reply(w, 400, map[string]string{"error": "ExpiredToken"})
				return
			}
			tok := r.URL.RawQuery
			f.tokens[tok] = r.URL.Query().Get("aud") + " " + r.URL.Query().Get("lxm")
			reply(w, 200, map[string]string{"token": tok})
			return
		case "org.tangled.knot.describeKnot":
			reply(w, 200, map[string]string{"did": knotDID})
			return
		case "org.tangled.repo.createRepo":
			if granted != want || !in.Private {
				reply(w, 403, map[string]string{"error": "Forbidden", "message": granted})
				return
			}
			path := filepath.Join(f.dir, platform, in.Name)
			if _, err := os.Stat(path); err == nil {
				reply(w, 409, map[string]string{"error": "Conflict"})
				return
			}
			if out, err := exec.Command(git, "init", "-q", "--bare", "-b", "main", path).CombinedOutput(); err != nil {
				t.Errorf("git init: %s", out)
			}
			reply(w, 200, map[string]string{"did": repoDID})
			return
		case "com.atproto.repo.createRecord", "com.atproto.repo.deleteRecord":
			if granted != repoDID+" "+method {
				reply(w, 403, map[string]string{"error": "Forbidden", "message": granted})
				return
			}
			f.records = append(f.records, method[strings.LastIndex(method, ".")+1:]+" "+in.Collection+"/"+in.Rkey)
			reply(w, 200, map[string]string{})
			return
		case "com.atproto.repo.listRecords":
			if granted != repoDID+" "+method {
				reply(w, 403, map[string]string{"error": "Forbidden"})
				return
			}
			var recs []map[string]any
			for _, editor := range f.indexers {
				recs = append(recs, map[string]any{"uri": "at://x", "value": map[string]string{"x-tngl-editor": editor}})
			}
			reply(w, 200, map[string]any{"records": recs})
			return
		}
		// Git over HTTP.
		if auth == "" && !f.public {
			reply(w, 401, map[string]string{"error": "AuthenticationRequired"})
			return
		}
		if auth != "" && granted != knotDID+" "+pushMethod {
			reply(w, 401, map[string]string{"error": "BadToken", "message": granted})
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return f, &Client{KnotURL: srv.URL, PDSURL: srv.URL, Account: "apps.test", Password: "pw", HTTP: srv.Client()}
}

func (f *fakeKnot) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", filepath.Join(f.dir, platform, "garden")}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func snapshot(t *testing.T, files map[string]string) *Snapshot {
	t.Helper()
	s := NewSnapshot()
	for name, body := range files {
		if err := s.Add(name, []byte(body), strings.HasSuffix(name, ".sh")); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestPushWithRealGit(t *testing.T) {
	f, c := newFakeKnot(t)
	f.expired = true
	ctx := context.Background()
	did, err := c.Create(ctx, "garden")
	if err != nil || did != repoDID {
		t.Fatal(did, err)
	}
	if f.sessions != 2 {
		t.Fatal("signed in", f.sessions, "times")
	}
	if _, err := c.Create(ctx, "garden"); !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	refs, err := c.Refs(ctx, "garden")
	if err != nil || len(refs) != 0 {
		t.Fatal(refs, err)
	}

	// Names that Git orders in its own way, big files, an empty one.
	big := strings.Repeat("0123456789abcdef", 1<<16)
	s := snapshot(t, map[string]string{"garden/a/x.txt": "x", "garden/a.b": "1", "garden/a-b": "2", "garden/run.sh": "#!/bin/sh\n",
		"garden/empty": "", "garden/big.txt": big, "garden/a/deep/er/f": "f", "garden/ümläut.txt": "ü"})
	at := time.Unix(1767300000, 0)
	tree := s.Tree()
	first := s.Commit(tree, "", "Agent <a@example.com>", "Add garden", at)
	if err := c.Push(ctx, "garden", s, "refs/heads/main", "", first); err != nil {
		t.Fatal(err)
	}
	f.git("fsck", "--strict", "--full")
	if got := f.git("-c", "core.quotePath=false", "ls-tree", "-r", "--format=%(objectmode) %(path) %(objectsize)", "main"); got != strings.Join([]string{
		"100644 a-b 1", "100644 a.b 1", "100644 a/deep/er/f 1", "100644 a/x.txt 1", "100644 big.txt 1048576", "100644 empty 0", "100755 run.sh 10", "100644 ümläut.txt 2",
	}, "\n") {
		t.Fatal(got)
	}

	s2 := snapshot(t, map[string]string{"garden/a.b": "new", "garden/c": ""})
	second := s2.Commit(s2.Tree(), first, "Agent <a@example.com>", "Update garden", at)
	if err := c.Push(ctx, "garden", s2, "refs/heads/main", first, second); err != nil {
		t.Fatal(err)
	}
	f.git("fsck", "--strict", "--full")
	if got := f.git("log", "--format=%H %an %ct %s", "main"); got != string(second)+" Agent 1767300000 Update garden\n"+string(first)+" Agent 1767300000 Add garden" {
		t.Fatal(got)
	}
	refs, err = c.Refs(ctx, "garden")
	if err != nil || len(refs) != 1 || refs["refs/heads/main"] != second {
		t.Fatal(refs, err)
	}
	// main is not where the caller thinks.
	s3 := snapshot(t, map[string]string{"garden/z": "z"})
	third := s3.Commit(s3.Tree(), first, "Agent <a@example.com>", "Late", at)
	if err := c.Push(ctx, "garden", s3, "refs/heads/main", first, third); err == nil {
		t.Fatal("overwrote a newer commit")
	}
	if got := f.git("rev-parse", "main"); got != string(second) {
		t.Fatal(got)
	}
	// The parent is gone from the repository. The same files then go on top of
	// another commit.
	gone := s3.Commit(s3.Tree(), ID(strings.Repeat("a", 40)), "Agent <a@example.com>", "Gone", at)
	if err := c.Push(ctx, "garden", s3, "refs/heads/telegram", "", gone); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
	fourth := s3.Commit(s3.Tree(), second, "Agent <a@example.com>", "Again", at)
	if err := c.Push(ctx, "garden", s3, "refs/heads/telegram", "", fourth); err != nil {
		t.Fatal(err)
	}
	f.git("fsck", "--strict", "--full")
	if got := f.git("rev-parse", "telegram^"); got != string(second) {
		t.Fatal(got)
	}
}

// /git must not wait for a slow knot or PDS.
func TestDIDDoesNotWait(t *testing.T) {
	arrived, release := make(chan bool, 2), make(chan bool)
	hung := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { arrived <- true; <-release }))
	defer hung.Close()
	defer close(release)
	_, c := newFakeKnot(t)
	pds := c.PDSURL
	for _, c := range []*Client{
		{KnotURL: hung.URL, PDSURL: pds, Account: "apps.test", Password: "pw", HTTP: hung.Client()},
		{KnotURL: pds, PDSURL: hung.URL, HTTP: hung.Client()},
	} {
		bg, stop := context.WithCancel(context.Background())
		defer stop()
		go c.Create(bg, "garden")
		<-arrived
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		did, err := c.DID(ctx)
		if c.PDSURL == pds && (did != platform || err != nil) {
			t.Fatal(did, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatal("waited", took)
		}
	}
}

func TestDIDIsCached(t *testing.T) {
	f, c := newFakeKnot(t)
	for range 2 {
		if did, err := c.DID(context.Background()); did != platform || err != nil {
			t.Fatal(did, err)
		}
		c.session = session{} // ran out
	}
	if f.sessions != 1 {
		t.Fatal(f.sessions, "sign-ins")
	}
}

func TestCheckPrivate(t *testing.T) {
	f, c := newFakeKnot(t)
	ctx := context.Background()
	if _, err := c.Create(ctx, "garden"); err != nil {
		t.Fatal(err)
	}
	const sara = "did:plc:sara"
	for _, c2 := range []struct {
		indexers        []string
		person          string
		shared, exposed bool
	}{
		{nil, "", false, false},
		{nil, sara, false, false},
		{[]string{sara}, sara, true, false},
		{[]string{platform}, "", false, true},
		{[]string{platform}, sara, false, true},
		{[]string{sara, platform}, sara, false, true},
		{[]string{""}, "", false, true},
	} {
		f.indexers = c2.indexers
		shared, err := c.CheckPrivate(ctx, "garden", repoDID, c2.person)
		if shared != c2.shared || errors.Is(err, ErrExposed) != c2.exposed || (err != nil) != c2.exposed {
			t.Fatal(c2, shared, err)
		}
	}
	f.indexers, f.public = nil, true
	if _, err := c.CheckPrivate(ctx, "garden", repoDID, sara); !errors.Is(err, ErrExposed) {
		t.Fatal(err)
	}
	c.KnotURL = "http://127.0.0.1:1"
	if _, err := c.CheckPrivate(ctx, "garden", repoDID, sara); err == nil || errors.Is(err, ErrExposed) {
		t.Fatal(err)
	}
}

func TestCollaborators(t *testing.T) {
	f, c := newFakeKnot(t)
	ctx := context.Background()
	if err := c.AddCollaborator(ctx, repoDID, "did:plc:sara"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveCollaborator(ctx, repoDID, "did:plc:sara"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.records, "; "); got != "createRecord org.tangled.graph.collaborator/did:plc:sara; deleteRecord org.tangled.graph.collaborator/did:plc:sara" {
		t.Fatal(got)
	}
	if f.sessions != 1 {
		t.Fatal(f.sessions, "sign-ins")
	}
}

func TestSnapshotPaths(t *testing.T) {
	s := NewSnapshot()
	if s.Add("a", nil, false) != nil || s.Add("a/b", nil, false) == nil || s.Add("c/d", nil, false) != nil || s.Add("c", nil, false) == nil {
		t.Fatal("a path was both a file and a folder")
	}
	// Order does not matter, and a file added twice counts once.
	a, b := NewSnapshot(), NewSnapshot()
	a.Add("x", []byte("1"), false)
	a.Add("y/z", []byte("2"), false)
	b.Add("y/z", []byte("old"), false)
	b.Add("y/z", []byte("2"), false)
	b.Add("x", []byte("1"), false)
	if a.Tree() != b.Tree() || b.Files() != 2 {
		t.Fatal(a.Tree(), b.Tree(), b.Files())
	}
}

func TestReports(t *testing.T) {
	for in, ok := range map[string]bool{
		pktLine("unpack ok\n") + pktLine("ok refs/heads/main\n") + flushPkt:                  true,
		pktLine("unpack ok\n") + pktLine("ng refs/heads/main non-fast-forward\n") + flushPkt: false,
		pktLine("unpack index-pack failed\n") + flushPkt:                                     false,
		pktLine("unpack ok\n") + flushPkt:                                                    false,
		"":                                                                                   false,
		"<html>":                                                                             false,
		"0003":                                                                               false,
	} {
		if err := parseReport(strings.NewReader(in), "refs/heads/main"); (err == nil) != ok {
			t.Errorf("%q: %v", in, err)
		}
	}
}
