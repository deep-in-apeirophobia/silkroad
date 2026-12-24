package ap

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"text/tabwriter"
)

// The owner's half of the Telegram inbox (docs/inbox.md, "Admin endpoints").
// The runner is in inbox_run.go.

type inboxUser struct {
	TelegramID int64  `json:"telegram_id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Queued     int    `json:"queued"`
	Running    int    `json:"running"`
}

var telegramUserID = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

func (c *cmd) inboxAllow(args []string) error {
	fs := c.flags("inbox allow")
	name := fs.String("name", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || strings.TrimSpace(*name) == "" {
		return usagef("usage: ap inbox allow <telegram-user-id> --name <name>")
	}
	return c.inboxPerson(http.MethodPut, pos[0], map[string]string{"name": strings.TrimSpace(*name)}, "allowed")
}

func (c *cmd) inboxDeny(args []string) error {
	pos, err := c.parse(c.flags("inbox deny"), args)
	if err != nil {
		return err
	}
	if err := exactArgs("inbox deny", pos, "telegram-user-id"); err != nil {
		return err
	}
	return c.inboxPerson(http.MethodDelete, pos[0], nil, "denied")
}

func (c *cmd) inboxPerson(method, id string, body any, verb string) error {
	if !telegramUserID.MatchString(id) {
		return usagef("%q is not a numeric Telegram user ID (usernames do not work)", id)
	}
	return c.inboxWrite(method, "/v1/inbox/people/"+id, body, verb+" "+id)
}

func (c *cmd) inboxPause(args []string) error {
	return c.inboxSwitch("pause", args, http.MethodPut, "paused: messages are queued until `ap inbox resume`")
}

func (c *cmd) inboxResume(args []string) error {
	return c.inboxSwitch("resume", args, http.MethodDelete, "resumed")
}

func (c *cmd) inboxSwitch(name string, args []string, method, done string) error {
	pos, err := c.parse(c.flags("inbox "+name), args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("usage: ap inbox %s", name)
	}
	return c.inboxWrite(method, "/v1/inbox/pause", nil, done)
}

func (c *cmd) inboxWrite(method, path string, body any, done string) error {
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(method, path, body)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
	} else {
		fmt.Fprintln(c.stdout, done)
	}
	return nil
}

func (c *cmd) inboxUsers(args []string) error {
	pos, err := c.parse(c.flags("inbox users"), args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("usage: ap inbox users")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	var v struct {
		Paused bool        `json:"paused"`
		People []inboxUser `json:"people"`
	}
	data, err := cl.DoJSON(http.MethodGet, "/v1/inbox/people", nil, &v)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	if v.Paused {
		fmt.Fprintln(c.stderr, "The inbox is paused; run `ap inbox resume` to continue.")
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TELEGRAM ID\tNAME\tSTATUS\tQUEUED\tRUNNING")
	for _, p := range v.People {
		// People who asked for access chose their own name.
		fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%d\n", p.TelegramID, oneLine(p.Name, 64), p.Status, p.Queued, p.Running)
	}
	return tw.Flush()
}
