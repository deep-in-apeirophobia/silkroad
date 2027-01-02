package server

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

const (
	aliceDID    = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
	pdsBobDID   = "did:plc:bbbbbbbbbbbbbbbbbbbbbbbb"
	aliceHandle = "alice.pds.example.com"
	aliceTG     = 777
)

var binding1, binding2 = strings.Repeat("1", 64), strings.Repeat("2", 64)

type sentCode struct {
	chat int64
	text string
}

type fakePDSBot struct {
	*fakeBot
	codes   []sentCode
	deleted []int64
	sendErr error
	block   chan struct{} // if set, SendCode waits for it
}

func (f *fakePDSBot) Username(context.Context) (string, error) { return "test_bot", nil }

func (f *fakePDSBot) SendCode(ctx context.Context, chat int64, text string) (int64, error) {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return 0, errors.New(f.sendErr.Error() + ": " + text)
	}
	f.codes = append(f.codes, sentCode{chat, text})
	return int64(len(f.codes)), nil
}

func (f *fakePDSBot) DeleteMessage(ctx context.Context, chat, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return nil
}

type pdsEnv struct {
	*env
	bot *fakePDSBot
	key string
	log *syncBuffer
}

func newPDSEnv(t *testing.T) *pdsEnv {
	bot, log := &fakePDSBot{fakeBot: &fakeBot{}}, &syncBuffer{}
	e := newEnv(t, func(c *Config) {
		c.TelegramOwner = tgOwner
		c.PDSLogin = PDSLoginConfig{Identity: "pds", Bot: bot}
		c.Logger = slog.New(slog.NewTextHandler(log, nil))
	})
	return &pdsEnv{env: e, bot: bot, key: e.identity("pds", "agent"), log: log}
}

func (e *pdsEnv) invite(handle, did string, user int64) resp {
	e.t.Helper()
	b := map[string]any{"handle": handle, "telegram_user_id": user}
	if did != "" {
		b["did"] = did
	}
	return e.do("POST", "/v1/pds/users", e.adminKey, b)
}

func (e *pdsEnv) press(link string, from, chat int64, typ string) {
	_, token, _ := strings.Cut(link, "?start=")
	e.srv.handleTelegramUpdate(e.t.Context(), e.bot, tgMessage("/start "+token, from, chat, typ, e.clock))
}

func (e *pdsEnv) linkAlice() {
	e.t.Helper()
	r := e.invite(aliceHandle, aliceDID, aliceTG)
	if r.code != 201 {
		e.t.Fatal(r.raw)
	}
	e.press(r.str("link"), aliceTG, aliceTG, "private")
	if s := e.status(aliceHandle); s != "active" {
		e.t.Fatal(s)
	}
}

func (e *pdsEnv) status(handle string) string {
	u, err := e.st.PDSUser(e.t.Context(), handle)
	if err != nil {
		return err.Error()
	}
	return pdsUserJSON(u).Status
}

func (e *pdsEnv) start(did, binding string) resp {
	e.t.Helper()
	r := e.do("POST", "/v1/pds/login/start", e.key, map[string]string{"did": did, "binding": binding, "app": "app.example.com"})
	if e.bot.block == nil {
		e.srv.WaitBackground()
	}
	return r
}

func (e *pdsEnv) verify(challenge, binding, code string) resp {
	e.t.Helper()
	r := e.do("POST", "/v1/pds/login/verify", e.key, map[string]string{"challenge": challenge, "binding": binding, "code": code})
	if e.bot.block == nil {
		e.srv.WaitBackground()
	}
	return r
}

var codeRE = regexp.MustCompile(`^(\d{4}) (\d{4}) `)

func (e *pdsEnv) lastCode() string {
	e.t.Helper()
	m := codeRE.FindStringSubmatch(e.bot.codes[len(e.bot.codes)-1].text)
	if m == nil {
		e.t.Fatal(e.bot.codes)
	}
	return m[1] + m[2]
}

func wrong(code string) string {
	if code[0] == '0' {
		return "1" + code[1:]
	}
	return "0" + code[1:]
}

