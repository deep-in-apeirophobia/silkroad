package inboxe2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
)

const (
	botToken = "123456:e2e-test-token"
	audience = "agent-platform-gateway"
)

// newCA makes a self-signed certificate for the fake endpoints and returns it
// with its PEM, which the processes under test are told to trust.
func newCA(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "inbox e2e"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    []string{"api.telegram.org"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func serveTLS(t *testing.T, addr string, cert tls.Certificate, h http.Handler) string {
	t.Helper()
	ln, err := tls.Listen("tcp", addr, &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

// fakeKube answers TokenReview only: tokens maps a bearer token to a
// "namespace:serviceaccount".
func fakeKube(tokens map[string]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
			http.Error(w, "not faked", http.StatusNotFound)
			return
		}
		var in struct {
			Spec struct{ Token string }
		}
		json.NewDecoder(r.Body).Decode(&in)
		status := map[string]any{"authenticated": false}
		if sa, ok := tokens[in.Spec.Token]; ok {
			status = map[string]any{"authenticated": true, "audiences": []string{audience},
				"user": map[string]string{"username": "system:serviceaccount:" + sa}}
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"status": status})
	})
}

type button struct {
	Text string `json:"text"`
	URL  string `json:"url"`
	Data string `json:"callback_data"`
}

// chatMessage is a message in a fake chat, from either side.
type chatMessage struct {
	ID      int64
	Chat    int64
	FromBot bool
	Text    string
	Buttons []button
	ReplyTo int64
}

// fakeTelegram implements the Bot API methods the gateway uses. Like the real
// one it keeps updates until a higher offset confirms them, refuses a second
// getUpdates reader and enforces the message length limit.
type fakeTelegram struct {
	mu        sync.Mutex
	changed   chan struct{}
	updates   []map[string]any
	nextID    int64 // update ids
	nextMsg   int64
	messages  []chatMessage
	answers   []string
	typing    map[int64]int
	polling   bool
	conflicts int
	unknown   []string
	// failSends makes the next n sendMessage calls fail with HTTP 500
	// without delivering.
	failSends int
}

func newFakeTelegram() *fakeTelegram {
	return &fakeTelegram{changed: make(chan struct{}), nextID: 1000, nextMsg: 1, typing: map[int64]int{}}
}

