// Package knot keeps files in private repositories on a Tangled knot, as one
// account of an AT Protocol PDS. The knot takes no password: the PDS signs a
// short-lived token for each call, which names the knot or the repository
// (audience) and the method.
package knot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

var (
	// ErrExists means that the account already has a repository of that name.
	ErrExists = errors.New("knot: a repository of that name exists")
	// ErrExposed means that someone other than the account and the people it
	// added may be able to read a repository.
	ErrExposed = errors.New("knot: the repository is not private")
)

const (
	collaborators = "org.tangled.graph.collaborator"
	indexers      = "org.tangled.space.indexer.allow"
	// An access token lasts two hours and signing in is rate limited.
	sessionTTL = time.Hour
	maxAnswer  = 1 << 20

	createMethod = "org.tangled.repo.createRepo"
	callTimeout  = time.Minute
	// The knot finishes a create even if nobody waits for it, and the name and
	// the public DID are then used up.
	createTimeout = 4 * time.Minute
)

type Client struct {
	// KnotURL and PDSURL may be addresses inside the cluster.
	KnotURL, PDSURL string
	// Account is the handle or DID, Password an app password of it.
	Account, Password string
	HTTP              *http.Client

	// mu is never held during a call: /git must not wait for a slow one.
	mu      sync.Mutex
	session session
	did     string // of Account; it never changes
	knotDID string
}

type session struct {
	AccessJWT string `json:"accessJwt"`
	DID       string `json:"did"`
	until     time.Time
}

// statusError is an answer that is not 200.
type statusError struct {
	call    string
	Status  int
	Code    string `json:"error"`
	Message string `json:"message"`
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d %s %.200s", e.call, e.Status, e.Code, e.Message)
}

func (c *Client) do(ctx context.Context, call, method, url, token, contentType string, body io.Reader, out any) error {
	limit := callTimeout
	if call == createMethod {
		limit = createTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", call, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e := &statusError{call: call, Status: resp.StatusCode}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if json.Unmarshal(b, e) != nil {
			e.Message = string(b)
		}
		return e
	}
	if read, ok := out.(func(io.Reader) error); ok {
		return read(io.LimitReader(resp.Body, 16*maxAnswer))
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(out); err != nil {
		return fmt.Errorf("%s: reading the answer: %w", call, err)
	}
	return nil
}

func (c *Client) xrpc(ctx context.Context, base, method string, query url.Values, token string, in, out any) error {
	u := base + "/xrpc/" + method
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	if in == nil {
		return c.do(ctx, method, http.MethodGet, u, token, "", nil, out)
	}
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return c.do(ctx, method, http.MethodPost, u, token, "application/json", bytes.NewReader(b), out)
}

func (c *Client) signIn(ctx context.Context) (session, error) {
	c.mu.Lock()
	s := c.session
	c.mu.Unlock()
	if time.Now().Before(s.until) {
		return s, nil
	}
	s = session{}
	if err := c.xrpc(ctx, c.PDSURL, "com.atproto.server.createSession", nil, "",
		map[string]string{"identifier": c.Account, "password": c.Password}, &s); err != nil {
		return session{}, err
	}
	if s.AccessJWT == "" || !strings.HasPrefix(s.DID, "did:") {
		return session{}, errors.New("knot: the PDS gave no session")
	}
	s.until = time.Now().Add(sessionTTL)
	c.mu.Lock()
	c.session, c.did = s, s.DID
	c.mu.Unlock()
	return s, nil
}

// DID is the account's DID, which is also the folder of its repositories.
func (c *Client) DID(ctx context.Context) (string, error) {
	c.mu.Lock()
	did := c.did
	c.mu.Unlock()
	if did != "" {
		return did, nil
	}
	s, err := c.signIn(ctx)
	return s.DID, err
}

func (c *Client) knot(ctx context.Context) (string, error) {
	c.mu.Lock()
	did := c.knotDID
	c.mu.Unlock()
	if did != "" {
		return did, nil
	}
	var out struct {
		DID string `json:"did"`
	}
	if err := c.xrpc(ctx, c.KnotURL, "org.tangled.knot.describeKnot", nil, "", nil, &out); err != nil {
		return "", err
	}
	if !strings.HasPrefix(out.DID, "did:") {
		return "", errors.New("knot: the knot did not say its DID")
	}
	c.mu.Lock()
	c.knotDID = out.DID
	c.mu.Unlock()
	return out.DID, nil
}

// token has the PDS sign a token for one method. An empty audience is the knot.
func (c *Client) token(ctx context.Context, audience, method string) (string, error) {
	if audience == "" {
		var err error
		if audience, err = c.knot(ctx); err != nil {
			return "", err
		}
	}
	for retry := false; ; retry = true {
		s, err := c.signIn(ctx)
		if err != nil {
			return "", err
		}
		var out struct {
			Token string `json:"token"`
		}
		err = c.xrpc(ctx, c.PDSURL, "com.atproto.server.getServiceAuth",
			url.Values{"aud": {audience}, "lxm": {method}}, s.AccessJWT, nil, &out)
		var se *statusError
		if errors.As(err, &se) && (se.Status == http.StatusUnauthorized || se.Code == "ExpiredToken") && !retry {
			c.mu.Lock()
			c.session = session{} // ended early, as after a change of password
			c.mu.Unlock()
			continue
		}
		if err == nil && out.Token == "" {
			err = errors.New("knot: the PDS gave no token")
		}
		return out.Token, err
	}
}

