package server

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/provider"
)

type chatEnv struct{ *userEnv }

const chatInstance = "00000000000000000000000000000001"

func newChatEnv(t *testing.T) *chatEnv {
	e := &chatEnv{newUserEnv(t)}
	e.srv.cfg.ChatIdentity = "sa:agents-untrusted:agent"
	e.srv.chatWait = time.Millisecond
	e.poll(chatInstance) // the bridge is there
	return e
}

func (e *chatEnv) poll(instance string) resp {
	return e.do("POST", "/v1/chat/next", e.agent, map[string]string{"instance": instance})
}

// write sends text as from and returns the bot's own reply, if any.
func (e *chatEnv) write(from int64, text string) string {
	before := len(e.bot.all())
	e.srv.handleTelegramUpdate(e.t.Context(), e.bot, tgMessage(text, from, from, "private", e.clock))
	if got := e.bot.all(); len(got) > before {
		if got[before].ChatID != from {
			e.t.Fatal(got[before])
		}
		return got[before].Text
	}
	return ""
}

func (e *chatEnv) job() (id, thread, text string) {
	e.t.Helper()
	r := e.poll(chatInstance)
	if r.code != 200 {
		e.t.Fatal(r.code, r.raw)
	}
	return fmt.Sprint(r.body["id"]), r.str("thread"), r.str("text")
}

// answer finishes a message and returns what the person got.
func (e *chatEnv) answer(id, text string, thread ...string) provider.Message {
	e.t.Helper()
	if r := e.do("POST", "/v1/chat/"+id+"/done", e.agent, map[string]string{"text": text, "thread": strings.Join(thread, "")}); r.code != 204 {
		e.t.Fatal(r.raw)
	}
	msgs := e.tg.messages()
	return msgs[len(msgs)-1]
}

func TestChatThreads(t *testing.T) {
	e := newChatEnv(t)
	if got := e.write(alice, "Make me a notes app\nwith colours"); got != "Working on it, in a new thread: “Make me a notes app”." {
		t.Fatal(got)
	}
	r := e.poll(chatInstance)
	if r.str("thread") != "" || r.str("text") != "Make me a notes app\nwith colours" || !strings.Contains(r.str("intro"), "--user telegram:1234567") {
		t.Fatal(r.raw)
	}
	one := fmt.Sprint(r.body["id"])
	// A second message waits for the first, in the same thread.
	if got := e.write(alice, "and a search box"); got != "" {
		t.Fatal(got)
	}
	if r := e.poll(chatInstance); r.code != 204 {
		t.Fatal(r.raw)
	}
	if m := e.answer(one, "Done.", "mcp:one"); m.To != "1234567" || m.Body != "Done." {
		t.Fatal(m)
	}
	two, thread, text := e.job()
	if thread != "mcp:one" || text != "and a search box" {
		t.Fatal(thread, text)
	}
	// Another thread runs beside it, and answers say where they come from.
	if got := e.write(alice, "/new Tell me a joke"); !strings.Contains(got, "“Tell me a joke”") {
		t.Fatal(got)
	}
	three, thread, _ := e.job()
	if thread != "" {
		t.Fatal(thread)
	}
	if m := e.answer(two, "Added."); m.Body != "[Make me a notes app]\nAdded." {
		t.Fatal(m.Body)
	}
	if m := e.answer(three, "Ha.", "mcp:two"); m.Body != "Ha." {
		t.Fatal(m.Body)
	}
	// Switch back with a button.
	e.write(alice, "/threads")
	list := e.bot.all()[len(e.bot.all())-1]
	if !strings.Contains(list.Text, "Tell me a joke") || len(list.Buttons) != 3 || list.Buttons[0][0].Text != "• Tell me a joke" {
		t.Fatal(list)
	}
	back := list.Buttons[1][0].Data
	// Not for anybody else.
	if r, _ := e.tap(999, back); strings.Contains(r.Text, "You are now") {
		t.Fatal(r)
	}
	if r, _ := e.tap(alice, back); r.Text != "You are now in “Make me a notes app”." {
		t.Fatal(r)
	}
	if got := e.write(alice, "/rename Notes"); got != "This thread is now “Notes”." {
		t.Fatal(got)
	}
	e.write(alice, "hello")
	id, thread, _ := e.job()
	if thread != "mcp:one" {
		t.Fatal(thread)
	}
	// T3 lost it (the weekly reset): the bridge starts over, and says so.
	if m := e.answer(id, "Hi.", "mcp:three"); !strings.Contains(m.Body, "was cleared") || !strings.HasSuffix(m.Body, "Hi.") {
		t.Fatal(m)
	}
	if r, _ := e.tap(alice, "t0"); !strings.Contains(r.Text, "New thread") {
		t.Fatal(r)
	}
	if got := e.write(alice, "fresh"); !strings.Contains(got, "new thread") {
		t.Fatal(got)
	}
}

