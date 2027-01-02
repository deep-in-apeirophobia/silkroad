package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// Interface checks: handlers only ever see Provider.
var (
	_ Provider = (*Telegram)(nil)
	_ Provider = (*Postmark)(nil)
)

func TestTelegramSend(t *testing.T) {
	var got map[string]any
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content-type %q", r.Header.Get("Content-Type"))
		}
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"ok":true,"result":{"message_id":4242}}`)
	}))
	defer srv.Close()

	tg := &Telegram{Token: "123:ABC", BaseURL: srv.URL, Client: srv.Client()}
	id, err := tg.Send(context.Background(), Message{To: "-100200", Subject: "Build done", Body: "all green"})
	if err != nil {
		t.Fatal(err)
	}
	if id != "4242" {
		t.Errorf("provider id %q", id)
	}
	if path != "/bot123:ABC/sendMessage" {
		t.Errorf("path %q", path)
	}
	if got["chat_id"] != "-100200" || got["text"] != "Build done\n\nall green" {
		t.Errorf("payload %v", got)
	}
	if _, ok := got["parse_mode"]; ok {
		t.Errorf("parse_mode should not be set: %v", got)
	}
}

func TestTelegramErrors(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		permanent  bool
		retryAfter time.Duration
	}{
		{"chat not found", 400, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`, true, 0},
		{"bad token", 401, `{"ok":false,"error_code":401,"description":"Unauthorized"}`, true, 0},
		{"flood", 429, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":17}}`, false, 17 * time.Second},
		{"server", 502, `bad gateway`, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			defer srv.Close()
			tg := &Telegram{Token: "secret-token", BaseURL: srv.URL, Client: srv.Client()}
			_, err := tg.Send(context.Background(), Message{To: "1", Body: "x"})
			if err == nil {
				t.Fatal("want error")
			}
			if IsPermanent(err) != c.permanent {
				t.Errorf("permanent=%v, want %v (%v)", IsPermanent(err), c.permanent, err)
			}
			if RetryAfter(err) != c.retryAfter {
				t.Errorf("retryAfter=%v want %v", RetryAfter(err), c.retryAfter)
			}
			if strings.Contains(err.Error(), "secret-token") {
				t.Errorf("error leaks token: %v", err)
			}
		})
	}
}

func TestTelegramNetworkErrorRedactsToken(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // connection refused
	tg := &Telegram{Token: "secret-token", BaseURL: url, Client: &http.Client{Timeout: time.Second}}
	_, err := tg.Send(context.Background(), Message{To: "1", Body: "x"})
	if err == nil || IsPermanent(err) {
		t.Fatalf("want transient error, got %v", err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("error leaks token: %v", err)
	}
}

func TestTelegramTruncatesLongText(t *testing.T) {
	long := strings.Repeat("😀", 3000) // 6000 UTF-16 units
	out := truncateUTF16(long, telegramMaxText)
	if n := len(utf16.Encode([]rune(out))); n > telegramMaxText {
		t.Fatalf("truncated text is %d units", n)
	}
	if !strings.HasSuffix(out, "[truncated]") {
		t.Fatalf("missing marker")
	}
	if truncateUTF16("short", telegramMaxText) != "short" {
		t.Fatal("short text changed")
	}
}

func TestTelegramNormalizeAddress(t *testing.T) {
	tg := NewTelegram("x")
	for _, ok := range []string{"123", "-1001234567890", "@my_channel"} {
		if got, err := tg.NormalizeAddress(ok); err != nil || got != ok {
			t.Errorf("%q: %q %v", ok, got, err)
		}
	}
	for _, bad := range []string{"", "abc", "12 3", "@ab", "1;rm -rf", "0", "0123", "-0123"} {
		if _, err := tg.NormalizeAddress(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if got, _ := tg.NormalizeAddress("@My_Channel"); got != "@my_channel" {
		t.Errorf("username not lowercased: %q", got)
	}
}

func TestTelegramMalformedTokenIsRedacted(t *testing.T) {
	tg := &Telegram{Token: "123:SECRET%zz", BaseURL: "https://api.telegram.org", Client: http.DefaultClient}
	_, err := tg.Send(context.Background(), Message{To: "1", Body: "x"})
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("token leaked or no error: %v", err)
	}
}

func TestTelegramLongTextKeepsLink(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	defer srv.Close()
	tg := &Telegram{Token: "t", BaseURL: srv.URL, Client: srv.Client()}
	link := "https://t3.example/thread/42"
	if _, err := tg.Send(context.Background(), Message{To: "1", Body: strings.Repeat("x", 5000), Link: link}); err != nil {
		t.Fatal(err)
	}
	text := got["text"].(string)
	if n := len(utf16.Encode([]rune(text))); n > telegramMaxText {
		t.Fatalf("text is %d units", n)
	}
	if !strings.HasSuffix(text, "\n\nThread: "+link) || !strings.Contains(text, "[truncated]") {
		t.Fatalf("link lost or not truncated: ...%s", text[len(text)-80:])
	}
}

func TestUnreadableSuccessIsTransient(t *testing.T) {
	for _, body := range []string{``, `{"ok":tr`, `<html>proxy</html>`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, body)
		}))
		tg := &Telegram{Token: "t", BaseURL: srv.URL, Client: srv.Client()}
		_, terr := tg.Send(context.Background(), Message{To: "1", Body: "x"})
		pm := &Postmark{Token: "t", From: "a@example.com", BaseURL: srv.URL, Client: srv.Client()}
		_, perr := pm.Send(context.Background(), Message{To: "b@example.com", Body: "x"})
		srv.Close()
		for name, err := range map[string]error{"telegram": terr, "postmark": perr} {
			if err == nil || IsPermanent(err) {
				t.Errorf("%s, 200 %q: want transient error, got %v", name, body, err)
			}
		}
	}
}

