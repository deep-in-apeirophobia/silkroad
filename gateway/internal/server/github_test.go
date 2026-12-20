package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/github"
)

type fakeGitHubApp struct {
	calls []string
	err   error
}

func (f *fakeGitHubApp) RepoToken(_ context.Context, repo string, installation int64) (github.InstallationToken, error) {
	f.calls = append(f.calls, fmt.Sprintf("%s@%d", repo, installation))
	if f.err != nil {
		return github.InstallationToken{}, f.err
	}
	return github.InstallationToken{Token: "ghs_secret", Repository: repo, ExpiresAt: time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)}, nil
}

func (f *fakeGitHubApp) OwnerToken(_ context.Context, owner string, installation int64, excluded map[string]bool) (github.InstallationToken, error) {
	var ex []string
	for r := range excluded {
		ex = append(ex, r)
	}
	f.calls = append(f.calls, fmt.Sprintf("%s/*@%d-%s", owner, installation, strings.Join(ex, ",")))
	if f.err != nil {
		return github.InstallationToken{}, f.err
	}
	return github.InstallationToken{Token: "ghs_owner", Repositories: []string{owner + "/a", owner + "/b"},
		ExpiresAt: time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)}, nil
}

func TestGitHubToken(t *testing.T) {
	app := &fakeGitHubApp{}
	var logs bytes.Buffer
	e := newEnv(t, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		c.GitHub = GitHubConfig{App: app, Installations: map[string]int64{"alice/one": 1, "bob/two": 2}}
	})
	e.reviewer.tokens["main"] = auth.ServiceAccount{Namespace: "agents-main", Name: "agent"}
	others := map[string]string{"admin": e.adminKey, "api-key agent": e.identity("agent", "agent"), "ci": e.identity("builder", "ci")}
	for _, sa := range []auth.ServiceAccount{
		{Namespace: "agents-untrusted", Name: "agent"}, {Namespace: "agents-main", Name: "default"},
		{Namespace: "services", Name: "agent"}, {Namespace: "agents-main", Name: "agent2"},
	} {
		tok := sa.Namespace + "/" + sa.Name
		e.reviewer.tokens[tok] = sa
		others[tok] = tok
	}
	ask := func(token, repo string) resp {
		return e.do("POST", "/v1/github/token", token, map[string]string{"repository": repo})
	}

	for label, tok := range others {
		if r := ask(tok, "alice/one"); r.code != 403 || r.str("error", "code") != "forbidden" {
			t.Errorf("%s: %d %s", label, r.code, r.raw)
		}
	}
	if r := ask("", "alice/one"); r.code != 401 {
		t.Errorf("no token: %d", r.code)
	}
	if r := ask("main", "alice/other"); r.code != 403 || r.str("error", "code") != "forbidden" {
		t.Errorf("unlisted repository: %d %s", r.code, r.raw)
	}
	for _, repo := range []string{"", "alice", "alice/one/x", "alice/*", "alice/.."} {
		if r := ask("main", repo); r.code != 400 {
			t.Errorf("repository %q: %d %s", repo, r.code, r.raw)
		}
	}
	if len(app.calls) != 0 {
		t.Fatalf("refused requests reached GitHub: %v", app.calls)
	}

	for _, repo := range []string{"alice/one", "Bob/Two"} {
		if r := ask("main", repo); r.code != 200 || r.str("token") != "ghs_secret" || r.str("expires_at") != "2026-12-01T13:00:00Z" {
			t.Fatalf("%s: %d %s", repo, r.code, r.raw)
		}
	}
	if got := strings.Join(app.calls, " "); got != "alice/one@1 Bob/Two@2" {
		t.Errorf("calls %s", got)
	}

	app.err = fmt.Errorf("%w: detail", github.ErrRefused)
	if r := ask("main", "alice/one"); r.code != 400 || r.str("error", "code") != "github_unavailable" || strings.Contains(r.raw, "detail") {
		t.Errorf("refused: %d %s", r.code, r.raw)
	}
	app.err = errors.New("timeout")
	if r := ask("main", "alice/one"); r.code != 503 {
		t.Errorf("down: %d %s", r.code, r.raw)
	}
	if strings.Contains(logs.String(), "ghs_secret") || !strings.Contains(logs.String(), "github token issued") {
		t.Errorf("logs:\n%s", logs.String())
	}
}

func TestGitHubTokenNotConfigured(t *testing.T) {
	e := newEnv(t)
	e.reviewer.tokens["main"] = auth.ServiceAccount{Namespace: "agents-main", Name: "agent"}
	r := e.do("POST", "/v1/github/token", "main", map[string]string{"repository": "alice/one"})
	if r.code != 400 || r.str("error", "code") != "github_unavailable" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
}

// An identity made a viewer by configuration loses GitHub access too.
func TestGitHubTokenViewer(t *testing.T) {
	app := &fakeGitHubApp{}
	e := newEnv(t, func(c *Config) {
		c.Auth.SetViewers([]string{GitHubIdentity})
		c.GitHub = GitHubConfig{App: app, Installations: map[string]int64{"alice/one": 1}}
	})
	e.reviewer.tokens["main"] = auth.ServiceAccount{Namespace: "agents-main", Name: "agent"}
	if r := e.do("POST", "/v1/github/token", "main", map[string]string{"repository": "alice/one"}); r.code != 403 || len(app.calls) != 0 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
}

