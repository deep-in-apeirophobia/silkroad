package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Gateway reads the gateway's GET endpoints as the panel's `viewer`
// identity. It never sends anything but GET.
type Gateway struct {
	// BaseURL is the gateway root, e.g.
	// http://gateway.agent-platform.svc.cluster.local:8080.
	BaseURL string
	// TokenFile holds the bearer token: the projected ServiceAccount token
	// in the cluster (re-read on every call, the kubelet rotates it), or a
	// file holding an ap_ API key of a viewer identity elsewhere.
	TokenFile string
	Client    *http.Client
}

const (
	maxGatewayJSON = 4 << 20
	maxGatewayLogs = 1 << 20
	maxTokenBytes  = 64 << 10
)

// Service is the service object of docs/deploy-api.md. Every string in it
// may be agent-controlled.
type Service struct {
	Name        string      `json:"name"`
	Owner       string      `json:"owner"`
	Protected   bool        `json:"protected"`
	Public      bool        `json:"public"`
	Spec        ServiceSpec `json:"spec"`
	URL         string      `json:"url"`
	InternalURL string      `json:"internal_url"`
	Status      string      `json:"status"`
	Message     string      `json:"message"`
	UpdatedAt   string      `json:"updated_at"`
}

type ServiceSpec struct {
	Image      string   `json:"image"`
	Port       int      `json:"port"`
	Size       string   `json:"size"`
	Secrets    []string `json:"secrets"`
	Volume     string   `json:"volume"`
	Database   bool     `json:"database"`
	Sleep      bool     `json:"sleep"`
	Metrics    bool     `json:"metrics"`
	HealthPath string   `json:"health_path"`
}

// Page is a page object from docs/pages-api.md.
type Page struct {
	Name        string  `json:"name"`
	URL         string  `json:"url"`
	Generation  string  `json:"generation"`
	Owner       string  `json:"owner"`
	Files       int64   `json:"files"`
	Bytes       int64   `json:"bytes"`
	PublishedAt string  `json:"published_at"`
	ExpiresAt   *string `json:"expires_at"`
	Pinned      bool    `json:"pinned"`
}

// Share is an active public link from GET /v1/shares (docs/pages-api.md).
// A viewer gets URL only for slug shares; a signed token URL is a
// credential and is never listed.
type Share struct {
	ID              string  `json:"id"`
	Page            string  `json:"page"`
	Generation      string  `json:"generation"`
	ExpiresAt       *string `json:"expires_at"` // nil: permanent
	Slug            string  `json:"slug"`
	URL             string  `json:"url"`
	HoldsGeneration bool    `json:"holds_generation"`
}

type Identity struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	CreatedAt string `json:"created_at"`
}

type Grant struct {
	Identity string `json:"identity"`
	Channel  string `json:"channel"`
	To       string `json:"to"`
}

// Message is an entry of GET /v1/messages (docs/panel-observability.md).
type Message struct {
	ID            string `json:"id"`
	Identity      string `json:"identity"`
	Channel       string `json:"channel"`
	To            string `json:"to"`
	Subject       string `json:"subject"`
	Body          string `json:"body"`
	BodyTruncated bool   `json:"body_truncated"`
	Status        string `json:"status"`
	Error         string `json:"error"`
	CreatedAt     string `json:"created_at"`
}

func (g *Gateway) Services(ctx context.Context) ([]Service, error) {
	var v struct {
		Services []Service `json:"services"`
	}
	err := g.getJSON(ctx, "/v1/services", nil, &v)
	return v.Services, err
}

// Service returns one service; name must already be validated.
func (g *Gateway) Service(ctx context.Context, name string) (*Service, error) {
	var v Service
	if err := g.getJSON(ctx, "/v1/services/"+url.PathEscape(name), nil, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

func (g *Gateway) Pages(ctx context.Context) ([]Page, error) {
	var v struct {
		Pages []Page `json:"pages"`
	}
	err := g.getJSON(ctx, "/v1/pages", nil, &v)
	return v.Pages, err
}

// Shares lists active public links. A gateway without sharing support
// answers 404 (ErrNotFound).
func (g *Gateway) Shares(ctx context.Context) ([]Share, error) {
	var v struct {
		Shares []Share `json:"shares"`
	}
	err := g.getJSON(ctx, "/v1/shares", nil, &v)
	return v.Shares, err
}

func (g *Gateway) Identities(ctx context.Context) ([]Identity, error) {
	var v struct {
		Identities []Identity `json:"identities"`
	}
	err := g.getJSON(ctx, "/v1/identities", nil, &v)
	return v.Identities, err
}

func (g *Gateway) Grants(ctx context.Context) ([]Grant, error) {
	var v struct {
		Grants []Grant `json:"grants"`
	}
	err := g.getJSON(ctx, "/v1/grants", nil, &v)
	return v.Grants, err
}

func (g *Gateway) Messages(ctx context.Context, limit int) ([]Message, error) {
	var v struct {
		Messages []Message `json:"messages"`
	}
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	err := g.getJSON(ctx, "/v1/messages", q, &v)
	return v.Messages, err
}

// ServiceLogs returns the current pod's log tail as plain text; name must
// already be validated.
func (g *Gateway) ServiceLogs(ctx context.Context, name string, tail int) (string, error) {
	q := url.Values{"tail": {strconv.Itoa(tail)}}
	resp, err := g.get(ctx, "/v1/services/"+url.PathEscape(name)+"/logs", q)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	// A long log line can push the tail over the limit; keep what fits
	// rather than failing.
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxGatewayLogs))
	if err != nil {
		return "", fmt.Errorf("gateway: reading logs: %w", err)
	}
	return string(b), nil
}

func (g *Gateway) getJSON(ctx context.Context, path string, q url.Values, v any) error {
	resp, err := g.get(ctx, path, q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := readLimited(resp.Body, maxGatewayJSON)
	if err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("gateway: invalid JSON from %s", path)
	}
	return nil
}

// get performs the request and returns the response only for 2xx; any
// other status becomes an error and the body is closed.
func (g *Gateway) get(ctx context.Context, path string, q url.Values) (*http.Response, error) {
	token, err := g.token()
	if err != nil {
		return nil, err
	}
	u := strings.TrimRight(g.BaseURL, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := g.Client.Do(req)
	if err != nil {
		// The error from net/http names the URL, which holds no secret.
		return nil, fmt.Errorf("gateway unreachable: %w", unwrapURLError(err))
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer resp.Body.Close()
	b, _ := readLimited(resp.Body, 16<<10)
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("gateway: %s: %w", path, ErrNotFound)
	}
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error.Code != "" {
		return nil, fmt.Errorf("gateway: %w", statusError(resp, e.Error.Code+": "+e.Error.Message))
	}
	return nil, fmt.Errorf("gateway: %w", statusError(resp, ""))
}

func (g *Gateway) token() (string, error) {
	if g.TokenFile == "" {
		return "", errors.New("gateway: no token file configured")
	}
	f, err := os.Open(g.TokenFile)
	if err != nil {
		return "", fmt.Errorf("gateway: cannot read token file: %w", err)
	}
	defer f.Close()
	b, err := readLimited(f, maxTokenBytes)
	if err != nil {
		return "", fmt.Errorf("gateway: token file: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" || strings.ContainsAny(t, " \t\r\n") {
		return "", errors.New("gateway: token file is empty or malformed")
	}
	return t, nil
}

// unwrapURLError drops the *url.Error wrapper ("Get \"http://...\": ...")
// to keep messages short; the operation is already named by the caller.
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
