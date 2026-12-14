package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-platform/gateway/internal/provider"
)

func tgMessage(text string, from, chat int64, typ string, at time.Time) provider.TelegramUpdate {
	m := &provider.TelegramMessage{Date: at.Unix(), Text: text}
	m.From = &struct {
		ID int64 `json:"id"`
	}{from}
	m.Chat.ID, m.Chat.Type = chat, typ
	return provider.TelegramUpdate{Message: m}
}

func TestTelegramShareCommand(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.atrin.dev"
		c.ShareKey = strings.Repeat("x", 32)
	})
	agent := e.identity("builder", "agent")
	e.publish(agent, "site", makeTarGz(t, file("index.html", "report")), "")
	const owner = 555
	say := func(text string, from, chat int64, typ string) string {
		t.Helper()
		before := len(e.tg.messages())
		e.srv.handleTelegramUpdate(t.Context(), tgMessage(text, from, chat, typ, e.clock), owner)
		msgs := e.tg.messages()
		if len(msgs) == before {
			return ""
		}
		if len(msgs) != before+1 || msgs[before].To != "555" {
			t.Fatal(msgs)
		}
		return msgs[before].Body
	}

	// Strangers, groups the owner is in, and stale commands get nothing.
	for _, c := range []struct {
		from, chat int64
		typ        string
	}{{777, 777, "private"}, {owner, -100, "group"}, {owner, -100, "supergroup"}} {
		if got := say("/share site", c.from, c.chat, c.typ); got != "" {
			t.Fatal(c, got)
		}
	}
	e.srv.handleTelegramUpdate(t.Context(), tgMessage("/share site", owner, owner, "private", e.clock.Add(-time.Hour)), owner)
	if len(e.tg.messages()) != 0 {
		t.Fatal(e.tg.messages())
	}
	if l := e.do("GET", "/v1/shares", e.adminKey, nil); l.raw != "{\"shares\":[]}\n" {
		t.Fatal(l.raw)
	}

	for text, want := range map[string]string{
		"/help":              "/share <page> [days]",
		" \t ":               "/share <page> [days]",
		"/nope":              "Unknown command",
		"hello":              "Unknown command",
		"/share":             "Usage:",
		"/share site 31":     "Usage:",
		"/share site x":      "Usage:",
		"/share Site":        "not a page name",
		"/share missing":     `No page "missing"`,
		"/share site 1 more": "Usage:",
	} {
		if got := say(text, owner, owner, "private"); !strings.Contains(got, want) {
			t.Fatal(text, got)
		}
	}

	got := say("/share@ApBot site 2", owner, owner, "private")
	l := e.do("GET", "/v1/shares", e.adminKey, nil)
	shares := l.body["shares"].([]any)
	if len(shares) != 1 {
		t.Fatal(l.raw)
	}
	v := shares[0].(map[string]any)
	if !strings.HasPrefix(got, v["url"].(string)+"\n") || !strings.Contains(got, "ap share revoke "+v["id"].(string)) ||
		!strings.HasPrefix(v["url"].(string), "https://share.atrin.dev/"+v["id"].(string)+".") || v["expires_at"] != rfc3339(e.clock.Add(48*time.Hour)) {
		t.Fatal(got, l.raw)
	}
}

type fakeUpdates struct {
	mu      sync.Mutex
	offsets []int64
	batches [][]provider.TelegramUpdate
	cancel  context.CancelFunc
}

func (f *fakeUpdates) GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]provider.TelegramUpdate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offsets = append(f.offsets, offset)
	if len(f.batches) == 0 {
		f.cancel()
		return nil, ctx.Err()
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	if b == nil {
		return nil, errors.New("conflict")
	}
	return b, nil
}

func TestTelegramPollingConfirmsUpdates(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	help := func(id int64) provider.TelegramUpdate {
		u := tgMessage("/help", 555, 555, "private", e.clock)
		u.UpdateID = id
		return u
	}
	bot := &fakeUpdates{cancel: cancel, batches: [][]provider.TelegramUpdate{{help(10), help(11)}, nil, {help(12)}}}
	e.srv.RunTelegramCommands(ctx, bot, 555)
	if got := bot.offsets; len(got) != 4 || got[0] != 0 || got[1] != 12 || got[2] != 12 || got[3] != 13 {
		t.Fatal(got)
	}
	if n := len(e.tg.messages()); n != 3 {
		t.Fatal(n)
	}
}
