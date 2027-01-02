package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrRefused: GitHub turned a token request down for a reason that retrying
// does not fix (wrong key, App not installed, repository or permission not
// granted to the installation).
var ErrRefused = errors.New("github refused the installation token request")

// appPermissions are the permissions of every installation token: what
// cloning, pushing, pull requests, issues and reading CI results need, and
// nothing else. GitHub adds
// metadata:read by itself. The App must have been granted all of them, or
// GitHub refuses the request.
var appPermissions = map[string]string{
	"actions":       "read",
	"checks":        "read",
	"contents":      "write",
	"issues":        "write",
	"pull_requests": "write",
	"workflows":     "write", // pushes that touch .github/workflows/
}

// App mints installation tokens for a GitHub App. The private key stays
// inside it; nothing is cached or stored.
type App struct {
	id      string
	key     *rsa.PrivateKey
	BaseURL string // default DefaultAPI
	HTTP    *http.Client
	Now     func() time.Time
}

// NewApp builds an App from its numeric id and the PEM private key GitHub
// generated (PKCS#1; PKCS#8 works too). Errors never contain key material.
func NewApp(baseURL, id, keyPEM string) (*App, error) {
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
		return nil, errors.New("the App id must be a positive number")
	}
	block, _ := pem.Decode([]byte(keyPEM))
	if block == nil {
		return nil, errors.New("the private key is not PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		k, err8 := x509.ParsePKCS8PrivateKey(block.Bytes)
		rk, ok := k.(*rsa.PrivateKey)
		if err8 != nil || !ok {
			return nil, errors.New("the private key is not an unencrypted RSA key")
		}
		key = rk
	}
	if baseURL == "" {
		baseURL = DefaultAPI
	}
	return &App{id: id, key: key, BaseURL: baseURL, HTTP: &http.Client{Timeout: 20 * time.Second}, Now: time.Now}, nil
}

// jwt signs the short-lived token that authenticates as the App itself. It
// is sent to GitHub only. GitHub allows at most 10 minutes; iat is set back
// to tolerate clock drift.
func (a *App) jwt() (string, error) {
	now := a.Now()
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(5 * time.Minute).Unix(),
		"iss": a.id,
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signed := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("github: sign App token")
	}
	return signed + "." + enc.EncodeToString(sig), nil
}

// InstallationToken is a token for one repository, or for the repositories
// of one owner.
type InstallationToken struct {
	Token     string
	ExpiresAt time.Time
	// Repository is owner/name as GitHub spells it (RepoToken only).
	Repository string
	// Repositories are the owner/name of every repository the token covers
	// (OwnerToken only).
	Repositories []string
}

// MaxOwnerRepositories is the most repositories GitHub puts in one token.
const MaxOwnerRepositories = 500

type accessToken struct {
	Token        string    `json:"token"`
	ExpiresAt    time.Time `json:"expires_at"`
	Repositories []struct {
		FullName string `json:"full_name"`
	} `json:"repositories"`
}

// accessToken asks GitHub for an installation token. A refusal that retrying
// does not fix is ErrRefused.
func (a *App) accessToken(ctx context.Context, installation int64, in map[string]any) (accessToken, error) {
	var out accessToken
	jwt, err := a.jwt()
	if err != nil {
		return out, err
	}
	c := &Client{BaseURL: a.BaseURL, Token: jwt, HTTP: a.HTTP}
	path := "/app/installations/" + strconv.FormatInt(installation, 10) + "/access_tokens"
	if err := c.do(ctx, "POST", path, nil, in, &out); err != nil {
		if permanent(err) {
			return accessToken{}, fmt.Errorf("%w: %w", ErrRefused, err)
		}
		return accessToken{}, err
	}
	if out.Token == "" || out.ExpiresAt.IsZero() {
		return accessToken{}, errors.New("github: installation token answer has no token or expiry")
	}
	return out, nil
}

// RepoToken mints a token limited to repo and appPermissions, through the
// given installation. GitHub expires it after one hour.
func (a *App) RepoToken(ctx context.Context, repo string, installation int64) (InstallationToken, error) {
	if _, err := repoPath(repo); err != nil {
		return InstallationToken{}, err
	}
	_, name, _ := strings.Cut(repo, "/")
	out, err := a.accessToken(ctx, installation, map[string]any{"repositories": []string{name}, "permissions": appPermissions})
	if err != nil {
		return InstallationToken{}, err
	}
	// GitHub takes the repository name without its owner. If the installation
	// belongs to another owner with a repository of the same name, the token
	// is for that one: do not hand it out.
	if len(out.Repositories) != 1 || !strings.EqualFold(out.Repositories[0].FullName, repo) {
		return InstallationToken{}, fmt.Errorf("%w: installation %d did not answer with a token for %s alone; is it the installation of that owner?",
			ErrRefused, installation, repo)
	}
	return InstallationToken{Token: out.Token, ExpiresAt: out.ExpiresAt, Repository: out.Repositories[0].FullName}, nil
}

