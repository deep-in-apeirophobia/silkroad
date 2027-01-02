package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-platform/gateway/internal/provider"
)

const tgOwner = 555

func tgMessage(text string, from, chat int64, typ string, at time.Time) provider.TelegramUpdate {
	m := &provider.TelegramMessage{MessageID: 1, Date: at.Unix(), Text: text, From: &provider.TelegramUser{ID: from}}
	m.Chat.ID, m.Chat.Type = chat, typ
	return provider.TelegramUpdate{Message: m}
}

// fakeBot records what the gateway asks of Telegram.
type fakeBot struct {
	mu        sync.Mutex
	replies   []provider.TelegramReply
	answered  []string
	answerErr error
	editErrs  []error // returned in order by edits
	// refuse, if set, fails a reply before it is recorded.
	refuse   func(provider.TelegramReply) error
	commands []provider.BotCommand
	offsets  []int64
	batches  [][]provider.TelegramUpdate
	cancel   context.CancelFunc
}

func (f *fakeBot) GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]provider.TelegramUpdate, error) {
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

func (f *fakeBot) Reply(ctx context.Context, r provider.TelegramReply) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Edit != 0 && len(f.editErrs) > 0 {
		err := f.editErrs[0]
		f.editErrs = f.editErrs[1:]
		return err
	}
	if f.refuse != nil {
		if err := f.refuse(r); err != nil {
			return err
		}
	}
	f.replies = append(f.replies, r)
	return nil
}

func (f *fakeBot) AnswerCallback(ctx context.Context, id, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.answerErr != nil {
		return f.answerErr
	}
	f.answered = append(f.answered, id)
	return nil
}

func (f *fakeBot) SetCommands(ctx context.Context, chatID int64, cmds []provider.BotCommand) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = cmds
	return nil
}

func (f *fakeBot) all() []provider.TelegramReply {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.replies)
}

type tgEnv struct {
	*storageEnv
	bot *fakeBot
}

func newTelegramEnv(t *testing.T) *tgEnv {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.atrin.dev"
		c.ShareKey = strings.Repeat("x", 32)
		c.TelegramOwner = tgOwner
		c.Owner["telegram"] = []string{"555"}
	})
	return &tgEnv{storageEnv: e, bot: &fakeBot{}}
}

// send delivers an update and returns the one reply it caused, if any.
func (e *tgEnv) send(u provider.TelegramUpdate) (provider.TelegramReply, bool) {
	e.t.Helper()
	before := len(e.bot.all())
	e.srv.handleTelegramUpdate(e.t.Context(), e.bot, u)
	got := e.bot.all()
	if len(got) == before {
		return provider.TelegramReply{}, false
	}
	if len(got) != before+1 || got[before].ChatID != tgOwner {
		e.t.Fatal(got)
	}
	return got[before], true
}

func (e *tgEnv) say(text string) provider.TelegramReply {
	e.t.Helper()
	r, ok := e.send(tgMessage(text, tgOwner, tgOwner, "private", e.clock))
	if !ok {
		e.t.Fatal("no reply to", text)
	}
	return r
}

func (e *tgEnv) replyTo(text string, to *provider.TelegramMessage) provider.TelegramReply {
	e.t.Helper()
	u := tgMessage(text, tgOwner, tgOwner, "private", e.clock)
	u.Message.ReplyTo = to
	r, ok := e.send(u)
	if !ok {
		e.t.Fatal("no reply to", text)
	}
	return r
}

// press taps a button under a message with id 99 and text, sent a minute ago.
func (e *tgEnv) press(data, text string) provider.TelegramReply {
	e.t.Helper()
	return e.pressOn(data, &provider.TelegramMessage{MessageID: 99, Date: e.clock.Add(-time.Minute).Unix(), Text: text})
}

