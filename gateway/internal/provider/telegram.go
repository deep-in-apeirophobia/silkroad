package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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
	Log     *slog.Logger // defaults to slog.Default()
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
	id, status, err := t.send(ctx, m)
	if err != nil && status == http.StatusBadRequest && len(m.Buttons) > 0 {
		// Buttons are extras: never lose the message over them.
		log := t.Log
		if log == nil {
			log = slog.Default()
		}
		log.Warn("telegram: message refused with buttons, sending it without them", "to", m.To, "err", err)
		m.Buttons = nil
		id, _, err = t.send(ctx, m)
	}
	return id, err
}

// send makes one sendMessage call and returns the HTTP status, 0 if none.
func (t *Telegram) send(ctx context.Context, m Message) (string, int, error) {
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
	body := map[string]any{
		"chat_id":                  m.To,
		"text":                     text,
		"disable_web_page_preview": true,
	}
	if kb := inlineKeyboard(m.Buttons); kb != nil {
		body["reply_markup"] = kb
	}
	payload, _ := json.Marshal(body)
	base := t.BaseURL
	if base == "" {
		base = TelegramAPI
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(base, "/")+"/bot"+t.Token+"/sendMessage", bytes.NewReader(payload))
	if err != nil {
		// The error quotes the URL, which holds the bot token.
		return "", 0, Permanentf("telegram: %s", redact(err.Error(), t.Token))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.Client.Do(req)
	if err != nil {
		// The URL holds the bot token; never surface it.
		return "", 0, Transientf("telegram: request failed: %s", redact(err.Error(), t.Token))
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var tr telegramResponse
	decodeErr := json.Unmarshal(data, &tr)
	if resp.StatusCode == http.StatusOK && decodeErr == nil && tr.OK {
		return strconv.FormatInt(tr.Result.MessageID, 10), resp.StatusCode, nil
	}
	if resp.StatusCode == http.StatusOK {
		// Unreadable success response: we can't tell whether it was sent.
		// Retry; at-least-once beats silently losing the message.
		return "", resp.StatusCode, Transientf("telegram: HTTP 200 with unreadable response: %s", truncate(string(data), 200))
	}
	desc := tr.Description
	if desc == "" {
		desc = strings.TrimSpace(truncate(string(data), 200))
	}
	msg := fmt.Sprintf("telegram: HTTP %d: %s", resp.StatusCode, desc)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", resp.StatusCode, &Error{Msg: msg, RetryAfter: time.Duration(tr.Parameters.RetryAfter) * time.Second}
	case resp.StatusCode >= 500:
		return "", resp.StatusCode, Transientf("%s", msg)
	default: // 400 chat not found, 401 bad token, 403 bot blocked: retrying will not help
		return "", resp.StatusCode, Permanentf("%s", msg)
	}
}

// TelegramUpdate is the part of a Bot API update the gateway reads: text
// messages and button presses, with who sent them and in which chat.
type TelegramUpdate struct {
	UpdateID      int64             `json:"update_id"`
	Message       *TelegramMessage  `json:"message"`
	CallbackQuery *TelegramCallback `json:"callback_query"`
}

type TelegramUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"` // chosen by the user, as is LastName
	LastName  string `json:"last_name"`
}

type TelegramChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"` // private, group, supergroup or channel
	// FirstName is set in private chats, and chosen by the user.
	FirstName string `json:"first_name"`
}

type TelegramMessage struct {
	MessageID       int64            `json:"message_id"`
	Date            int64            `json:"date"`      // Unix seconds; 0 for a message the bot can no longer see
	EditDate        int64            `json:"edit_date"` // Unix seconds of the last edit, if any
	Text            string           `json:"text"`
	Entities        []TelegramEntity `json:"entities"`
	Caption         string           `json:"caption"`
	CaptionEntities []TelegramEntity `json:"caption_entities"`
	From            *TelegramUser    `json:"from"` // absent for channel posts
	Chat            TelegramChat     `json:"chat"`
	ReplyTo         *TelegramMessage `json:"reply_to_message"`
	UsersShared     *UsersShared     `json:"users_shared"`
	// ForwardOrigin and ViaBot are set when From sent on someone else's words.
	ForwardOrigin *struct{} `json:"forward_origin"`
	ViaBot        *struct{} `json:"via_bot"`
}

