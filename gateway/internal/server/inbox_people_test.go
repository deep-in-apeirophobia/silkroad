package server

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// tapThread presses the button of /threads labelled label.
func (e *inboxEnv) tapThread(from int64, label string) string {
	e.t.Helper()
	e.write(from, "/threads", 0)
	all := e.bot.all()
	for _, row := range all[len(all)-1].Buttons {
		for _, b := range row {
			if b.Text == label {
				return e.tap(from, b.Data)
			}
		}
	}
	e.t.Fatalf("no button %q in %v", label, all[len(all)-1])
	return ""
}

func (e *inboxEnv) tap(from int64, data string) string {
	e.t.Helper()
	return e.handle(provider.TelegramUpdate{CallbackQuery: &provider.TelegramCallback{ID: "q", From: provider.TelegramUser{ID: from}, Data: data,
		Message: &provider.TelegramMessage{MessageID: 7, Chat: provider.TelegramChat{ID: from, Type: "private"}}}})
}

// runs answers the next job, which must need no classifier, and returns the title.
func (e *inboxEnv) runs(text string) string {
	e.t.Helper()
	c := e.claim("run")
	e.clock = e.clock.Add(time.Second)
	if c.texts() != text {
		e.t.Fatalf("answered %q, want %q", c.texts(), text)
	}
	e.must(202, e.call(c, "complete", map[string]any{"reply": "ok"}))
	e.outbox()
	return c.Conversation.Title
}

func TestInboxPinnedThread(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.allow(omar, "Omar")
	garlic, _ := e.write(sara, "Garlic", 0)
	e.runs("Garlic")
	// The first thread was not asked for, so the next message is sorted.
	e.write(sara, "second", 0)
	e.must(200, e.call(e.claim("route"), "route", map[string]any{"title": "Second"}))
	e.runs("second")

	e.write(sara, "/new Onions", 0)
	e.runs("Onions")
	e.write(sara, "more", 0)
	if got := e.runs("more"); got != "Onions" {
		t.Fatal(got)
	}
	// A reply goes to its own thread, once.
	e.write(sara, "about garlic", garlic)
	if got := e.runs("about garlic"); got != "Garlic" {
		t.Fatal(got)
	}
	e.write(sara, "onions again", 0)
	if got := e.runs("onions again"); got != "Onions" {
		t.Fatal(got)
	}

	if got := e.tapThread(sara, "Garlic"); !strings.Contains(got, "now in “Garlic”") {
		t.Fatal(got)
	}
	e.write(sara, "one", 0)
	if got := e.runs("one"); got != "Garlic" {
		t.Fatal(got)
	}
	if _, d := e.write(sara, "/rename  Garlic\nbed", 0); d != "“Garlic” is now “Garlic bed”." {
		t.Fatal(d)
	}
	if got := e.threads(sara); got != "• Garlic bed|Onions|Second|+ New thread|Sort by topic" {
		t.Fatal(got)
	}
	// The button works although messages came after the list.
	if got := e.tapThread(sara, "+ New thread"); !strings.Contains(got, "first message") {
		t.Fatal(got)
	}
	e.write(sara, "Leeks", 0)
	if got := e.runs("Leeks"); got != "Leeks" {
		t.Fatal(got)
	}
	e.write(sara, "leeks too", 0)
	if got := e.runs("leeks too"); got != "Leeks" {
		t.Fatal(got)
	}
	if got := e.tapThread(sara, "Sort by topic"); !strings.Contains(got, "sorted by topic again") {
		t.Fatal(got)
	}
	e.write(sara, "any", 0)
	e.claim("route")

	// Nobody can enter another person's thread, or use the buttons uninvited.
	p, _ := e.st.InboxPersonByTelegram(t.Context(), sara)
	convs, _ := e.st.OpenInboxConversations(t.Context(), p.ID, e.clock, 1)
	if got := e.tap(omar, "t"+convs[0].ID); !strings.Contains(got, "is gone") {
		t.Fatal(got)
	}
	if got := e.tap(4242, "tnew"); !strings.Contains(got, "no longer works") {
		t.Fatal(got)
	}
	if _, d := e.write(omar, "/rename x", 0); !strings.Contains(d, "no threads yet") {
		t.Fatal(d)
	}
}

