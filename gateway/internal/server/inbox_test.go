package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

const (
	inboxAgent = "sa:agents-untrusted:agent"
	runnerTok  = "runner-token"
	sara, omar = int64(1001), int64(1002)
)

// inboxEnv drives the inbox as Telegram and as the runner.
type inboxEnv struct {
	*tgEnv
	next int64 // Telegram message ids of incoming messages
}

func newInboxEnv(t *testing.T) *inboxEnv {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.atrin.dev"
		c.ShareKey = strings.Repeat("x", 32)
		c.TelegramOwner = tgOwner
		c.Owner["telegram"] = []string{"555"}
		c.InboxIdentity = inboxAgent
		c.ShareWildcardDomain = "apps.example.com"
		c.ShareRequesters = []string{inboxAgent}
	})
	e.reviewer.tokens[runnerTok] = auth.ServiceAccount{Namespace: "agents-untrusted", Name: "agent"}
	e.tg.nextID = 50000
	return &inboxEnv{tgEnv: &tgEnv{storageEnv: e, bot: &fakeBot{}}, next: 1}
}

func (e *inboxEnv) allow(id int64, name string) {
	e.t.Helper()
	if r := e.do("PUT", fmt.Sprintf("/v1/share-users/telegram:%d?name=%s", id, name), e.adminKey, nil); r.code != 200 {
		e.t.Fatal(r.raw)
	}
	e.outbox()
}

func (e *inboxEnv) update(from int64, text string, replyTo int64) provider.TelegramUpdate {
	u := tgMessage(text, from, from, "private", e.clock)
	u.Message.MessageID = e.next
	u.UpdateID = e.next
	e.next++
	if replyTo != 0 {
		u.Message.ReplyTo = &provider.TelegramMessage{MessageID: replyTo}
	}
	return u
}

// write sends a message and returns its Telegram id and any direct reply.
func (e *inboxEnv) write(from int64, text string, replyTo int64) (int64, string) {
	e.t.Helper()
	u := e.update(from, text, replyTo)
	return u.Message.MessageID, e.handle(u)
}

func (e *inboxEnv) handle(u provider.TelegramUpdate) string {
	e.t.Helper()
	before := len(e.bot.all())
	if err := e.srv.handleTelegramUpdate(e.t.Context(), e.bot, u); err != nil {
		e.t.Fatal(err)
	}
	got := e.bot.all()[before:]
	if len(got) == 0 {
		return ""
	}
	if u.Message != nil && got[0].ChatID != u.Message.From.ID {
		e.t.Fatal("replied to another chat", got)
	}
	return got[0].Text
}

// outbox sends what is queued and returns the new messages.
func (e *inboxEnv) outbox() []provider.Message {
	before := len(e.tg.messages())
	e.srv.ProcessDue(e.t.Context())
	return e.tg.messages()[before:]
}

type claimed struct {
	Job struct {
		ID, Kind string
		Attempt  int
	}
	Person       struct{ ID, Name string }
	Message      struct{ ID, Text string }
	Messages     []struct{ ID, Text string }
	Conversation struct {
		ID, Title string
		ThreadID  *string `json:"thread_id"`
	}
	History    []struct{ Role, Text string }
	Candidates []struct {
		ID, Title string
		LastReply string `json:"last_reply"`
	}
	raw string
}

func (c claimed) texts() string {
	var out []string
	for _, m := range c.Messages {
		out = append(out, m.Text)
	}
	return strings.Join(out, "|")
}

func (e *inboxEnv) tryClaim(runner string) (claimed, bool) {
	e.t.Helper()
	r := e.do("POST", "/v1/inbox/claim", runnerTok, map[string]string{"runner": runner})
	var c claimed
	if r.code == 204 {
		return c, false
	}
	if r.code != 200 {
		e.t.Fatal(r.raw)
	}
	if err := json.Unmarshal([]byte(r.raw), &c); err != nil {
		e.t.Fatal(err)
	}
	c.raw = r.raw
	return c, true
}

func (e *inboxEnv) claim(kind string) claimed {
	e.t.Helper()
	c, ok := e.tryClaim("env1")
	if !ok || c.Job.Kind != kind {
		e.t.Fatalf("want a %s job, got %v %s", kind, ok, c.raw)
	}
	return c
}

func (e *inboxEnv) idle() {
	e.t.Helper()
	if c, ok := e.tryClaim("env1"); ok {
		e.t.Fatal("unexpected job", c.raw)
	}
}

func (e *inboxEnv) call(c claimed, op string, body map[string]any) resp {
	e.t.Helper()
	b := map[string]any{"attempt": c.Job.Attempt}
	for k, v := range body {
		b[k] = v
	}
	return e.do("POST", "/v1/inbox/jobs/"+c.Job.ID+"/"+op, runnerTok, b)
}

func (e *inboxEnv) must(code int, r resp) resp {
	e.t.Helper()
	if r.code != code {
		e.t.Fatalf("want %d: %d %s", code, r.code, r.raw)
	}
	return r
}