// Relayed reports whether the text may be someone else's than From's.
func (m *TelegramMessage) Relayed() bool { return m.ForwardOrigin != nil || m.ViaBot != nil }

// UsersShared is what a press on a RequestUsers button sends.
type UsersShared struct {
	RequestID int32        `json:"request_id"`
	Users     []SharedUser `json:"users"`
}

type SharedUser struct {
	ID        int64  `json:"user_id"`
	FirstName string `json:"first_name"` // chosen by that user, as is LastName
	LastName  string `json:"last_name"`
}

// TelegramEntity marks a span of a message's text. The gateway reads only
// the URLs of text_link entities: links whose text differs from the URL.
type TelegramEntity struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// TelegramCallback is a press on an inline keyboard button: Data is the
// button's, Message the message it sits under.
type TelegramCallback struct {
	ID      string           `json:"id"`
	From    TelegramUser     `json:"from"`
	Message *TelegramMessage `json:"message"`
	Data    string           `json:"data"`
}

// Links returns the message's text (or caption) and the targets of its
// text links, where page URLs may hide behind other words.
func (m *TelegramMessage) Links() (text string, urls []string) {
	text, ents := m.Text, m.Entities
	if text == "" {
		text, ents = m.Caption, m.CaptionEntities
	}
	for _, e := range ents {
		if e.Type == "text_link" && e.URL != "" {
			urls = append(urls, e.URL)
		}
	}
	return text, urls
}

// GetUpdates long-polls for messages and button presses sent to the bot,
// waiting up to wait for one. offset confirms every update below it, so
// Telegram stops returning them. Keep wait under the client's timeout.
func (t *Telegram) GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]TelegramUpdate, error) {
	var updates []TelegramUpdate
	err := t.call(ctx, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         int(wait / time.Second),
		"allowed_updates": []string{"message", "callback_query"},
	}, &updates)
	// 409 means a webhook is set or another process polls this bot.
	return updates, err
}

// TelegramReply is a message the bot sends, or an edit of one it sent.
type TelegramReply struct {
	ChatID int64
	Text   string // plain text, no parse_mode
	// Buttons replace the message's inline keyboard; none removes it.
	Buttons [][]Button
	// ReplyTo quotes a message in the chat; if it is gone, the reply is
	// sent anyway. Ignored for edits.
	ReplyTo int64
	// Edit replaces the text and buttons of this message instead of
	// sending a new one.
	Edit int64
	// RequestUsers puts a button under the keyboard that lets the reader pick
	// people, whose IDs the bot then gets as UsersShared. Private chats only.
	// Ignored with Buttons: a message has one keyboard.
	RequestUsers *RequestUsers
	// RemoveKeyboard takes such a button away again.
	RemoveKeyboard bool
}

// RequestUsers is a button that opens Telegram's own list of the reader's chats
// and contacts.
type RequestUsers struct {
	ID   int32 // comes back in UsersShared
	Text string
	Max  int // people picked at once, at most 10
}

// Reply sends r, or edits the message r.Edit names.
func (t *Telegram) Reply(ctx context.Context, r TelegramReply) error {
	text := truncateUTF16(r.Text, telegramMaxText)
	body := map[string]any{
		"chat_id":                  r.ChatID,
		"text":                     text,
		"disable_web_page_preview": true,
	}
	// An edit without reply_markup would keep the old buttons.
	kb := inlineKeyboard(r.Buttons)
	if kb == nil && r.Edit != 0 {
		kb = map[string]any{"inline_keyboard": [][]any{}}
	}
	if q := r.RequestUsers; kb == nil && q != nil {
		kb = map[string]any{"resize_keyboard": true, "one_time_keyboard": true, "keyboard": [][]any{{map[string]any{
			"text":          q.Text,
			"request_users": map[string]any{"request_id": q.ID, "user_is_bot": false, "max_quantity": q.Max, "request_name": true},
		}}}}
	} else if kb == nil && r.RemoveKeyboard {
		kb = map[string]any{"remove_keyboard": true}
	}
	if kb != nil {
		body["reply_markup"] = kb
	}
	method := "sendMessage"
	if r.Edit != 0 {
		method = "editMessageText"
		body["message_id"] = r.Edit
	} else if r.ReplyTo != 0 {
		body["reply_parameters"] = map[string]any{"message_id": r.ReplyTo, "allow_sending_without_reply": true}
	}
	return t.call(ctx, method, body, nil)
}

