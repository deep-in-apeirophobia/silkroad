package ap

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"
)

// Accounts on the AT Protocol PDS that sign in with Telegram codes
// (docs/pds-login.md). The gateway keeps who gets the codes. This command
// talks to the PDS itself, so the PDS admin password stays on the owner's
// machine and out of the gateway.

const defaultPDSURL = "https://pds.atrin.dev"

var (
	pdsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	pdsPoll  = 2 * time.Second
	// readPDSAdminPassword asks the cluster, as infra/atproto/create_user.py does.
	readPDSAdminPassword = func() (string, error) {
		out, err := exec.Command("kubectl", "--context", "atrin-ctx", "-n", "atproto", "get",
			"secret/pds-env", "-o", "jsonpath={.data.PDS_ADMIN_PASSWORD}").Output()
		if err != nil {
			return "", withStderr(err)
		}
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
		return string(b), err
	}
)

// withStderr adds what a failed command printed: "exit status 1" alone does not
// say whether the context is missing or the cluster cannot be reached.
func withStderr(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(exit.Stderr))
	}
	return err
}

type pdsUser struct {
	Handle         string `json:"handle"`
	DID            string `json:"did,omitempty"`
	TelegramUserID int64  `json:"telegram_user_id"`
	Status         string `json:"status"`
	LinkExpiresAt  string `json:"link_expires_at,omitempty"`
	Link           string `json:"link,omitempty"`
}

func (c *cmd) pdsUser(args []string) error {
	return c.sub("pds user", args, map[string]func([]string) error{
		"create": c.pdsUserCreate, "link": c.pdsUserLink, "unlink": c.pdsUserUnlink, "list": c.pdsUserList, "ls": c.pdsUserList,
	})
}