func (e *tgEnv) pressOn(data string, m *provider.TelegramMessage) provider.TelegramReply {
	e.t.Helper()
	m.Chat = provider.TelegramChat{ID: tgOwner, Type: "private"}
	q := &provider.TelegramCallback{ID: "q", From: provider.TelegramUser{ID: tgOwner}, Data: data, Message: m}
	r, ok := e.send(provider.TelegramUpdate{CallbackQuery: q})
	if !ok {
		e.t.Fatal("no reply to button", data)
	}
	return r
}

func (e *tgEnv) shares() []map[string]any {
	e.t.Helper()
	l := e.do("GET", "/v1/shares", e.adminKey, nil)
	var out []map[string]any
	for _, v := range l.body["shares"].([]any) {
		out = append(out, v.(map[string]any))
	}
	return out
}

func buttonData(r provider.TelegramReply) []string {
	var out []string
	for _, row := range r.Buttons {
		for _, b := range row {
			out = append(out, b.Data+b.URL)
		}
	}
	return out
}

func TestTelegramShareCommand(t *testing.T) {
	e := newTelegramEnv(t)
	agent := e.identity("builder", "agent")
	e.publish(agent, "site", makeTarGz(t, file("index.html", "report")), "")

	// Strangers, groups the owner is in, and stale commands get nothing.
	for _, c := range []struct {
		from, chat int64
		typ        string
	}{{777, 777, "private"}, {tgOwner, -100, "group"}, {tgOwner, -100, "supergroup"}} {
		if r, ok := e.send(tgMessage("/share site", c.from, c.chat, c.typ, e.clock)); ok {
			t.Fatal(c, r)
		}
	}
	if r, ok := e.send(tgMessage("/share site", tgOwner, tgOwner, "private", e.clock.Add(-time.Hour))); ok {
		t.Fatal(r)
	}
	if len(e.shares()) != 0 {
		t.Fatal(e.shares())
	}

	for text, want := range map[string]string{
		"/help":              "/share <page> [days]",
		" \t ":               "/share <page> [days]",
		"/nope":              "Unknown command",
		"hello":              "Unknown command",
		"/share site 31":     "Usage:",
		"/share site x":      "Usage:",
		"/share Site":        "not a page name",
		"/share missing":     `No page "missing"`,
		"/share site 1 more": "Usage:",
	} {
		if got := e.say(text).Text; !strings.Contains(got, want) {
			t.Fatal(text, got)
		}
	}

	got := e.say("/share@ApBot site 2")
	shares := e.shares()
	if len(shares) != 1 {
		t.Fatal(shares)
	}
	v := shares[0]
	url, id := v["url"].(string), v["id"].(string)
	if !strings.HasPrefix(got.Text, url+"\n") || !strings.Contains(got.Text, "Page: "+pagesBase+"/site/") ||
		!strings.HasPrefix(url, "https://share.atrin.dev/"+id+".") || v["expires_at"] != rfc3339(e.clock.Add(48*time.Hour)) {
		t.Fatal(got, shares)
	}
	if b := buttonData(got); !slices.Equal(b, []string{url, "r" + id}) {
		t.Fatal(b)
	}

	// Revoke turns the message into a notice and kills the link.
	r := e.press("r"+id, got.Text)
	if r.Edit != 99 || len(r.Buttons) != 0 || !strings.Contains(r.Text, "site revoked") || len(e.shares()) != 0 {
		t.Fatal(r, e.shares())
	}
	if r := e.press("r"+id, got.Text); r.Edit != 99 || !strings.Contains(r.Text, "revoked") {
		t.Fatal(r)
	}
}