// AnswerCallback acknowledges a button press, which stops the button's
// spinner, with an optional short notice. Telegram refuses answers to
// presses older than a few minutes.
func (t *Telegram) AnswerCallback(ctx context.Context, id, text string) error {
	body := map[string]any{"callback_query_id": id}
	if text != "" {
		body["text"] = text
	}
	return t.call(ctx, "answerCallbackQuery", body, nil)
}

// Username returns the bot's @name without the @, for t.me links.
func (t *Telegram) Username(ctx context.Context) (string, error) {
	var me struct {
		Username string `json:"username"`
	}
	if err := t.call(ctx, "getMe", map[string]any{}, &me); err != nil {
		return "", err
	}
	if me.Username == "" {
		return "", errors.New("telegram: the bot has no username")
	}
	return me.Username, nil
}

// SendCode sends a message holding a one-time code and returns its id, for
// DeleteMessage. Telegram blocks forwarding and saving it.
func (t *Telegram) SendCode(ctx context.Context, chatID int64, text string) (int64, error) {
	var sent struct {
		MessageID int64 `json:"message_id"`
	}
	err := t.call(ctx, "sendMessage", map[string]any{
		"chat_id":                  chatID,
		"text":                     text,
		"disable_web_page_preview": true,
		"protect_content":          true,
	}, &sent)
	return sent.MessageID, err
}

// DeleteMessage removes a message the bot sent, for both sides of the chat.
// Telegram allows it for 48 hours.
func (t *Telegram) DeleteMessage(ctx context.Context, chatID, messageID int64) error {
	return t.call(ctx, "deleteMessage", map[string]any{"chat_id": chatID, "message_id": messageID}, nil)
}

// Typing shows "typing" in a chat for a few seconds.
func (t *Telegram) Typing(ctx context.Context, chatID int64) error {
	return t.call(ctx, "sendChatAction", map[string]any{"chat_id": chatID, "action": "typing"}, nil)
}

// BotCommand is an entry in the bot's command menu.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// SetCommands sets the command menu Telegram shows in one private chat.
func (t *Telegram) SetCommands(ctx context.Context, chatID int64, cmds []BotCommand) error {
	return t.call(ctx, "setMyCommands", map[string]any{
		"commands": cmds,
		"scope":    map[string]any{"type": "chat", "chat_id": chatID},
	}, nil)
}

// call invokes a Bot API method and decodes its result into out, if given.
func (t *Telegram) call(ctx context.Context, method string, payload, out any) error {
	data, _ := json.Marshal(payload)
	base := t.BaseURL
	if base == "" {
		base = TelegramAPI
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(base, "/")+"/bot"+t.Token+"/"+method, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("telegram: %s", redact(err.Error(), t.Token))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.Client.Do(req)
	if err != nil {
		// The URL holds the bot token; never surface it, nor wrap err.
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			return fmt.Errorf("telegram: %s timed out: %w", method, context.DeadlineExceeded)
		}
		return fmt.Errorf("telegram: %s failed: %s", method, redact(err.Error(), t.Token))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	var r struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &r); err != nil || !r.OK {
		desc := r.Description
		if desc == "" {
			desc = strings.TrimSpace(truncate(string(body), 200))
		}
		return fmt.Errorf("telegram: %s: HTTP %d: %s", method, resp.StatusCode, desc)
	}
	if out != nil {
		if err := json.Unmarshal(r.Result, out); err != nil {
			return fmt.Errorf("telegram: %s: unreadable result: %v", method, err)
		}
	}
	return nil
}

// inlineKeyboard renders buttons as a Bot API InlineKeyboardMarkup, or nil
// for none.
func inlineKeyboard(rows [][]Button) map[string]any {
	var kb [][]map[string]string
	for _, row := range rows {
		var r []map[string]string
		for _, b := range row {
			if b.URL != "" {
				r = append(r, map[string]string{"text": b.Text, "url": b.URL})
			} else {
				r = append(r, map[string]string{"text": b.Text, "callback_data": b.Data})
			}
		}
		if len(r) > 0 {
			kb = append(kb, r)
		}
	}
	if kb == nil {
		return nil
	}
	return map[string]any{"inline_keyboard": kb}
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
