package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

func newMobileEnv(t *testing.T) *inboxEnv {
	e := newInboxEnv(t)
	e.srv.cfg.InboxT3URL = "https://t3.example.com"
	return e
}

// access asks for a pair or unpair job, as the runner does all the time.
func (e *inboxEnv) access() (claimed, bool) {
	e.t.Helper()
	r := e.do("POST", "/v1/inbox/access/claim", runnerTok, map[string]string{"runner": "env1"})
	if r.code == 204 {
		return claimed{}, false
	}
	e.must(200, r)
	c := claimed{raw: r.raw}
	if err := json.Unmarshal([]byte(r.raw), &c); err != nil {
		e.t.Fatal(err)
	}
	return c, true
}

func (e *inboxEnv) accessJob(kind string) claimed {
	e.t.Helper()
	c, ok := e.access()
	if !ok || c.Job.Kind != kind {
		e.t.Fatalf("want a %s job, got %v %s", kind, ok, c.raw)
	}
	return c
}

func (e *inboxEnv) code(v string) map[string]any {
	return map[string]any{"code": v, "expires_at": e.clock.Add(15 * time.Minute).Format(time.RFC3339Nano)}
}

// pair takes a person through /mobile.
func (e *inboxEnv) pair(id int64, code string) {
	e.t.Helper()
	e.access()
	if _, said := e.write(id, "/mobile", 0); !strings.Contains(said, "making a code") {
		e.t.Fatal(said)
	}
	e.must(204, e.call(e.accessJob("pair"), "access", e.code(code)))
}

func (e *inboxEnv) removeUser(id string) {
	e.t.Helper()
	e.must(204, e.do("DELETE", "/v1/share-users/telegram:"+id, e.adminKey, nil))
}

func TestInboxMobileOff(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	if got := e.tg.messages(); strings.Contains(got[0].Body, "mobile") || strings.Contains(got[0].Body, "Others who use") {
		t.Fatal(got)
	}
	// Then it is a message like any other.
	if _, said := e.write(sara, "/mobile", 0); said != "" {
		t.Fatal(said)
	}
	if c := e.claim("run"); c.texts() != "/mobile" {
		t.Fatal(c.raw)
	}
	for _, c := range e.bot.commands {
		if c.Command == "mobile" {
			t.Fatal("the menu offers /mobile")
		}
	}
	e.removeUser("1001")
	if c, ok := e.access(); ok {
		t.Fatal("nothing to sign out", c.raw)
	}
}

func TestInboxPairing(t *testing.T) {
	e := newMobileEnv(t)
	e.allow(sara, "Sara")
	if got := e.tg.messages(); !strings.Contains(got[0].Body, "/mobile") || !strings.Contains(got[0].Body, "Others who use this bot can read") {
		t.Fatal(got)
	}
	// A runner that does not ask for these jobs cannot make a code.
	e.clock = e.clock.Add(2 * time.Minute)
	e.tryClaim("env1")
	if _, said := e.write(sara, "/mobile", 0); !strings.Contains(said, "offline") {
		t.Fatal(said)
	}
	if c, ok := e.access(); ok {
		t.Fatal(c.raw)
	}

	if _, said := e.write(sara, "/mobile", 0); !strings.Contains(said, "making a code") {
		t.Fatal(said)
	}
	if _, said := e.write(sara, "/mobile", 0); !strings.Contains(said, "still working") {
		t.Fatal(said)
	}
	e.idle() // not for the queue that agents' turns can block
	c := e.accessJob("pair")
	if c.Person.Name != "Sara" || c.Job.Attempt != 1 || strings.Contains(c.raw, "1001") {
		t.Fatal(c.raw)
	}
	for _, body := range []map[string]any{e.code("not a code"), {"code": "ABCDEFGH2345"}, {}} {
		if r := e.call(c, "access", body); r.code != 400 {
			t.Fatal(body, r.raw)
		}
	}
	e.must(400, e.call(c, "complete", map[string]any{"reply": "x"}))
	sent := len(e.tg.messages())
	e.must(204, e.call(c, "access", e.code("ABCDEFGH2345")))
	got := e.tg.messages()[sent:]
	if len(got) != 1 || got[0].To != "1001" {
		t.Fatal(got)
	}
	for _, want := range []string{"Address: https://t3.example.com\n", "Code: ABCDEFGH2345\n", "next 15 minutes", "“Sara”", "Others who use this bot can read"} {
		if !strings.Contains(got[0].Body, want) {
			t.Errorf("no %q in %s", want, got[0].Body)
		}
	}
	// Once: a repeated call sends nothing.
	e.must(409, e.call(c, "access", e.code("ABCDEFGH2345")))
	if n := len(e.tg.messages()); n != sent+1 {
		t.Fatal(n)
	}
	if r := e.do("GET", "/v1/messages", e.adminKey, nil); strings.Contains(r.raw, "ABCDEFGH2345") {
		t.Fatal("the code was stored", r.raw)
	}
	for _, tok := range []string{e.adminKey, e.identity("builder", "agent")} {
		if r := e.do("POST", "/v1/inbox/access/claim", tok, map[string]string{"runner": "x"}); r.code != 403 {
			t.Fatal(r.raw)
		}
	}
	for range 9 {
		e.pair(sara, "ABCDEFGH2345")
	}
	if _, said := e.write(sara, "/mobile", 0); !strings.Contains(said, "too many") {
		t.Fatal(said)
	}
}