func TestPostmarkSend(t *testing.T) {
	var got postmarkRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/email" || r.Method != http.MethodPost {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-Postmark-Server-Token") != "pm-token" {
			t.Errorf("token header %q", r.Header.Get("X-Postmark-Server-Token"))
		}
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"To":"owner@example.com","ErrorCode":0,"Message":"OK","MessageID":"b7bc2f4a-e38e-4336-af7d-e6c392c2f817"}`)
	}))
	defer srv.Close()

	pm := &Postmark{Token: "pm-token", From: "Agents <agents@example.com>", BaseURL: srv.URL, Client: srv.Client()}
	id, err := pm.Send(context.Background(), Message{To: "owner@example.com", Subject: "Hi", Body: "text", Link: "https://t3.example/t/1"})
	if err != nil {
		t.Fatal(err)
	}
	if id != "b7bc2f4a-e38e-4336-af7d-e6c392c2f817" {
		t.Errorf("id %q", id)
	}
	want := postmarkRequest{From: "Agents <agents@example.com>", To: "owner@example.com", Subject: "Hi", TextBody: "text\n\nThread: https://t3.example/t/1", MessageStream: "outbound"}
	if got != want {
		t.Errorf("payload %+v", got)
	}
}

func TestPostmarkErrors(t *testing.T) {
	cases := []struct {
		status    int
		body      string
		permanent bool
	}{
		{422, `{"ErrorCode":406,"Message":"You tried to send to a recipient that has been marked as inactive."}`, true},
		{401, `{"ErrorCode":10,"Message":"No Account or Server API tokens were supplied"}`, true},
		{429, `{"ErrorCode":429,"Message":"Rate limit exceeded"}`, false},
		{503, ``, false},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		}))
		pm := &Postmark{Token: "t", From: "a@example.com", BaseURL: srv.URL, Client: srv.Client()}
		_, err := pm.Send(context.Background(), Message{To: "b@example.com", Body: "x"})
		srv.Close()
		if err == nil || IsPermanent(err) != c.permanent {
			t.Errorf("HTTP %d: err=%v permanent=%v want %v", c.status, err, IsPermanent(err), c.permanent)
		}
	}
}

func TestNormalizeEmail(t *testing.T) {
	for in, want := range map[string]string{
		"a@example.com":                  "a@example.com",
		"First.Last+tag@Sub.Example.org": "first.last+tag@sub.example.org",
		"x_y%z@a-b.co":                   "x_y%z@a-b.co",
	} {
		if got, err := NormalizeEmail(in); err != nil || got != want {
			t.Errorf("%q: got %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"", "nope", "A <a@example.com>", "<a@example.com>", "a@example.com; rm -rf /", "$(x)@example.com",
		"a*@example.com", "a?@example.com", "a!-1@example.com", "{a,b}@example.com", "~a@example.com",
		"bob\u202e@example.com", "bob\u200b@example.com", "bob@\u0435xample.com", "a..b@example.com",
		"a@localhost", "a@-example.com", ".a@example.com",
	} {
		if _, err := NormalizeEmail(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestTelegramGetUpdates(t *testing.T) {
	var got map[string]any
	var path string
	status, body := 200, `{"ok":true,"result":[{"update_id":7,"message":{"date":1800000000,"text":"/share site","from":{"id":42,"first_name":"Sara","last_name":"L"},"chat":{"id":42,"type":"private"}}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	defer srv.Close()
	tg := &Telegram{Token: "123:ABC", BaseURL: srv.URL, Client: srv.Client()}
	ups, err := tg.GetUpdates(context.Background(), 5, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/bot123:ABC/getUpdates" || got["offset"] != 5.0 || got["timeout"] != 10.0 {
		t.Fatal(path, got)
	}
	m := ups[0].Message
	if len(ups) != 1 || ups[0].UpdateID != 7 || m.Text != "/share site" || m.From.ID != 42 || m.From.FirstName != "Sara" || m.From.LastName != "L" || m.Chat.ID != 42 || m.Chat.Type != "private" {
		t.Fatalf("%+v", ups)
	}
	status, body = 409, `{"ok":false,"error_code":409,"description":"Conflict: terminated by other getUpdates request"}`
	if _, err := tg.GetUpdates(context.Background(), 0, 0); err == nil || !strings.Contains(err.Error(), "Conflict") || strings.Contains(err.Error(), "ABC") {
		t.Fatal(err)
	}
}

func TestTelegramBotCalls(t *testing.T) {
	type call struct {
		path string
		body string
	}
	var calls []call
	result := `{"message_id":1}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, call{strings.TrimPrefix(r.URL.Path, "/bot1:T/"), string(b)})
		if strings.HasSuffix(r.URL.Path, "/answerCallbackQuery") && strings.Contains(string(b), "old") {
			w.WriteHeader(400)
			io.WriteString(w, `{"ok":false,"description":"Bad Request: query is too old"}`)
			return
		}
		io.WriteString(w, `{"ok":true,"result":`+result+`}`)
	}))
	defer srv.Close()
	tg := &Telegram{Token: "1:T", BaseURL: srv.URL, Client: srv.Client()}
	ctx := context.Background()

	if _, err := tg.Send(ctx, Message{To: "5", Body: "b", Buttons: [][]Button{{{Text: "Share a", Data: "pa"}, {Text: "Open", URL: "https://x/"}}}}); err != nil {
		t.Fatal(err)
	}
	result = `true`
	if err := tg.Reply(ctx, TelegramReply{ChatID: 5, Text: "q", ReplyTo: 9, Buttons: [][]Button{{{Text: "7 days", Data: "d7"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := tg.Reply(ctx, TelegramReply{ChatID: 5, Text: "done", Edit: 9, ReplyTo: 3}); err != nil {
		t.Fatal(err)
	}
	if err := tg.AnswerCallback(ctx, "q1", ""); err != nil {
		t.Fatal(err)
	}
	if err := tg.AnswerCallback(ctx, "old", ""); err == nil || !strings.Contains(err.Error(), "too old") || strings.Contains(err.Error(), "1:T") {
		t.Fatal(err)
	}
	if err := tg.SetCommands(ctx, 5, []BotCommand{{Command: "share", Description: "Share"}}); err != nil {
		t.Fatal(err)
	}
	n := len(calls)
	if err := tg.Typing(ctx, 5); err != nil || calls[n].path != "sendChatAction" || calls[n].body != `{"action":"typing","chat_id":5}` {
		t.Fatal(err, calls[n:])
	}
	calls = calls[:n]
	result = `[{"update_id":3,"callback_query":{"id":"q2","from":{"id":5},"data":"d7",
		"message":{"message_id":9,"date":1,"text":"see link","chat":{"id":5,"type":"private"},
		"entities":[{"type":"text_link","offset":4,"length":4,"url":"https://p/a/"}]}}}]`
	u, err := tg.GetUpdates(ctx, 3, time.Second)
	if err != nil || len(u) != 1 || u[0].CallbackQuery == nil || u[0].CallbackQuery.Data != "d7" || u[0].CallbackQuery.From.ID != 5 {
		t.Fatal(u, err)
	}
	if text, urls := u[0].CallbackQuery.Message.Links(); text != "see link" || len(urls) != 1 || urls[0] != "https://p/a/" {
		t.Fatal(text, urls)
	}

	want := []call{
		{"sendMessage", `{"chat_id":"5","disable_web_page_preview":true,"reply_markup":{"inline_keyboard":[[{"callback_data":"pa","text":"Share a"},{"text":"Open","url":"https://x/"}]]},"text":"b"}`},
		{"sendMessage", `{"chat_id":5,"disable_web_page_preview":true,"reply_markup":{"inline_keyboard":[[{"callback_data":"d7","text":"7 days"}]]},"reply_parameters":{"allow_sending_without_reply":true,"message_id":9},"text":"q"}`},
		// An edit always sends a keyboard, so an edit without buttons drops the old ones.
		{"editMessageText", `{"chat_id":5,"disable_web_page_preview":true,"message_id":9,"reply_markup":{"inline_keyboard":[]},"text":"done"}`},
		{"answerCallbackQuery", `{"callback_query_id":"q1"}`},
		{"answerCallbackQuery", `{"callback_query_id":"old"}`},
		{"setMyCommands", `{"commands":[{"command":"share","description":"Share"}],"scope":{"chat_id":5,"type":"chat"}}`},
		{"getUpdates", `{"allowed_updates":["message","callback_query"],"offset":3,"timeout":1}`},
	}
	if len(calls) != len(want) {
		t.Fatal(calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("call %d:\n got %v\nwant %v", i, calls[i], want[i])
		}
	}
}

// A 400 for a message with buttons is retried once without them.
func TestTelegramSendDropsRejectedButtons(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if strings.Contains(string(b), "reply_markup") {
			w.WriteHeader(400)
			io.WriteString(w, `{"ok":false,"description":"Bad Request: BUTTON_DATA_INVALID"}`)
			return
		}
		io.WriteString(w, `{"ok":true,"result":{"message_id":7}}`)
	}))
	defer srv.Close()
	tg := &Telegram{Token: "1:T", BaseURL: srv.URL, Client: srv.Client()}
	id, err := tg.Send(context.Background(), Message{To: "5", Body: "b", Buttons: [][]Button{{{Text: "x", Data: "y"}}}})
	if err != nil || id != "7" || len(bodies) != 2 {
		t.Fatal(id, err, bodies)
	}
	// Without buttons, a 400 stays permanent and is not retried.
	bodies = nil
	srvErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodies = append(bodies, "x")
		w.WriteHeader(400)
		io.WriteString(w, `{"ok":false,"description":"Bad Request: chat not found"}`)
	}))
	defer srvErr.Close()
	tg.BaseURL = srvErr.URL
	if _, err := tg.Send(context.Background(), Message{To: "5", Body: "b"}); !IsPermanent(err) || len(bodies) != 1 {
		t.Fatal(err, bodies)
	}
}

// A 5xx or 429 for a message with buttons is retried by the outbox as it
// is, not resent without the buttons.
func TestTelegramSendKeepsButtonsOnTransientErrors(t *testing.T) {
	for _, code := range []int{429, 502} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(code)
			io.WriteString(w, `{"ok":false,"description":"busy","parameters":{"retry_after":3}}`)
		}))
		tg := &Telegram{Token: "1:T", BaseURL: srv.URL, Client: srv.Client()}
		_, err := tg.Send(context.Background(), Message{To: "5", Body: "b", Buttons: [][]Button{{{Text: "x", Data: "y"}}}})
		srv.Close()
		if err == nil || IsPermanent(err) || calls != 1 {
			t.Fatal(code, err, calls)
		}
	}
}

func TestTelegramCallTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release) // before Close, which waits for the handler
	tg := &Telegram{Token: "secret-token", BaseURL: srv.URL, Client: &http.Client{Timeout: 50 * time.Millisecond}}
	err := tg.Reply(context.Background(), TelegramReply{ChatID: 5, Text: "x"})
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "secret-token") {
		t.Fatal(err)
	}
}

func TestTelegramCodeMessages(t *testing.T) {
	var paths []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		paths, bodies = append(paths, r.URL.Path), append(bodies, b)
		switch r.URL.Path {
		case "/bot1:x/getMe":
			io.WriteString(w, `{"ok":true,"result":{"id":1,"username":"some_bot"}}`)
		case "/bot1:x/sendMessage":
			io.WriteString(w, `{"ok":true,"result":{"message_id":42}}`)
		default:
			io.WriteString(w, `{"ok":true,"result":true}`)
		}
	}))
	defer srv.Close()
	tg := NewTelegram("1:x")
	tg.BaseURL = srv.URL
	if n, err := tg.Username(t.Context()); err != nil || n != "some_bot" {
		t.Fatal(n, err)
	}
	if id, err := tg.SendCode(t.Context(), 7, "1234"); err != nil || id != 42 {
		t.Fatal(id, err)
	}
	if err := tg.DeleteMessage(t.Context(), 7, 42); err != nil {
		t.Fatal(err)
	}
	if bodies[1]["protect_content"] != true || bodies[1]["chat_id"] != 7.0 {
		t.Fatal(bodies[1])
	}
	if paths[2] != "/bot1:x/deleteMessage" || bodies[2]["message_id"] != 42.0 {
		t.Fatal(paths, bodies)
	}
}
