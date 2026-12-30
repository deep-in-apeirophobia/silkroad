package ap

import (
	"flag"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
)

type share struct {
	ID        string `json:"id"`
	Page      string `json:"page"`
	Slug      string `json:"slug"`
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at"`
	Subdomain bool   `json:"subdomain"`
	Download  bool   `json:"download"`
}

func (c *cmd) share(args []string) error {
	for len(args) > 0 && (args[0] == "--json" || args[0] == "-json") {
		c.json = true
		args = args[1:]
	}
	if len(args) > 0 {
		switch args[0] {
		case "list":
			return c.shareList(args[1:])
		case "revoke":
			return c.shareRevoke(args[1:])
		}
	}
	fs := c.flags("share")
	ttl := fs.Int("ttl-days", 7, "")
	slug := fs.String("slug", "", "")
	permanent := fs.Bool("permanent", false, "")
	subdomain := fs.Bool("subdomain", false, "")
	download := fs.Bool("download", false, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	ttlSet, slugSet := false, false
	fs.Visit(func(f *flag.Flag) {
		ttlSet = ttlSet || f.Name == "ttl-days"
		slugSet = slugSet || f.Name == "slug"
	})
	if len(pos) != 1 || *ttl < 1 || *ttl > 30 || (*permanent && (*slug == "" || ttlSet)) || (*subdomain && !*permanent) || (slugSet && *slug == "") {
		return usagef("usage: ap share <page> [--ttl-days 1-30] [--slug <name> [--permanent [--subdomain]]] [--download]")
	}
	if err := checkPageName(pos[0]); err != nil {
		return err
	}
	path := "/v1/pages/" + pos[0] + "/shares?ttl_days=" + strconv.Itoa(*ttl)
	if *permanent {
		path = "/v1/pages/" + pos[0] + "/shares?permanent=true"
	}
	if *slug != "" {
		if !slugPattern.MatchString(*slug) || *slug == "healthz" || *slug == "metrics" {
			return usagef("invalid slug %q: lowercase letters, digits and -, starting with a letter or digit, at most 63 characters", *slug)
		}
		path += "&slug=" + *slug
	}
	if *subdomain {
		if strings.HasSuffix(*slug, "-") || strings.HasPrefix(*slug, "xn--") {
			return usagef("invalid subdomain %q: it must not end with - or start with xn--", *slug)
		}
		path += "&subdomain=true"
	}
	if *download {
		path += "&download=true"
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	var v share
	data, err := cl.DoJSON(http.MethodPost, path, nil, &v)
	if err != nil {
		return err
	}
	// A gateway that predates one of these ignores its parameter and
	// makes another kind of share: never hand that out as if it were what was asked for.
	if v.Slug != *slug || (*permanent && v.ExpiresAt != "") || v.Subdomain != *subdomain || v.Download != *download {
		return fmt.Errorf("the gateway made a different share than asked (slug %q, expires %q, subdomain %t, download %t): it may predate that option; revoke it with `ap share revoke %s`",
			v.Slug, v.ExpiresAt, v.Subdomain, v.Download, v.ID)
	}
	if c.json {
		c.writeRaw(data)
	} else {
		fmt.Fprintln(c.stdout, v.URL)
		if v.ExpiresAt == "" {
			fmt.Fprintf(c.stderr, "share %s never expires; after a republish of %s it serves this version for 7 more days\n", v.ID, v.Page)
		} else {
			fmt.Fprintf(c.stderr, "share %s expires %s\n", v.ID, v.ExpiresAt)
		}
		if v.Download {
			fmt.Fprintf(c.stderr, "visitors can download every file of the page, linked or not: %s?__zip_download\n", v.URL)
		}
	}
	return nil
}

func (c *cmd) shareList(args []string) error {
	pos, err := c.parse(c.flags("share list"), args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("usage: ap share list [<page>]")
	}
	path := "/v1/shares"
	if len(pos) == 1 {
		if err := checkPageName(pos[0]); err != nil {
			return err
		}
		path += "?page=" + pos[0]
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	var links []share
	if err := decodeList(data, "shares", &links); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tPAGE\tEXPIRES\tDOWNLOAD\tURL")
	for _, v := range links {
		url := v.URL
		if url == "" {
			url = "-" // only the owner's key gets URLs
		}
		expires := v.ExpiresAt
		if expires == "" {
			expires = "never"
		}
		download := "no"
		if v.Download {
			download = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", v.ID, v.Page, expires, download, url)
	}
	return tw.Flush()
}

var (
	shareID     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

func (c *cmd) shareRevoke(args []string) error {
	pos, err := c.parse(c.flags("share revoke"), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || !shareID.MatchString(pos[0]) {
		return usagef("usage: ap share revoke <share-id> (32 lowercase hex digits)")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodDelete, "/v1/shares/"+pos[0], nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
	} else {
		fmt.Fprintf(c.stdout, "revoked share %s\n", pos[0])
	}
	return nil
}