// answer runs the next job and returns the conversation and the Telegram id
// of the reply.
func (e *inboxEnv) answer(text string) (string, int64) {
	e.t.Helper()
	c := e.claim("run")
	e.must(202, e.call(c, "complete", map[string]any{"reply": text}))
	id := int64(e.tg.nextID)
	if got := e.outbox(); len(got) != 1 || got[0].Body != c.Conversation.Title+"\n\n"+text {
		e.t.Fatal(got)
	}
	return c.Conversation.ID, id
}

func TestInboxOff(t *testing.T) {
	e := newTelegramEnv(t)
	if r := e.do("POST", "/v1/inbox/claim", e.identity("builder", "agent"), map[string]string{"runner": "x"}); r.code != 400 || errCode(r) != "inbox_unavailable" {
		t.Fatal(r.raw)
	}
	if r := e.do("GET", "/v1/inbox/people", e.adminKey, nil); r.code != 400 || errCode(r) != "inbox_unavailable" {
		t.Fatal(r.raw)
	}
	if r := e.say("/inbox"); !strings.HasPrefix(r.Text, "Unknown command") {
		t.Fatal(r)
	}
	if r, ok := e.send(tgMessage("/start", sara, sara, "private", e.clock)); ok {
		t.Fatal(r)
	}
}

func TestInboxConversation(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	if got := e.tg.messages(); len(got) != 1 || got[0].To != "1001" || !strings.Contains(got[0].Body, "owner can read") {
		t.Fatal(got)
	}
	first, direct := e.write(sara, "How do I\nplant garlic?", 0)
	if direct != "" {
		t.Fatal(direct)
	}
	e.write(sara, "/new Something else", 0)
	c := e.claim("run")
	if c.Conversation.Title != "How do I plant garlic?" || c.texts() != "How do I\nplant garlic?" || c.Person.Name != "Sara" ||
		c.Conversation.ThreadID != nil || !strings.Contains(c.raw, `"history":[]`) || !regexp.MustCompile(`^c[a-z2-7]{10}$`).MatchString(c.Conversation.ID) {
		t.Fatal(c.raw)
	}
	if strings.Contains(c.raw, "1001") {
		t.Fatal("the runner sees a Telegram id", c.raw)
	}
	// Another topic of the same person runs alongside; the same one waits.
	e.write(sara, "And onions?", first)
	other := e.claim("run")
	if other.Conversation.Title != "Something else" || other.texts() != "Something else" {
		t.Fatal(other.raw)
	}
	e.idle()

	e.must(200, e.call(c, "heartbeat", nil))
	e.srv.WaitBackground()
	// Shown when each of the two runs was claimed, and with the heartbeat.
	if !slices.Equal(e.tg.typing, []int64{sara, sara, sara}) {
		t.Fatal(e.tg.typing)
	}
	e.must(204, e.call(c, "thread", map[string]any{"thread_id": "mcp:1", "runner": "env1"}))
	done := e.must(202, e.call(c, "complete", map[string]any{"reply": "In autumn."}))
	reply := int64(e.tg.nextID)
	if got := e.outbox(); len(got) != 1 || got[0].To != "1001" || got[0].Body != "How do I plant garlic?\n\nIn autumn." || got[0].Buttons != nil {
		t.Fatal(got)
	}
	// A repeated complete answers the same and sends nothing.
	if r := e.must(202, e.call(c, "complete", map[string]any{"reply": "again"})); r.raw != done.raw || len(e.outbox()) != 0 {
		t.Fatal(r.raw)
	}
	for _, op := range []string{"heartbeat", "fail"} {
		if r := e.call(c, op, nil); r.code != 409 || errCode(r) != "lease_lost" {
			t.Fatal(op, r.raw)
		}
	}

	// The waiting message continues in the thread, without history.
	c2 := e.claim("run")
	if c2.texts() != "And onions?" || c2.Conversation.ThreadID == nil || *c2.Conversation.ThreadID != "mcp:1" || strings.Contains(c2.raw, `"history"`) {
		t.Fatal(c2.raw)
	}
	e.must(202, e.call(c2, "complete", map[string]any{"reply": "Spring."}))
	e.outbox()

	// A reply to the bot's message; a recreated T3 gets the transcript.
	e.write(sara, "Thanks", reply)
	c3, _ := e.tryClaim("env2")
	var hist []string
	for _, h := range c3.History {
		hist = append(hist, h.Role+":"+h.Text)
	}
	if c3.Conversation.ID != c.Conversation.ID || c3.Conversation.ThreadID != nil ||
		strings.Join(hist, "|") != "user:How do I\nplant garlic?|assistant:In autumn.|user:And onions?|assistant:Spring." {
		t.Fatal(c3.raw)
	}
	// Job calls for the wrong kind, an unknown job, and no attempt.
	e.must(400, e.call(c3, "route", map[string]any{"title": "x"}))
	e.must(404, e.do("POST", "/v1/inbox/jobs/job_x/fail", runnerTok, map[string]any{"attempt": 1}))
	e.must(400, e.call(c3, "complete", map[string]any{"attempt": 0, "reply": "x"}))
	e.must(400, e.call(c3, "complete", map[string]any{"reply": " "}))
	e.must(400, e.call(c3, "complete", map[string]any{"reply": strings.Repeat("x", 32<<10+1)}))
}