// signal wakes long polls and waiting assertions. Call with mu held.
func (f *fakeTelegram) signal() {
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method, ok := strings.CutPrefix(r.URL.Path, "/bot"+botToken+"/")
	if !ok {
		tgError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var in struct {
		Offset      int64           `json:"offset"`
		Timeout     int             `json:"timeout"`
		ChatID      json.RawMessage `json:"chat_id"`
		Text        string          `json:"text"`
		MessageID   int64           `json:"message_id"`
		ReplyMarkup struct {
			InlineKeyboard [][]button `json:"inline_keyboard"`
		} `json:"reply_markup"`
		ReplyParameters struct {
			MessageID int64 `json:"message_id"`
		} `json:"reply_parameters"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		tgError(w, http.StatusBadRequest, "Bad Request: "+err.Error())
		return
	}
	var chat int64
	fmt.Sscan(strings.Trim(string(in.ChatID), `"`), &chat)
	var buttons []button
	for _, row := range in.ReplyMarkup.InlineKeyboard {
		buttons = append(buttons, row...)
	}
	for _, b := range buttons {
		if len(b.Data) > 64 || (b.Data == "" && b.URL == "") {
			tgError(w, http.StatusBadRequest, "Bad Request: BUTTON_DATA_INVALID")
			return
		}
	}
	tooLong := len(utf16.Encode([]rune(in.Text))) > 4096

	switch method {
	case "getUpdates":
		f.getUpdates(w, r, in.Offset, time.Duration(in.Timeout)*time.Second)
		return
	case "sendMessage":
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failSends > 0 {
			f.failSends--
			tgError(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		if strings.TrimSpace(in.Text) == "" || tooLong {
			tgError(w, http.StatusBadRequest, "Bad Request: message text is empty or too long")
			return
		}
		m := chatMessage{ID: f.nextMsg, Chat: chat, FromBot: true, Text: in.Text, Buttons: buttons, ReplyTo: in.ReplyParameters.MessageID}
		f.nextMsg++
		f.messages = append(f.messages, m)
		f.signal()
		tgResult(w, map[string]any{"message_id": m.ID, "chat": map[string]any{"id": chat}})
	case "editMessageText":
		f.mu.Lock()
		defer f.mu.Unlock()
		for i := range f.messages {
			if m := &f.messages[i]; m.ID == in.MessageID && m.Chat == chat && m.FromBot {
				m.Text, m.Buttons = in.Text, buttons
				f.signal()
				tgResult(w, map[string]any{"message_id": m.ID})
				return
			}
		}
		tgError(w, http.StatusBadRequest, "Bad Request: message to edit not found")
	case "answerCallbackQuery":
		f.mu.Lock()
		f.answers = append(f.answers, in.Text)
		f.mu.Unlock()
		tgResult(w, true)
	case "sendChatAction":
		f.mu.Lock()
		f.typing[chat]++
		f.mu.Unlock()
		tgResult(w, true)
	case "setMyCommands", "deleteMyCommands":
		tgResult(w, true)
	default:
		f.mu.Lock()
		f.unknown = append(f.unknown, method)
		f.mu.Unlock()
		tgError(w, http.StatusNotFound, "Not Found")
	}
}

func (f *fakeTelegram) getUpdates(w http.ResponseWriter, r *http.Request, offset int64, wait time.Duration) {
	f.mu.Lock()
	if f.polling {
		f.conflicts++
		f.mu.Unlock()
		tgError(w, http.StatusConflict, "Conflict: terminated by other getUpdates request")
		return
	}
	f.polling = true
	deadline := time.After(wait)
	for {
		kept := f.updates[:0]
		for _, u := range f.updates {
			if u["update_id"].(int64) >= offset {
				kept = append(kept, u)
			}
		}
		f.updates = kept
		if len(kept) > 0 {
			out := append([]map[string]any(nil), kept...)
			f.polling = false
			f.mu.Unlock()
			tgResult(w, out)
			return
		}
		ch := f.changed
		f.mu.Unlock()
		done := false
		select {
		case <-ch:
		case <-deadline:
			done = true
		case <-r.Context().Done():
			done = true
		}
		f.mu.Lock()
		if done {
			f.polling = false
			f.mu.Unlock()
			tgResult(w, []any{})
			return
		}
	}
}

func tgResult(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": v})
}

func tgError(w http.ResponseWriter, code int, desc string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": code, "description": desc})
}

// user is a person's side of the private chat with the bot.
type user struct {
	tg   *fakeTelegram
	id   int64
	name string
}

func (u *user) raw(m map[string]any, replyTo int64) int64 {
	f := u.tg
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextMsg
	f.nextMsg++
	msg := map[string]any{
		"message_id": id, "date": time.Now().Unix(),
		"from": map[string]any{"id": u.id, "first_name": u.name, "is_bot": false},
		"chat": map[string]any{"id": u.id, "type": "private", "first_name": u.name},
	}
	for k, v := range m {
		msg[k] = v
	}
	if replyTo != 0 {
		for _, old := range f.messages {
			if old.ID == replyTo && old.Chat == u.id {
				msg["reply_to_message"] = map[string]any{"message_id": old.ID, "date": time.Now().Unix(),
					"text": old.Text, "chat": map[string]any{"id": u.id, "type": "private"}}
			}
		}
	}
	text, _ := msg["text"].(string)
	f.messages = append(f.messages, chatMessage{ID: id, Chat: u.id, Text: text, ReplyTo: replyTo})
	f.updates = append(f.updates, map[string]any{"update_id": f.nextID, "message": msg})
	f.nextID++
	f.signal()
	return id
}

// say sends text to the bot and returns the message ID.
func (u *user) say(text string) int64 { return u.raw(map[string]any{"text": text}, 0) }

// reply sends text as a reply to a message in the same chat.
func (u *user) reply(to int64, text string) int64 { return u.raw(map[string]any{"text": text}, to) }

// press presses a button under a bot message.
func (u *user) press(m chatMessage, b button) {
	f := u.tg
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, map[string]any{"update_id": f.nextID, "callback_query": map[string]any{
		"id": fmt.Sprint("cb", f.nextID), "data": b.Data,
		"from": map[string]any{"id": u.id, "first_name": u.name},
		"message": map[string]any{"message_id": m.ID, "date": time.Now().Unix(), "text": m.Text,
			"chat": map[string]any{"id": u.id, "type": "private"}},
	}})
	f.nextID++
	f.signal()
}

// inbox returns the bot's messages to this user after message ID since.
func (u *user) inbox(since int64) []chatMessage {
	u.tg.mu.Lock()
	defer u.tg.mu.Unlock()
	var out []chatMessage
	for _, m := range u.tg.messages {
		if m.FromBot && m.Chat == u.id && m.ID > since {
			out = append(out, m)
		}
	}
	return out
}

// mark returns a message ID that later messages exceed.
func (u *user) mark() int64 {
	u.tg.mu.Lock()
	defer u.tg.mu.Unlock()
	return u.tg.nextMsg - 1
}

// expect waits for a bot message to this user after since that contains
// every one of want.
func (u *user) expect(t *testing.T, since int64, within time.Duration, want ...string) chatMessage {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
	next:
		for _, m := range u.inbox(since) {
			for _, w := range want {
				if !strings.Contains(m.Text, w) {
					continue next
				}
			}
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s got no message with %q within %s; got %+v", u.name, want, within, u.inbox(since))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (m chatMessage) button(t *testing.T, text string) button {
	t.Helper()
	for _, b := range m.Buttons {
		if strings.Contains(b.Text, text) {
			return b
		}
	}
	t.Fatalf("no %q button under %q: %+v", text, m.Text, m.Buttons)
	return button{}
}
