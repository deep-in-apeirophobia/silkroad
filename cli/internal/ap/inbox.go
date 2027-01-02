package ap

import (
	"fmt"
	"net/http"
	"text/tabwriter"
)

// The owner's half of the Telegram inbox (docs/inbox.md, "Admin endpoints").
// `ap user add` and `ap user rm` say who may use it.
// The runner is in inbox_run.go.

type inboxUser struct {
	TelegramID int64  `json:"telegram_id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Queued     int    `json:"queued"`
	Running    int    `json:"running"`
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