func TestInboxRouteJobs(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.allow(omar, "Omar")
	e.write(sara, "Garlic", 0)
	saras, _ := e.answer("ok")
	e.write(omar, "Taxes", 0)
	omars, omarReply := e.answer("ok")

	e.write(sara, "one", 0)
	e.write(sara, "two", 0)
	e.write(omar, "three", 0)
	r1 := e.claim("route")
	if r1.Message.Text != "one" || len(r1.Candidates) != 1 || r1.Candidates[0].ID != saras || r1.Candidates[0].LastReply != "ok" {
		t.Fatal(r1.raw)
	}
	// One route job per person at a time, in order.
	r2 := e.claim("route")
	if r2.Message.Text != "three" || r2.Candidates[0].ID != omars {
		t.Fatal(r2.raw)
	}
	e.idle()
	// Another person's conversation is refused, and the job stays held.
	if r := e.call(r1, "route", map[string]any{"conversation_id": omars}); r.code != 404 || errCode(r) != "not_found" {
		t.Fatal(r.raw)
	}
	e.must(400, e.call(r1, "route", nil))
	e.must(400, e.call(r1, "route", map[string]any{"conversation_id": saras, "title": "x"}))
	if r := e.must(200, e.call(r1, "route", map[string]any{"conversation_id": saras})); r.str("id") != saras || r.str("title") != "Garlic" {
		t.Fatal(r.raw)
	}
	e.must(409, e.call(r1, "route", map[string]any{"title": "x"}))
	run := e.claim("run")
	if run.texts() != "one" || run.Conversation.ID != saras || run.Person.Name != "Sara" {
		t.Fatal(run.raw)
	}
	r3 := e.claim("route")
	if r3.Message.Text != "two" {
		t.Fatal(r3.raw)
	}
	fresh := e.must(200, e.call(r3, "route", map[string]any{"title": " A new\n" + strings.Repeat("t", 80)})).str("title")
	if len(fresh) != 60 || !strings.HasPrefix(fresh, "A new t") {
		t.Fatal(fresh)
	}

	// Sara cannot join Omar's conversation by quoting its message ids.
	e.must(200, e.call(r2, "route", map[string]any{"title": "Other"}))
	e.write(sara, "sneaky", omarReply)
	e.write(sara, "sneaky", 2) // Omar's "Taxes" is a message in his chat, not hers
	n := 0
	for {
		c, ok := e.tryClaim("env1")
		if !ok {
			break
		}
		if c.Person.Name == "Sara" && c.Conversation.ID == omars {
			t.Fatal(c.raw)
		}
		if c.Job.Kind == "route" {
			n++
			for _, cand := range c.Candidates {
				if cand.ID == omars {
					t.Fatal(c.raw)
				}
			}
			e.must(200, e.call(c, "route", map[string]any{"title": "z"}))
		}
	}
	if n != 2 {
		t.Fatal(n, "messages were routed")
	}
}

func TestInboxLeases(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.write(sara, "hello", 0)
	c1 := e.claim("run")
	e.idle()
	// A late heartbeat still counts while nobody else has the job.
	e.clock = e.clock.Add(3 * time.Minute)
	e.must(200, e.call(c1, "heartbeat", nil))
	e.idle()
	e.write(sara, "/new x", 0) // another conversation is not blocked
	e.answer("y")
	m1 := c1.Messages[0].ID
	e.clock = e.clock.Add(2 * time.Minute)
	c2 := e.claim("run")
	if c2.Job.ID != c1.Job.ID || c2.Job.Attempt != 2 || len(c2.Messages) != 1 || c2.Messages[0].ID != m1 {
		t.Fatal(c2.raw)
	}
	for op, body := range map[string]map[string]any{
		"heartbeat": nil, "complete": {"reply": "stale"}, "fail": {"error": "stale"}, "thread": {"thread_id": "t", "runner": "r"},
	} {
		if r := e.call(c1, op, body); r.code != 409 || errCode(r) != "lease_lost" {
			t.Fatal(op, r.raw)
		}
	}
	// A failed attempt is retried after 30 s, the third one is the last.
	e.must(204, e.call(c2, "thread", map[string]any{"thread_id": "mcp:9", "runner": "env1"}))
	e.must(204, e.call(c2, "fail", map[string]any{"error": "boom"}))
	e.must(409, e.call(c2, "complete", map[string]any{"reply": "late"}))
	e.idle()
	e.clock = e.clock.Add(30 * time.Second)
	c3 := e.claim("run")
	if c3.Job.Attempt != 3 || len(e.outbox()) != 0 {
		t.Fatal(c3.raw)
	}
	e.must(400, e.call(c3, "fail", map[string]any{"error": "x", "thread_url": "javascript:1"}))
	e.must(204, e.call(c3, "fail", map[string]any{"error": "boom", "thread_url": "https://t3.example/t/9"}))
	got := e.outbox()
	if len(got) != 2 || got[0].To != "1001" || !strings.Contains(got[0].Body, "went wrong") || strings.Contains(got[0].Body, "boom") ||
		got[1].To != "555" || !strings.Contains(got[1].Body, "boom") || !strings.Contains(got[1].Body, "mcp:9") || got[1].Link != "https://t3.example/t/9" {
		t.Fatal(got)
	}
	e.idle()

	// Three leases that ran out end the job too.
	e.write(sara, "/new crash", 0)
	for range 3 {
		e.claim("run")
		e.clock = e.clock.Add(store.InboxLease)
	}
	e.idle()
	if got := e.outbox(); len(got) != 2 || !strings.Contains(got[1].Body, "lease ran out") {
		t.Fatal(got)
	}
	if n := e.srv.mInboxJobs.Value("run", "failed"); n != 2 {
		t.Fatal(n)
	}
}