// A publish holds the page's lock while it uploads. Sharing waits only
// briefly for it, and makes no link after saying that it failed.
func TestShareDuringPublish(t *testing.T) {
	e := newTelegramEnv(t)
	agent := e.identity("builder", "agent")
	e.publish(agent, "site", makeTarGz(t, file("index.html", "report")), "")
	share := func() (string, resp) {
		r, _ := e.srv.telegramShare(context.Background(), "site", 1)
		return r.Text, e.do("POST", "/v1/pages/site/shares", e.adminKey, nil)
	}

	unlock := e.srv.pageLocks.lock("site")
	stuck := time.AfterFunc(20*time.Second, func() { panic("sharing waited for the publish") })
	text, r := share()
	stuck.Stop()
	unlock()
	if !strings.Contains(text, "is busy") || r.code != 409 || errCode(r) != "conflict" {
		t.Fatal(text, r.raw)
	}
	if n := len(e.shares()); n != 0 {
		t.Fatal("links made after the refusal:", n)
	}

	// A short hold, such as the sweep's, is waited out.
	unlock = e.srv.pageLocks.lock("site")
	time.AfterFunc(200*time.Millisecond, unlock)
	if text, r := share(); !strings.Contains(text, "Public link to site") || r.code != 200 {
		t.Fatal(text, r.raw)
	}
}

func TestTelegramShareByReply(t *testing.T) {
	e := newTelegramEnv(t)
	agent := e.identity("builder", "agent")
	for _, p := range []string{"site", "docs"} {
		e.publish(agent, p, makeTarGz(t, file("index.html", p)), "")
	}
	agentMsg := func(text string) *provider.TelegramMessage {
		return &provider.TelegramMessage{MessageID: 7, Text: text}
	}

	if r := e.replyTo("/share", agentMsg("nothing here, see "+pagesBase+"/Site_2/ or "+pagesBase+"/site.html")); !strings.Contains(r.Text, "links no page") {
		t.Fatal(r)
	}
	if r := e.replyTo("/share 0", agentMsg(pagesBase+"/site/")); !strings.Contains(r.Text, "Usage:") {
		t.Fatal(r)
	}

	// One page, linked in the text or behind a text link: shared at once.
	r := e.replyTo("/share 30", agentMsg("[builder] Report\n\nPublished: "+pagesBase+"/site/index.html."))
	if s := e.shares(); len(s) != 1 || s[0]["page"] != "site" || s[0]["expires_at"] != rfc3339(e.clock.Add(30*24*time.Hour)) || !strings.HasPrefix(r.Text, s[0]["url"].(string)) {
		t.Fatal(r, s)
	}
	hidden := agentMsg("The report is ready.")
	hidden.Entities = []provider.TelegramEntity{{Type: "text_link", URL: pagesBase + "/docs"}}
	if r := e.replyTo("/share", hidden); !strings.Contains(r.Text, "Public link to docs") {
		t.Fatal(r)
	}

	// A page name, even a numeric one, still names the page.
	if r := e.replyTo("/share docs 3", agentMsg(pagesBase+"/site/")); !strings.Contains(r.Text, "Public link to docs") {
		t.Fatal(r)
	}

	// Several pages: pick one, then a duration, in the same message.
	r = e.replyTo("/share", agentMsg("See "+pagesBase+"/site/ and ("+pagesBase+"/docs) and "+pagesBase+"/site/a.html"))
	if b := buttonData(r); !slices.Equal(b, []string{"Psite", "Pdocs"}) {
		t.Fatal(r)
	}
	r = e.press("Pdocs", r.Text)
	if r.Edit != 99 || !strings.Contains(r.Text, pagesBase+"/docs/") || !slices.Equal(buttonData(r), []string{"d1", "d7", "d30", "x"}) {
		t.Fatal(r)
	}
	n := len(e.shares())
	if r := e.press("x", r.Text); r.Edit != 99 || r.Text != "Not shared." || len(e.shares()) != n {
		t.Fatal(r)
	}
	r = e.press("d1", r.Text)
	if s := e.shares(); r.Edit != 99 || len(s) != n+1 || !strings.Contains(r.Text, "Public link to docs, until "+e.clock.Add(24*time.Hour).Format("2006-01-02 15:04")) {
		t.Fatal(r, s)
	}
	if r := e.press("d1", "Share it?"); !strings.Contains(r.Text, "no longer works") || r.Edit != 0 {
		t.Fatal(r)
	}
}

