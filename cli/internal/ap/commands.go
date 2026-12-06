package ap

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
)

type messageRequest struct {
	Channel        string `json:"channel,omitempty"`
	To             string `json:"to,omitempty"`
	Subject        string `json:"subject,omitempty"`
	Body           string `json:"body"`
	ThreadURL      string `json:"thread_url,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

type message struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

type grant struct {
	Identity string `json:"identity,omitempty"`
	Channel  string `json:"channel"`
	To       string `json:"to"`
}

type identity struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	CreatedAt string `json:"created_at,omitempty"`
	APIKey    string `json:"api_key,omitempty"`
}

var validChannels = map[string]bool{"telegram": true, "email": true}

func (c *cmd) notify(args []string) error {
	var req messageRequest
	fs := c.flags("notify")
	fs.StringVar(&req.Channel, "channel", "", "")
	fs.StringVar(&req.To, "to", "", "")
	fs.StringVar(&req.Subject, "subject", "", "")
	fs.StringVar(&req.ThreadURL, "thread-url", "", "")
	fs.StringVar(&req.IdempotencyKey, "idempotency-key", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if req.Channel != "" && !validChannels[req.Channel] {
		return usagef("--channel must be telegram or email, got %q", req.Channel)
	}

	if len(pos) == 1 && pos[0] == "-" {
		pos = nil
	}
	if len(pos) > 0 {
		req.Body = strings.Join(pos, " ")
	} else {
		if f, ok := c.stdin.(*os.File); ok {
			if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
				return usagef("ap notify needs a message body: pass it as arguments or pipe it on stdin")
			}
		}
		b, err := io.ReadAll(io.LimitReader(c.stdin, 1<<20))
		if err != nil {
			return fmt.Errorf("reading body from stdin: %w", err)
		}
		req.Body = strings.TrimRight(string(b), "\n")
	}
	if strings.TrimSpace(req.Body) == "" {
		return usagef("ap notify needs a non-empty message body: pass it as arguments or pipe it on stdin")
	}

	cl, err := c.client()
	if err != nil {
		return err
	}
	var m message
	data, err := cl.DoJSON(http.MethodPost, "/v1/messages", req, &m)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "%s %s\n", m.ID, m.Status)
	return nil
}

func (c *cmd) whoami(args []string) error {
	pos, err := c.parse(c.flags("whoami"), args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("usage: ap whoami")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	var who struct {
		Name   string  `json:"name"`
		Kind   string  `json:"kind"`
		Grants []grant `json:"grants"`
	}
	data, err := cl.DoJSON(http.MethodGet, "/v1/whoami", nil, &who)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "name:     %s\nkind:     %s\nauth:     %s\ngateway:  %s\n",
		who.Name, who.Kind, cl.cfg.AuthSource, cl.cfg.GatewayURL)
	if len(who.Grants) == 0 {
		fmt.Fprintln(c.stdout, "grants:   none (you may message the owner only)")
		return nil
	}
	fmt.Fprintln(c.stdout, "grants:   owner (default), plus:")
	for _, g := range who.Grants {
		fmt.Fprintf(c.stdout, "  %s %s\n", g.Channel, g.To)
	}
	return nil
}

func (c *cmd) messageStatus(args []string) error {
	pos, err := c.parse(c.flags("message status"), args)
	if err != nil {
		return err
	}
	if err := exactArgs("message status", pos, "id"); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	var m message
	data, err := cl.DoJSON(http.MethodGet, "/v1/messages/"+url.PathEscape(pos[0]), nil, &m)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "%s %s", m.ID, m.Status)
	if m.CreatedAt != "" {
		fmt.Fprintf(c.stdout, " created_at=%s", m.CreatedAt)
	}
	if m.Error != "" {
		fmt.Fprintf(c.stdout, " error=%q", m.Error)
	}
	fmt.Fprintln(c.stdout)
	return nil
}

var validKinds = map[string]bool{"agent": true, "admin": true, "ci": true}

func (c *cmd) identityCreate(args []string) error {
	fs := c.flags("identity create")
	kind := fs.String("kind", "agent", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs("identity create", pos, "name"); err != nil {
		return err
	}
	if !validKinds[*kind] {
		return usagef("--kind must be agent, admin or ci, got %q", *kind)
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	var id identity
	data, err := cl.DoJSON(http.MethodPost, "/v1/identities", identity{Name: pos[0], Kind: *kind}, &id)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "created identity %s (%s)\n", id.Name, *kind)
	fmt.Fprintln(c.stderr, "API key (shown once; store it now):")
	fmt.Fprintln(c.stdout, id.APIKey)
	return nil
}

func (c *cmd) identityList(args []string) error {
	pos, err := c.parse(c.flags("identity list"), args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("usage: ap identity list")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodGet, "/v1/identities", nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	var ids []identity
	if err := decodeList(data, "identities", &ids); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tKIND\tCREATED")
	for _, id := range ids {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", id.Name, id.Kind, id.CreatedAt)
	}
	return tw.Flush()
}

func (c *cmd) identityRevoke(args []string) error {
	pos, err := c.parse(c.flags("identity revoke"), args)
	if err != nil {
		return err
	}
	if err := exactArgs("identity revoke", pos, "name"); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodDelete, "/v1/identities/"+url.PathEscape(pos[0]), nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "revoked identity %s\n", pos[0])
	return nil
}

// grantFlags parses `<identity> --channel C --to R` for grant add/remove.
// --channel may be omitted when --to carries a channel prefix.
func (c *cmd) grantFlags(name string, args []string) (grant, error) {
	var g grant
	fs := c.flags(name)
	fs.StringVar(&g.Channel, "channel", "", "")
	fs.StringVar(&g.To, "to", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return g, err
	}
	usage := usagef("usage: ap %s <identity> --channel telegram|email --to RECIPIENT", name)
	if len(pos) != 1 || g.To == "" {
		return g, usage
	}
	g.Identity = pos[0]
	if g.Channel == "" {
		if prefix, _, ok := strings.Cut(g.To, ":"); ok && validChannels[prefix] {
			g.Channel = prefix
		} else {
			return g, usage
		}
	}
	if !validChannels[g.Channel] {
		return g, usagef("--channel must be telegram or email, got %q", g.Channel)
	}
	return g, nil
}

func (c *cmd) grantAdd(args []string) error {
	g, err := c.grantFlags("grant add", args)
	if err != nil {
		return err
	}
	return c.grantWrite(http.MethodPost, g, "granted")
}

func (c *cmd) grantRemove(args []string) error {
	g, err := c.grantFlags("grant remove", args)
	if err != nil {
		return err
	}
	return c.grantWrite(http.MethodDelete, g, "removed grant")
}

func (c *cmd) grantWrite(method string, g grant, verb string) error {
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(method, "/v1/grants", g)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "%s: %s may send on %s to %s\n", verb, g.Identity, g.Channel, g.To)
	return nil
}

func (c *cmd) grantList(args []string) error {
	fs := c.flags("grant list")
	ident := fs.String("identity", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("usage: ap grant list [--identity NAME]")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	path := "/v1/grants"
	if *ident != "" {
		path += "?" + url.Values{"identity": {*ident}}.Encode()
	}
	data, err := cl.Do(http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	var gs []grant
	if err := decodeList(data, "grants", &gs); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "IDENTITY\tCHANNEL\tTO")
	for _, g := range gs {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", g.Identity, g.Channel, g.To)
	}
	return tw.Flush()
}

// decodeList accepts {"<key>": [...]} as documented, and tolerates a bare
// JSON array.
func decodeList(data []byte, key string, out any) error {
	var wrapped map[string]json.RawMessage
	if err := json.Unmarshal(data, &wrapped); err == nil {
		if raw, ok := wrapped[key]; ok {
			data = raw
		}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("unexpected gateway response: %w", err)
	}
	return nil
}
