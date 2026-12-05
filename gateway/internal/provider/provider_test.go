package provider

import (
	"context"
	"encoding/json"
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

func TestTelegramValidateAddress(t *testing.T) {
	tg := NewTelegram("x")
	for _, ok := range []string{"123", "-1001234567890", "@my_channel"} {
		if err := tg.ValidateAddress(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "abc", "12 3", "@ab", "1;rm -rf"} {
		if err := tg.ValidateAddress(bad); err == nil {
			t.Errorf("%q accepted", bad)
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
	id, err := pm.Send(context.Background(), Message{To: "owner@example.com", Subject: "Hi", Body: "text"})
	if err != nil {
		t.Fatal(err)
	}
	if id != "b7bc2f4a-e38e-4336-af7d-e6c392c2f817" {
		t.Errorf("id %q", id)
	}
	want := postmarkRequest{From: "Agents <agents@example.com>", To: "owner@example.com", Subject: "Hi", TextBody: "text", MessageStream: "outbound"}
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

func TestValidateEmail(t *testing.T) {
	for _, ok := range []string{"a@example.com", "first.last+tag@sub.example.org"} {
		if err := ValidateEmail(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "nope", "A <a@example.com>", "<a@example.com>", "a@example.com; rm -rf /", "$(x)@example.com"} {
		if err := ValidateEmail(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
