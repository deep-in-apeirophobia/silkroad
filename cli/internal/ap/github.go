package ap

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	githubRepo  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	githubOwner = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
)

type githubToken struct {
	Repository string    `json:"repository"`
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// fetchGitHubToken asks the gateway for a token limited to repo. Nothing is
// written to disk: every call gets a new one.
func (c *cmd) fetchGitHubToken(repo string) (githubToken, []byte, error) {
	return c.requestGitHubToken(map[string]string{"repository": repo})
}

func (c *cmd) requestGitHubToken(body map[string]string) (githubToken, []byte, error) {
	var t githubToken
	cl, err := c.client()
	if err != nil {
		return t, nil, err
	}
	data, err := cl.DoJSON(http.MethodPost, "/v1/github/token", body, &t)
	if err != nil {
		return t, nil, err
	}
	// The token goes into line-based output, so it must be one plain word.
	if t.Token == "" || strings.ContainsFunc(t.Token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return t, nil, fmt.Errorf("unexpected gateway response: no usable token")
	}
	return t, data, nil
}

// githubTokenCmd implements `ap github token OWNER/REPO` and
// `ap github token --owner OWNER`.
func (c *cmd) githubTokenCmd(args []string) error {
	fs := c.flags("github token")
	owner := fs.String("owner", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	body := map[string]string{}
	if *owner != "" {
		if len(pos) != 0 {
			return usagef("usage: ap github token <owner/repo> | --owner <owner>")
		}
		if !githubOwner.MatchString(*owner) {
			return usagef("%q is not a GitHub user or organization name", *owner)
		}
		body["owner"] = *owner
	} else {
		if len(pos) != 1 {
			return usagef("usage: ap github token <owner/repo> | --owner <owner>")
		}
		if !githubRepo.MatchString(pos[0]) {
			return usagef("%q is not a GitHub repository as owner/repo", pos[0])
		}
		body["repository"] = pos[0]
	}
	t, data, err := c.requestGitHubToken(body)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintln(c.stdout, t.Token)
	return nil
}

// githubCredential implements `ap github credential get|store|erase`, a Git
// credential helper (gitcredentials(7)). Git reads stdout, so errors go to
// stderr even with --json. Requests that are not for https://github.com get
// an empty answer, which makes Git try its next helper.
func (c *cmd) githubCredential(args []string) error {
	c.stdoutIsData = true
	pos, err := c.parse(c.flags("github credential"), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("usage: ap github credential get|store|erase (called by git)")
	}
	if pos[0] != "get" {
		// store and erase: nothing is kept, so nothing to do. Helpers must
		// ignore operations they do not know. The input is drained because
		// Git may still be writing it.
		_, _ = io.Copy(io.Discard, io.LimitReader(c.stdin, 1<<20))
		return nil
	}
	attrs, err := readCredential(c.stdin)
	if err != nil {
		return localf("reading the credential request: %w", err)
	}
	if attrs["protocol"] != "https" || !strings.EqualFold(attrs["host"], "github.com") {
		return nil
	}
	if attrs["path"] == "" {
		return usagef("git did not send the repository path; run: git config --global credential.https://github.com.useHttpPath true")
	}
	repo := strings.TrimSuffix(strings.Trim(attrs["path"], "/"), ".git")
	if !githubRepo.MatchString(repo) {
		return usagef("%q is not the path of a GitHub repository", attrs["path"])
	}
	t, _, err := c.fetchGitHubToken(repo)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "username=x-access-token\npassword=%s\n", t.Token)
	if !t.ExpiresAt.IsZero() {
		fmt.Fprintf(c.stdout, "password_expiry_utc=%d\n", t.ExpiresAt.Unix())
	}
	return nil
}

// readCredential reads Git's key=value lines up to a blank line or EOF.
func readCredential(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(io.LimitReader(r, 1<<20))
	for sc.Scan() {
		if sc.Text() == "" {
			break
		}
		if k, v, ok := strings.Cut(sc.Text(), "="); ok {
			out[k] = v
		}
	}
	return out, sc.Err()
}
