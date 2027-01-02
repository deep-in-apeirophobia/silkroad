package ap

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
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
	User      string `json:"user"`
	Status    string `json:"status"` // approval_required: a user was asked
	Person    string `json:"person"` // whose app or link it is; only the owner's key gets it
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
	user := fs.String("user", "", "")
	conversation := fs.String("conversation", "", "")
	app := fs.String("app", "", "")
	replace := fs.Bool("replace", false, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	ttlSet, slugSet := set["ttl-days"], set["slug"]
	if set["conversation"] {
		if len(pos) != 1 || slugSet || *permanent || *subdomain || *download || set["user"] || *ttl < 1 || *ttl > 7 ||
			(set["app"] && (*app == "" || ttlSet)) || (*replace && *app == "") {
			return usagef("usage: ap share <page> --conversation <id> [--ttl-days 1-7 | --app <name> [--replace]]")
		}
		if err := checkPageName(pos[0]); err != nil {
			return err
		}
		return c.shareInbox(pos[0], *conversation, *ttl, *app, *replace)
	}
	if set["app"] || *replace {
		return usagef("--app and --replace need --conversation")
	}
	if len(pos) != 1 || *ttl < 1 || *ttl > 30 || (*permanent && (*slug == "" || ttlSet)) || (*subdomain && !*permanent) || (*user != "" && (*download || !*subdomain && (slugSet || *ttl > 7))) || (slugSet && *slug == "") {
		return usagef("usage: ap share <page> [--ttl-days 1-30] [--slug <name> [--permanent [--subdomain]]] [--user <user> | --download]; for a user: either --slug with --permanent and --subdomain, or a link for at most 7 days")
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
		if strings.HasSuffix(*slug, "-") || (len(*slug) > 3 && (*slug)[2:4] == "--") {
			return usagef("invalid subdomain %q: it must not end with - or have -- as its third and fourth characters", *slug)
		}
		path += "&subdomain=true"
	}
	if *download {
		path += "&download=true"
	}
	wantSlug := *slug
	if *user != "" {
		m := shareUser.FindStringSubmatch(*user)
		if m == nil {
			return usagef("invalid user %q: %s", *user, shareUserUsage)
		}
		path += "&user=" + *user
		if *slug != "" {
			wantSlug += "." + m[1] + m[2]
		}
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
	if v.Status == "approval_required" {
		// Not on stdout: the address does not work yet.
		return &APIError{Status: http.StatusForbidden, Code: "approval_required",
			Message: fmt.Sprintf("%s was asked in Telegram to approve %s by %s. It is not public until they press Approve, and the bot then gives them the address; tell them to look there", *user, orDefault(v.URL, "a link"), v.ExpiresAt)}
	}
	// A gateway that predates one of these ignores its parameter and
	// makes another kind of share: never hand that out as if it were what was asked for.
	if v.Slug != wantSlug || (*permanent && v.ExpiresAt != "") || v.Subdomain != *subdomain || v.Download != *download || (*user != "" && *slug == "" && v.User == "") {
		return fmt.Errorf("the gateway made a different share than asked (slug %q, expires %q, subdomain %t, download %t): it may predate that option; revoke it with `ap share revoke %s`",
			v.Slug, v.ExpiresAt, v.Subdomain, v.Download, v.ID)
	}
	c.printShare(data, v, *user != "")
	return nil
}

// printShare prints the address. app says that it is a person's own, which
// keeps its version after a republish.
func (c *cmd) printShare(data []byte, v share, app bool) {
	if c.json {
		c.writeRaw(data)
		return
	}
	fmt.Fprintln(c.stdout, v.URL)
	switch {
	case v.ExpiresAt != "":
		fmt.Fprintf(c.stderr, "share %s expires %s\n", v.ID, v.ExpiresAt)
	case app:
		fmt.Fprintf(c.stderr, "share %s never expires and keeps showing this version of %s\n", v.ID, v.Page)
	default:
		fmt.Fprintf(c.stderr, "share %s never expires; after a republish of %s it serves this version for 7 more days\n", v.ID, v.Page)
	}
	if v.Download {
		fmt.Fprintf(c.stderr, "visitors can download every file of the page, linked or not: %s?__zip_download\n", v.URL)
	}
}

var conversationID = regexp.MustCompile(`^c[a-z2-7]{10}$`)

// shareInbox implements `ap share <page> --conversation <id>`: a link, or with
// app the person's own address, that an inbox agent may make itself, for a page
// named after its conversation (docs/inbox.md, "Sharing").
func (c *cmd) shareInbox(page, conversation string, ttlDays int, app string, replace bool) error {
	if !conversationID.MatchString(conversation) {
		return usagef("invalid conversation ID %q: use the one at the start of your prompt", conversation)
	}
	if !strings.HasPrefix(page, conversation+"-") {
		return usagef("the page must be named %s-<what> to be shared with this conversation: publish it again with that --name", conversation)
	}
	body := map[string]any{"page": page, "ttl_days": ttlDays}
	if app != "" {
		if !slugPattern.MatchString(app) || strings.HasSuffix(app, "-") || (len(app) > 3 && app[2:4] == "--") {
			return usagef("invalid app name %q: lowercase letters, digits and -, not at either end", app)
		}
		body = map[string]any{"page": page, "app": app, "replace": replace}
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	var v share
	data, err := cl.DoJSON(http.MethodPost, "/v1/inbox/conversations/"+conversation+"/shares", body, &v)
	if err != nil {
		return err
	}
	c.printShare(data, v, app != "")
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
	fmt.Fprintln(tw, "ID\tPAGE\tEXPIRES\tDOWNLOAD\tFOR\tURL")
	for _, v := range links {
		link := v.URL
		if link == "" {
			link = "-" // only the owner's key gets URLs
		}
		expires := v.ExpiresAt
		if expires == "" {
			expires = "never"
		}
		download := "no"
		if v.Download {
			download = "yes"
		}
		// People may have chosen their own name.
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", v.ID, v.Page, expires, download, orDefault(oneLine(v.Person, 64), "-"), link)
	}
	return tw.Flush()
}

var (
	shareID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// telegram:<user id>, or bluesky:did:plc:<id>; not a handle.
	shareUser   = regexp.MustCompile(`^(?:telegram:([1-9][0-9]{0,18})|bluesky:did:plc:([a-z2-7]{24}))$`)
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

const shareUserUsage = "want telegram:<numeric user id> or bluesky:did:plc:<id> (the DID, not the handle)"

type shareUserView struct {
	Subject    string `json:"subject"`
	Label      string `json:"label"`
	TelegramID int64  `json:"telegram_id"`
}

func (c *cmd) userAdd(args []string) error {
	fs := c.flags("user add")
	telegram := fs.String("telegram", "", "")
	name := fs.String("name", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || !shareUser.MatchString(pos[0]) {
		return usagef("usage: ap user add <user> [--telegram <user id>] [--name <name>]; %s", shareUserUsage)
	}
	query := url.Values{}
	if n := strings.TrimSpace(*name); n != "" {
		query.Set("name", n)
	}
	if *telegram != "" {
		if !shareUser.MatchString("telegram:" + *telegram) {
			return usagef("--telegram wants a numeric user id")
		}
		query.Set("telegram_id", *telegram)
	}
	path := "/v1/share-users/" + pos[0]
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	var u shareUserView
	data, err := cl.DoJSON(http.MethodPut, path, nil, &u)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "added %s; apps go to <app>.%s.<shares domain>, or to their name on the PDS instead\n", u.Subject, u.Label)
	if u.TelegramID == 0 {
		fmt.Fprintln(c.stderr, "no Telegram account: they cannot write to the bot, and you approve their apps yourself")
	} else {
		fmt.Fprintln(c.stderr, "they can write to the bot, once they have opened it in Telegram and pressed Start")
	}
	return nil
}

func (c *cmd) userList(args []string) error {
	pos, err := c.parse(c.flags("user list"), args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("usage: ap user list")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodGet, "/v1/share-users", nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	var users []shareUserView
	if err := decodeList(data, "users", &users); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "USER\tAPPROVES")
	for _, u := range users {
		approver := "owner"
		if u.TelegramID != 0 {
			approver = "telegram:" + strconv.FormatInt(u.TelegramID, 10)
		}
		fmt.Fprintf(tw, "%s\t%s\n", u.Subject, approver)
	}
	return tw.Flush()
}

func (c *cmd) userRm(args []string) error {
	pos, err := c.parse(c.flags("user rm"), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || !shareUser.MatchString(pos[0]) {
		return usagef("usage: ap user rm <user>; %s", shareUserUsage)
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodDelete, "/v1/share-users/"+pos[0], nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
	} else {
		fmt.Fprintf(c.stdout, "removed %s and took their apps down\n", pos[0])
		var v struct {
			StillListed []shareUserView `json:"still_listed"`
		}
		if len(data) > 0 && json.Unmarshal(data, &v) == nil {
			for _, u := range v.StillListed {
				fmt.Fprintf(c.stderr, "their Telegram account is also listed as %s, so they can still write to the bot; remove that too: ap user rm %s\n", u.Subject, u.Subject)
			}
		}
	}
	return nil
}