func TestTelegramButtons(t *testing.T) {
	e := newTelegramEnv(t)
	agent := e.identity("builder", "agent")
	e.publish(agent, "site", makeTarGz(t, file("index.html", "x")), "")
	key := e.identity("notifier", "agent")

	// An agent's message to the owner that links pages gets Share buttons.
	body := "Done: " + pagesBase + "/site/ and " + pagesBase + "/old/"
	if r := e.do("POST", "/v1/messages", key, map[string]string{"body": body}); r.code != 202 {
		t.Fatal(r.raw)
	}
	e.do("POST", "/v1/messages", key, map[string]string{"body": "no pages"})
	e.srv.ProcessDue(t.Context())
	msgs := e.tg.messages()
	if len(msgs) != 2 || !slices.Equal(buttonData(provider.TelegramReply{Buttons: msgs[0].Buttons}), []string{"psite", "pold"}) ||
		msgs[0].Buttons[0][0].Text != "Share site" || msgs[1].Buttons != nil {
		t.Fatal(msgs)
	}

	// Share asks for a duration in a reply to that message.
	r := e.press("psite", body)
	if r.ReplyTo != 99 || r.Edit != 0 || !slices.Equal(buttonData(r), []string{"d1", "d7", "d30", "x"}) {
		t.Fatal(r)
	}
	r = e.press("d7", r.Text)
	if s := e.shares(); r.Edit != 99 || len(s) != 1 {
		t.Fatal(r, s)
	}
	// A page gone since: the question stays, and the answer is a new message.
	oldQ := &provider.TelegramMessage{MessageID: 98, Date: e.clock.Unix(), Text: "Share old? " + pagesBase + "/old/"}
	if r := e.pressOn("d7", oldQ); r.Edit != 0 || !strings.Contains(r.Text, `No page "old"`) {
		t.Fatal(r)
	}
	// It can be answered again: a failure does not use the question up.
	if r := e.pressOn("d7", oldQ); !strings.Contains(r.Text, `No page "old"`) {
		t.Fatal(r)
	}

	// /shares lists links; revoking one redraws the list.
	e.say("/share site 2")
	r = e.say("/shares")
	if !strings.HasPrefix(r.Text, "Public links (2):") || len(r.Buttons) != 2 || r.Buttons[0][0].Data[0] != 'R' {
		t.Fatal(r)
	}
	r = e.press(r.Buttons[0][0].Data, r.Text)
	if r.Edit != 99 || !strings.HasPrefix(r.Text, "Public links (1):") || len(e.shares()) != 1 {
		t.Fatal(r)
	}
	r = e.press(r.Buttons[0][0].Data, r.Text)
	if r.Edit != 99 || r.Text != "No public links. Share a page with /share." || len(r.Buttons) != 0 {
		t.Fatal(r)
	}

	// /share alone offers the latest pages.
	if r := e.say("/share"); !slices.Equal(buttonData(r), []string{"Psite"}) {
		t.Fatal(r)
	}

	for _, data := range []string{"", "?", "pSite", "d31", "rnope", "Rnope"} {
		if r := e.press(data, "x"); !strings.Contains(r.Text, "no longer works") {
			t.Fatal(data, r)
		}
	}

	// Presses by others, or that Telegram will not let us answer, do nothing.
	q := &provider.TelegramCallback{ID: "q", From: provider.TelegramUser{ID: 777}, Data: "d7",
		Message: &provider.TelegramMessage{MessageID: 99, Text: pagesBase + "/site/", Chat: provider.TelegramChat{ID: tgOwner, Type: "private"}}}
	if r, ok := e.send(provider.TelegramUpdate{CallbackQuery: q}); ok {
		t.Fatal(r)
	}
	q.From.ID, q.Message.Chat = tgOwner, provider.TelegramChat{ID: -100, Type: "group"}
	if r, ok := e.send(provider.TelegramUpdate{CallbackQuery: q}); ok {
		t.Fatal(r)
	}

	// Telegram refusing the answer does not decide; the question's age does.
	e.bot.answerErr = errors.New("query is too old")
	question := pagesBase + "/site/"
	old := &provider.TelegramMessage{MessageID: 50, Date: e.clock.Add(-time.Hour).Unix(), Text: question}
	if r := e.pressOn("d7", old); !strings.Contains(r.Text, "expired") || len(e.shares()) != 0 {
		t.Fatal(r)
	}
	gone := &provider.TelegramMessage{MessageID: 51, Text: ""} // no longer visible to the bot: date 0
	if r := e.pressOn("d7", gone); !strings.Contains(r.Text, "no longer works") {
		t.Fatal(r)
	}
	// A question edited recently (a page list turned into it) counts from the edit.
	edited := &provider.TelegramMessage{MessageID: 52, Date: old.Date, EditDate: e.clock.Unix(), Text: question}
	if r := e.pressOn("d7", edited); r.Edit != 52 || len(e.shares()) != 1 {
		t.Fatal(r)
	}
	// A second press on the same question makes no second link.
	if r := e.pressOn("d30", edited); r.Edit != 0 || !strings.Contains(r.Text, "already shared") || len(e.shares()) != 1 {
		t.Fatal(r)
	}
}

