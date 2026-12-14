package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const TelegramAPI = "https://api.telegram.org"

// telegramMaxText is Telegram's limit on message text, in UTF-16 code units.
const telegramMaxText = 4096

// Telegram sends through the Bot API sendMessage method. Text is sent
// without parse_mode: agent-written Markdown often fails Telegram's strict
// parser, and plain text always delivers.
type Telegram struct {
	Token   string
	BaseURL string // defaults to TelegramAPI; tests point it at a fake
	Client  *http.Client
}

func NewTelegram(token string) *Telegram {
	return &Telegram{Token: token, BaseURL: TelegramAPI, Client: &http.Client{Timeout: 15 * time.Second}}
}

func (t *Telegram) Channel() string { return "telegram" }

// Numeric chat ids (negative for groups, no leading zeros) or
// @channelusername.
var telegramChat = regexp.MustCompile(`^(-?[1-9][0-9]{0,19}|@[A-Za-z][A-Za-z0-9_]{4,31})$`)

// NormalizeAddress lowercases @usernames, which Telegram matches without
// regard to case, so each chat has one spelling in grants.
func (t *Telegram) NormalizeAddress(addr string) (string, error) {
	if !telegramChat.MatchString(addr) {
		return "", fmt.Errorf("invalid telegram chat id %q: want a numeric id or @channelname", addr)
	}
	if strings.HasPrefix(addr, "@") {
		addr = strings.ToLower(addr)
	}
	return addr, nil
}

type telegramResponse struct {
	OK          bool   `json:"ok"`
	Description string `json:"description"`
	ErrorCode   int    `json:"error_code"`
	Result      struct {
		MessageID int64 `json:"message_id"`
	} `json:"result"`
	Parameters struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func (t *Telegram) Send(ctx context.Context, m Message) (string, error) {
	text := m.Body
	if m.Subject != "" {
		text = m.Subject + "\n\n" + text
	}
	// Shorten the text, never the link: the link is how the owner replies.
	suffix := ""
	if m.Link != "" {
		suffix = "\n\nThread: " + m.Link
	}
	text = truncateUTF16(text, telegramMaxText-len(utf16.Encode([]rune(suffix)))) + suffix
	payload, _ := json.Marshal(map[string]any{
		"chat_id":                  m.To,
		"text":                     text,
		"disable_web_page_preview": true,
	})
	base := t.BaseURL
	if base == "" {
		base = TelegramAPI
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(base, "/")+"/bot"+t.Token+"/sendMessage", bytes.NewReader(payload))
	if err != nil {
		// The error quotes the URL, which holds the bot token.
		return "", Permanentf("telegram: %s", redact(err.Error(), t.Token))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.Client.Do(req)
	if err != nil {
		// The URL holds the bot token; never surface it.
		return "", Transientf("telegram: request failed: %s", redact(err.Error(), t.Token))
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var tr telegramResponse
	decodeErr := json.Unmarshal(data, &tr)
	if resp.StatusCode == http.StatusOK && decodeErr == nil && tr.OK {
		return strconv.FormatInt(tr.Result.MessageID, 10), nil
	}
	if resp.StatusCode == http.StatusOK {
		// Unreadable success response: we can't tell whether it was sent.
		// Retry; at-least-once beats silently losing the message.
		return "", Transientf("telegram: HTTP 200 with unreadable response: %s", truncate(string(data), 200))
	}
	desc := tr.Description
	if desc == "" {
		desc = strings.TrimSpace(truncate(string(data), 200))
	}
	msg := fmt.Sprintf("telegram: HTTP %d: %s", resp.StatusCode, desc)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", &Error{Msg: msg, RetryAfter: time.Duration(tr.Parameters.RetryAfter) * time.Second}
	case resp.StatusCode >= 500:
		return "", Transientf("%s", msg)
	default: // 400 chat not found, 401 bad token, 403 bot blocked: retrying will not help
		return "", Permanentf("%s", msg)
	}
}

// TelegramUpdate is the part of a Bot API update the gateway reads: text
// messages, with who sent them and in which chat.
type TelegramUpdate struct {
	UpdateID int64            `json:"update_id"`
	Message  *TelegramMessage `json:"message"`
}

type TelegramMessage struct {
	Date int64  `json:"date"` // Unix seconds
	Text string `json:"text"`
	From *struct {
		ID int64 `json:"id"`
	} `json:"from"` // absent for channel posts
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"` // private, group, supergroup or channel
	} `json:"chat"`
}

// GetUpdates long-polls for messages sent to the bot, waiting up to wait
// for one. offset confirms every update below it, so Telegram stops
// returning them. Keep wait under the client's timeout.
func (t *Telegram) GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]TelegramUpdate, error) {
	payload, _ := json.Marshal(map[string]any{
		"offset":          offset,
		"timeout":         int(wait / time.Second),
		"allowed_updates": []string{"message"},
	})
	base := t.BaseURL
	if base == "" {
		base = TelegramAPI
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(base, "/")+"/bot"+t.Token+"/getUpdates", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("telegram: %s", redact(err.Error(), t.Token))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("telegram: getUpdates failed: %s", redact(err.Error(), t.Token))
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	var r struct {
		OK          bool             `json:"ok"`
		Description string           `json:"description"`
		Result      []TelegramUpdate `json:"result"`
	}
	if err := json.Unmarshal(data, &r); err != nil || !r.OK {
		desc := r.Description
		if desc == "" {
			desc = strings.TrimSpace(truncate(string(data), 200))
		}
		// 409 here means a webhook is set or another process polls this bot.
		return nil, fmt.Errorf("telegram: getUpdates: HTTP %d: %s", resp.StatusCode, desc)
	}
	return r.Result, nil
}

func truncateUTF16(s string, max int) string {
	if len(s) <= max { // bytes >= UTF-16 units, so this is a safe fast path
		return s
	}
	const marker = "\n…[truncated]"
	limit := max - len(utf16.Encode([]rune(marker)))
	units := 0
	for i, r := range s {
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if units+n > limit {
			return s[:i] + marker
		}
		units += n
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func redact(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "<redacted>")
}
