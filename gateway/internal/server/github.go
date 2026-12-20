package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/github"
	"agent-platform/gateway/internal/service"
)

// GitHubIdentity is the only identity that may get GitHub tokens: the agent
// of cluster-main. The name can only come from a verified ServiceAccount
// token, since API-key identities cannot contain ":".
const GitHubIdentity = "sa:agents-main:agent"

// GitHubTokens mints installation tokens: for one repository, or for every
// repository of an owner except the excluded ones.
type GitHubTokens interface {
	RepoToken(ctx context.Context, repo string, installation int64) (github.InstallationToken, error)
	OwnerToken(ctx context.Context, owner string, installation int64, excluded map[string]bool) (github.InstallationToken, error)
}

// GitHubConfig configures the GitHub App token broker (docs/github-app.md).
type GitHubConfig struct {
	// App nil means the broker is off: token requests answer
	// github_unavailable.
	App GitHubTokens
	// Installations maps a lowercase owner/name, or owner/* for every
	// repository of an owner, to the installation that covers it
	// (github.ParseInstallations). A repository not covered is refused.
	Installations map[string]int64
	// Excluded lists lowercase owner/name repositories, without ".git", that
	// are refused even when an owner/* entry covers them: the services
	// repository.
	Excluded map[string]bool
}

// handleGitHubToken answers POST /v1/github/token, with {"repository":
// "owner/name"} for one repository or {"owner": "owner"} for every
// repository an owner/* entry covers. The token appears in the response body
// only: it is never logged, stored or cached.
func (s *Server) handleGitHubToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := identityFrom(r.Context())
	if id.Name != GitHubIdentity || id.Kind != auth.KindAgent {
		s.mGitHubTokens.Inc("forbidden")
		writeError(w, http.StatusForbidden, "forbidden", "this identity may not use GitHub credentials", "")
		return
	}
	var req struct {
		Repository string `json:"repository"`
		Owner      string `json:"owner"`
	}
	if !decodeJSON(w, r, &req) {
		s.mGitHubTokens.Inc("invalid")
		return
	}
	if req.Owner != "" && req.Repository != "" {
		s.mGitHubTokens.Inc("invalid")
		writeError(w, http.StatusBadRequest, "invalid_request", "give repository or owner, not both", "")
		return
	}
	if req.Owner != "" {
		s.githubOwnerToken(w, r, req.Owner)
		return
	}
	if !service.ValidRepo(req.Repository) {
		s.mGitHubTokens.Inc("invalid")
		writeError(w, http.StatusBadRequest, "invalid_request", "repository must be a GitHub repository as owner/name", "")
		return
	}
	if s.cfg.GitHub.App == nil {
		s.githubUnconfigured(w)
		return
	}
	// Refused whether or not an entry covers it, so that the message never
	// suggests listing it. Compared as Excluded is kept: lowercase, no ".git".
	if s.cfg.GitHub.Excluded[strings.TrimSuffix(strings.ToLower(req.Repository), ".git")] {
		s.mGitHubTokens.Inc("forbidden")
		writeError(w, http.StatusForbidden, "forbidden",
			fmt.Sprintf("repository %s is the services repository; only the gateway writes to it", req.Repository), "")
		return
	}
	installation, ok := github.InstallationFor(s.cfg.GitHub.Installations, req.Repository)
	if !ok {
		s.mGitHubTokens.Inc("forbidden")
		writeError(w, http.StatusForbidden, "forbidden",
			fmt.Sprintf("repository %s is not enabled for agents; the owner can add it to AP_GITHUB_APP_REPOSITORIES", req.Repository), "")
		return
	}
	tok, err := s.cfg.GitHub.App.RepoToken(r.Context(), req.Repository, installation)
	if err != nil {
		s.githubTokenFailed(w, id.Name, "repository", req.Repository, installation, err)
		return
	}
	s.mGitHubTokens.Inc("ok")
	s.log.Info("github token issued", "identity", id.Name, "repository", tok.Repository,
		"installation", installation, "expires_at", rfc3339(tok.ExpiresAt))
	writeJSON(w, http.StatusOK, map[string]string{
		"repository": tok.Repository, "token": tok.Token, "expires_at": rfc3339(tok.ExpiresAt),
	})
}

// githubOwnerToken answers a request for every repository of owner. Only an
// owner/* entry enables it; the services repository is left out of the
// token.
func (s *Server) githubOwnerToken(w http.ResponseWriter, r *http.Request, owner string) {
	id := identityFrom(r.Context())
	if !service.ValidRepo(owner+"/x") || strings.Contains(owner, "/") {
		s.mGitHubTokens.Inc("invalid")
		writeError(w, http.StatusBadRequest, "invalid_request", "owner must be a GitHub user or organization name", "")
		return
	}
	if s.cfg.GitHub.App == nil {
		s.githubUnconfigured(w)
		return
	}
	installation, ok := s.cfg.GitHub.Installations[strings.ToLower(owner)+"/*"]
	if !ok {
		s.mGitHubTokens.Inc("forbidden")
		writeError(w, http.StatusForbidden, "forbidden",
			fmt.Sprintf("owner %s has no %s/* entry in AP_GITHUB_APP_REPOSITORIES; ask for a token for one repository instead", owner, owner), "")
		return
	}
	tok, err := s.cfg.GitHub.App.OwnerToken(r.Context(), owner, installation, s.cfg.GitHub.Excluded)
	if err != nil {
		s.githubTokenFailed(w, id.Name, "owner", owner, installation, err)
		return
	}
	s.mGitHubTokens.Inc("ok")
	s.log.Info("github token issued", "identity", id.Name, "owner", owner, "repositories", len(tok.Repositories),
		"installation", installation, "expires_at", rfc3339(tok.ExpiresAt))
	writeJSON(w, http.StatusOK, map[string]any{
		"owner": owner, "repositories": tok.Repositories, "token": tok.Token, "expires_at": rfc3339(tok.ExpiresAt),
	})
}

func (s *Server) githubUnconfigured(w http.ResponseWriter) {
	s.mGitHubTokens.Inc("unavailable")
	writeError(w, http.StatusBadRequest, "github_unavailable", "the GitHub App is not configured on this gateway", "")
}

// githubTokenFailed answers a token request GitHub did not grant. what is
// "repository" or "owner", name its value.
func (s *Server) githubTokenFailed(w http.ResponseWriter, identity, what, name string, installation int64, err error) {
	s.mGitHubTokens.Inc("error")
	s.log.Error("github token", "identity", identity, what, name, "installation", installation, "err", err)
	if errors.Is(err, github.ErrRefused) {
		writeError(w, http.StatusBadRequest, "github_unavailable",
			fmt.Sprintf("GitHub refused a token for %s; the owner must check the App's installation and permissions", name), "")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "unavailable", "could not get a token from GitHub; retry later", "")
}