// The owner's list and the inbox are one: whoever is on the first may use the
// second, however they got there.
func TestInboxOneList(t *testing.T) {
	e := newInboxEnv(t)
	allowed := func(id int64) bool {
		p, err := e.st.InboxPersonByTelegram(t.Context(), id)
		return err == nil && p.Status == store.PersonAllowed
	}
	subjects := func() string {
		users, _ := e.st.ShareUsers(t.Context(), 0)
		var out []string
		for _, u := range users {
			out = append(out, u.Subject)
		}
		return strings.Join(out, " ")
	}
	// The Allow button.
	e.write(sara, "/start", 0)
	e.press(buttonData(provider.TelegramReply{Buttons: e.outbox()[0].Buttons})[0], "")
	if !allowed(sara) || subjects() != "telegram:1001" {
		t.Fatal(subjects())
	}
	// A Bluesky user and their Telegram account.
	bob := "/v1/share-users/bluesky:did:plc:" + bobDID
	e.must(200, e.do("PUT", bob, e.adminKey, nil))
	if allowed(omar) {
		t.Fatal("allowed without a Telegram account")
	}
	e.outbox()
	e.must(200, e.do("PUT", bob+"?telegram_id=1002&name=Bob", e.adminKey, nil))
	if got := e.outbox(); !allowed(omar) || subjects() != "bluesky:did:plc:"+bobDID+" telegram:1001" || len(got) != 1 || got[0].To != "1002" {
		t.Fatal(subjects(), got)
	}
	// A second entry with the same account keeps the inbox open.
	e.must(200, e.do("PUT", "/v1/share-users/telegram:1002", e.adminKey, nil))
	if p, _ := e.st.InboxPersonByTelegram(t.Context(), omar); p.Name != "Bob" || len(e.outbox()) != 0 {
		t.Fatal(p)
	}
	if r := e.must(200, e.do("DELETE", "/v1/share-users/telegram:1002", e.adminKey, nil)); !strings.Contains(r.raw, "bluesky:did:plc:"+bobDID) {
		t.Fatal(r.raw)
	}
	if !allowed(omar) {
		t.Fatal("denied while still on the list")
	}
	// Another account takes over from the old one.
	e.must(200, e.do("PUT", bob+"?telegram_id=1003", e.adminKey, nil))
	if allowed(omar) || !allowed(1003) {
		t.Fatal("the old account can still write")
	}
	e.must(204, e.do("DELETE", bob, e.adminKey, nil))
	if allowed(1003) || subjects() != "telegram:1001" {
		t.Fatal(subjects())
	}
}