func TestChatPublish(t *testing.T) {
	e := newChatEnv(t)
	bob := "bluesky:did:plc:" + bobDID
	e.do("PUT", "/v1/share-users/"+bob+"?telegram_id=888", e.adminKey, nil)
	e.write(alice, "make an app")
	r := e.poll(chatInstance)
	id, key := fmt.Sprint(r.body["id"]), r.str("key")
	ask := func(key, user string) resp {
		return e.do("POST", "/v1/pages/site/shares?permanent=true&subdomain=true&slug=test&user="+user+"&chat_key="+key, e.agent, nil)
	}
	before := len(e.tg.messages())
	// Not without the key, nor with another person's.
	for _, k := range []string{"", e.srv.chatKey(888)} {
		if r := ask(k, "telegram:1234567"); r.code != 202 {
			t.Fatal(r.raw)
		}
	}
	// Not under someone else's subdomain: bob is asked.
	if r := ask(key, bob); r.code != 202 || e.live("test."+bobDID) {
		t.Fatal(r.raw)
	}
	// A link still needs approval.
	if r := e.do("POST", "/v1/pages/site/shares?user=telegram:1234567&chat_key="+key, e.agent, nil); r.code != 202 {
		t.Fatal(r.raw)
	}
	if e.live(aliceApp) || len(e.tg.messages()) != before+3 {
		t.Fatal(e.tg.messages()[before:])
	}
	// Under their own: at once, and they are told, with a way back.
	r = ask(key, "telegram:1234567")
	if r.code != 200 || r.str("url") != "https://test.1234567.apps.example.com/" || !e.live(aliceApp) {
		t.Fatal(r.raw)
	}
	msgs := e.tg.messages()
	told := msgs[len(msgs)-1]
	if told.To != "1234567" || !strings.Contains(told.Body, r.str("url")) {
		t.Fatal(told)
	}
	e.tap(alice, told.Buttons[0][0].Data)
	if e.live(aliceApp) {
		t.Fatal("still there")
	}
	// Only its own pages, still.
	main := e.identity("builder", "agent")
	e.publish(main, "private", e.site, "")
	if r := e.do("POST", "/v1/pages/private/shares?permanent=true&subdomain=true&slug=x&user=telegram:1234567&chat_key="+key, e.agent, nil); r.code != 404 {
		t.Fatal(r.raw)
	}
	// Once the answer is given the right is gone.
	e.answer(id, "Done.")
	e.publish(e.agent, "site", e.site, "")
	if r := ask(key, "telegram:1234567"); r.code != 202 || e.live(aliceApp) {
		t.Fatal(r.raw)
	}
}