// OwnerToken mints a token with appPermissions for every repository of owner
// that the installation covers, except those in excluded (lowercase
// owner/name, no ".git"). GitHub expires it after one hour.
//
// GitHub can only leave a repository out of a token by listing the ones to
// put in, so the gateway first lists the installation's repositories with a
// metadata-only token that never leaves this function, then revokes it.
func (a *App) OwnerToken(ctx context.Context, owner string, installation int64, excluded map[string]bool) (InstallationToken, error) {
	if _, err := repoPath(owner + "/x"); err != nil {
		return InstallationToken{}, fmt.Errorf("github: invalid owner %q", owner)
	}
	list, err := a.accessToken(ctx, installation, map[string]any{"permissions": map[string]string{"metadata": "read"}})
	if err != nil {
		return InstallationToken{}, err
	}
	lc := &Client{BaseURL: a.BaseURL, Token: list.Token, HTTP: a.HTTP}
	defer func() {
		// Best effort: it expires within the hour anyway.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = lc.do(ctx, "DELETE", "/installation/token", nil, nil, nil)
	}()

	var names, full []string
	for page := 1; ; page++ {
		var out struct {
			TotalCount   int `json:"total_count"`
			Repositories []struct {
				FullName string `json:"full_name"`
			} `json:"repositories"`
		}
		q := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
		if err := lc.do(ctx, "GET", "/installation/repositories", q, nil, &out); err != nil {
			if permanent(err) {
				return InstallationToken{}, fmt.Errorf("%w: %w", ErrRefused, err)
			}
			return InstallationToken{}, err
		}
		for _, r := range out.Repositories {
			o, name, ok := strings.Cut(r.FullName, "/")
			// An installation belongs to one account. Another owner here
			// means the configured installation id is not this owner's.
			if !ok || !strings.EqualFold(o, owner) {
				return InstallationToken{}, fmt.Errorf("%w: installation %d covers %s; is it the installation of %s?",
					ErrRefused, installation, r.FullName, owner)
			}
			if excluded[strings.ToLower(r.FullName)] {
				continue
			}
			names, full = append(names, name), append(full, r.FullName)
		}
		if len(out.Repositories) < 100 || page*100 >= out.TotalCount {
			break
		}
		if page*100 >= 2*MaxOwnerRepositories {
			return InstallationToken{}, fmt.Errorf("%w: installation %d covers more than %d repositories", ErrRefused, installation, 2*MaxOwnerRepositories)
		}
	}
	if len(names) == 0 {
		return InstallationToken{}, fmt.Errorf("%w: installation %d covers no repository of %s that agents may use", ErrRefused, installation, owner)
	}
	if len(names) > MaxOwnerRepositories {
		return InstallationToken{}, fmt.Errorf("%w: %s has %d repositories, more than the %d GitHub puts in one token",
			ErrRefused, owner, len(names), MaxOwnerRepositories)
	}

	out, err := a.accessToken(ctx, installation, map[string]any{"repositories": names, "permissions": appPermissions})
	if err != nil {
		return InstallationToken{}, err
	}
	// Check that GitHub scoped the token to exactly the repositories asked
	// for: an answer without a list would cover the excluded ones as well.
	want := map[string]bool{}
	for _, f := range full {
		want[strings.ToLower(f)] = true
	}
	got := map[string]bool{}
	for _, r := range out.Repositories {
		got[strings.ToLower(r.FullName)] = true
	}
	if len(got) != len(want) {
		return InstallationToken{}, fmt.Errorf("%w: installation %d answered with a token for %d repositories, asked for %d",
			ErrRefused, installation, len(got), len(want))
	}
	for f := range got {
		if !want[f] {
			return InstallationToken{}, fmt.Errorf("%w: installation %d answered with a token that covers %s", ErrRefused, installation, f)
		}
	}
	return InstallationToken{Token: out.Token, ExpiresAt: out.ExpiresAt, Repositories: full}, nil
}

// permanent reports whether a failed token request will fail again.
func permanent(err error) bool {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		return true
	}
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code >= 500 || ae.Code == http.StatusTooManyRequests {
		return false
	}
	// GitHub also answers 403 when rate limited.
	return !strings.Contains(strings.ToLower(ae.Message), "rate limit")
}

// ParseInstallations parses the JSON object {"owner/name": installation id}.
// A key "owner/*" covers every repository of that owner. Keys come back
// lowercased, because GitHub names are case-insensitive.
func ParseInstallations(v string) (map[string]int64, error) {
	out := map[string]int64{}
	if strings.TrimSpace(v) == "" {
		return out, nil
	}
	var in map[string]int64
	if err := json.Unmarshal([]byte(v), &in); err != nil || in == nil {
		return nil, errors.New(`want a JSON object such as {"owner/name": 12345678} or {"owner/*": 12345678}`)
	}
	for repo, id := range in {
		check := repo
		if owner, ok := strings.CutSuffix(repo, "/*"); ok {
			check = owner + "/x" // validates the owner part
		}
		if _, err := repoPath(check); err != nil || strings.HasSuffix(strings.ToLower(repo), ".git") {
			return nil, fmt.Errorf("%q must be owner/name or owner/*", repo)
		}
		if id <= 0 {
			return nil, fmt.Errorf("%s: the installation id must be a positive number", repo)
		}
		key := strings.ToLower(repo)
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("%s is listed twice", key)
		}
		out[key] = id
	}
	return out, nil
}

// InstallationFor finds the installation that covers repo in a map from
// ParseInstallations: the repository's own entry, or else its owner's
// "owner/*" entry.
func InstallationFor(installations map[string]int64, repo string) (int64, bool) {
	repo = strings.ToLower(repo)
	if id, ok := installations[repo]; ok {
		return id, true
	}
	owner, _, ok := strings.Cut(repo, "/")
	if !ok {
		return 0, false
	}
	id, ok := installations[owner+"/*"]
	return id, ok
}