func TestInboxApps(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.allow(omar, "Omar")
	site := makeTarGz(t, file("index.html", "x"))
	share := func(conv, page string, body map[string]any) resp {
		body["page"] = page
		return e.do("POST", "/v1/inbox/conversations/"+conv+"/shares", runnerTok, body)
	}
	app := func(name string) map[string]any { return map[string]any{"app": name} }

	e.write(sara, "/new Notes", 0)
	job := e.claim("run")
	conv := job.Conversation.ID
	e.must(200, e.publish(runnerTok, conv+"-notes", site, ""))
	before := len(e.tg.messages())
	r := e.must(200, share(conv, conv+"-notes", app("notes")))
	if r.str("url") != "https://notes.1001.apps.example.com/" || r.str("expires_at") != "" {
		t.Fatal(r.raw)
	}
	told := e.tg.messages()[before:]
	if len(told) != 1 || told[0].To != "1001" || !strings.Contains(told[0].Body, "https://notes.1001.apps.example.com/") {
		t.Fatal(told)
	}
	// A new version from the same page moves the address without asking.
	e.must(200, e.publish(runnerTok, conv+"-notes", site, ""))
	e.must(200, share(conv, conv+"-notes", app("notes")))

	// From another thread it takes --replace.
	e.write(sara, "/new Again", 0)
	other := e.claim("run")
	page := other.Conversation.ID + "-notes"
	e.must(200, e.publish(runnerTok, page, site, ""))
	if r := e.must(409, share(other.Conversation.ID, page, app("notes"))); !strings.Contains(r.raw, "--replace") {
		t.Fatal(r.raw)
	}
	e.must(200, share(other.Conversation.ID, page, map[string]any{"app": "notes", "replace": true}))
	if s := e.shares(); len(s) != 1 || s[0]["page"] != page {
		t.Fatal(s)
	}

	for name, body := range map[string]map[string]any{
		"host name": app("a-"), "nested": app("a.b"), "ttl": {"app": "x", "ttl_days": 3},
		"replace a link": {"replace": true}, "long link": {"ttl_days": 8},
	} {
		if r := share(conv, conv+"-notes", body); r.code != 400 {
			t.Fatal(name, r.raw)
		}
	}
	// Only while that person is being answered; a link needs no answer in progress.
	e.must(202, e.call(job, "complete", map[string]any{"reply": "done"}))
	if r := e.must(403, share(conv, conv+"-notes", app("late"))); !strings.Contains(r.raw, "being answered") {
		t.Fatal(r.raw)
	}
	e.must(200, share(conv, conv+"-notes", map[string]any{}))

	// Both are the person's own to remove.
	e.outbox()
	e.write(sara, "/apps", 0)
	all := e.bot.all()
	list := all[len(all)-1]
	if len(buttonData(list)) != 2 || !strings.Contains(list.Text, "https://share.atrin.dev/") {
		t.Fatal(list)
	}
	if got := e.tap(omar, buttonData(list)[0]); !strings.Contains(got, "already gone") {
		t.Fatal(got)
	}
	for _, b := range buttonData(list) {
		if got := e.tap(sara, b); !strings.HasPrefix(got, "Removed") {
			t.Fatal(got)
		}
	}
	if s := e.shares(); len(s) != 0 {
		t.Fatal(s)
	}
	// Removing the person takes their apps down.
	e.must(200, share(other.Conversation.ID, page, app("notes")))
	e.must(204, e.do("DELETE", "/v1/share-users/telegram:1001", e.adminKey, nil))
	if s := e.shares(); len(s) != 0 {
		t.Fatal(s)
	}
	e.must(403, share(other.Conversation.ID, page, app("notes")))
}

// People are told why nothing happens, once.
func TestInboxDelayNotice(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.allow(omar, "Omar")
	if _, d := e.write(sara, "Garlic", 0); d != "" {
		t.Fatal(d)
	}
	c := e.claim("run")
	e.clock = e.clock.Add(20 * time.Second)
	e.must(200, e.call(c, "heartbeat", nil))
	if _, d := e.write(omar, "Taxes", 0); !strings.Contains(d, "busy") {
		t.Fatal(d)
	}
	if _, d := e.write(omar, "and VAT", 0); d != "" {
		t.Fatal(d)
	}
	e.must(204, e.call(c, "fail", map[string]any{"error": "x"}))
	e.clock = e.clock.Add(3 * time.Minute)
	if _, d := e.write(sara, "/new x", 0); !strings.Contains(d, "offline") {
		t.Fatal(d)
	}
}

func TestInboxUsageLimitNotice(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.write(sara, "Garlic", 0)
	for range 3 {
		c := e.claim("run")
		e.must(204, e.call(c, "fail", map[string]any{"error": "API Error: Your credit balance is too low"}))
		e.clock = e.clock.Add(time.Minute)
	}
	got := e.outbox()
	if i := slices.IndexFunc(got, func(m provider.Message) bool { return m.To == "1001" }); i < 0 || !strings.Contains(got[i].Body, "usage limit") {
		t.Fatal(got)
	}
}