func TestPDSLinkNeedsTheNamedUserInAPrivateChat(t *testing.T) {
	e := newPDSEnv(t)
	r := e.invite(aliceHandle, "", aliceTG)
	if r.code != 201 || !strings.HasPrefix(r.str("link"), "https://t.me/test_bot?start=") || r.str("status") != "pending" {
		t.Fatal(r.raw)
	}
	link := r.str("link")
	_, token, _ := strings.Cut(link, "?start=")

	// In a group, or from an owner who is not the named user.
	e.press(link, aliceTG, -100, "group")
	if len(e.bot.all()) != 0 || e.status(aliceHandle) != "pending" {
		t.Fatal("linked from a group", e.bot.all())
	}
	e.press(link, 888, 888, "private")
	if got := e.bot.all(); len(got) != 1 || got[0].ChatID != 888 || !strings.Contains(got[0].Text, "888") || strings.Contains(got[0].Text, "777") {
		t.Fatal(got)
	}
	if e.status(aliceHandle) != "pending" {
		t.Fatal("linked to the wrong user")
	}
	// A new link replaces the old one.
	link2 := e.invite(aliceHandle, "", aliceTG).str("link")
	e.press(link, aliceTG, aliceTG, "private")
	if len(e.bot.all()) != 1 || e.status(aliceHandle) != "pending" {
		t.Fatal("a replaced link still works")
	}
	e.press(link2, aliceTG, aliceTG, "private")
	if e.status(aliceHandle) != "verified" {
		t.Fatal(e.status(aliceHandle))
	}
	// Used up.
	n := len(e.bot.all())
	e.press(link2, aliceTG, aliceTG, "private")
	if len(e.bot.all()) != n {
		t.Fatal("a used link was answered")
	}
	// No code before there is an account.
	if e.start(aliceDID, binding1).code != 200 || len(e.bot.codes) != 0 {
		t.Fatal("sent a code without an account")
	}
	if r := e.do("PUT", "/v1/pds/users/"+aliceHandle+"/did", e.adminKey, map[string]string{"did": aliceDID}); r.code != 200 || r.str("status") != "active" {
		t.Fatal(r.raw)
	}
	if strings.Contains(e.log.String(), token) {
		t.Fatal("link token in the log")
	}
	if raw := e.do("GET", "/v1/pds/users", e.adminKey, nil).raw; strings.Contains(raw, "link") {
		t.Fatal(raw)
	}
}

func TestPDSLinkExpires(t *testing.T) {
	e := newPDSEnv(t)
	link := e.invite(aliceHandle, aliceDID, aliceTG).str("link")
	e.clock = e.clock.Add(pdsLinkTTL)
	e.press(link, aliceTG, aliceTG, "private")
	if e.status(aliceHandle) != "pending" {
		t.Fatal("expired link worked")
	}
}

func TestPDSLinksDoNotOpenOwnerCommands(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	n := len(e.bot.all())
	for _, text := range []string{"/help", "/start", "/shares", "/share site", "/start " + strings.Repeat("x", 32), "hi"} {
		e.srv.handleTelegramUpdate(t.Context(), e.bot, tgMessage(text, aliceTG, aliceTG, "private", e.clock))
	}
	q := &provider.TelegramCallback{ID: "q", From: provider.TelegramUser{ID: aliceTG}, Data: "R0123456789abcdef0123456789abcdef",
		Message: &provider.TelegramMessage{Chat: provider.TelegramChat{ID: aliceTG, Type: "private"}}}
	e.srv.handleTelegramUpdate(t.Context(), e.bot, provider.TelegramUpdate{CallbackQuery: q})
	if got := e.bot.all(); len(got) != n || len(e.bot.answered) != 0 {
		t.Fatalf("a linked user got owner replies: %v", got[n:])
	}
	// The owner's own commands still work, and the owner can have an account.
	e.srv.handleTelegramUpdate(t.Context(), e.bot, tgMessage("/start", tgOwner, tgOwner, "private", e.clock))
	if got := e.bot.all(); len(got) != n+1 || got[n].ChatID != tgOwner {
		t.Fatal(got)
	}
	e.press(e.invite("me.pds.example.com", pdsBobDID, tgOwner).str("link"), tgOwner, tgOwner, "private")
	if e.status("me.pds.example.com") != "active" {
		t.Fatal(e.status("me.pds.example.com"))
	}
}

func TestPDSLinkConflicts(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	if r := e.invite(aliceHandle, aliceDID, 999); r.code != 409 {
		t.Fatal(r.raw)
	}
	if r := e.invite("other.pds.example.com", aliceDID, 999); r.code != 409 {
		t.Fatal("one DID, two handles:", r.raw)
	}
	if r := e.do("PUT", "/v1/pds/users/"+aliceHandle+"/did", e.adminKey, map[string]string{"did": pdsBobDID}); r.code != 409 {
		t.Fatal("DID replaced:", r.raw)
	}
	for _, b := range []map[string]any{
		{"handle": "alice", "telegram_user_id": 1},
		{"handle": "Alice.pds.example.com", "telegram_user_id": 1},
		{"handle": aliceHandle, "telegram_user_id": -100},
		{"handle": aliceHandle},
		{"handle": aliceHandle, "telegram_user_id": 1, "did": "did:key:x"},
	} {
		if r := e.do("POST", "/v1/pds/users", e.adminKey, b); r.code != 400 {
			t.Errorf("%v: %s", b, r.raw)
		}
	}
	// A pending link does not count as verified.
	e.invite("bob.pds.example.com", "", 1)
	if r := e.do("PUT", "/v1/pds/users/bob.pds.example.com/did", e.adminKey, map[string]string{"did": pdsBobDID}); r.code != 409 {
		t.Fatal(r.raw)
	}
}

