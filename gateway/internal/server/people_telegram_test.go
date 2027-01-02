package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/bluesky"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

const bobHandle = "bob.example.com"

type fakeBluesky struct {
	dids map[string]string // by handle
	err  error
}

func (f *fakeBluesky) ResolveHandle(_ context.Context, handle string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if did := f.dids[handle]; did != "" {
		return did, nil
	}
	return "", bluesky.ErrNotFound
}

func (f *fakeBluesky) Handles(_ context.Context, dids []string) (map[string]string, error) {
	out := map[string]string{}
	for h, did := range f.dids {
		for _, d := range dids {
			if d == did && f.err == nil {
				out[did] = h
			}
		}
	}
	return out, f.err
}

func newPeopleEnv(t *testing.T) (*inboxEnv, *fakeBluesky) {
	e := newInboxEnv(t)
	f := &fakeBluesky{dids: map[string]string{bobHandle: "did:plc:" + bobDID, "web.example.com": "did:web:web.example.com"}}
	e.srv.cfg.Bluesky = f
	return e, f
}

func (e *inboxEnv) status(id int64) string {
	p, err := e.st.InboxPersonByTelegram(e.t.Context(), id)
	if err != nil {
		return ""
	}
	return p.Status
}

func (e *inboxEnv) list() string {
	users, err := e.st.ShareUsers(e.t.Context(), 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, u := range users {
		out = append(out, fmt.Sprintf("%s=%d", u.Subject, u.TelegramID))
	}
	return strings.Join(out, " ")
}

// say sends text as the owner and returns the one reply.
func (e *inboxEnv) say(text string) provider.TelegramReply {
	e.t.Helper()
	before := len(e.bot.all())
	e.write(tgOwner, text, 0)
	got := e.bot.all()[before:]
	if len(got) != 1 {
		e.t.Fatalf("%q: want one reply, got %v", text, got)
	}
	return got[0]
}

// pressed presses the button labelled label under r, as the owner.
func (e *inboxEnv) pressed(r provider.TelegramReply, label string) provider.TelegramReply {
	e.t.Helper()
	for _, row := range r.Buttons {
		for _, b := range row {
			if b.Text == label {
				e.tap(tgOwner, b.Data)
				all := e.bot.all()
				return all[len(all)-1]
			}
		}
	}
	e.t.Fatalf("no button %q in %v", label, r)
	return r
}

func (e *inboxEnv) pick(from int64, request int32, users ...provider.SharedUser) provider.TelegramReply {
	e.t.Helper()
	u := e.update(from, "", 0)
	u.Message.UsersShared = &provider.UsersShared{RequestID: request, Users: users}
	before := len(e.bot.all())
	e.handle(u)
	got := e.bot.all()[before:]
	if len(got) == 0 {
		return provider.TelegramReply{}
	}
	return got[0]
}

func TestAllowFromTelegram(t *testing.T) {
	e, _ := newPeopleEnv(t)
	r := e.say("/allow")
	if r.RequestUsers == nil || r.RequestUsers.Max != 10 || len(r.Buttons) != 0 {
		t.Fatal(r)
	}
	id := r.RequestUsers.ID
	got := e.pick(tgOwner, id, provider.SharedUser{ID: sara, FirstName: "Sara", LastName: "S"}, provider.SharedUser{ID: omar, FirstName: "Omar"})
	if !got.RemoveKeyboard || !strings.Contains(got.Text, "Added Sara S (1001)") || !strings.Contains(got.Text, "Omar (1002)") || !strings.Contains(got.Text, "press Start") {
		t.Fatal(got)
	}
	if e.list() != "telegram:1001=1001 telegram:1002=1002" || e.status(sara) != store.PersonAllowed || e.status(omar) != store.PersonAllowed {
		t.Fatal(e.list())
	}
	// The welcome says who answers and who can read along.
	if m := e.outbox(); len(m) != 2 || !strings.Contains(m[0].Body, "owner can read") {
		t.Fatal(m)
	}
	// They can write at once.
	e.write(sara, "hello", 0)
	e.claim("run")

	// One press, one answer, and only to a button the bot showed lately.
	if got := e.pick(tgOwner, id, provider.SharedUser{ID: 1003}); !strings.Contains(got.Text, "expired") {
		t.Fatal(got)
	}
	r = e.say("/allow")
	e.clock = e.clock.Add(pickTTL + time.Second)
	if got := e.pick(tgOwner, r.RequestUsers.ID, provider.SharedUser{ID: 1003}); !strings.Contains(got.Text, "expired") {
		t.Fatal(got)
	}
	if e.status(1003) != "" {
		t.Fatal("added through an expired button")
	}

	// By ID, with and without a name.
	if r := e.say("/allow 1003 Nora N"); !strings.Contains(r.Text, "Added Nora N (1003)") {
		t.Fatal(r)
	}
	if r := e.say("/allow telegram:1003"); r.Text != "Nora N (1003) is already on the list." {
		t.Fatal(r)
	}
	if r := e.say("/allow 1004"); !strings.Contains(r.Text, "(1004)") || e.status(1004) != store.PersonAllowed {
		t.Fatal(r)
	}
	if r := e.say("/allow me Atrin"); !strings.Contains(r.Text, "Added you") || e.status(tgOwner) != store.PersonAllowed {
		t.Fatal(r)
	}
	// The owner's commands stay commands.
	if r := e.say("/allow @someone"); !strings.Contains(r.Text, "@username") {
		t.Fatal(r)
	}
	for _, bad := range []string{"-5", "0", "+4917012345", "nodots", "99999999999999999999"} {
		if r := e.say("/allow " + bad); !strings.Contains(r.Text, "neither") {
			t.Fatal(bad, r)
		}
	}
}

func TestAllowSomeoneIgnoredOrRemoved(t *testing.T) {
	e, _ := newPeopleEnv(t)
	e.write(sara, "/start", 0)
	e.press(buttonData(provider.TelegramReply{Buttons: e.outbox()[0].Buttons})[1], "")
	if e.status(sara) != store.PersonIgnored {
		t.Fatal(e.status(sara))
	}
	e.say("/allow 1001")
	if e.status(sara) != store.PersonAllowed {
		t.Fatal(e.status(sara))
	}
	e.pressed(e.pressed(e.say("/people"), "Remove (no name) (1001)"), "Remove")
	if e.status(sara) != store.PersonDenied || e.list() != "" {
		t.Fatal(e.status(sara), e.list())
	}
	e.say("/allow 1001")
	if e.status(sara) != store.PersonAllowed || e.list() != "telegram:1001=1001" {
		t.Fatal(e.status(sara), e.list())
	}
}

func TestAllowBluesky(t *testing.T) {
	e, f := newPeopleEnv(t)
	bob := "bluesky:did:plc:" + bobDID
	r := e.say("/allow @Bob.Example.com Bobby")
	if r.RequestUsers == nil || r.RequestUsers.Max != 1 || !strings.Contains(r.Text, bobHandle+" (did:plc:"+bobDID+")") || e.list() != bob+"=0" {
		t.Fatal(r, e.list())
	}
	if p := e.say("/people"); !strings.Contains(p.Text, bobHandle+" - no Telegram account") {
		t.Fatal(p)
	}
	got := e.pick(tgOwner, r.RequestUsers.ID, provider.SharedUser{ID: omar, FirstName: "Robert"})
	if !got.RemoveKeyboard || !strings.Contains(got.Text, "Bobby (1002)") || e.list() != bob+"=1002" || e.status(omar) != store.PersonAllowed {
		t.Fatal(got, e.list())
	}
	// Again by handle: the account stays, and the DID is what is stored.
	f.dids["new.example.com"] = "did:plc:" + bobDID
	delete(f.dids, bobHandle)
	if r := e.say("/allow new.example.com"); r.RequestUsers != nil || e.list() != bob+"=1002" {
		t.Fatal(r, e.list())
	}
	// Another account takes over from the old one.
	e.say("/allow did:plc:" + bobDID + " 1003")
	if e.list() != bob+"=1003" || e.status(omar) != store.PersonDenied || e.status(1003) != store.PersonAllowed {
		t.Fatal(e.list())
	}
	// The owner's two accounts are one person.
	e.say("/allow me Atrin")
	e.say("/allow new.example.com me")
	if e.list() != bob+"=555 telegram:555=555" || e.status(1003) != store.PersonDenied {
		t.Fatal(e.list())
	}
	p := e.say("/people")
	if !strings.Contains(p.Text, "Atrin (555), Bluesky new.example.com") || len(p.Buttons) != 2 || len(p.Buttons[1]) != 1 {
		t.Fatal(p)
	}

	for handle, want := range map[string]string{"gone.example.com": "no Bluesky account", "web.example.com": "Only did:plc"} {
		if r := e.say("/allow " + handle); !strings.Contains(r.Text, want) {
			t.Fatal(r)
		}
	}
	f.err = errors.New("down")
	before := e.list()
	if r := e.say("/allow other.example.com"); !strings.Contains(r.Text, "Nobody was added") || e.list() != before {
		t.Fatal(r)
	}
	if r := e.say("/people"); !strings.Contains(r.Text, "did:plc:"+bobDID) {
		t.Fatal(r)
	}
}

func TestPeopleButtons(t *testing.T) {
	e, _ := newPeopleEnv(t)
	r := e.say("/people")
	if !strings.Contains(r.Text, "Nobody") || len(r.Buttons) != 1 || len(r.Buttons[0]) != 2 {
		t.Fatal(r)
	}
	if r := e.pressed(r, "Add someone"); r.RequestUsers == nil || r.Edit != 0 {
		t.Fatal(r)
	}
	if r := e.pressed(r, "Add me"); e.status(tgOwner) != store.PersonAllowed || !strings.Contains(r.Text, "Added you") || len(r.Buttons) != 2 || len(r.Buttons[1]) != 1 {
		t.Fatal(r)
	}

	// Removing someone listed twice closes everything, apps included.
	e.allow(sara, "Sara")
	e.say("/allow " + bobHandle + " 1001")
	e.write(sara, "/new Notes", 0)
	job := e.claim("run")
	page := job.Conversation.ID + "-notes"
	e.must(200, e.publish(runnerTok, page, makeTarGz(t, file("index.html", "x")), ""))
	e.must(200, e.do("POST", "/v1/inbox/conversations/"+job.Conversation.ID+"/shares", runnerTok, map[string]any{"page": page, "app": "notes"}))
	r = e.say("/people")
	label := "Remove " + excerpt("Sara (1001), Bluesky "+bobHandle, inboxButtonText)
	ask := e.pressed(r, label)
	if !strings.Contains(ask.Text, "(1) go offline") || ask.Edit == 0 || e.status(sara) != store.PersonAllowed {
		t.Fatal(ask)
	}
	if kept := e.pressed(ask, "Keep"); !strings.Contains(kept.Text, "Sara") || e.status(sara) != store.PersonAllowed {
		t.Fatal(kept)
	}
	done := e.pressed(ask, "Remove")
	if !strings.Contains(done.Text, "Removed Sara") || e.status(sara) != store.PersonDenied || e.list() != "telegram:555=555" || len(e.shares()) != 0 {
		t.Fatal(done, e.list(), e.shares())
	}
	e.must(409, e.call(job, "complete", map[string]any{"reply": "late"}))
	// A second press finds nobody.
	if again := e.pressed(ask, "Remove"); !strings.Contains(again.Text, "not on the list any more") {
		t.Fatal(again)
	}
}

// Without storage their apps cannot be taken down, but the inbox closes at once.
func TestPeopleRemoveWithoutStorage(t *testing.T) {
	e, _ := newPeopleEnv(t)
	e.allow(sara, "Sara")
	e.say("/allow " + bobHandle + " 1001")
	e.write(sara, "/new Notes", 0)
	job := e.claim("run")
	page := job.Conversation.ID + "-notes"
	e.must(200, e.publish(runnerTok, page, makeTarGz(t, file("index.html", "x")), ""))
	e.must(200, e.do("POST", "/v1/inbox/conversations/"+job.Conversation.ID+"/shares", runnerTok, map[string]any{"page": page, "app": "notes"}))
	pages := e.srv.cfg.Pages
	e.srv.cfg.Pages = nil
	e.tap(tgOwner, "k1001:1001")
	all := e.bot.all()
	if r := all[len(all)-1]; !strings.Contains(r.Text, "can no longer write") || e.status(sara) != store.PersonDenied || e.list() == "" {
		t.Fatal(r, e.status(sara))
	}
	e.srv.cfg.Pages = pages
	e.pressed(all[len(all)-1], "Remove")
	if e.list() != "" || len(e.shares()) != 0 {
		t.Fatal(e.list())
	}
}

// Nobody but the owner, in their private chat, can see or change the list.
func TestPeopleOwnerOnly(t *testing.T) {
	e, _ := newPeopleEnv(t)
	e.allow(sara, "Sara")
	r := e.say("/allow")
	before := e.list()
	for _, from := range []int64{sara, 4242} {
		e.write(from, "/allow 4242", 0)
		e.write(from, "/people", 0)
		e.pick(from, r.RequestUsers.ID, provider.SharedUser{ID: 4242})
		for _, data := range []string{"l", "A", "m", "q1001", "k1001:1001"} {
			if got := e.tap(from, data); got != "" {
				t.Fatal(from, data, got)
			}
		}
	}
	// The owner's own press in a group.
	g := tgMessage("/allow 4242", tgOwner, -100, "supergroup", e.clock)
	before2 := len(e.bot.all())
	if err := e.srv.handleTelegramUpdate(t.Context(), e.bot, g); err != nil || len(e.bot.all()) != before2 {
		t.Fatal(err, e.bot.all()[before2:])
	}
	if e.list() != before || e.status(4242) != "" {
		t.Fatal(e.list())
	}
	for _, m := range e.bot.all() {
		if m.ChatID != 0 && m.ChatID != tgOwner && strings.Contains(m.Text, "may use the bot") {
			t.Fatal(m)
		}
	}
	// The picker still works for the owner.
	if got := e.pick(tgOwner, r.RequestUsers.ID, provider.SharedUser{ID: omar, FirstName: "Omar"}); !strings.Contains(got.Text, "Added Omar") {
		t.Fatal(got)
	}
}

// Someone else's words, sent on by the owner, are not the owner's command.
func TestForwardedCommand(t *testing.T) {
	e, _ := newPeopleEnv(t)
	for _, allowed := range []bool{false, true} {
		if allowed {
			e.say("/allow me")
		}
		before := e.list()
		for _, via := range []bool{false, true} {
			u := e.update(tgOwner, "/allow 4242 Support", 0)
			if via {
				u.Message.ViaBot = &struct{}{}
			} else {
				u.Message.ForwardOrigin = &struct{}{}
			}
			got := e.handle(u)
			if e.list() != before || e.status(4242) != "" || (!allowed && !strings.Contains(got, "forwarded")) || strings.Contains(got, "Added") {
				t.Fatal(got, e.list())
			}
		}
	}
}

// An old question removes only whom it named.
func TestPeopleOldQuestion(t *testing.T) {
	e, _ := newPeopleEnv(t)
	e.say("/allow " + bobHandle + " 1002 Omar")
	ask := e.pressed(e.say("/people"), "Remove "+excerpt("Omar (1002), Bluesky "+bobHandle, inboxButtonText))
	e.say("/allow me")
	e.say("/allow " + bobHandle + " me")
	before := e.list()
	again := e.pressed(ask, "Remove")
	if !strings.Contains(again.Text, "has changed") || !strings.Contains(again.Text, "(555)") || e.list() != before || e.status(tgOwner) != store.PersonAllowed {
		t.Fatal(again, e.list())
	}
	if e.pressed(again, "Remove"); e.list() != "" {
		t.Fatal(e.list())
	}
}

func TestAllowNames(t *testing.T) {
	e, _ := newPeopleEnv(t)
	e.say("/allow " + bobHandle + " 1002 Bob")
	before := e.list()
	for _, text := range []string{bobHandle + " @alice", bobHandle + " +4917012345", "1003 1004 1005", "1003 @alice", bobHandle + " 1003 1004"} {
		if r := e.say("/allow " + text); !strings.Contains(r.Text, "changed nothing") || e.list() != before {
			t.Fatal(text, r, e.list())
		}
	}
	name := func(id int64) string { p, _ := e.st.InboxPersonByTelegram(t.Context(), id); return p.Name }
	pick := func(id int64, first string) {
		t.Helper()
		e.pick(tgOwner, e.say("/allow").RequestUsers.ID, provider.SharedUser{ID: id, FirstName: first})
	}
	// What the owner typed stays; a placeholder does not.
	e.say("/allow 1001 Sara from work")
	e.say("/allow 1003")
	pick(1001, "xX_S_Xx")
	pick(1002, "B0b")
	pick(1003, "Nora")
	if name(1001) != "Sara from work" || name(1002) != "Bob" || name(1003) != "Nora" {
		t.Fatal(name(1001), name(1002), name(1003))
	}
	e.say("/allow 1003 Nora N")
	if name(1003) != "Nora N" {
		t.Fatal(name(1003))
	}
}

// Settling a Bluesky user's account closes the picker that asked for it.
func TestAllowBlueskyAnsweredTwice(t *testing.T) {
	e, _ := newPeopleEnv(t)
	id := e.say("/allow " + bobHandle).RequestUsers.ID
	if r := e.say("/allow " + bobHandle + " 1002 Omar"); !r.RemoveKeyboard {
		t.Fatal(r)
	}
	if got := e.pick(tgOwner, id, provider.SharedUser{ID: 1003}); !strings.Contains(got.Text, "expired") || e.status(omar) != store.PersonAllowed {
		t.Fatal(got)
	}
	if r := e.say("/allow " + bobHandle + " 1003"); !strings.Contains(r.Text, "Omar (1002), can no longer write") {
		t.Fatal(r)
	}
}

func TestTypedName(t *testing.T) {
	for _, bad := range []string{"12345678O", "۱۲۳۴۵۶۷۸۹", "telegram:12x", "t.me/sara", "https://t.me/sara", "@sara", "+4912", "-5"} {
		if name, ok := typedName([]string{bad, "Smith"}); ok {
			t.Errorf("%s was taken as the name %q", bad, name)
		}
	}
	for _, good := range []string{"Sara", "سارا", "O'Neil", "J.R."} {
		if name, ok := typedName([]string{good, "3rd"}); !ok || name != good+" 3rd" {
			t.Errorf("%s: %q %v", good, name, ok)
		}
	}
}