func (c *cmd) pdsUserCreate(args []string) error {
	fs := c.flags("pds user create")
	email := fs.String("email", "", "")
	telegram := fs.Int64("telegram-id", 0, "")
	timeout := fs.Duration("timeout", 10*time.Minute, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *email == "" || *telegram <= 0 || *timeout <= 0 {
		return usagef("usage: ap pds user create <name> --email ADDR --telegram-id N [--timeout D]; N is the person's numeric Telegram user id")
	}
	pds, err := c.pds()
	if err != nil {
		return err
	}
	domain, err := pds.handleDomain()
	if err != nil {
		return err
	}
	name := strings.TrimSuffix(pos[0], domain)
	if !pdsLabel.MatchString(name) {
		return usagef("invalid name %q: one lowercase DNS label, with or without %s", pos[0], domain)
	}
	handle := name + domain
	cl, err := c.client()
	if err != nil {
		return err
	}
	// Everything that can fail goes before the person is asked to do anything.
	if _, exists, err := pds.resolve(handle); err != nil {
		return err
	} else if exists {
		return localf("%s already exists; to give it Telegram sign-in: ap pds user link %s --telegram-id %d", handle, handle, *telegram)
	}
	if pds.admin, err = c.pdsAdminPassword(); err != nil {
		return err
	}
	if _, err := c.linkTelegram(cl, map[string]any{"handle": handle, "telegram_user_id": *telegram}, *timeout); err != nil {
		return err
	}
	did, err := pds.createAccount(handle, *email)
	if err != nil {
		return fmt.Errorf("%w; Telegram is verified, so run the same command again to continue. "+
			"If it then says the account exists, use: ap pds user link %s --telegram-id %d", err, handle, *telegram)
	}
	var u pdsUser
	data, err := cl.DoJSON(http.MethodPut, "/v1/pds/users/"+url.PathEscape(handle)+"/did", map[string]string{"did": did}, &u)
	if err != nil {
		fmt.Fprintf(c.stderr, "%s exists as %s, but is not linked yet. Finish with: ap pds user link %s --telegram-id %d\n", handle, did, handle, *telegram)
		return err
	}
	return c.printPDSUser(data, u)
}

func (c *cmd) pdsUserLink(args []string) error {
	fs := c.flags("pds user link")
	telegram := fs.Int64("telegram-id", 0, "")
	timeout := fs.Duration("timeout", 10*time.Minute, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *telegram <= 0 || *timeout <= 0 {
		return usagef("usage: ap pds user link <handle> --telegram-id N [--timeout D]; N is the person's numeric Telegram user id")
	}
	pds, err := c.pds()
	if err != nil {
		return err
	}
	handle, err := pds.fullHandle(pos[0])
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	did, exists, err := pds.resolve(handle)
	if err != nil {
		return err
	}
	if exists {
		// A PDS resolves handles hosted elsewhere too, and for those takes the
		// word of whoever runs the handle's domain. Only the account can say
		// that the handle is its own.
		exists, err = pds.owns(did, handle)
		if err != nil {
			return err
		}
	}
	if !exists {
		return localf("%s is not the handle of an account on %s", handle, pds.base)
	}
	u, err := c.linkTelegram(cl, map[string]any{"handle": handle, "did": did, "telegram_user_id": *telegram}, *timeout)
	if err != nil {
		return err
	}
	return c.printPDSUser(nil, u)
}

func (c *cmd) pdsUserUnlink(args []string) error {
	pos, err := c.parse(c.flags("pds user unlink"), args)
	if err != nil {
		return err
	}
	if err := exactArgs("pds user unlink", pos, "handle or DID"); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	handle, err := c.linkedAs(cl, pos[0])
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodDelete, "/v1/pds/users/"+url.PathEscape(handle), nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "unlinked %s\n", handle)
	fmt.Fprintln(c.stderr, "Sessions that are already signed in stay signed in.")
	return nil
}

// linkedAs returns the handle under which the gateway keeps the account that
// who, a handle or DID, names now. Handles change, and can pass to someone else.
func (c *cmd) linkedAs(cl *Client, who string) (string, error) {
	data, err := cl.Do(http.MethodGet, "/v1/pds/users", nil)
	if err != nil {
		return "", err
	}
	var users []pdsUser
	if err := decodeList(data, "users", &users); err != nil {
		return "", err
	}
	did := ""
	if strings.HasPrefix(who, "did:") {
		did = who
	} else {
		pds, err := c.pds()
		if err != nil {
			return "", err
		}
		if who, err = pds.fullHandle(who); err != nil {
			return "", fmt.Errorf("%w; try the full handle or the DID from: ap pds user list", err)
		}
		// Without the PDS, go by the handle it was linked as: a link may have
		// to end now.
		if did, _, err = pds.resolve(who); err != nil {
			fmt.Fprintf(c.stderr, "Could not ask the PDS whose handle %s is now (%v).\n", who, err)
		}
	}
	for _, u := range users {
		if did != "" && u.DID == did {
			return u.Handle, nil
		}
	}
	for _, u := range users {
		if u.Handle != who {
			continue
		}
		if did != "" && u.DID != "" {
			return "", localf("%s is now the handle of %s, which is not linked. The link made under that name is for %s; to end it: ap pds user unlink %s", who, did, u.DID, u.DID)
		}
		return u.Handle, nil
	}
	return "", localf("%s is not linked to a Telegram user; see: ap pds user list", who)
}

func (c *cmd) pdsUserList(args []string) error {
	pos, err := c.parse(c.flags("pds user list"), args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("usage: ap pds user list")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodGet, "/v1/pds/users", nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	var users []pdsUser
	if err := decodeList(data, "users", &users); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "HANDLE\tSTATUS\tTELEGRAM\tDID")
	for _, u := range users {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", u.Handle, u.Status, u.TelegramUserID, orDefault(u.DID, "-"))
	}
	return tw.Flush()
}

func (c *cmd) printPDSUser(data []byte, u pdsUser) error {
	if c.json {
		if data == nil {
			c.writeJSON(u)
		} else {
			c.writeRaw(data)
		}
		return nil
	}
	fmt.Fprintf(c.stdout, "%s %s\n", u.Handle, u.DID)
	return nil
}

// linkTelegram makes the link and waits until its Telegram user opened it.
func (c *cmd) linkTelegram(cl *Client, req map[string]any, timeout time.Duration) (pdsUser, error) {
	var u pdsUser
	if _, err := cl.DoJSON(http.MethodPost, "/v1/pds/users", req, &u); err != nil {
		return u, err
	}
	if u.Status != "pending" {
		return u, nil // opened before, by a run that stopped after it
	}
	// On stderr: stdout is the result, and scripts parse it.
	fmt.Fprintf(c.stderr, "Send this link to Telegram user %d. Only they can use it, once:\n\n    %s\n\nWaiting for them to open it and press Start...\n",
		u.TelegramUserID, u.Link)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(pdsPoll)
		data, err := cl.Do(http.MethodGet, "/v1/pds/users", nil)
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status < 500 {
			return u, err
		}
		if err != nil {
			continue // a restart of the gateway; the link outlives it
		}
		var users []pdsUser
		if err := decodeList(data, "users", &users); err != nil {
			return u, err
		}
		found := false
		for _, v := range users {
			if v.Handle != u.Handle {
				continue
			}
			found = true
			if v.TelegramUserID != u.TelegramUserID {
				return u, localf("%s was given to another Telegram user meanwhile", u.Handle)
			}
			if v.Status != "pending" {
				return v, nil
			}
		}
		if !found {
			return u, localf("%s was unlinked meanwhile", u.Handle)
		}
	}
	return u, localf("nobody opened the link within %s. Run the command again for a new link", timeout)
}

// ---- the PDS ----

type pdsClient struct {
	base, admin string
	http        *http.Client
}

