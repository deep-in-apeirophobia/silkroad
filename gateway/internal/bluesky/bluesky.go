// Package bluesky looks up who a Bluesky handle belongs to, and back, with
// Bluesky's public API. It needs no account.
package bluesky

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const PublicAPI = "https://public.api.bsky.app"

// ErrNotFound means that the handle belongs to nobody.
var ErrNotFound = errors.New("no such handle")

type Client struct {
	BaseURL string
	HTTP    *http.Client
}

func New() *Client {
	return &Client{BaseURL: PublicAPI, HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// ResolveHandle returns the DID of handle.
func (c *Client) ResolveHandle(ctx context.Context, handle string) (string, error) {
	var out struct {
		DID string `json:"did"`
	}
	status, err := c.get(ctx, "com.atproto.identity.resolveHandle", url.Values{"handle": {handle}}, &out)
	if status == http.StatusBadRequest {
		return "", ErrNotFound
	}
	if err == nil && out.DID == "" {
		err = errors.New("bluesky: an answer without a DID")
	}
	return out.DID, err
}

// maxProfiles is the API's limit for one call.
const maxProfiles = 25

// Handles returns the current handles of dids, without those it cannot tell.
func (c *Client) Handles(ctx context.Context, dids []string) (map[string]string, error) {
	handles := map[string]string{}
	for len(dids) > 0 {
		n := min(len(dids), maxProfiles)
		var out struct {
			Profiles []struct {
				DID    string `json:"did"`
				Handle string `json:"handle"`
			} `json:"profiles"`
		}
		if _, err := c.get(ctx, "app.bsky.actor.getProfiles", url.Values{"actors": dids[:n]}, &out); err != nil {
			return handles, err
		}
		for _, p := range out.Profiles {
			if p.Handle != "handle.invalid" {
				handles[p.DID] = p.Handle
			}
		}
		dids = dids[n:]
	}
	return handles, nil
}

func (c *Client) get(ctx context.Context, method string, query url.Values, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(c.BaseURL, "/")+"/xrpc/"+method+"?"+query.Encode(), nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("bluesky: %s: %w", method, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("bluesky: %s: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("bluesky: %s: HTTP %d", method, resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return resp.StatusCode, fmt.Errorf("bluesky: %s: unreadable answer: %w", method, err)
	}
	return resp.StatusCode, nil
}