func TestInboxDeny(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.allow(omar, "Omar")
	e.write(sara, "Garlic", 0)
	conv, _ := e.answer("ok")
	e.write(omar, "Taxes", 0)
	omars, _ := e.answer("ok")
	site := makeTarGz(t, file("index.html", "x"))
	links := map[string]string{}
	for _, id := range []string{conv, omars} {
		e.must(200, e.publish(runnerTok, id+"-page", site, ""))
		links[id] = e.must(200, e.do("POST", "/v1/inbox/conversations/"+id+"/shares", runnerTok, map[string]any{"page": id + "-page"})).str("id")
	}

	e.write(sara, "/new running", 0)
	running := e.claim("run")
	e.write(sara, "/new retrying", 0)
	retrying := e.claim("run")
	e.must(204, e.call(retrying, "fail", map[string]any{"error": "x"}))
	e.write(sara, "/new done", 0)
	finished := e.claim("run")
	e.must(202, e.call(finished, "complete", map[string]any{"reply": "never sent"}))
	e.write(sara, "waiting", 0)
	// A reply the sender holds already, when the denial lands.
	inFlight, err := e.st.ClaimDue(t.Context(), e.clock, e.clock.Add(time.Minute), 5)
	if err != nil || len(inFlight) != 1 {
		t.Fatal(inFlight, err)
	}

	del := func() resp { return e.do("DELETE", "/v1/share-users/telegram:1001", e.adminKey, nil) }
	e.must(204, del())
	for _, c := range []claimed{running, retrying, finished} {
		if r := e.call(c, "complete", map[string]any{"reply": "x"}); r.code != 409 {
			t.Fatal(r.raw)
		}
	}
	if status, _ := e.srv.attempt(t.Context(), inFlight[0]); status != store.StatusFailed {
		t.Fatal(status)
	}
	e.clock = e.clock.Add(time.Hour)
	if got := e.outbox(); len(got) != 0 {
		t.Fatal(got)
	}
	if s := e.shares(); len(s) != 1 || s[0]["id"] != links[omars] {
		t.Fatal(s)
	}
	if _, ok := e.fake.Object("pages", shareKey(links[conv])); ok {
		t.Fatal("the link still works")
	}
	if r := e.do("POST", "/v1/inbox/conversations/"+conv+"/shares", runnerTok, map[string]any{"page": conv + "-page"}); r.code != 403 {
		t.Fatal(r.raw)
	}
	for _, text := range []string{"hello?", "/start"} {
		if _, direct := e.write(sara, text, 0); direct != "" {
			t.Fatal(direct)
		}
	}
	e.idle()
	if len(e.outbox()) != 0 {
		t.Fatal("wrote to a denied person or asked again")
	}
	e.must(404, del())
	e.must(404, e.do("DELETE", "/v1/share-users/telegram:9", e.adminKey, nil))

	// Allowed again: old jobs stay dead, new messages work.
	e.allow(sara, "Sara")
	e.must(409, e.call(running, "complete", map[string]any{"reply": "x"}))
	e.write(sara, "/new back", 0)
	e.answer("hi")
}

