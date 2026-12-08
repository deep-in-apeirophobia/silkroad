package github_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"agent-platform/gateway/internal/github"
	"agent-platform/gateway/internal/github/githubtest"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

func TestContents(t *testing.T) {
	gh := githubtest.New("owner/services", "main")
	defer gh.Close()
	gh.Token = "ghp_secret"
	c := github.New(gh.URL, "ghp_secret")
	ctx := context.Background()

	if files, err := c.ListDir(ctx, "owner/services", "main", "services"); err != nil || len(files) != 0 {
		t.Fatalf("empty dir: %v %v", files, err)
	}
	content := []byte(strings.Repeat("line\n", 100))
	v1, err := c.PutFile(ctx, "owner/services", "main", "services/a.yaml", content, "", "create a")
	if err != nil || v1 == "" {
		t.Fatal(v1, err)
	}
	if _, err := c.PutFile(ctx, "owner/services", "main", "services/a.yaml", content, "", "create again"); !errors.Is(err, github.ErrConflict) {
		t.Fatalf("create over existing: %v", err)
	}
	f, err := c.GetFile(ctx, "owner/services", "main", "services/a.yaml")
	if err != nil || string(f.Content) != string(content) || f.SHA != v1 {
		t.Fatalf("get: %v %+v", err, f)
	}
	v2, err := c.PutFile(ctx, "owner/services", "main", "services/a.yaml", []byte("new"), v1, "update a")
	if err != nil || v2 == v1 {
		t.Fatal(v2, err)
	}
	if _, err := c.PutFile(ctx, "owner/services", "main", "services/a.yaml", []byte("x"), v1, "stale"); !errors.Is(err, github.ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
	files, err := c.ListDir(ctx, "owner/services", "main", "services")
	if err != nil || len(files) != 1 || files[0].Path != "services/a.yaml" || files[0].SHA != v2 {
		t.Fatalf("list: %v %+v", err, files)
	}
	if err := c.DeleteFile(ctx, "owner/services", "main", "services/a.yaml", v2, "delete a"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetFile(ctx, "owner/services", "main", "services/a.yaml"); !errors.Is(err, github.ErrNotFound) {
		t.Fatalf("get deleted: %v", err)
	}
	if len(gh.Commits) != 3 || gh.Commits[0].Message != "create a" {
		t.Fatalf("commits %+v", gh.Commits)
	}

	// A wrong token fails without the token in the error.
	bad := github.New(gh.URL, "ghp_wrong_token_value")
	_, err = bad.GetFile(ctx, "owner/services", "main", "services/a.yaml")
	if err == nil || strings.Contains(err.Error(), "ghp_wrong_token_value") {
		t.Fatalf("bad token: %v", err)
	}
	if _, err := c.GetFile(ctx, "../evil", "main", "x"); err == nil {
		t.Fatal("invalid repo accepted")
	}
}

func TestCommitOnDefaultBranch(t *testing.T) {
	gh := githubtest.New("owner/services", "main")
	defer gh.Close()
	gh.DefaultBranch["owner/app"] = "main"
	gh.Known["owner/app"] = map[string]bool{sha: true, strings.Repeat("b", 40): true}
	gh.Reachable["owner/app"] = map[string]bool{sha: true}
	c := github.New(gh.URL, "")
	ctx := context.Background()

	ok, branch, err := c.CommitOnDefaultBranch(ctx, "owner/app", sha)
	if err != nil || !ok || branch != "main" {
		t.Fatal(ok, branch, err)
	}
	ok, _, err = c.CommitOnDefaultBranch(ctx, "owner/app", strings.Repeat("b", 40))
	if err != nil || ok {
		t.Fatalf("branch-only commit: %v %v", ok, err)
	}
	if _, _, err := c.CommitOnDefaultBranch(ctx, "owner/app", strings.Repeat("c", 40)); !errors.Is(err, github.ErrNotFound) {
		t.Fatalf("unknown commit: %v", err)
	}
	if _, _, err := c.CommitOnDefaultBranch(ctx, "owner/missing", sha); !errors.Is(err, github.ErrNotFound) {
		t.Fatalf("unknown repo: %v", err)
	}
	if _, _, err := c.CommitOnDefaultBranch(ctx, "owner/app", "main"); err == nil {
		t.Fatal("non-SHA accepted")
	}
}
