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

// InstallationToken is a token for one repository.
type InstallationToken struct {
	Token      string
	ExpiresAt  time.Time
	Repository string // owner/name as GitHub spells it
}

// RepoToken mints a token limited to repo and appPermissions, through the
// given installation. GitHub expires it after one hour.
func (a *App) RepoToken(ctx context.Context, repo string, installation int64) (InstallationToken, error) {
	if _, err := repoPath(repo); err != nil {
		return InstallationToken{}, err
	}
	_, name, _ := strings.Cut(repo, "/")
	jwt, err := a.jwt()
	if err != nil {
		return InstallationToken{}, err
	}
	var out struct {
		Token        string    `json:"token"`
		ExpiresAt    time.Time `json:"expires_at"`
		Repositories []struct {
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	c := &Client{BaseURL: a.BaseURL, Token: jwt, HTTP: a.HTTP}
	in := map[string]any{"repositories": []string{name}, "permissions": appPermissions}
	path := "/app/installations/" + strconv.FormatInt(installation, 10) + "/access_tokens"
	if err := c.do(ctx, "POST", path, nil, in, &out); err != nil {
		if permanent(err) {
			return InstallationToken{}, fmt.Errorf("%w: %w", ErrRefused, err)
		}
		return InstallationToken{}, err
	}
	// GitHub takes the repository name without its owner. If the installation
	// belongs to another owner with a repository of the same name, the token
	// is for that one: do not hand it out.
	if len(out.Repositories) != 1 || !strings.EqualFold(out.Repositories[0].FullName, repo) {
		return InstallationToken{}, fmt.Errorf("%w: installation %d did not answer with a token for %s alone; is it the installation of that owner?",
			ErrRefused, installation, repo)
	}
	if out.Token == "" || out.ExpiresAt.IsZero() {
		return InstallationToken{}, errors.New("github: installation token answer has no token or expiry")
	}
	return InstallationToken{Token: out.Token, ExpiresAt: out.ExpiresAt, Repository: out.Repositories[0].FullName}, nil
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
