// Package github is a minimal GitHub REST client: the Contents API for the
// services repository, and the commit reachability check for protected
// services. Tokens are sent only in the Authorization header and never
// appear in errors.
package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// DefaultAPI is the GitHub REST API base URL.
const DefaultAPI = "https://api.github.com"

var (
	// ErrNotFound: the repository, path or commit does not exist (or the
	// token cannot see it).
	ErrNotFound = errors.New("not found")
	// ErrConflict: the file changed since it was read.
	ErrConflict = errors.New("conflict")
)

// Client calls the GitHub REST API.
type Client struct {
	BaseURL string // default DefaultAPI
	Token   string // optional for public reads
	HTTP    *http.Client
}

// New returns a client with a 20-second timeout.
func New(baseURL, token string) *Client {
	if baseURL == "" {
		baseURL = DefaultAPI
	}
	return &Client{BaseURL: baseURL, Token: token, HTTP: &http.Client{Timeout: 20 * time.Second}}
}

// APIError is a GitHub error answer.
type APIError struct {
	Code    int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("github: HTTP %d: %s", e.Code, e.Message) }

var repoRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)

func repoPath(repo string) (string, error) {
	if !repoRE.MatchString(repo) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") {
		return "", fmt.Errorf("github: invalid repository %q", repo)
	}
	return "/repos/" + repo, nil
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	u := strings.TrimRight(c.BaseURL, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "agent-platform-gateway")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("github: %s %s: %w", method, path, unwrapURLError(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("github: read response: %w", err)
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Message
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		switch resp.StatusCode {
		case http.StatusNotFound:
			return fmt.Errorf("%w: %s", ErrNotFound, path)
		case http.StatusConflict:
			return fmt.Errorf("%w: %s", ErrConflict, msg)
		case http.StatusUnprocessableEntity:
			// The Contents API answers 422 when "sha" does not match.
			if strings.Contains(strings.ToLower(msg), "sha") {
				return fmt.Errorf("%w: %s", ErrConflict, msg)
			}
		}
		return &APIError{Code: resp.StatusCode, Message: msg}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("github: decode %s: %w", path, err)
		}
	}
	return nil
}

// unwrapURLError drops the URL from a transport error. URLs here hold no
// secrets, but keeping errors short helps.
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// File is one file in a repository.
type File struct {
	Path    string
	SHA     string // blob SHA
	Content []byte // nil in directory listings
}

type contentEntry struct {
	Type     string `json:"type"`
	Path     string `json:"path"`
	SHA      string `json:"sha"`
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
}

// GetFile reads path at ref.
func (c *Client) GetFile(ctx context.Context, repo, ref, path string) (File, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return File{}, err
	}
	var e contentEntry
	if err := c.do(ctx, "GET", rp+"/contents/"+escapePath(path), url.Values{"ref": {ref}}, nil, &e); err != nil {
		return File{}, err
	}
	if e.Type != "file" {
		return File{}, fmt.Errorf("github: %s is a %s, not a file", path, e.Type)
	}
	if e.Encoding != "base64" {
		return File{}, fmt.Errorf("github: %s: unexpected encoding %q", path, e.Encoding)
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(e.Content, "\n", ""))
	if err != nil {
		return File{}, fmt.Errorf("github: %s: %w", path, err)
	}
	return File{Path: e.Path, SHA: e.SHA, Content: data}, nil
}

// ListDir lists the files directly in dir at ref. A missing directory is
// empty.
func (c *Client) ListDir(ctx context.Context, repo, ref, dir string) ([]File, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	var entries []contentEntry
	err = c.do(ctx, "GET", rp+"/contents/"+escapePath(dir), url.Values{"ref": {ref}}, nil, &entries)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []File
	for _, e := range entries {
		if e.Type == "file" {
			out = append(out, File{Path: e.Path, SHA: e.SHA})
		}
	}
	return out, nil
}

// PutFile creates (prevSHA "") or updates path on branch and returns the
// new blob SHA. ErrConflict when prevSHA is stale.
func (c *Client) PutFile(ctx context.Context, repo, branch, path string, content []byte, prevSHA, message string) (string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	in := map[string]string{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
		"branch":  branch,
	}
	if prevSHA != "" {
		in["sha"] = prevSHA
	}
	var out struct {
		Content struct {
			SHA string `json:"sha"`
		} `json:"content"`
	}
	if err := c.do(ctx, "PUT", rp+"/contents/"+escapePath(path), nil, in, &out); err != nil {
		return "", err
	}
	return out.Content.SHA, nil
}

// DeleteFile deletes path on branch.
func (c *Client) DeleteFile(ctx context.Context, repo, branch, path, sha, message string) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	in := map[string]string{"message": message, "sha": sha, "branch": branch}
	return c.do(ctx, "DELETE", rp+"/contents/"+escapePath(path), nil, in, nil)
}

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// CommitOnDefaultBranch reports whether commit is reachable from repo's
// default branch: the default branch's head is the commit or descends from
// it. A commit GitHub does not know is ErrNotFound.
func (c *Client) CommitOnDefaultBranch(ctx context.Context, repo, commit string) (bool, string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return false, "", err
	}
	if !shaRE.MatchString(commit) {
		return false, "", fmt.Errorf("github: %q is not a full commit SHA", commit)
	}
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.do(ctx, "GET", rp, nil, nil, &r); err != nil {
		return false, "", err
	}
	if r.DefaultBranch == "" {
		return false, "", errors.New("github: repository has no default branch")
	}
	// compare/BASE...HEAD: "behind" means HEAD is an ancestor of BASE.
	var cmp struct {
		Status string `json:"status"`
	}
	err = c.do(ctx, "GET", rp+"/compare/"+url.PathEscape(r.DefaultBranch)+"..."+commit, url.Values{"per_page": {"1"}}, nil, &cmp)
	if err != nil {
		return false, r.DefaultBranch, err
	}
	return cmp.Status == "identical" || cmp.Status == "behind", r.DefaultBranch, nil
}