func TestInboxShares(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.allow(omar, "Omar")
	e.write(sara, "Garlic", 0)
	saras, _ := e.answer("ok")
	e.write(omar, "Taxes", 0)
	omars, _ := e.answer("ok")
	site := makeTarGz(t, file("index.html", "x"))
	page := saras + "-report"
	e.must(200, e.publish(runnerTok, page, site, ""))
	builder := e.identity("builder", "agent")
	e.must(200, e.publish(builder, saras+"-foreign", site, ""))
	e.must(200, e.publish(runnerTok, "plain", site, ""))

	e.must(200, e.publish(runnerTok, "caaaaaaaaaa-x", site, ""))

	share := func(tok, conv, page string) resp {
		return e.do("POST", "/v1/inbox/conversations/"+conv+"/shares", tok, map[string]any{"page": page, "ttl_days": 2})
	}
	for _, c := range []struct {
		tok, conv, page string
		code            int
	}{
		{runnerTok, omars, page, 403},               // made for someone else
		{runnerTok, saras, "plain", 403},            // for nobody
		{runnerTok, saras, saras + "-foreign", 403}, // another identity's page
		{runnerTok, "caaaaaaaaaa", "caaaaaaaaaa-x", 403},
		{runnerTok, saras, saras + "-missing", 404},
		{e.adminKey, saras, page, 403},
		{builder, saras, page, 403},
	} {
		if r := share(c.tok, c.conv, c.page); r.code != c.code {
			t.Fatal(c, r.raw)
		}
	}
	r := e.must(200, share(runnerTok, saras, page))
	id := r.str("id")
	if !strings.HasPrefix(r.str("url"), "https://share.atrin.dev/"+id+".") || r.str("expires_at") != rfc3339(e.clock.Add(48*time.Hour)) || strings.Contains(r.raw, "Sara") {
		t.Fatal(r.raw)
	}
	if rec, _ := e.fake.Object("pages", shareKey(id)); strings.Contains(string(rec), "conversation") || strings.Contains(string(rec), "Sara") {
		t.Fatal(string(rec))
	}
	if s := e.shares(); len(s) != 1 || s[0]["person"] != "Sara" || s[0]["conversation"] != saras {
		t.Fatal(s)
	}
	if v := e.do("GET", "/v1/shares", e.identity("panel", "viewer"), nil); strings.Contains(v.raw, "Sara") {
		t.Fatal(v.raw)
	}
	list := e.say("/shares")
	if !strings.Contains(list.Text, "inbox link for Sara") || !slices.Equal(buttonData(list), []string{"R" + id}) {
		t.Fatal(list)
	}
	e.press("R"+id, list.Text)
	if len(e.shares()) != 0 {
		t.Fatal(e.shares())
	}
	// Revoked links still count towards the 20 a day.
	for range 19 {
		e.must(200, share(runnerTok, saras, page))
	}
	if r := share(runnerTok, saras, page); r.code != 403 || !strings.Contains(r.raw, "daily limit") {
		t.Fatal(r.raw)
	}
	if n := len(e.fake.Keys("pages", "shares/")); n != 19 {
		t.Fatal(n)
	}
	e.clock = e.clock.Add(24 * time.Hour)
	e.must(200, share(runnerTok, saras, page))
	// The ordinary share endpoint still needs the owner.
	if r := e.do("POST", "/v1/pages/"+page+"/shares", runnerTok, nil); r.code != 403 || errCode(r) != "grant_required" {
		t.Fatal(r.raw)
	}
}

func TestInboxAccessRequests(t *testing.T) {
	e := newInboxEnv(t)
	start := func(id int64) {
		u := e.update(id, "/start", 0)
		u.Message.From.FirstName, u.Message.From.LastName = "Sa‮ra\n", strings.Repeat("x", 100)
		if got := e.handle(u); got != "" {
			t.Fatal(got)
		}
	}
	if _, direct := e.write(sara, "hi", 0); direct != "" || len(e.outbox()) != 0 {
		t.Fatal("answered a stranger")
	}
	start(sara)
	got := e.outbox()
	if len(got) != 2 || got[0].To != "555" || got[1].To != "1001" || !strings.Contains(got[1].Body, "request was sent") ||
		!strings.Contains(got[0].Body, "Name: Sara "+strings.Repeat("x", 59)+"\nTelegram ID: 1001") {
		t.Fatal(got)
	}
	data := buttonData(provider.TelegramReply{Buttons: got[0].Buttons})
	if len(data) != 2 {
		t.Fatal(data)
	}
	start(sara) // once per person
	for id := int64(2001); id <= 2010; id++ {
		start(id) // and five a day
	}
	if got := e.outbox(); len(got) != 8 {
		t.Fatal(len(got))
	}
	// Someone else cannot press the owner's button.
	q := &provider.TelegramCallback{ID: "q", From: provider.TelegramUser{ID: sara}, Data: data[0], Message: &provider.TelegramMessage{Chat: provider.TelegramChat{ID: sara, Type: "private"}}}
	if r, ok := e.send(provider.TelegramUpdate{CallbackQuery: q}); ok {
		t.Fatal(r)
	}
	if r := e.press(data[1], ""); r.Edit != 99 || !strings.HasPrefix(r.Text, "Ignored Sara") {
		t.Fatal(r)
	}
	if e.write(sara, "hi", 0); len(e.outbox()) != 0 {
		t.Fatal("answered an ignored person")
	}
	if r := e.press(data[0], ""); r.Edit != 99 || !strings.Contains(r.Text, "can use the inbox") {
		t.Fatal(r)
	}
	if got := e.outbox(); len(got) != 1 || got[0].To != "1001" || !strings.Contains(got[0].Body, "AI agent") {
		t.Fatal(got)
	}
	e.write(sara, "hi", 0)
	e.answer("hello")
	// An old Allow button does not undo a denial.
	e.must(204, e.do("DELETE", "/v1/share-users/telegram:1001", e.adminKey, nil))
	if r := e.press(data[0], ""); !strings.Contains(r.Text, "removed since") {
		t.Fatal(r)
	}
	if _, err := e.st.InboxPersonByTelegram(t.Context(), 2010); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	// Groups never count, even with an allowed person in them.
	e.allow(omar, "Omar")
	if e.handle(tgMessage("hi", omar, -100, "group", e.clock)) != "" {
		t.Fatal("answered a group")
	}
	e.idle()
}

