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

// GitHubTokens mints a token for one repository through an installation.
type GitHubTokens interface {
	RepoToken(ctx context.Context, repo string, installation int64) (github.InstallationToken, error)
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

// handleGitHubToken answers POST /v1/github/token. The token appears in the
// response body only: it is never logged, stored or cached.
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
	}
	if !decodeJSON(w, r, &req) {
		s.mGitHubTokens.Inc("invalid")
		return
	}
	if !service.ValidRepo(req.Repository) {
		s.mGitHubTokens.Inc("invalid")
		writeError(w, http.StatusBadRequest, "invalid_request", "repository must be a GitHub repository as owner/name", "")
		return
	}
	if s.cfg.GitHub.App == nil {
		s.mGitHubTokens.Inc("unavailable")
		writeError(w, http.StatusBadRequest, "github_unavailable", "the GitHub App is not configured on this gateway", "")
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
		s.mGitHubTokens.Inc("error")
		s.log.Error("github token", "identity", id.Name, "repository", req.Repository, "installation", installation, "err", err)
		if errors.Is(err, github.ErrRefused) {
			writeError(w, http.StatusBadRequest, "github_unavailable",
				fmt.Sprintf("GitHub refused a token for %s; the owner must check the App's installation and permissions", req.Repository), "")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "unavailable", "could not get a token from GitHub; retry later", "")
		return
	}
	s.mGitHubTokens.Inc("ok")
	s.log.Info("github token issued", "identity", id.Name, "repository", tok.Repository,
		"installation", installation, "expires_at", rfc3339(tok.ExpiresAt))
	writeJSON(w, http.StatusOK, map[string]string{
		"repository": tok.Repository, "token": tok.Token, "expires_at": rfc3339(tok.ExpiresAt),
	})
}
