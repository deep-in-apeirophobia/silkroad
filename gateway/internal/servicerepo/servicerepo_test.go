package servicerepo_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"agent-platform/gateway/internal/github"
	"agent-platform/gateway/internal/github/githubtest"
	"agent-platform/gateway/internal/servicerepo"
)

func testRepo(t *testing.T, r servicerepo.Repo) {
	t.Helper()
	ctx := context.Background()
	if _, err := r.Get(ctx, "a"); !errors.Is(err, servicerepo.ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	if err := r.Put(ctx, "a", []byte("one"), "", "create a"); err != nil {
		t.Fatal(err)
	}
	if err := r.Put(ctx, "b", []byte("bee"), "", "create b"); err != nil {
		t.Fatal(err)
	}
	if err := r.Put(ctx, "a", []byte("dup"), "", "create a again"); !errors.Is(err, servicerepo.ErrConflict) {
		t.Fatalf("create over existing: %v", err)
	}
	f, err := r.Get(ctx, "a")
	if err != nil || string(f.Content) != "one" {
		t.Fatal(f, err)
	}
	if err := r.Put(ctx, "a", []byte("two"), f.Version, "update a"); err != nil {
		t.Fatal(err)
	}
	if err := r.Put(ctx, "a", []byte("three"), f.Version, "stale"); !errors.Is(err, servicerepo.ErrConflict) {
		t.Fatalf("stale: %v", err)
	}
	list, err := r.List(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "a" || string(list[0].Content) != "two" || list[1].Name != "b" {
		t.Fatalf("list %v %+v", err, list)
	}
	f, _ = r.Get(ctx, "a")
	if err := r.Delete(ctx, "a", f.Version, "delete a"); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, "a", f.Version, "delete a"); !errors.Is(err, servicerepo.ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
	list, _ = r.List(ctx)
	if len(list) != 1 || list[0].Name != "b" {
		t.Fatalf("after delete %+v", list)
	}
}

func TestMemory(t *testing.T) { testRepo(t, servicerepo.NewMemory()) }

func TestGitHub(t *testing.T) {
	gh := githubtest.New("owner/services", "deploy")
	defer gh.Close()
	gh.Token = "tok"
	r := servicerepo.NewGitHub(github.New(gh.URL, "tok"), "owner/services", "deploy")
	testRepo(t, r)
	if b, ok := gh.File("services/b.yaml"); !ok || string(b) != "bee" {
		t.Fatalf("file on GitHub: %q", b)
	}
	// Files outside services/*.yaml are ignored; listing reuses the cache.
	gh.SetFile("services/README.md", []byte("x"))
	gh.SetFile("services/nested/c.yaml", []byte("x"))
	before := len(gh.Requests)
	list, err := r.List(context.Background())
	if err != nil || len(list) != 1 || list[0].Name != "b" {
		t.Fatalf("list %v %+v", err, list)
	}
	if n := len(gh.Requests) - before; n != 1 {
		t.Fatalf("cached listing made %d requests: %v", n, gh.Requests[before:])
	}
	// A change made elsewhere is picked up by its new blob SHA.
	gh.SetFile("services/b.yaml", []byte("changed"))
	list, _ = r.List(context.Background())
	if string(list[0].Content) != "changed" {
		t.Fatalf("stale cache: %q", list[0].Content)
	}
}

func TestReceiver(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/hook/digest" {
			w.WriteHeader(404)
			return
		}
		hits.Add(1)
	}))
	defer srv.Close()
	if err := servicerepo.NewReceiver(srv.URL + "/hook/digest").Poke(context.Background()); err != nil || hits.Load() != 1 {
		t.Fatal(err, hits.Load())
	}
	err := servicerepo.NewReceiver(srv.URL + "/hook/secretdigest").Poke(context.Background())
	if err == nil || strings.Contains(err.Error(), "secretdigest") {
		t.Fatalf("error leaks URL or is nil: %v", err)
	}
	err = servicerepo.NewReceiver("http://127.0.0.1:1/hook/secretdigest").Poke(context.Background())
	if err == nil || strings.Contains(err.Error(), "secretdigest") {
		t.Fatalf("error leaks URL or is nil: %v", err)
	}
}