func TestPDSLoginOnce(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	r := e.start(aliceDID, binding1)
	if r.code != 200 || len(e.bot.codes) != 1 || e.bot.codes[0].chat != aliceTG {
		t.Fatal(r.raw, e.bot.codes)
	}
	if txt := e.bot.codes[0].text; !strings.Contains(txt, aliceHandle) || !strings.Contains(txt, "app.example.com") {
		t.Fatal(txt)
	}
	id, code := r.str("challenge"), e.lastCode()
	if v := e.verify(id, binding2, code); v.code != 422 {
		t.Fatal("worked in another browser:", v.raw)
	}
	if v := e.verify(id, binding1, wrong(code)); v.code != 422 || len(e.bot.deleted) != 0 {
		t.Fatal(v.raw)
	}
	if v := e.verify(id, binding1, code); v.code != 200 || v.str("did") != aliceDID {
		t.Fatal(v.raw)
	}
	if len(e.bot.deleted) != 1 {
		t.Fatal("code message kept")
	}
	if v := e.verify(id, binding1, code); v.code != 422 {
		t.Fatal("code worked twice")
	}
	// Nothing about the code is kept: not in the log, not as a message.
	if l := e.log.String(); strings.Contains(l, code) || strings.Contains(l, code[:4]+" "+code[4:]) {
		t.Fatal("code in the log")
	}
	if msgs, _ := e.st.ListMessages(t.Context(), "", 100); len(msgs) != 0 {
		t.Fatal("code stored as a message", msgs)
	}
}

func TestPDSLoginAttemptsAndExpiry(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	id := e.start(aliceDID, binding1).str("challenge")
	code := e.lastCode()
	for range pdsMaxAttempts {
		e.verify(id, binding1, wrong(code))
	}
	if v := e.verify(id, binding1, code); v.code != 422 || len(e.bot.deleted) != 1 {
		t.Fatal("no attempt limit", v.raw)
	}

	e.clock = e.clock.Add(time.Minute)
	id = e.start(aliceDID, binding1).str("challenge")
	code = e.lastCode()
	e.clock = e.clock.Add(pdsCodeTTL)
	if v := e.verify(id, binding1, code); v.code != 422 {
		t.Fatal("expired code worked")
	}
	e.srv.forgetPDSMessages(e.srv.pdsLogins.dropExpired(e.clock))
	e.srv.WaitBackground()
	if len(e.bot.deleted) != 2 || len(e.srv.pdsLogins.open) != 0 {
		t.Fatal("expired message kept", e.bot.deleted)
	}
}

func TestPDSLoginThrottle(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	if e.start(aliceDID, binding1).code != 200 || e.start(aliceDID, binding2).code != 429 {
		t.Fatal("no minimum interval")
	}
	for range pdsStartsPerHour - 1 {
		e.clock = e.clock.Add(pdsMinInterval)
		if r := e.start(aliceDID, binding1); r.code != 200 {
			t.Fatal(r.raw)
		}
	}
	e.clock = e.clock.Add(pdsMinInterval)
	if e.start(aliceDID, binding1).code != 429 || len(e.bot.codes) != pdsStartsPerHour {
		t.Fatal("no hourly limit")
	}
	if e.start(pdsBobDID, binding1).code != 200 {
		t.Fatal("one account's limit hit another")
	}
	e.clock = e.clock.Add(time.Hour)
	if e.start(aliceDID, binding1).code != 200 {
		t.Fatal("limit does not lift")
	}
}

// Someone else starting a sign-in must not cancel the real one.
func TestPDSLoginsAreIndependent(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	id := e.start(aliceDID, binding1).str("challenge")
	code := e.lastCode()
	e.clock = e.clock.Add(pdsMinInterval)
	other := e.start(aliceDID, binding2).str("challenge")
	if v := e.verify(other, binding2, code); v.code != 422 {
		t.Fatal("a code worked for another sign-in")
	}
	if v := e.verify(id, binding1, code); v.code != 200 {
		t.Fatal(v.raw)
	}
}

func TestPDSLoginUnlinkedLooksTheSame(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	a, b := e.start(aliceDID, binding1), e.start(pdsBobDID, binding1)
	if a.code != b.code || len(a.str("challenge")) != len(b.str("challenge")) || len(a.body) != len(b.body) {
		t.Fatal(a.raw, b.raw)
	}
	if len(e.bot.codes) != 1 || e.start(pdsBobDID, binding1).code != 429 {
		t.Fatal("differs")
	}
}

