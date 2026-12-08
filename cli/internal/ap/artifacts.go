package ap

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
)

type artifact struct {
	Key       string `json:"key"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

var keySegmentRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// checkArtifactKey applies the contract's key rules from docs/pages-api.md.
func checkArtifactKey(key string) error {
	bad := func(why string) error {
		return usagef("invalid artifact key %q: %s (keys are segments of A-Z a-z 0-9 . _ - joined by /, up to 512 bytes)", key, why)
	}
	if len(key) == 0 || len(key) > 512 {
		return bad("length must be 1 to 512 bytes")
	}
	for _, seg := range strings.Split(key, "/") {
		switch {
		case seg == "":
			return bad("empty segment")
		case seg == "." || seg == "..":
			return bad("'.' and '..' segments are not allowed")
		case !keySegmentRE.MatchString(seg):
			return bad("unsupported character")
		}
	}
	return nil
}

// Keys contain only unreserved characters and '/', so they go into the URL
// path as they are.
func artifactPath(key string) string { return "/v1/artifacts/" + key }

func (c *cmd) artifactPut(args []string) error {
	pos, err := c.parse(c.flags("artifact put"), args)
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return usagef("usage: ap artifact put <file|-> [<key>]")
	}
	src, key := pos[0], ""
	if len(pos) == 2 {
		key = pos[1]
	} else if src == "-" {
		return usagef("ap artifact put - needs a key: ap artifact put - <key>")
	} else {
		key = filepath.Base(src)
	}
	if err := checkArtifactKey(key); err != nil {
		return err
	}

	var (
		body io.Reader = c.stdin
		size int64     = -1
	)
	if src != "-" {
		f, err := os.Open(src)
		if err != nil {
			return usagef("cannot read %s: %v", src, err)
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if st.IsDir() {
			return usagef("%s is a directory; artifacts are single files (tar it first, or use 'ap publish' for a site)", src)
		}
		if st.Mode().IsRegular() {
			size = st.Size()
		}
		body = f
	}

	cl, err := c.client()
	if err != nil {
		return err
	}
	resp, err := cl.Stream(http.MethodPut, artifactPath(key), body, size, "application/octet-stream")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var a artifact
	data, err := readJSON(resp.Body, &a)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "%s %d sha256:%s\n", a.Key, a.Bytes, a.SHA256)
	return nil
}

func (c *cmd) artifactGet(args []string) error {
	fs := c.flags("artifact get")
	out := fs.String("o", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs("artifact get", pos, "key"); err != nil {
		return err
	}
	key := pos[0]
	if err := checkArtifactKey(key); err != nil {
		return err
	}
	// Settle where the bytes go before asking for them, so a bad destination
	// fails at once instead of after a long download.
	dest := *out
	switch {
	case dest == "-":
		// stdout carries the data, so --json errors go to stderr.
		c.stdoutIsData = true
	case dest == "":
		dest = path.Base(key)
		if _, err := os.Lstat(dest); err == nil {
			return usagef("%s already exists; pass -o %s to overwrite it, or -o - for stdout", dest, dest)
		}
	default:
		if st, err := os.Stat(dest); err == nil && st.IsDir() {
			dest = filepath.Join(dest, path.Base(key)) // like cp
		}
	}
	var tmp *os.File
	if dest != "-" {
		if st, err := os.Stat(dest); err == nil && st.IsDir() {
			return usagef("cannot write %s: it is a directory; pass -o with a file name", dest)
		}
		// Download next to the destination and rename, so a failed download
		// never leaves a truncated file behind.
		tmp, err = os.CreateTemp(filepath.Dir(dest), "."+filepath.Base(dest)+".ap-*")
		if err != nil {
			return usagef("cannot write %s: %s", dest, errReason(err))
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
	}

	cl, err := c.client()
	if err != nil {
		return err
	}
	resp, err := cl.Stream(http.MethodGet, artifactPath(key), nil, 0, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var w io.Writer = c.stdout
	if tmp != nil {
		w = tmp
	}
	n, err := io.Copy(&tagWriter{w: w}, resp.Body)
	var werr *writeError
	switch {
	case errors.As(err, &werr):
		// Disk full, closed pipe and so on: local, not worth retrying as is.
		return localf("writing %s: %v", destName(dest), werr.err)
	case err != nil:
		return fmt.Errorf("downloading %s: %w", key, err)
	}
	if err := checkLength(key, n, resp.ContentLength); err != nil {
		return err
	}
	if tmp == nil {
		return nil
	}
	if err := tmp.Close(); err != nil {
		return localf("writing %s: %v", dest, err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return localf("writing %s: %v", dest, err)
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return localf("writing %s: %v", dest, err)
	}
	if c.json {
		c.writeJSON(map[string]any{"key": key, "bytes": n, "path": dest})
		return nil
	}
	fmt.Fprintf(c.stdout, "%s\n", dest)
	return nil
}

func destName(dest string) string {
	if dest == "-" {
		return "stdout"
	}
	return dest
}

// tagWriter tags write errors so they can be told apart from errors reading
// the response in an io.Copy.
type tagWriter struct{ w io.Writer }

type writeError struct{ err error }

func (e *writeError) Error() string { return e.err.Error() }

func (t *tagWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil {
		err = &writeError{err}
	}
	return n, err
}

func checkLength(key string, got, want int64) error {
	if want >= 0 && got != want {
		return fmt.Errorf("downloading %s: got %d of %d bytes; retry", key, got, want)
	}
	return nil
}

func (c *cmd) artifactLs(args []string) error {
	pos, err := c.parse(c.flags("artifact ls"), args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("usage: ap artifact ls [<prefix>]")
	}
	p := "/v1/artifacts"
	if len(pos) == 1 && pos[0] != "" {
		p += "?" + url.Values{"prefix": {pos[0]}}.Encode()
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodGet, p, nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	var as []artifact
	if err := decodeList(data, "artifacts", &as); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tBYTES\tUPDATED")
	for _, a := range as {
		fmt.Fprintf(tw, "%s\t%d\t%s\n", a.Key, a.Bytes, a.UpdatedAt)
	}
	return tw.Flush()
}

func (c *cmd) artifactRm(args []string) error {
	pos, err := c.parse(c.flags("artifact rm"), args)
	if err != nil {
		return err
	}
	if err := exactArgs("artifact rm", pos, "key"); err != nil {
		return err
	}
	if err := checkArtifactKey(pos[0]); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodDelete, artifactPath(pos[0]), nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "deleted artifact %s\n", pos[0])
	return nil
}