func TestInboxPairingFails(t *testing.T) {
	e := newMobileEnv(t)
	e.allow(sara, "Sara")
	e.access()
	e.write(sara, "/mobile", 0)
	for range 3 {
		e.must(204, e.call(e.accessJob("pair"), "fail", map[string]any{"error": "boom"}))
		e.clock = e.clock.Add(store.InboxRetryDelay)
	}
	got := e.outbox()
	if len(got) != 2 || got[0].To != "1001" || !strings.Contains(got[0].Body, "/mobile again") || got[1].To != "555" || !strings.Contains(got[1].Body, "boom") {
		t.Fatal(got)
	}
	if c, ok := e.access(); ok {
		t.Fatal(c.raw)
	}
}

func TestInboxUnpair(t *testing.T) {
	e := newMobileEnv(t)
	e.allow(sara, "Sara")
	e.allow(omar, "Omar")
	e.pair(sara, "ABCDEFGH2345")
	e.removeUser("1002") // never asked for a code
	if c, ok := e.access(); ok {
		t.Fatal(c.raw)
	}

	// Removed while another code is being made: that one is never sent.
	e.write(sara, "/mobile", 0)
	late := e.accessJob("pair")
	e.must(204, e.do("PUT", "/v1/inbox/pause", e.adminKey, nil))
	e.removeUser("1001")
	sent := len(e.tg.messages())
	e.must(409, e.call(late, "access", e.code("LATELATELATE")))
	if n := len(e.tg.messages()); n != sent {
		t.Fatal("a removed person was sent a code")
	}

	// Even while the inbox is paused, and for as long as it takes.
	var c claimed
	for i := range 5 {
		c = e.accessJob("unpair")
		if c.Job.Attempt != i+1 || c.Person.ID != late.Person.ID {
			t.Fatal(c.raw)
		}
		e.must(200, e.call(c, "heartbeat", nil))
		e.must(204, e.call(c, "fail", map[string]any{"error": "t3 is busy"}))
		e.clock = e.clock.Add(10 * time.Minute)
	}
	e.srv.WaitBackground()
	if len(e.tg.typing) != 0 {
		t.Error("showed typing to a removed person")
	}
	if got := e.outbox(); len(got) != 1 || got[0].To != "555" || !strings.Contains(got[0].Body, "inbox:"+c.Person.ID) || !strings.Contains(got[0].Body, "t3 is busy") {
		t.Fatal("want one message, to the owner", got)
	}

	// A lost runner does not end it, nor does the sweep.
	c = e.accessJob("unpair")
	e.clock = e.clock.Add(store.InboxRetention + time.Hour)
	e.srv.SweepInbox(t.Context())
	// Let in again meanwhile, she waits until the old devices are gone.
	e.allow(sara, "Sara")
	e.access()
	if _, said := e.write(sara, "/mobile", 0); !strings.Contains(said, "still working") {
		t.Fatal(said)
	}
	e.clock = e.clock.Add(store.InboxLease)
	c = e.accessJob("unpair")
	e.must(204, e.call(c, "access", nil))
	if c, ok := e.access(); ok {
		t.Fatal(c.raw)
	}
	e.pair(sara, "ABCDEFGH2345")
	if n := e.srv.mInboxJobs.Value("unpair", "done"); n != 1 {
		t.Fatal(n)
	}
}

// An access job in progress is not an agent at work.
func TestInboxPairingIsNotLoad(t *testing.T) {
	e := newMobileEnv(t)
	e.allow(sara, "Sara")
	e.access()
	e.write(sara, "/mobile", 0)
	e.accessJob("pair")
	e.clock = e.clock.Add(time.Minute)
	if _, said := e.write(sara, "hello", 0); strings.Contains(said, "busy") {
		t.Fatal(said)
	}
}

func TestInboxMobileMenu(t *testing.T) {
	e := newMobileEnv(t)
	e.allow(tgOwner, "Owner")
	e.write(tgOwner, "/threads", 0)
	names := func(cmds []provider.BotCommand) (out []string) {
		for _, c := range cmds {
			out = append(out, c.Command)
		}
		return out
	}
	if got := strings.Join(names(e.bot.commands), " "); !strings.HasPrefix(got, "new threads rename apps mobile inbox") {
		t.Fatal(got)
	}
	if got := strings.Join(names(inboxCommands), " "); got != "new threads rename apps help" {
		t.Fatal("the shared menu was changed:", got)
	}
}