func TestChatLimitsAndOutages(t *testing.T) {
	e := newChatEnv(t)
	for i := range maxChatWaiting {
		e.write(alice, fmt.Sprint("message ", i))
	}
	if got := e.write(alice, "one more"); !strings.Contains(got, "still waiting") {
		t.Fatal(got)
	}
	id, _, _ := e.job()
	// The bridge restarted: the run is lost, and the person hears about it.
	if r := e.poll("00000000000000000000000000000002"); r.code != 200 {
		t.Fatal(r.raw)
	}
	msgs := e.tg.messages()
	if !strings.Contains(msgs[len(msgs)-1].Body, "interrupted") {
		t.Fatal(msgs)
	}
	if r := e.do("POST", "/v1/chat/"+id+"/done", e.agent, map[string]string{"text": "late"}); r.code != 404 {
		t.Fatal(r.raw)
	}
	// Telegram is down: the bridge is told to try again.
	e = newChatEnv(t)
	e.write(alice, "hi")
	id, _, _ = e.job()
	e.tg.fail = []error{errors.New("timeout")}
	if r := e.do("POST", "/v1/chat/"+id+"/done", e.agent, map[string]string{"text": "x"}); r.code != 502 {
		t.Fatal(r.raw)
	}
	e.answer(id, "x")
	// Nobody polls.
	e.clock = e.clock.Add(chatOffline + time.Second)
	if got := e.write(alice, "hello?"); !strings.Contains(got, "offline") {
		t.Fatal(got)
	}
	for range maxChatDaily - 2 {
		id, _, _ = e.job()
		e.answer(id, "ok")
		e.write(alice, "again")
	}
	id, _, _ = e.job()
	e.answer(id, "ok")
	if got := e.write(alice, "too much"); !strings.Contains(got, "limit") {
		t.Fatal(got)
	}
	e.clock = e.clock.Add(25 * time.Hour)
	if got := e.write(alice, "next day"); strings.Contains(got, "limit") {
		t.Fatal(got)
	}
}

func TestChatWho(t *testing.T) {
	e := newChatEnv(t)
	if got := e.write(999, "hello"); got != "" {
		t.Fatal("answered a stranger")
	}
	if r := e.poll(chatInstance); r.code != 204 {
		t.Fatal(r.raw)
	}
	main := e.identity("builder", "agent")
	if r := e.do("POST", "/v1/chat/next", main, map[string]string{"instance": chatInstance}); r.code != 403 {
		t.Fatal(r.raw)
	}
	// Photos and the like.
	u := tgMessage("", alice, alice, "private", e.clock)
	e.srv.handleTelegramUpdate(t.Context(), e.bot, u)
	if got := e.bot.all(); got[len(got)-1].Text != "I can only read text." {
		t.Fatal(got)
	}
	if got := e.write(alice, "/start"); got != chatUsage || e.bot.commands[0].Command != "new" {
		t.Fatal(got)
	}
	// The owner keeps their commands, and chats only if registered.
	if got := e.write(tgOwner, "hello"); !strings.HasPrefix(got, "Unknown command") {
		t.Fatal(got)
	}
	e.do("PUT", "/v1/share-users/telegram:555", e.adminKey, nil)
	if got := e.write(tgOwner, "/shares"); !strings.HasPrefix(got, "No public links") {
		t.Fatal(got)
	}
	if got := e.write(tgOwner, "hello"); !strings.Contains(got, "new thread") {
		t.Fatal(got)
	}
	id, _, _ := e.job()
	e.answer(id, "hi")
	// A removed user's waiting message is not answered, and nothing is kept.
	e.write(alice, "secret")
	e.do("DELETE", "/v1/share-users/telegram:1234567", e.adminKey, nil)
	if r := e.poll(chatInstance); r.code != 204 {
		t.Fatal(r.raw)
	}
	if threads, _ := e.st.ChatThreads(t.Context(), alice, 9); len(threads) != 0 {
		t.Fatal(threads)
	}
	// Without a bridge identity there is no chat.
	e.srv.cfg.ChatIdentity = ""
	e.do("PUT", "/v1/share-users/telegram:1234567", e.adminKey, nil)
	if got := e.write(alice, "hello"); got != userUsage {
		t.Fatal(got)
	}
}

func TestSplitMessage(t *testing.T) {
	if got := splitMessage("short"); len(got) != 1 || got[0] != "short" {
		t.Fatal(got)
	}
	got := splitMessage(strings.Repeat("a", 3000) + "\n" + strings.Repeat("b", 3000))
	if len(got) != 2 || strings.Contains(got[0], "b") || strings.Contains(got[1], "a") {
		t.Fatal(len(got))
	}
	got = splitMessage(strings.Repeat("😀", 20000))
	if len(got) != maxChatParts || !strings.HasSuffix(got[4], "(the rest was cut)") || strings.ContainsRune(got[0], '�') {
		t.Fatal(len(got))
	}
}