// threads returns the button labels of /threads.
func (e *inboxEnv) threads(from int64) string {
	e.t.Helper()
	e.write(from, "/threads", 0)
	all := e.bot.all()
	var out []string
	for _, row := range all[len(all)-1].Buttons {
		for _, b := range row {
			out = append(out, b.Text)
		}
	}
	return strings.Join(out, "|")
}

func TestInboxPersonCommands(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	if _, d := e.write(sara, "/threads", 0); !strings.Contains(d, "no open threads") {
		t.Fatal(d)
	}
	if _, d := e.write(sara, "/help", 0); !strings.Contains(d, "/threads") || strings.Contains(d, "/share") {
		t.Fatal(d)
	}
	if _, d := e.write(sara, "", 0); d != "I can only read text for now." {
		t.Fatal(d)
	}
	e.write(sara, "Garlic", 0)
	garlic, reply := e.answer("ok")
	newCmd := e.update(sara, "/new", 0)
	if d := e.handle(newCmd); !strings.Contains(d, "next message") {
		t.Fatal(d)
	}
	e.clock = e.clock.Add(time.Second)
	e.write(sara, "Onions", 0)
	if c := e.claim("run"); c.Conversation.Title != "Onions" {
		t.Fatal(c.raw)
	}
	// The redelivered /new does not affect the message after it.
	e.handle(newCmd)
	e.write(sara, "more", 0)
	e.idle() // pinned to Onions, which is being answered
	if got := e.threads(sara); got != "• Onions|Garlic|+ New thread|Sort by topic" {
		t.Fatal(got)
	}
	// Closed after 14 days; a reply reopens it.
	e.clock = e.clock.Add(15 * 24 * time.Hour)
	if _, d := e.write(sara, "/threads", 0); !strings.Contains(d, "no open threads") {
		t.Fatal(d)
	}
	e.write(sara, "back", reply)
	if got := e.threads(sara); got != "Garlic|+ New thread" { // Onions is closed, and so not pinned any more
		t.Fatal(got)
	}
	for {
		c, ok := e.tryClaim("env1")
		if !ok {
			t.Fatal("no run job for the reopened conversation")
		}
		if c.Conversation.ID == garlic && c.texts() == "back" {
			break
		}
	}
}

func TestInboxLimits(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	for range 22 {
		e.write(sara, "/new x", 0)
	}
	if n, _ := e.st.CountInboxQueued(t.Context()); n != 20 {
		t.Fatal(n)
	}
	if got := e.outbox(); len(got) != 1 || !strings.Contains(got[0].Body, "too many") {
		t.Fatal(got)
	}
	drain := func() {
		for {
			c, ok := e.tryClaim("env1")
			if !ok {
				break
			}
			e.must(202, e.call(c, "complete", map[string]any{"reply": "ok"}))
		}
		e.outbox()
	}
	drain()
	for range 15 {
		e.write(sara, "/new x", 0)
	}
	if n, _ := e.st.CountInboxQueued(t.Context()); n != 10 { // 30 an hour
		t.Fatal(n)
	}
	if got := e.outbox(); len(got) != 0 { // told already
		t.Fatal(got)
	}
	total := 30
	for range 6 {
		drain()
		e.clock = e.clock.Add(time.Hour)
		for range 20 {
			e.write(sara, "/new x", 0)
		}
		n, _ := e.st.CountInboxQueued(t.Context())
		total += n
	}
	if total != 50 {
		t.Fatal(total)
	}
}

