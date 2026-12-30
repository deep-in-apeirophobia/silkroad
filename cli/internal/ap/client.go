package ap

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// APIError is a non-2xx response from the gateway, decoded from the
// {"error": {...}} envelope in docs/gateway-api.md.
type APIError struct {
	Status       int    `json:"status"`
	Code         string `json:"code"`
	Message      string `json:"message"`
	OwnerCommand string `json:"owner_command,omitempty"`
	// OwnerNotified is nil when the gateway omitted it.
	OwnerNotified *bool `json:"owner_notified,omitempty"`
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("%s (HTTP %d)", e.Code, e.Status)
	}
	return fmt.Sprintf("%s: %s (HTTP %d)", e.Code, e.Message, e.Status)
}

// Client talks to the gateway HTTP API.
type Client struct {
	cfg  *Config
	http *http.Client
	// stream is used for uploads and downloads, which may take longer than
	// any fixed overall timeout. It still bounds the wait for response headers.
	stream *http.Client
}

func NewClient(cfg *Config, hc *http.Client) *Client {
	if hc != nil {
		return &Client{cfg: cfg, http: hc, stream: hc}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 10 * time.Minute
	return &Client{
		cfg:    cfg,
		http:   &http.Client{Timeout: 30 * time.Second},
		stream: &http.Client{Transport: tr},
	}
}

// Stream sends body (which may be nil) as-is and returns the response on 2xx;
// the caller must close its body. size is the Content-Length, or -1 if
// unknown (the body is then sent chunked). Non-2xx responses become *APIError.
func (c *Client) Stream(method, path string, body io.Reader, size int64, contentType string) (*http.Response, error) {
	req, err := http.NewRequest(method, c.cfg.GatewayURL+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = size
		if size == 0 {
			req.Body = http.NoBody
		}
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	resp, err := c.stream.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach gateway at %s: %w", c.cfg.GatewayURL, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return nil, decodeAPIError(resp.StatusCode, data)
}

// Do sends a request and returns the raw response body on 2xx. A nil in is
// sent without a body. Non-2xx responses become *APIError.
func (c *Client) Do(method, path string, in any) ([]byte, error) {
	return c.DoContext(context.Background(), method, path, in)
}

// DoContext is Do with a context that ends the request early.
func (c *Client) DoContext(ctx context.Context, method, path string, in any) ([]byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.GatewayURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach gateway at %s: %w", c.cfg.GatewayURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("reading gateway response: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return data, nil
	}
	return nil, decodeAPIError(resp.StatusCode, data)
}

func decodeAPIError(status int, data []byte) *APIError {
	var env struct {
		Error *APIError `json:"error"`
	}
	if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code != "" {
		env.Error.Status = status
		return env.Error
	}
	// Not the documented envelope (e.g. a proxy error page).
	e := &APIError{Status: status, Code: fmt.Sprintf("http_%d", status)}
	msg := strings.TrimSpace(string(data))
	if len(msg) > 500 {
		msg = msg[:500] + "..."
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	e.Message = msg
	return e
}

// DoJSON is Do followed by decoding the body into out (if non-nil).
func (c *Client) DoJSON(method, path string, in, out any) ([]byte, error) {
	data, err := c.Do(method, path, in)
	if err != nil {
		return nil, err
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("unexpected gateway response: %w", err)
		}
	}
	return data, nil
}

// readJSON reads a successful response body and decodes it into out.
func readJSON(r io.Reader, out any) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("reading gateway response: %w", err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return nil, fmt.Errorf("unexpected gateway response: %w", err)
	}
	return data, nil
}