func TestTelegramEditFallbacks(t *testing.T) {
	e := newTelegramEnv(t)
	agent := e.identity("builder", "agent")
	e.publish(agent, "site", makeTarGz(t, file("index.html", "x")), "")

	// A question that can no longer be edited gets its answer as a new message.
	e.bot.editErrs = []error{errors.New("telegram: editMessageText: HTTP 400: Bad Request: message to edit not found")}
	r := e.press("d7", pagesBase+"/site/")
	if r.Edit != 0 || !strings.Contains(r.Text, "Public link to site") || len(e.shares()) != 1 {
		t.Fatal(r)
	}
	// An edit that changes nothing is fine as it is.
	e.bot.editErrs = []error{errors.New("telegram: editMessageText: HTTP 400: Bad Request: message is not modified")}
	before := len(e.bot.all())
	e.srv.handleTelegramUpdate(t.Context(), e.bot, provider.TelegramUpdate{CallbackQuery: &provider.TelegramCallback{
		ID: "q", From: provider.TelegramUser{ID: tgOwner}, Data: "x",
		Message: &provider.TelegramMessage{MessageID: 99, Chat: provider.TelegramChat{ID: tgOwner, Type: "private"}}}})
	if len(e.bot.all()) != before {
		t.Fatal(e.bot.all())
	}
}

func TestTelegramSharesKeepsNamedLinks(t *testing.T) {
	e := newTelegramEnv(t)
	agent := e.identity("builder", "agent")
	e.publish(agent, "site", makeTarGz(t, file("index.html", "x")), "")
	if r := e.do("POST", "/v1/pages/site/shares?slug=home&permanent=true", e.adminKey, nil); r.code != 200 {
		t.Fatal(r.raw)
	}
	e.say("/share site")
	r := e.say("/shares")
	if len(r.Buttons) != 1 || !strings.Contains(r.Text, "permanent") || !strings.Contains(r.Text, "Revoke with: ap share revoke ") {
		t.Fatal(r)
	}
}

// Without a bot that answers them, messages carry no buttons.
func TestTelegramNoButtonsWithoutCommands(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.atrin.dev"
		c.ShareKey = strings.Repeat("x", 32)
	})
	key := e.identity("notifier", "agent")
	e.do("POST", "/v1/messages", key, map[string]string{"body": pagesBase + "/site/"})
	e.srv.ProcessDue(t.Context())
	if msgs := e.tg.messages(); len(msgs) != 1 || msgs[0].Buttons != nil {
		t.Fatal(msgs)
	}
}

