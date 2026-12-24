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
	conversation := fs.String("conversation", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	ttlSet, slugSet, convSet := false, false, false
	fs.Visit(func(f *flag.Flag) {
		ttlSet = ttlSet || f.Name == "ttl-days"
		slugSet = slugSet || f.Name == "slug"
		convSet = convSet || f.Name == "conversation"
	})
	if len(pos) != 1 || *ttl < 1 || *ttl > 30 || (*permanent && (*slug == "" || ttlSet)) || (slugSet && *slug == "") || (convSet && (slugSet || *permanent)) {
		return usagef("usage: ap share <page> [--ttl-days 1-30] [--slug <name> [--permanent] | --conversation <id>]")
	}
	if err := checkPageName(pos[0]); err != nil {
		return err
	}
	if convSet {
		return c.shareInbox(pos[0], *conversation, *ttl)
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
	cl, err := c.client()
	if err != nil {
		return err
	}
	var v share
	data, err := cl.DoJSON(http.MethodPost, path, nil, &v)
	if err != nil {
		return err
	}
	// A gateway that predates slugs ignores the parameters and makes a
	// token share: never hand that out as if it were what was asked for.
	if v.Slug != *slug || (*permanent && v.ExpiresAt != "") {
		return fmt.Errorf("the gateway made a different share than asked (slug %q, expires %q): it may predate slug or permanent shares; revoke it with `ap share revoke %s`",
			v.Slug, v.ExpiresAt, v.ID)
	}
	c.printShare(data, v)
	return nil
}

func (c *cmd) printShare(data []byte, v share) {
	if c.json {
		c.writeRaw(data)
		return
	}
	fmt.Fprintln(c.stdout, v.URL)
	if v.ExpiresAt == "" {
		fmt.Fprintf(c.stderr, "share %s never expires; after a republish of %s it serves this version for 7 more days\n", v.ID, v.Page)
	} else {
		fmt.Fprintf(c.stderr, "share %s expires %s\n", v.ID, v.ExpiresAt)
	}
}

var conversationID = regexp.MustCompile(`^c[a-z2-7]{10}$`)

// shareInbox implements `ap share <page> --conversation <id>`: a link an inbox
// agent may make itself, for a page named after its conversation
// (docs/inbox.md, "Share links").
func (c *cmd) shareInbox(page, conversation string, ttlDays int) error {
	if !conversationID.MatchString(conversation) {
		return usagef("invalid conversation ID %q: use the one at the start of your prompt", conversation)
	}
	if !strings.HasPrefix(page, conversation+"-") {
		return usagef("the page must be named %s-<what> to be shared with this conversation: publish it again with that --name", conversation)
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	var v share
	data, err := cl.DoJSON(http.MethodPost, "/v1/inbox/conversations/"+conversation+"/shares",
		map[string]any{"page": page, "ttl_days": ttlDays}, &v)
	if err != nil {
		return err
	}
	c.printShare(data, v)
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
	fmt.Fprintln(tw, "ID\tPAGE\tEXPIRES\tURL")
	for _, v := range links {
		url := v.URL
		if url == "" {
			url = "-" // only the owner's key gets URLs
		}
		expires := v.ExpiresAt
		if expires == "" {
			expires = "never"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", v.ID, v.Page, expires, url)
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