func (c *cmd) pds() (*pdsClient, error) {
	raw := strings.TrimRight(orDefault(c.getenv("AP_PDS_URL"), defaultPDSURL), "/")
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
		return nil, usagef("AP_PDS_URL %q must be an origin such as %s", raw, defaultPDSURL)
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme != "https" && (u.Scheme != "http" || ip == nil || !ip.IsLoopback()) {
		return nil, usagef("AP_PDS_URL must use https: requests to it carry the PDS admin password")
	}
	return &pdsClient{base: raw, http: &http.Client{
		Timeout: 60 * time.Second,
		// Never follow a redirect with the admin password.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// handleDomain returns the domain the PDS gives handles under, with its
// leading dot.
func (p *pdsClient) handleDomain() (string, error) {
	var out struct {
		Domains []string `json:"availableUserDomains"`
	}
	if err := p.call(context.Background(), http.MethodGet, "com.atproto.server.describeServer", nil, "", &out); err != nil {
		return "", err
	}
	if len(out.Domains) == 0 || !strings.HasPrefix(out.Domains[0], ".") {
		return "", localf("%s offers no handle domain", p.base)
	}
	return out.Domains[0], nil
}

// fullHandle completes a bare name and leaves a full handle alone.
func (p *pdsClient) fullHandle(v string) (string, error) {
	if strings.Contains(v, ".") {
		return v, nil
	}
	domain, err := p.handleDomain()
	return v + domain, err
}

func (c *cmd) pdsAdminPassword() (string, error) {
	if v := c.getenv("PDS_ADMIN_PASSWORD"); v != "" {
		return v, nil
	}
	v, err := readPDSAdminPassword()
	if err != nil || v == "" {
		return "", localf("could not read the PDS admin password with kubectl; set PDS_ADMIN_PASSWORD (%v)", err)
	}
	return v, nil
}

type pdsError struct {
	status       int
	method, code string
}

func (e *pdsError) Error() string {
	return fmt.Sprintf("PDS: %s returned %d (%s)", e.method, e.status, e.code)
}

// call makes an XRPC call. Errors carry the PDS's error code only: messages
// may repeat input.
func (p *pdsClient) call(ctx context.Context, verb, method string, body any, auth string, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, verb, p.base+"/xrpc/"+method, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	name, _, _ := strings.Cut(method, "?")
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach the PDS for %s: %w", name, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("reading the PDS's answer to %s: %w", name, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return &pdsError{resp.StatusCode, name, orDefault(e.Error, "unknown")}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("unexpected answer from the PDS to %s", name)
	}
	return nil
}

func (p *pdsClient) resolve(handle string) (did string, exists bool, err error) {
	var out struct {
		DID string `json:"did"`
	}
	err = p.call(context.Background(), http.MethodGet, "com.atproto.identity.resolveHandle?handle="+url.QueryEscape(handle), nil, "", &out)
	var pe *pdsError
	if errors.As(err, &pe) && pe.status == http.StatusBadRequest {
		return "", false, nil
	}
	return out.DID, err == nil, err
}

// owns reports whether did is an account on this PDS whose handle is handle.
// The PDS answers this call only for its own accounts, and compares the handle
// with the account's DID document.
func (p *pdsClient) owns(did, handle string) (bool, error) {
	var out struct {
		Handle  string `json:"handle"`
		Correct bool   `json:"handleIsCorrect"`
	}
	err := p.call(context.Background(), http.MethodGet, "com.atproto.repo.describeRepo?repo="+url.QueryEscape(did), nil, "", &out)
	var pe *pdsError
	if errors.As(err, &pe) && (pe.status == http.StatusBadRequest || pe.status == http.StatusNotFound) {
		return false, nil
	}
	return err == nil && out.Correct && strings.EqualFold(out.Handle, handle), err
}

// createAccount makes the account with a one-use invite. The PDS insists on
// a password, so it gets a random one that nobody sees.
func (p *pdsClient) createAccount(handle, email string) (string, error) {
	ctx := context.Background()
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+p.admin))
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	var invite struct {
		Code string `json:"code"`
	}
	if err := p.call(ctx, http.MethodPost, "com.atproto.server.createInviteCode", map[string]int{"useCount": 1}, basic, &invite); err != nil {
		return "", err
	}
	var account struct {
		DID        string `json:"did"`
		RefreshJwt string `json:"refreshJwt"`
	}
	err := p.call(ctx, http.MethodPost, "com.atproto.server.createAccount", map[string]string{
		"handle": handle, "email": email, "password": base64.RawURLEncoding.EncodeToString(raw), "inviteCode": invite.Code,
	}, "", &account)
	if err != nil {
		if e := p.call(ctx, http.MethodPost, "com.atproto.admin.disableInviteCodes", map[string][]string{"codes": {invite.Code}}, basic, nil); e != nil {
			return "", fmt.Errorf("%w (and the unused invite could not be revoked: %v)", err, e)
		}
		return "", err
	}
	// Creating an account signs it in. Nobody uses that session, so end it;
	// it expires by itself if this fails.
	_ = p.call(ctx, http.MethodPost, "com.atproto.server.deleteSession", nil, "Bearer "+account.RefreshJwt, nil)
	return account.DID, nil
}