func TestLinkedPages(t *testing.T) {
	s := New(Config{PagesBaseURL: "https://pages.x.ts.net/"})
	b := "https://pages.x.ts.net/"
	for text, want := range map[string][]string{
		b + "a":                   {"a"},
		b + "a/ " + b + "a/x":     {"a"},
		"(" + b + "a-1), " + b:    {"a-1"},
		b + "a. Next":             {"a"},
		b + "a?x " + b + "b#y":    {"a", "b"},
		b + "a.html " + b + "B":   nil,
		b + "a_b " + b + "a%20":   nil,
		b + "healthz/":            nil,
		"https://pages.x.ts.net":  nil,
		"http://pages.x.ts.net/a": nil,
	} {
		if got := s.linkedPages(text, nil); !slices.Equal(got, want) {
			t.Fatal(text, got)
		}
	}
	if got := s.linkedPages("", []string{b + "z/"}); !slices.Equal(got, []string{"z"}) {
		t.Fatal(got)
	}
}

func TestTelegramPollingConfirmsUpdates(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.TelegramOwner = tgOwner })
	ctx, cancel := context.WithCancel(t.Context())
	help := func(id int64) provider.TelegramUpdate {
		u := tgMessage("/help", tgOwner, tgOwner, "private", e.clock)
		u.UpdateID = id
		return u
	}
	bot := &fakeBot{cancel: cancel, batches: [][]provider.TelegramUpdate{{help(10), help(11)}, nil, {help(12)}}}
	e.srv.RunTelegramCommands(ctx, bot)
	if got := bot.offsets; len(got) != 4 || got[0] != 0 || got[1] != 12 || got[2] != 12 || got[3] != 13 {
		t.Fatal(got)
	}
	if n := len(bot.all()); n != 3 {
		t.Fatal(n)
	}
	if len(bot.commands) != 3 || bot.commands[0].Command != "share" {
		t.Fatal(bot.commands)
	}
	// The last poll, which the shutdown ends, counts as neither.
	m := e.do("GET", "/metrics", "", nil).raw
	for _, want := range []string{`ap_gateway_telegram_polls_total{result="ok"} 2`, `ap_gateway_telegram_polls_total{result="error"} 1`} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

// The longest page name fits Telegram's 64 bytes of button data.
func TestTelegramLongestPageName(t *testing.T) {
	e := newTelegramEnv(t)
	name := strings.Repeat("a", 63)
	key := e.identity("notifier", "agent")
	e.do("POST", "/v1/messages", key, map[string]string{"body": pagesBase + "/" + name + "/"})
	e.srv.ProcessDue(t.Context())
	msgs := e.tg.messages()
	if len(msgs) != 1 || len(msgs[0].Buttons) != 1 || len(msgs[0].Buttons[0][0].Data) != 64 {
		t.Fatal(msgs)
	}
}