func TestPDSUnlinkStopsPendingCodes(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	id := e.start(aliceDID, binding1).str("challenge")
	code := e.lastCode()
	if r := e.do("DELETE", "/v1/pds/users/"+aliceHandle, e.adminKey, nil); r.code != 204 {
		t.Fatal(r.raw)
	}
	if v := e.verify(id, binding1, code); v.code != 422 || len(e.bot.deleted) != 1 {
		t.Fatal(v.raw)
	}
	if e.do("DELETE", "/v1/pds/users/"+aliceHandle, e.adminKey, nil).code != 404 {
		t.Fatal("unlinked twice")
	}
	// Lost Telegram access: link again, to another user.
	e.press(e.invite(aliceHandle, aliceDID, 999).str("link"), 999, 999, "private")
	e.clock = e.clock.Add(time.Minute)
	e.start(aliceDID, binding1)
	if last := e.bot.codes[len(e.bot.codes)-1]; last.chat != 999 {
		t.Fatal(last)
	}
}

// An unlink that comes while a code is being made does not see it.
func TestPDSCodeFromBeforeAnUnlink(t *testing.T) {
	for _, relink := range []bool{false, true} {
		e := newPDSEnv(t)
		e.linkAlice()
		id := e.start(aliceDID, binding1).str("challenge")
		code := e.lastCode()
		if err := e.st.DeletePDSUser(t.Context(), aliceHandle); err != nil {
			t.Fatal(err)
		}
		if relink {
			e.press(e.invite(aliceHandle, aliceDID, 999).str("link"), 999, 999, "private")
		}
		if v := e.verify(id, binding1, code); v.code != 422 {
			t.Fatal(relink, v.raw)
		}
	}
}

func TestPDSLinkConflictNamesTheOldHandle(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	if r := e.invite("alice.example.com", aliceDID, 999); r.code != 409 || !strings.Contains(r.raw, aliceHandle) {
		t.Fatal(r.raw)
	}
}

func TestPDSCodeSendFailureHidesTheCode(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	e.bot.sendErr = errors.New("telegram: HTTP 403: bot was blocked")
	if e.start(aliceDID, binding1).code != 200 {
		t.Fatal("tells that sending failed")
	}
	l := e.log.String()
	if !strings.Contains(l, "bot was blocked") || !strings.Contains(l, "<code> is your sign-in code") {
		t.Fatal(l)
	}
}

// A code sent only after its sign-in was dropped is deleted too.
func TestPDSLateCodeIsDeleted(t *testing.T) {
	e := newPDSEnv(t)
	e.linkAlice()
	e.bot.block = make(chan struct{})
	e.start(aliceDID, binding1)
	e.srv.pdsLogins.dropDID(aliceDID)
	close(e.bot.block)
	e.srv.WaitBackground()
	if len(e.bot.deleted) != 1 {
		t.Fatal(e.bot.deleted)
	}
}

func TestPDSIdentityIsNarrow(t *testing.T) {
	e := newPDSEnv(t)
	agent := e.identity("builder", "agent")
	body := map[string]string{"did": aliceDID, "binding": binding1}
	for _, tok := range []string{agent, e.adminKey} {
		for _, p := range []string{"start", "verify"} {
			if r := e.do("POST", "/v1/pds/login/"+p, tok, body); r.code != 403 {
				t.Fatal(p, r.raw)
			}
		}
	}
	if r := e.do("POST", "/v1/pds/users", agent, map[string]any{"handle": aliceHandle, "telegram_user_id": 1}); r.code != 403 {
		t.Fatal(r.raw)
	}
	for _, rt := range e.srv.Routes() {
		if rt.Access == public || rt.Access == pdsOnly {
			continue
		}
		p := strings.NewReplacer("{name}", "x", "{id}", "x", "{key...}", "x", "{key}", "x", "{handle}", "x").Replace(rt.Pattern)
		if r := e.do(rt.Method, p, e.key, nil); r.code != 403 {
			t.Errorf("the PDS identity may call %s %s: %d", rt.Method, rt.Pattern, r.code)
		}
	}
}

func TestPDSLoginOff(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.TelegramOwner = tgOwner })
	agent := e.identity("builder", "agent")
	if r := e.do("POST", "/v1/pds/users", e.adminKey, map[string]any{"handle": aliceHandle, "telegram_user_id": 1}); r.code != 400 {
		t.Fatal(r.raw)
	}
	if r := e.do("POST", "/v1/pds/login/start", agent, map[string]string{"did": aliceDID, "binding": binding1}); r.code != 403 {
		t.Fatal(r.raw)
	}
	if _, err := e.st.PDSUser(t.Context(), aliceHandle); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
}
