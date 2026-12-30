package ap

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
)

type page struct {
	Name        string  `json:"name"`
	URL         string  `json:"url"`
	Generation  string  `json:"generation,omitempty"`
	Files       int     `json:"files"`
	Bytes       int64   `json:"bytes"`
	PublishedAt string  `json:"published_at"`
	ExpiresAt   *string `json:"expires_at"`
	Pinned      bool    `json:"pinned"`
	Owner       string  `json:"owner,omitempty"`
}

func (p page) expiry() string {
	if p.Pinned || p.ExpiresAt == nil {
		return "pinned"
	}
	return *p.ExpiresAt
}

func (c *cmd) publish(args []string) error {
	fs := c.flags("publish")
	name := fs.String("name", "", "")
	ttl := fs.Int("ttl-days", 0, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("usage: ap publish <dir|file> [--name NAME] [--ttl-days 1-30]")
	}
	if *ttl != 0 && (*ttl < 1 || *ttl > 30) {
		return usagef("--ttl-days must be between 1 and 30, got %d", *ttl)
	}
	root := pos[0]
	s, err := collectSite(root)
	if err != nil {
		return err
	}
	if *name == "" {
		*name = defaultPageName(root, s.single != "")
		if *name == "" {
			return usagef("cannot derive a page name from %q; pass --name", root)
		}
		if err := checkPageName(*name); err != nil {
			return usagef("the default page name %q (from %s) is not usable; pass --name", *name, root)
		}
		if genericPage[*name] {
			return usagef("the default page name %q (from %s) is too generic: page names are shared by all agents, "+
				"so it may belong to someone else or replace another page of yours. Pass --name, e.g. --name <project>-%s", *name, root, *name)
		}
	} else if err := checkPageName(*name); err != nil {
		return err
	}

	cl, err := c.client()
	if err != nil {
		return err
	}
	path := "/v1/pages/" + *name
	if *ttl != 0 {
		path += "?" + url.Values{"ttl_days": {strconv.Itoa(*ttl)}}.Encode()
	}

	if names := s.unintended(); len(names) > 0 {
		more := ""
		if len(names) > 10 {
			more = fmt.Sprintf(" and %d more", len(names)-10)
			names = names[:10]
		}
		fmt.Fprintf(c.stderr, "warning: publishing hidden files or source maps: %s%s\n"+
			"Anyone who can open the page can read them. If that is not intended, remove them and publish again.\n",
			strings.Join(names, ", "), more)
	}

	// Stream the archive: it is never held in memory or written to disk.
	pr, pw := io.Pipe()
	tarErr := make(chan error, 1)
	go func() {
		err := s.writeTarGz(pw)
		pw.CloseWithError(err)
		tarErr <- err
	}()
	resp, err := cl.Stream(http.MethodPut, path, pr, -1, "application/gzip")
	pr.CloseWithError(io.ErrClosedPipe) // unblock the writer if the request ended early
	if terr := <-tarErr; terr != nil && !errors.Is(terr, io.ErrClosedPipe) {
		var lErr *localError
		if errors.As(terr, &lErr) {
			return localf("building the archive: %w", lErr.err)
		}
		return fmt.Errorf("building the archive: %w", terr)
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var p page
	data, err := readJSON(resp.Body, &p)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	u := p.URL
	if s.single != "" && s.single != "index.html" {
		// A lone non-HTML file is not at the page root; print its own URL.
		u += url.PathEscape(s.single)
	}
	fmt.Fprintln(c.stdout, u)
	fmt.Fprintf(c.stderr, "published %s: %d files, %s, expires %s\n", p.Name, p.Files, humanBytes(p.Bytes), p.expiry())
	return nil
}

func (c *cmd) pageList(args []string) error {
	pos, err := c.parse(c.flags("page list"), args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("usage: ap page list")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodGet, "/v1/pages", nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	var ps []page
	if err := decodeList(data, "pages", &ps); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tOWNER\tFILES\tSIZE\tEXPIRES\tURL")
	for _, p := range ps {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n", p.Name, p.Owner, p.Files, humanBytes(p.Bytes), p.expiry(), p.URL)
	}
	return tw.Flush()
}

// pageOne runs a request on one named page and prints the page it returns.
func (c *cmd) pageOne(cmdName, method, suffix string, args []string) error {
	pos, err := c.parse(c.flags(cmdName), args)
	if err != nil {
		return err
	}
	if err := exactArgs(cmdName, pos, "name"); err != nil {
		return err
	}
	if err := checkPageName(pos[0]); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	var p page
	data, err := cl.DoJSON(method, "/v1/pages/"+pos[0]+suffix, nil, &p)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "name:       %s\nurl:        %s\n", p.Name, p.URL)
	if p.Owner != "" {
		fmt.Fprintf(c.stdout, "owner:      %s\n", p.Owner)
	}
	fmt.Fprintf(c.stdout, "files:      %d (%s)\npublished:  %s\nexpires:    %s\n",
		p.Files, humanBytes(p.Bytes), p.PublishedAt, p.expiry())
	return nil
}

func (c *cmd) pageShow(args []string) error {
	return c.pageOne("page show", http.MethodGet, "", args)
}

func (c *cmd) pagePin(args []string) error {
	return c.pageOne("page pin", http.MethodPost, "/pin", args)
}

func (c *cmd) pageUnpin(args []string) error {
	return c.pageOne("page unpin", http.MethodDelete, "/pin", args)
}

func (c *cmd) pageRm(args []string) error {
	pos, err := c.parse(c.flags("page rm"), args)
	if err != nil {
		return err
	}
	if err := exactArgs("page rm", pos, "name"); err != nil {
		return err
	}
	if err := checkPageName(pos[0]); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodDelete, "/v1/pages/"+pos[0], nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "deleted page %s\n", pos[0])
	return nil
}