func TestTelegramReplyFallbacks(t *testing.T) {
	e := newTelegramEnv(t)
	agent := e.identity("builder", "agent")
	e.publish(agent, "site", makeTarGz(t, file("index.html", "x")), "")

	// Commands are answered in reply to themselves.
	if r := e.say("/help"); r.ReplyTo != 1 {
		t.Fatal(r)
	}

	// Telegram refusing the buttons (say, an Open URL it rejects) still
	// shows the link, without them.
	e.bot.refuse = func(r provider.TelegramReply) error {
		if len(r.Buttons) > 0 {
			return errors.New("telegram: sendMessage: HTTP 400: Bad Request: BUTTON_URL_INVALID")
		}
		return nil
	}
	r := e.say("/share site")
	if len(r.Buttons) != 0 || !strings.Contains(r.Text, "Public link to site") {
		t.Fatal(r)
	}
	// A refused edit falls back to a new message, then drops the buttons.
	e.bot.editErrs = []error{errors.New("telegram: editMessageText: HTTP 400: Bad Request: message to edit not found")}
	if r := e.press("d7", pagesBase+"/site/"); r.Edit != 0 || len(r.Buttons) != 0 || !strings.Contains(r.Text, "Public link to site") {
		t.Fatal(r)
	}
	// An edit refused for its buttons is retried as the same edit without
	// them, so the question loses its buttons.
	q101 := &provider.TelegramMessage{MessageID: 101, Date: e.clock.Unix(), Text: pagesBase + "/site/"}
	if r := e.pressOn("d7", q101); r.Edit != 101 || len(r.Buttons) != 0 || !strings.Contains(r.Text, "Public link to site") {
		t.Fatal(r)
	}
	// A failure that is not about buttons keeps them.
	e.bot.refuse = func(r provider.TelegramReply) error {
		if r.Edit != 0 {
			return errors.New("telegram: editMessageText: HTTP 400: Bad Request: message can't be edited")
		}
		return nil
	}
	q102 := &provider.TelegramMessage{MessageID: 102, Date: e.clock.Unix(), Text: pagesBase + "/site/"}
	if r := e.pressOn("d7", q102); r.Edit != 0 || len(r.Buttons) != 2 {
		t.Fatal(r)
	}
	e.bot.refuse = nil

	// After a timed-out edit nothing more is sent: the edit may have landed.
	e.bot.editErrs = []error{fmt.Errorf("telegram: editMessageText timed out: %w", context.DeadlineExceeded)}
	before := len(e.bot.all())
	q := &provider.TelegramMessage{MessageID: 77, Date: e.clock.Unix(), Text: pagesBase + "/site/"}
	q.Chat = provider.TelegramChat{ID: tgOwner, Type: "private"}
	e.srv.handleTelegramUpdate(t.Context(), e.bot, provider.TelegramUpdate{CallbackQuery: &provider.TelegramCallback{
		ID: "q", From: provider.TelegramUser{ID: tgOwner}, Data: "d1", Message: q}})
	if len(e.bot.all()) != before || len(e.shares()) != 5 {
		t.Fatal(e.bot.all(), e.shares())
	}
}

func TestButtonsRefused(t *testing.T) {
	for msg, want := range map[string]bool{
		"telegram: sendMessage: HTTP 400: Bad Request: BUTTON_URL_INVALID":                                    true,
		"telegram: editMessageText: HTTP 400: Bad Request: BUTTON_DATA_INVALID":                               true,
		"telegram: sendMessage: HTTP 400: Bad Request: inline keyboard button URL 'x' is invalid: Wrong port": true,
		"telegram: sendMessage: HTTP 400: Bad Request: can't parse reply markup JSON object":                  true,
		"telegram: editMessageText: HTTP 400: Bad Request: message to edit not found":                         false,
		"telegram: sendMessage: HTTP 502: Bad Gateway (button)":                                               false,
	} {
		if got := buttonsRefused(errors.New(msg)); got != want {
			t.Error(msg, got)
		}
	}
}

// A page list turned into a question by an edit counts from the edit, even
// when Telegram does not report edit_date.
func TestTelegramQuestionAgeFromEdit(t *testing.T) {
	e := newTelegramEnv(t)
	agent := e.identity("builder", "agent")
	e.publish(agent, "site", makeTarGz(t, file("index.html", "x")), "")
	list := &provider.TelegramMessage{MessageID: 60, Date: e.clock.Add(-time.Hour).Unix(), Text: "Which page?"}
	q := e.pressOn("Psite", list)
	if q.Edit != 60 {
		t.Fatal(q)
	}
	asked := &provider.TelegramMessage{MessageID: 60, Date: list.Date, Text: q.Text}
	if r := e.pressOn("d7", asked); r.Edit != 60 || len(e.shares()) != 1 {
		t.Fatal(r)
	}
}
