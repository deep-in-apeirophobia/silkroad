package ap

import (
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
	dest := *out
	if dest == "" {
		dest = path.Base(key)
		if _, err := os.Lstat(dest); err == nil {
			return usagef("%s already exists; pass -o %s to overwrite it, or -o - for stdout", dest, dest)
		}
	}
	if dest == "-" {
		// stdout carries the data, so --json errors go to stderr.
		c.stdoutIsData = true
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

	if dest == "-" {
		n, err := io.Copy(c.stdout, resp.Body)
		if err != nil {
			return fmt.Errorf("downloading %s: %w", key, err)
		}
		return checkLength(key, n, resp.ContentLength)
	}

	// Download next to the destination and rename, so a failed download never
	// leaves a truncated file behind.
	tmp, err := os.CreateTemp(filepath.Dir(dest), "."+filepath.Base(dest)+".ap-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("downloading %s: %w", key, err)
	}
	if err := checkLength(key, n, resp.ContentLength); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return err
	}
	if c.json {
		c.writeJSON(map[string]any{"key": key, "bytes": n, "path": dest})
		return nil
	}
	fmt.Fprintf(c.stdout, "%s\n", dest)
	return nil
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