func TestInboxOwner(t *testing.T) {
	e := newInboxEnv(t)
	// Not allowed: as without an inbox.
	if r := e.say("hello"); !strings.HasPrefix(r.Text, "Unknown command") {
		t.Fatal(r)
	}
	if r := e.say("/inbox"); !strings.Contains(r.Text, "Nobody") {
		t.Fatal(r)
	}
	e.allow(tgOwner, "Me")
	old := e.update(tgOwner, "hello", 0)
	old.Message.Date = e.clock.Add(-time.Hour).Unix() // no age limit here
	if d := e.handle(old); d != "" {
		t.Fatal(d)
	}
	for text, want := range map[string]string{"/help": "/share <page>", "/shares": "No public links", "/share nope": `No page "nope"`, "/threads": "sorted by topic"} {
		if r := e.say(text); !strings.Contains(r.Text, want) {
			t.Fatal(text, r)
		}
	}
	r := e.say("/inbox")
	if !strings.Contains(r.Text, "Me (555): 1 queued, 0 running") || !slices.Equal(buttonData(r), []string{"z1"}) {
		t.Fatal(r)
	}
	if r := e.press("z1", r.Text); r.Edit != 99 || !strings.Contains(r.Text, "paused") || !slices.Equal(buttonData(r), []string{"z0"}) {
		t.Fatal(r)
	}
	e.idle()
	if r := e.do("GET", "/v1/inbox/people", e.adminKey, nil); r.body["paused"] != true || !strings.Contains(r.raw, `"telegram_id":555,"name":"Me","status":"allowed","queued":1,"running":0`) {
		t.Fatal(r.raw)
	}
	e.must(204, e.do("DELETE", "/v1/inbox/pause", e.adminKey, nil))
	e.answer("hi")
	e.must(204, e.do("PUT", "/v1/inbox/pause", e.adminKey, nil))
	e.write(tgOwner, "/new x", 0)
	e.idle()
}

// The poller moves its offset past a message only once it is stored.
func TestInboxPollerRetriesFailedWrites(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	db, err := sql.Open("sqlite", "file:"+e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER broken BEFORE INSERT ON inbox_messages WHEN NEW.text = '/new two' OR NEW.text = 'two'
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	batch := []provider.TelegramUpdate{e.update(sara, "/new one", 0), e.update(sara, "/new two", 0), e.update(sara, "/new three", 0)}
	ctx, cancel := context.WithCancel(t.Context())
	bot := &pollBot{fakeBot: fakeBot{cancel: cancel}, updates: batch}
	bot.onPoll = func(n int) {
		if n == 2 {
			if c, _ := e.st.CountInboxQueued(t.Context()); c != 1 {
				t.Error("stored", c)
			}
			if _, err := db.Exec(`DROP TRIGGER broken`); err != nil {
				t.Error(err)
			}
		}
	}
	e.srv.RunTelegramCommands(ctx, bot)
	if !slices.Equal(bot.offsets, []int64{0, 2, 4}) {
		t.Fatal(bot.offsets)
	}
	if bot.commands[0].Command != "new" { // the person's menu, set after the owner's
		t.Fatal(bot.commands)
	}
	// After a restart Telegram delivers the last batch again.
	for _, u := range batch {
		e.handle(u)
	}
	var got []string
	for {
		c, ok := e.tryClaim("env1")
		if !ok {
			break
		}
		got = append(got, c.texts())
	}
	if !slices.Equal(got, []string{"one", "two", "three"}) || e.srv.mInboxMessages.Value("duplicate") != 3 {
		t.Fatal(got)
	}
}

// pollBot returns the updates at or above the offset, as Telegram does.
type pollBot struct {
	fakeBot
	updates []provider.TelegramUpdate
	onPoll  func(n int)
}

func (b *pollBot) GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]provider.TelegramUpdate, error) {
	b.offsets = append(b.offsets, offset)
	b.onPoll(len(b.offsets))
	var out []provider.TelegramUpdate
	for _, u := range b.updates {
		if u.UpdateID >= offset {
			out = append(out, u)
		}
	}
	if out == nil {
		b.cancel()
	}
	return out, nil
}

func TestInboxLongReply(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.write(sara, "Long", 0)
	c := e.claim("run")
	line := strings.Repeat("é", 99) + "\n"
	e.must(202, e.call(c, "complete", map[string]any{"reply": strings.Repeat(line, 90)}))
	// The first part fails once: the others wait for it.
	e.tg.fail = []error{provider.Transientf("flaky")}
	if got := e.outbox(); len(got) != 0 {
		t.Fatal(len(got))
	}
	e.clock = e.clock.Add(time.Minute)
	first := int64(e.tg.nextID)
	got := e.outbox()
	if len(got) != 3 || !strings.HasPrefix(got[0].Body, "Long\n\n") {
		t.Fatal(len(got))
	}
	all := ""
	for _, m := range got {
		if len([]rune(m.Body)) > 4096 || strings.HasSuffix(m.Body, "\n") {
			t.Fatal(len(m.Body))
		}
		all += m.Body + "\n"
	}
	if all != "Long\n\n"+strings.Repeat(line, 90) {
		t.Fatal("text changed")
	}
	// Any part leads back to the conversation.
	for i := range int64(3) {
		e.write(sara, "re", first+i)
	}
	if r := e.claim("run"); r.Conversation.ID != c.Conversation.ID || r.texts() != "re|re|re" {
		t.Fatal(r.raw)
	}
}