// Removing someone closes the inbox to them even while their pages cannot be
// taken down, and can be repeated until they are.
func TestInboxRemoveWithoutStorage(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.write(sara, "/new Notes", 0)
	job := e.claim("run")
	conv := job.Conversation.ID
	e.must(200, e.publish(runnerTok, conv+"-notes", makeTarGz(t, file("index.html", "x")), ""))
	e.must(200, e.do("POST", "/v1/inbox/conversations/"+conv+"/shares", runnerTok, map[string]any{"page": conv + "-notes"}))
	// An approval that another agent asked for must not outlive the removal.
	before := len(e.tg.messages())
	e.must(202, e.do("POST", "/v1/pages/"+conv+"-notes/shares?permanent=true&subdomain=true&slug=x&user=telegram:1001", runnerTok, nil))
	approve := buttonData(provider.TelegramReply{Buttons: e.tg.messages()[before].Buttons})[0]
	e.fake.Close()
	remove := func() resp { return e.do("DELETE", "/v1/share-users/telegram:1001", e.adminKey, nil) }
	if r := remove(); r.code < 500 {
		t.Fatal(r.raw)
	}
	if r := e.call(job, "complete", map[string]any{"reply": "x"}); r.code != 409 {
		t.Fatal(r.raw)
	}
	if _, err := e.st.GetShareUser(t.Context(), "1001"); err != nil {
		t.Fatal("forgotten with a link still up", err)
	}
	if got := e.tap(sara, approve); !strings.Contains(got, "expired or was already answered") {
		t.Fatal(got)
	}
	// Nor can anyone ask for a new one, or an answer under way still publish.
	if r := e.do("POST", "/v1/pages/"+conv+"-notes/shares?permanent=true&subdomain=true&slug=y&user=telegram:1001", runnerTok, nil); r.code != 403 {
		t.Fatal(r.raw)
	}
	var refused shareRefusal
	if _, err := e.srv.createUserShare(t.Context(), store.ShareRequest{Label: "1001", Slug: "y.1001", Page: conv + "-notes"}, shareRequest{}); !errors.As(err, &refused) {
		t.Fatal(err)
	}
	// The sweep would take the link down too.
	if s, err := e.st.InboxSharesToRevoke(t.Context()); err != nil || len(s) != 1 {
		t.Fatal(s, err)
	}
}

// A Bluesky user who changes Telegram accounts keeps their apps.
func TestInboxAppsSurviveNewAccount(t *testing.T) {
	e := newInboxEnv(t)
	put := func(query string) {
		e.must(200, e.do("PUT", "/v1/share-users/bluesky:did:plc:"+bobDID+query, e.adminKey, nil))
	}
	put("?telegram_id=1001&name=Bob")
	put("?name=Bobby") // a new name changes nothing else
	if p, _ := e.st.InboxPersonByTelegram(t.Context(), sara); p.Status != store.PersonAllowed || p.Name != "Bobby" {
		t.Fatal(p)
	}
	e.write(sara, "/new Notes", 0)
	conv := e.claim("run").Conversation.ID
	e.must(200, e.publish(runnerTok, conv+"-notes", makeTarGz(t, file("index.html", "x")), ""))
	e.must(200, e.do("POST", "/v1/inbox/conversations/"+conv+"/shares", runnerTok, map[string]any{"page": conv + "-notes", "app": "notes"}))
	put("?telegram_id=1002&name=Bob")
	if s, err := e.st.InboxSharesToRevoke(t.Context()); err != nil || len(s) != 0 {
		t.Fatal(s, err)
	}
	// Whose it is stays known after the conversation is gone.
	e.clock = e.clock.Add(31 * 24 * time.Hour)
	e.srv.SweepInbox(t.Context())
	if s := e.shares(); len(s) != 1 || s[0]["person"] != "Bob" {
		t.Fatal(s)
	}
}

func TestInboxPinnedBeyondTheList(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	old, _ := e.write(sara, "Old", 0)
	for range 11 {
		e.clock = e.clock.Add(time.Hour)
		e.write(sara, "/new x", 0)
	}
	p, _ := e.st.InboxPersonByTelegram(t.Context(), sara)
	convs, _ := e.st.OpenInboxConversations(t.Context(), p.ID, e.clock, 100)
	if _, err := e.st.PinInboxConversation(t.Context(), p.ID, convs[len(convs)-1].ID, e.clock.Add(-24*time.Hour)); err != nil {
		t.Fatal(old, err)
	}
	if got := e.threads(sara); !strings.Contains(got, "• Old|+ New thread|Sort by topic") || strings.Count(got, "|") != 11 {
		t.Fatal(got)
	}
}