// An owner/* entry covers every repository of that owner except the excluded
// services repository; an exact entry wins over it.
func TestGitHubTokenOwnerWildcard(t *testing.T) {
	app := &fakeGitHubApp{}
	e := newEnv(t, func(c *Config) {
		c.GitHub = GitHubConfig{App: app,
			Installations: map[string]int64{"alice/*": 1, "alice/special": 9},
			Excluded:      map[string]bool{"alice/services": true}}
	})
	e.reviewer.tokens["main"] = auth.ServiceAccount{Namespace: "agents-main", Name: "agent"}
	ask := func(repo string) resp {
		return e.do("POST", "/v1/github/token", "main", map[string]string{"repository": repo})
	}
	for _, repo := range []string{"alice/services", "Alice/Services", "alice/services.git", "Alice/Services.GIT", "bob/one"} {
		if r := ask(repo); r.code != 403 || r.str("error", "code") != "forbidden" {
			t.Errorf("%s: %d %s", repo, r.code, r.raw)
		}
	}
	for _, repo := range []string{"alice/anything", "Alice/special"} {
		if r := ask(repo); r.code != 200 {
			t.Errorf("%s: %d %s", repo, r.code, r.raw)
		}
	}
	if got := strings.Join(app.calls, " "); got != "alice/anything@1 Alice/special@9" {
		t.Errorf("calls %s", got)
	}
}

// The services repository gets its own message even when nothing covers it.
func TestGitHubTokenExcludedUncovered(t *testing.T) {
	app := &fakeGitHubApp{}
	e := newEnv(t, func(c *Config) {
		c.GitHub = GitHubConfig{App: app, Installations: map[string]int64{"alice/one": 1},
			Excluded: map[string]bool{"bob/services": true}}
	})
	e.reviewer.tokens["main"] = auth.ServiceAccount{Namespace: "agents-main", Name: "agent"}
	r := e.do("POST", "/v1/github/token", "main", map[string]string{"repository": "Bob/Services"})
	if r.code != 403 || !strings.Contains(r.raw, "services repository") || strings.Contains(r.raw, "AP_GITHUB_APP_REPOSITORIES") || len(app.calls) != 0 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
}

// {"owner": ...} needs an owner/* entry and hands the excluded repositories
// to the App, which leaves them out of the token.
func TestGitHubOwnerToken(t *testing.T) {
	app := &fakeGitHubApp{}
	var logs bytes.Buffer
	e := newEnv(t, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		c.GitHub = GitHubConfig{App: app,
			Installations: map[string]int64{"alice/*": 1, "bob/one": 2},
			Excluded:      map[string]bool{"alice/services": true}}
	})
	e.reviewer.tokens["main"] = auth.ServiceAccount{Namespace: "agents-main", Name: "agent"}
	e.reviewer.tokens["untrusted"] = auth.ServiceAccount{Namespace: "agents-untrusted", Name: "agent"}
	ask := func(token string, body map[string]string) resp {
		return e.do("POST", "/v1/github/token", token, body)
	}

	if r := ask("untrusted", map[string]string{"owner": "alice"}); r.code != 403 {
		t.Errorf("untrusted: %d %s", r.code, r.raw)
	}
	if r := ask(e.adminKey, map[string]string{"owner": "alice"}); r.code != 403 {
		t.Errorf("admin: %d %s", r.code, r.raw)
	}
	// Repositories listed by name do not make an owner token.
	for _, owner := range []string{"bob", "carol"} {
		if r := ask("main", map[string]string{"owner": owner}); r.code != 403 || !strings.Contains(r.raw, owner+"/*") {
			t.Errorf("%s: %d %s", owner, r.code, r.raw)
		}
	}
	for _, body := range []map[string]string{
		{"owner": "alice/x"}, {"owner": "-alice"}, {"owner": "*"}, {"owner": "alice", "repository": "alice/one"},
	} {
		if r := ask("main", body); r.code != 400 || r.str("error", "code") != "invalid_request" {
			t.Errorf("%v: %d %s", body, r.code, r.raw)
		}
	}
	if len(app.calls) != 0 {
		t.Fatalf("refused requests reached GitHub: %v", app.calls)
	}

	r := ask("main", map[string]string{"owner": "Alice"})
	if r.code != 200 || r.str("token") != "ghs_owner" || r.str("owner") != "Alice" || r.str("expires_at") != "2026-12-01T13:00:00Z" ||
		!strings.Contains(r.raw, `"repositories":["Alice/a","Alice/b"]`) {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if got := strings.Join(app.calls, " "); got != "Alice/*@1-alice/services" {
		t.Errorf("calls %s", got)
	}

	app.err = fmt.Errorf("%w: detail", github.ErrRefused)
	if r := ask("main", map[string]string{"owner": "alice"}); r.code != 400 || r.str("error", "code") != "github_unavailable" || strings.Contains(r.raw, "detail") {
		t.Errorf("refused: %d %s", r.code, r.raw)
	}
	app.err = errors.New("timeout")
	if r := ask("main", map[string]string{"owner": "alice"}); r.code != 503 {
		t.Errorf("down: %d %s", r.code, r.raw)
	}
	if strings.Contains(logs.String(), "ghs_owner") || !strings.Contains(logs.String(), "repositories=2") {
		t.Errorf("logs:\n%s", logs.String())
	}
}

func TestGitHubOwnerTokenNotConfigured(t *testing.T) {
	e := newEnv(t)
	e.reviewer.tokens["main"] = auth.ServiceAccount{Namespace: "agents-main", Name: "agent"}
	r := e.do("POST", "/v1/github/token", "main", map[string]string{"owner": "alice"})
	if r.code != 400 || r.str("error", "code") != "github_unavailable" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
}