func TestSplitTelegram(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"short", []string{"short"}},
		{" \n ", nil},
		{"0123456\n89abc", []string{"0123456", "89abc"}},
		{"0123456789\n  x", []string{"0123456789", "  x"}},
		{"0123456 89abc", []string{"0123456", "89abc"}},
		{"0\n23456789abc", []string{"0\n23456789", "abc"}},
		{strings.Repeat("😀", 6), []string{strings.Repeat("😀", 5), "😀"}},
		{strings.Repeat("a", 45), []string{strings.Repeat("a", 10), strings.Repeat("a", 10), strings.Repeat("a", 10), strings.Repeat("a", 15)}},
	} {
		if got := splitTelegram(c.in, 10, 4); !slices.Equal(got, c.want) {
			t.Errorf("%q: %q", c.in, got)
		}
	}
}

func TestInboxPrivacyAndSweep(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	e.write(sara, "Secret garlic", 0)
	c := e.claim("run")
	id := e.must(202, e.call(c, "complete", map[string]any{"reply": "Secret answer"})).str("id")
	e.outbox()
	viewer := e.do("GET", "/v1/messages", e.identity("panel", "viewer"), nil)
	if strings.Contains(viewer.raw, "ecret") || strings.Contains(viewer.raw, "1001") || !strings.Contains(viewer.raw, id) {
		t.Fatal(viewer.raw)
	}
	if r := e.do("GET", "/v1/messages", e.adminKey, nil); !strings.Contains(r.raw, "Secret answer") {
		t.Fatal(r.raw)
	}
	mine := e.do("GET", "/v1/messages", runnerTok, nil)
	if strings.Contains(mine.raw, "1001") || !strings.Contains(mine.raw, id) || !strings.Contains(mine.raw, `"to":"inbox:`+c.Conversation.ID) {
		t.Fatal(mine.raw)
	}
	e.do("POST", "/v1/messages", runnerTok, send("to the owner"))
	// The inbox grants no other messaging right.
	if r := e.do("POST", "/v1/messages", runnerTok, send("x", "to", "telegram:1001")); r.code != 403 {
		t.Fatal(r.raw)
	}

	e.clock = e.clock.Add(29 * 24 * time.Hour)
	e.srv.SweepInbox(t.Context())
	if _, err := e.st.GetMessage(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	e.clock = e.clock.Add(24 * time.Hour)
	e.srv.SweepInbox(t.Context())
	if _, err := e.st.GetMessage(t.Context(), id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	e.must(404, e.call(c, "heartbeat", nil))
	msgs, _ := e.st.ListMessages(t.Context(), "", 100)
	for _, m := range msgs {
		if m.Inbox != "" {
			t.Fatal(m)
		}
	}
	if len(msgs) == 0 {
		t.Fatal("other messages were swept")
	}
	if r := e.do("GET", "/v1/inbox/people", e.adminKey, nil); !strings.Contains(r.raw, "Sara") {
		t.Fatal(r.raw)
	}
}

func TestInboxLongPoll(t *testing.T) {
	e := newInboxEnv(t)
	e.allow(sara, "Sara")
	for _, bad := range []string{"26", "-1", "x", ""} {
		e.must(400, e.do("POST", "/v1/inbox/claim?wait="+bad, runnerTok, map[string]string{"runner": "a"}))
	}
	e.must(400, e.do("POST", "/v1/inbox/claim", runnerTok, map[string]string{}))
	e.must(403, e.do("POST", "/v1/inbox/claim", e.adminKey, map[string]string{"runner": "a"}))

	poll := func() (chan resp, time.Time) {
		out := make(chan resp, 1)
		go func() { out <- e.do("POST", "/v1/inbox/claim?wait=25", runnerTok, map[string]string{"runner": "a"}) }()
		time.Sleep(50 * time.Millisecond)
		return out, time.Now()
	}
	// The store stays usable while a claim waits, and a message ends the wait.
	got, at := poll()
	e.write(sara, "hello", 0)
	if r := <-got; r.code != 200 || time.Since(at) > time.Second {
		t.Fatal(r.raw, time.Since(at))
	}

	// Shutdown ends it too.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: e.srv}
	go srv.Serve(ln)
	code := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", "http://"+ln.Addr().String()+"/v1/inbox/claim?wait=25", strings.NewReader(`{"runner":"a"}`))
		req.Header.Set("Authorization", "Bearer "+runnerTok)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			code <- 0
			return
		}
		r.Body.Close()
		code <- r.StatusCode
	}()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	e.srv.BeginShutdown()
	if err := srv.Shutdown(t.Context()); err != nil || time.Since(start) > 2*time.Second {
		t.Fatal(err, time.Since(start))
	}
	if c := <-code; c != 204 {
		t.Fatal(c)
	}
}