func (c *Client) call(ctx context.Context, audience, method string, query url.Values, in, out any) error {
	token, err := c.token(ctx, audience, method)
	if err != nil {
		return err
	}
	return c.xrpc(ctx, c.KnotURL, method, query, token, in, out)
}

// Create makes a private repository and returns its DID, which the knot
// registers on plc.directory for good.
func (c *Client) Create(ctx context.Context, name string) (string, error) {
	var out struct {
		DID string `json:"did"`
	}
	err := c.call(ctx, "", createMethod, nil,
		map[string]any{"name": name, "private": true, "defaultBranch": "main"}, &out)
	var se *statusError
	if errors.As(err, &se) && se.Status == http.StatusConflict {
		return "", ErrExists
	}
	if err == nil && !strings.HasPrefix(out.DID, "did:") {
		err = errors.New("knot: the new repository has no DID")
	}
	return out.DID, err
}

// CheckPrivate asks for the repository without signing in, by its DID and by
// its name, and returns ErrExposed unless both are refused and nobody let an
// outside service read it. Nobody except person, an added account: what it can
// read, it can pass on anyway. shared says that it did.
func (c *Client) CheckPrivate(ctx context.Context, name, did, person string) (shared bool, err error) {
	owner, err := c.DID(ctx)
	if err != nil {
		return false, err
	}
	for _, path := range []string{did, owner + "/" + name} {
		err := c.do(ctx, "an anonymous clone", http.MethodGet, c.KnotURL+"/"+path+"/info/refs?service=git-upload-pack", "", "", nil, nil)
		var se *statusError
		switch {
		case err == nil:
			return false, fmt.Errorf("%w: anyone can clone it", ErrExposed)
		case !errors.As(err, &se):
			return false, err
		case se.Status != http.StatusUnauthorized && se.Status != http.StatusForbidden && se.Status != http.StatusNotFound:
			return false, err // says nothing about who may read it
		}
	}
	var out struct {
		Cursor  string `json:"cursor"`
		Records []struct {
			Value struct {
				// The knot sets this to the account that made the entry.
				Editor string `json:"x-tngl-editor"`
			} `json:"value"`
		} `json:"records"`
	}
	if err := c.call(ctx, did, "com.atproto.repo.listRecords", url.Values{"repo": {did}, "collection": {indexers}}, nil, &out); err != nil {
		return false, err
	}
	for _, r := range out.Records {
		if person == "" || r.Value.Editor != person {
			return false, fmt.Errorf("%w: %q let an outside service read it (KNOT_SYNC_INDEXERS)", ErrExposed, r.Value.Editor)
		}
	}
	if out.Cursor != "" {
		return false, fmt.Errorf("%w: too many outside services may read it", ErrExposed)
	}
	return len(out.Records) > 0, nil
}

func (c *Client) gitURL(ctx context.Context, name string) (string, error) {
	owner, err := c.DID(ctx)
	return c.KnotURL + "/" + owner + "/" + name, err
}

const pushMethod = "org.tangled.git.receivePack"

// Refs returns the branches and tags of a repository by full name.
func (c *Client) Refs(ctx context.Context, name string) (map[string]ID, error) {
	base, err := c.gitURL(ctx, name)
	if err != nil {
		return nil, err
	}
	token, err := c.token(ctx, "", pushMethod)
	if err != nil {
		return nil, err
	}
	var refs map[string]ID
	err = c.do(ctx, "listing branches", http.MethodGet, base+"/info/refs?service=git-receive-pack", token, "", nil, func(r io.Reader) error {
		refs, err = parseRefs(r)
		return err
	})
	return refs, err
}

// Push sends the snapshot and moves ref from old (empty: a new ref) to new. It
// fails if ref is not at old any more.
func (c *Client) Push(ctx context.Context, name string, s *Snapshot, ref string, old, new ID) error {
	base, err := c.gitURL(ctx, name)
	if err != nil {
		return err
	}
	token, err := c.token(ctx, "", pushMethod)
	if err != nil {
		return err
	}
	if old == "" {
		old = zeroID
	}
	var body bytes.Buffer
	body.WriteString(pktLine(fmt.Sprintf("%s %s %s\x00 report-status agent=silkroad-gateway", old, new, ref)) + flushPkt)
	if err := s.writePack(&body); err != nil {
		return err
	}
	return c.do(ctx, "pushing", http.MethodPost, base+"/git-receive-pack", token, "application/x-git-receive-pack-request", &body,
		func(r io.Reader) error { return parseReport(r, ref) })
}

// AddCollaborator lets an account read and push to a repository.
func (c *Client) AddCollaborator(ctx context.Context, repo, account string) error {
	return c.call(ctx, repo, "com.atproto.repo.createRecord", nil, map[string]any{
		"repo": repo, "collection": collaborators, "rkey": account,
		"record": map[string]string{"$type": collaborators, "createdAt": time.Now().UTC().Format(time.RFC3339)},
	}, nil)
}

// RemoveCollaborator takes that back. Someone who was none is not an error.
func (c *Client) RemoveCollaborator(ctx context.Context, repo, account string) error {
	return c.call(ctx, repo, "com.atproto.repo.deleteRecord", nil,
		map[string]string{"repo": repo, "collection": collaborators, "rkey": account}, nil)
}
