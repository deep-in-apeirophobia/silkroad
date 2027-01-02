package server

import (
	"strings"
	"testing"

	"agent-platform/gateway/internal/store"
)

// The inbox and the PDS links share the bot. A link is for the person it was made
// for and is no way into the inbox, and the inbox does not swallow it.
func TestPDSLinkWithInbox(t *testing.T) {
	e := newInboxEnv(t)
	bot := &fakePDSBot{fakeBot: e.bot}
	e.srv.cfg.PDSLogin = PDSLoginConfig{Identity: "pds", Bot: bot}
	link := func(handle string, id int64) string {
		t.Helper()
		r := e.do("POST", "/v1/pds/users", e.adminKey, map[string]any{"handle": handle, "telegram_user_id": id})
		_, token, ok := strings.Cut(r.str("link"), "?start=")
		if r.code != 201 || !ok {
			t.Fatal(r.raw)
		}
		return "/start " + token
	}
	known := func(id int64) bool { _, err := e.st.InboxPersonByTelegram(t.Context(), id); return err == nil }

	// Someone the inbox does not know.
	start := link("omar.pds.example.com", omar)
	if _, got := e.write(4242, start, 0); !strings.Contains(got, "another Telegram account") {
		t.Fatal(got)
	}
	if _, got := e.write(omar, start, 0); !strings.Contains(got, "Linked.") {
		t.Fatal(got)
	}
	// Used up, or made up: no answer, and the owner is not asked.
	for _, text := range []string{start, start + " ", "/start " + strings.Repeat("a", len(start)-len("/start "))} {
		for _, from := range []int64{omar, 4242} {
			if _, got := e.write(from, text, 0); got != "" {
				t.Fatal(got)
			}
		}
	}
	if known(omar) || known(4242) || len(e.outbox()) != 0 {
		t.Fatal("a link opened the way to the inbox")
	}
	// Being linked gives nothing else.
	for _, text := range []string{"hello", "/new x", "/apps", "/allow 4242", "/people", "/share x"} {
		if _, got := e.write(omar, text, 0); got != "" {
			t.Fatal(text, got)
		}
	}
	e.idle()
	// /start alone still asks.
	if e.write(omar, "/start", 0); !known(omar) {
		t.Fatal("no request")
	}

	// Someone allowed links their account, and it is not a message to the agent.
	e.allow(sara, "Sara")
	if _, got := e.write(sara, link("sara.pds.example.com", sara), 0); !strings.Contains(got, "Linked.") {
		t.Fatal(got)
	}
	e.idle()
	if p, _ := e.st.InboxPersonByTelegram(t.Context(), sara); p.Status != store.PersonAllowed {
		t.Fatal(p)
	}
}
