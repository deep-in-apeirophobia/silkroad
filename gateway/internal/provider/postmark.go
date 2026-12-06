package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const PostmarkAPI = "https://api.postmarkapp.com"

// Postmark sends email through Postmark's single-message endpoint. It
// provides the "email" channel; another email backend would implement the
// same channel name.
type Postmark struct {
	Token   string
	From    string
	Stream  string // message stream; defaults to "outbound"
	BaseURL string // defaults to PostmarkAPI; tests point it at a fake
	Client  *http.Client
}

func NewPostmark(token, from string) *Postmark {
	return &Postmark{Token: token, From: from, BaseURL: PostmarkAPI, Client: &http.Client{Timeout: 15 * time.Second}}
}

func (p *Postmark) Channel() string { return "email" }

func (p *Postmark) NormalizeAddress(addr string) (string, error) {
	return NormalizeEmail(addr)
}

// Plain ASCII addresses only. The address is shown to the owner and pasted
// into a shell inside owner_command, so this rules out glob and history
// characters, quotes, and look-alike or invisible Unicode.
var emailAddr = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._%+-]{0,63}@[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)+$`)

// NormalizeEmail accepts a bare address such as name@example.com and
// returns it lowercased, so comparisons and grants ignore case.
func NormalizeEmail(addr string) (string, error) {
	if len(addr) > 254 || !emailAddr.MatchString(addr) || strings.Contains(addr, "..") {
		return "", fmt.Errorf("invalid email address %q: want a plain ASCII address like name@example.com", addr)
	}
	return strings.ToLower(addr), nil
}

type postmarkRequest struct {
	From          string `json:"From"`
	To            string `json:"To"`
	Subject       string `json:"Subject"`
	TextBody      string `json:"TextBody"`
	MessageStream string `json:"MessageStream"`
}

type postmarkResponse struct {
	ErrorCode int    `json:"ErrorCode"`
	Message   string `json:"Message"`
	MessageID string `json:"MessageID"`
}

func (p *Postmark) Send(ctx context.Context, m Message) (string, error) {
	stream := p.Stream
	if stream == "" {
		stream = "outbound"
	}
	body := m.Body
	if m.Link != "" {
		body += "\n\nThread: " + m.Link
	}
	payload, _ := json.Marshal(postmarkRequest{
		From: p.From, To: m.To, Subject: m.Subject, TextBody: body, MessageStream: stream,
	})
	base := p.BaseURL
	if base == "" {
		base = PostmarkAPI
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/email", bytes.NewReader(payload))
	if err != nil {
		return "", Permanentf("postmark: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Postmark-Server-Token", p.Token)
	resp, err := p.Client.Do(req)
	if err != nil {
		return "", Transientf("postmark: request failed: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var pr postmarkResponse
	decodeErr := json.Unmarshal(data, &pr)
	if resp.StatusCode == http.StatusOK {
		if decodeErr == nil && pr.ErrorCode == 0 && pr.MessageID != "" {
			return pr.MessageID, nil
		}
		if decodeErr != nil || pr.MessageID == "" {
			// No acknowledgement we can read: retry rather than call it sent.
			return "", Transientf("postmark: HTTP 200 without a message id: %s", truncate(string(data), 200))
		}
	}
	desc := pr.Message
	if desc == "" {
		desc = strings.TrimSpace(truncate(string(data), 200))
	}
	msg := fmt.Sprintf("postmark: HTTP %d (code %d): %s", resp.StatusCode, pr.ErrorCode, desc)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return "", Transientf("%s", msg)
	default: // 401 bad token, 422 invalid or inactive recipient, etc.
		return "", Permanentf("%s", msg)
	}
}
