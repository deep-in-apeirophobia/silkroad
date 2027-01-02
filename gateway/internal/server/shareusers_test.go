package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

const (
	alice    = 1234567
	aliceApp = "test.1234567"
	bobDID   = "ewvi7nxzyoun6zhxrhs64oiz"
)

type fakeCert struct {
	names []string
	sets  int
	err   error
}

func (f *fakeCert) Names(context.Context) ([]string, string, error) {
	return slices.Clone(f.names), "7", f.err
}

func (f *fakeCert) SetNames(_ context.Context, names []string, version string) error {
	if version != "7" {
		return errors.New("wrong version")
	}
	f.names, f.sets = names, f.sets+1
	return nil
}

type userEnv struct {
	*tgEnv
	cert  *fakeCert
	agent string // runs as the shared untrusted identity
	site  []byte
}

func newUserEnv(t *testing.T) *userEnv {
	cert := &fakeCert{names: []string{"placeholder.apps.example.com"}}
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.example.com"
		c.ShareKey = strings.Repeat("x", 32)
		c.ShareWildcardDomain = "apps.example.com"
		c.ShareRequesters = []string{"sa:agents-untrusted:agent"}
		c.ShareCertificate = cert
		c.TelegramOwner = tgOwner
		c.Owner["telegram"] = []string{"555"}
	})
	e.reviewer.tokens["untrusted"] = authSA("agents-untrusted", "agent")
	u := &userEnv{&tgEnv{storageEnv: e, bot: &fakeBot{}}, cert, "untrusted", makeTarGz(t, file("index.html", "app"))}
	for _, p := range []string{"telegram:1234567", "bluesky:did:plc:" + bobDID} {
		if r := e.do("PUT", "/v1/share-users/"+p, e.adminKey, nil); r.code != 200 {
			t.Fatal(r.raw)
		}
	}
	u.publish(u.agent, "site", u.site, "")
	return u
}

func (e *userEnv) ask(token, page, app, user string) resp {
	return e.do("POST", "/v1/pages/"+page+"/shares?permanent=true&subdomain=true&slug="+app+"&user="+user, token, nil)
}

// request asks as the agent and returns the Approve and Decline data.
func (e *userEnv) request(page, app string) (approve, decline string) {
	e.t.Helper()
	before := len(e.tg.messages())
	r := e.ask(e.agent, page, app, "telegram:1234567")
	msgs := e.tg.messages()
	if r.code != 202 || r.str("status") != "approval_required" || len(msgs) != before+1 {
		e.t.Fatal(r.raw, len(msgs)-before)
	}
	m := msgs[before]
	if m.To != "1234567" || !strings.Contains(m.Body, r.str("url")) || strings.Contains(m.Body, pagesBase) {
		e.t.Fatal(m)
	}
	return m.Buttons[0][0].Data, m.Buttons[0][1].Data
}

// tap presses a button in from's private chat.
func (e *userEnv) tap(from int64, data string) (provider.TelegramReply, bool) {
	e.t.Helper()
	before := len(e.bot.all())
	m := &provider.TelegramMessage{MessageID: 9, Chat: provider.TelegramChat{ID: from, Type: "private"}}
	e.srv.handleTelegramUpdate(e.t.Context(), e.bot, provider.TelegramUpdate{CallbackQuery: &provider.TelegramCallback{
		ID: "q", From: provider.TelegramUser{ID: from}, Data: data, Message: m}})
	got := e.bot.all()
	if len(got) == before {
		return provider.TelegramReply{}, false
	}
	r := got[len(got)-1]
	if r.ChatID != from { // never into someone else's chat
		e.t.Fatal(r)
	}
	return r, true
}

func (e *userEnv) live(slug string) bool {
	_, ok := e.fake.Object("pages", slugKey(slug))
	return ok
}

func TestUserShareApproval(t *testing.T) {
	e := newUserEnv(t)
	approve, _ := e.request("site", "test")
	if e.live(aliceApp) || e.cert.sets != 0 {
		t.Fatal("public before approval")
	}
	// Asking again for the same thing sends no second message.
	if r := e.ask(e.agent, "site", "test", "telegram:1234567"); r.code != 202 || len(e.tg.messages()) != 1 {
		t.Fatal(r.raw)
	}
	// Nobody else can approve: not another person, not even the owner.
	for _, who := range []int64{999, tgOwner} {
		if r, _ := e.tap(who, approve); strings.Contains(r.Text, "Published") || e.live(aliceApp) {
			t.Fatal(who, r)
		}
	}
	r, _ := e.tap(alice, approve)
	if !strings.Contains(r.Text, "https://test.1234567.apps.example.com/") || !e.live(aliceApp) {
		t.Fatal(r)
	}
	if !slices.Equal(e.cert.names, []string{"placeholder.apps.example.com", aliceApp + ".apps.example.com"}) {
		t.Fatal(e.cert.names)
	}
	// One press only.
	if r, _ := e.tap(alice, approve); strings.Contains(r.Text, "Published") {
		t.Fatal(r)
	}
	// The owner sees it and can revoke it.
	l := e.do("GET", "/v1/shares", e.adminKey, nil)
	if !strings.Contains(l.raw, `"slug":"`+aliceApp+`"`) {
		t.Fatal(l.raw)
	}
	if b, _ := e.fake.Object("pages", sitemapKey); strings.Contains(string(b), "1234567") {
		t.Fatal(string(b))
	}
	// The sweep leaves a user's record alone, and rewrites it if lost.
	e.srv.SweepPages(t.Context())
	if !e.live(aliceApp) {
		t.Fatal("swept")
	}
}

func TestUserShareDeclineExpiryAndChange(t *testing.T) {
	e := newUserEnv(t)
	approve, decline := e.request("site", "test")
	if r, _ := e.tap(alice, decline); !strings.Contains(r.Text, "Declined") {
		t.Fatal(r)
	}
	e.tap(alice, approve)

	approve, _ = e.request("site", "test")
	e.publish(e.agent, "site", e.site, "") // swapped after the user looked
	if r, _ := e.tap(alice, approve); !strings.Contains(r.Text, "changed after the request") {
		t.Fatal(r)
	}
	approve, _ = e.request("site", "test")
	e.clock = e.clock.Add(shareRequestTTL)
	if r, _ := e.tap(alice, approve); !strings.Contains(r.Text, "expired") {
		t.Fatal(r)
	}
	if e.live(aliceApp) || e.cert.sets != 0 {
		t.Fatal("published")
	}
}

func TestUserShareWhoMayAsk(t *testing.T) {
	e := newUserEnv(t)
	main := e.identity("builder", "agent")
	e.publish(main, "private", e.site, "")
	// Another identity's page must not go public through a user.
	if r := e.ask(e.agent, "private", "test", "telegram:1234567"); r.code != 404 {
		t.Fatal(r.raw)
	}
	// Agents that are not listed ask the owner, as before.
	if r := e.ask(main, "private", "test", "telegram:1234567"); r.code != 403 ||
		r.str("error", "owner_command") != "ap share private --slug test --permanent --subdomain --user telegram:1234567" {
		t.Fatal(r.raw)
	}
	before := len(e.tg.messages())
	if r := e.ask(e.agent, "site", "test", "telegram:777"); r.code != 403 || errCode(r) != "forbidden" {
		t.Fatal(r.raw)
	}
	for _, bad := range []string{"telegram:0", "telegram:abc", "alice", "bluesky:alice.bsky.social", "bluesky:did:web:example.com", "telegram:1234567.x"} {
		if r := e.ask(e.agent, "site", "test", bad); r.code != 400 {
			t.Fatal(bad, r.raw)
		}
	}
	for _, app := range []string{"a.b", "my--app", "xn--a", "a-"} {
		if r := e.ask(e.agent, "site", app, "telegram:1234567"); r.code != 400 {
			t.Fatal(app, r.raw)
		}
	}
	// Without user, an untrusted agent still needs the owner.
	if r := e.do("POST", "/v1/pages/site/shares?slug=x&permanent=true&subdomain=true", e.agent, nil); errCode(r) != "grant_required" {
		t.Fatal(r.raw)
	}
	// Agents cannot register users.
	if r := e.do("PUT", "/v1/share-users/telegram:777", e.agent, nil); r.code != 403 {
		t.Fatal(r.raw)
	}
	if len(e.tg.messages()) != before {
		t.Fatal("a refused request messaged someone")
	}
}

func TestUserShareBluesky(t *testing.T) {
	e := newUserEnv(t)
	subject := "bluesky:did:plc:" + bobDID
	// No Telegram account: the owner decides.
	r := e.ask(e.agent, "site", "test", subject)
	if errCode(r) != "grant_required" || !strings.HasSuffix(r.str("error", "owner_command"), "--user "+subject) {
		t.Fatal(r.raw)
	}
	r = e.ask(e.adminKey, "site", "test", subject)
	if r.code != 200 || r.str("url") != "https://test."+bobDID+".apps.example.com/" {
		t.Fatal(r.raw)
	}
	// Linked to one: that account approves.
	if r := e.do("PUT", "/v1/share-users/"+subject+"?telegram_id=888", e.adminKey, nil); r.code != 200 {
		t.Fatal(r.raw)
	}
	if r := e.ask(e.agent, "site", "other", subject); r.code != 202 || e.tg.messages()[0].To != "888" {
		t.Fatal(r.raw)
	}
	approve := e.tg.messages()[0].Buttons[0][0].Data
	e.tap(alice, approve)
	if e.live("other." + bobDID) {
		t.Fatal("approved by another user")
	}
	e.tap(888, approve)
	if !e.live("other." + bobDID) {
		t.Fatal("not published")
	}
	if r := e.do("PUT", "/v1/share-users/telegram:1234567?telegram_id=888", e.adminKey, nil); r.code != 400 {
		t.Fatal(r.raw)
	}
}

// Users of the shared environment can overwrite and delete each other's
// pages. An approved app survives that.
func TestUserShareOutlivesPage(t *testing.T) {
	e := newUserEnv(t)
	approve, _ := e.request("site", "test")
	e.tap(alice, approve)
	record, _ := e.fake.Object("pages", slugKey(aliceApp))
	files := func() int { return len(e.fake.Keys("pages", "sites/site/")) }

	e.publish(e.agent, "site", e.site, "")
	e.srv.SweepPages(t.Context())
	if got, _ := e.fake.Object("pages", slugKey(aliceApp)); string(got) != string(record) {
		t.Fatal(string(got))
	}
	if r := e.do("DELETE", "/v1/pages/site", e.agent, nil); r.code != 204 {
		t.Fatal(r.raw)
	}
	e.srv.SweepPages(t.Context())
	if !e.live(aliceApp) || files() != 1 {
		t.Fatal("app gone with the page", files())
	}
	// The owner deleting the page does take it down.
	e.publish(e.agent, "site", e.site, "")
	if r := e.do("DELETE", "/v1/pages/site", e.adminKey, nil); r.code != 204 || e.live(aliceApp) || files() != 0 {
		t.Fatal(r.raw, files())
	}
}

func TestUserShareLimits(t *testing.T) {
	e := newUserEnv(t)
	for i := range maxShareRequests {
		approve, _ := e.request("site", fmt.Sprint("app", i))
		e.tap(alice, approve)
	}
	if r := e.ask(e.agent, "site", "more", "telegram:1234567"); r.code != 429 {
		t.Fatal(r.raw)
	}
	e.clock = e.clock.Add(shareRequestTTL)
	approve, _ := e.request("site", "more")
	if r, _ := e.tap(alice, approve); !strings.Contains(r.Text, "5 apps") {
		t.Fatal(r)
	}
	// Updating an app needs neither room nor a certificate.
	sets := e.cert.sets
	e.publish(e.agent, "site", e.site, "")
	approve, _ = e.request("site", "app0")
	if r, _ := e.tap(alice, approve); !strings.Contains(r.Text, "Published") || e.cert.sets != sets {
		t.Fatal(r)
	}
	// Another page cannot take the address.
	e.publish(e.agent, "second", e.site, "")
	if r := e.ask(e.agent, "second", "app0", "telegram:1234567"); r.code != 409 {
		t.Fatal(r.raw)
	}

	// A sixth new address in a week is refused, even with room for the app:
	// one user cannot spend everyone's weekly allowance.
	gone, err := e.st.ShareBySlug(t.Context(), "app1.1234567")
	if err != nil {
		t.Fatal(err)
	}
	e.tap(alice, "v"+gone.ID)
	approve, _ = e.request("site", "sixth")
	if r, _ := e.tap(alice, approve); !strings.Contains(r.Text, "a week") || e.live("sixth.1234567") {
		t.Fatal(r)
	}
	// One they had is still on the certificate, so it costs nothing. The name
	// stays there so that browsers can learn the app is gone.
	if !slices.Contains(e.cert.names, "app1.1234567.apps.example.com") || e.cert.sets != sets {
		t.Fatal(e.cert.names)
	}
	approve, _ = e.request("site", "app1")
	if r, _ := e.tap(alice, approve); !strings.Contains(r.Text, "Published") || e.cert.sets != sets {
		t.Fatal(r)
	}

	bob := "bluesky:did:plc:" + bobDID
	for range maxCertAddsWeekly - maxUserShares {
		if err := e.st.NoteCertAdd(t.Context(), "someone", e.clock); err != nil {
			t.Fatal(err)
		}
	}
	if r := e.ask(e.adminKey, "site", "test", bob); r.code != 409 || !strings.Contains(r.raw, "all users") {
		t.Fatal(r.raw)
	}
	e.clock = e.clock.Add(8 * 24 * time.Hour)
	e.do("DELETE", "/v1/share-users/telegram:1234567", e.adminKey, nil)
	// Full: names of apps that are gone make room.
	for i := range maxCertNames - len(e.cert.names) {
		e.cert.names = append(e.cert.names, fmt.Sprintf("old%d.42.apps.example.com", i))
	}
	if r := e.ask(e.adminKey, "site", "test", bob); r.code != 200 ||
		!slices.Equal(e.cert.names, []string{"placeholder.apps.example.com", "test." + bobDID + ".apps.example.com"}) {
		t.Fatal(r.raw, e.cert.names)
	}
	// A certificate that was created anew gets the live names back, once each.
	e.cert.names = []string{"placeholder.apps.example.com"}
	for range 2 {
		if r := e.ask(e.adminKey, "site", "test", bob); r.code != 200 || len(e.cert.names) != 2 {
			t.Fatal(r.raw, e.cert.names)
		}
	}
	e.cert.names = []string{"placeholder.apps.example.com"}
	if r := e.ask(e.adminKey, "site", "again", bob); r.code != 200 || len(e.cert.names) != 3 {
		t.Fatal(r.raw, e.cert.names)
	}
	// No certificate, no share.
	e.cert.err = errors.New("offline")
	if r := e.ask(e.adminKey, "site", "two", bob); r.code != 500 || e.live("two."+bobDID) {
		t.Fatal(r.raw)
	}
	e.cert.err = nil
	for i := range maxCertNames {
		e.cert.names = append(e.cert.names, fmt.Sprintf("fixed%d.example.com", i))
	}
	if r := e.ask(e.adminKey, "site", "two", bob); r.code != 409 || !strings.Contains(r.raw, "no room") {
		t.Fatal(r.raw)
	}
}

// An upload holds its page's lock for as long as the sender likes. The bot
// must not wait for all of it.
func TestUserShareDuringUpload(t *testing.T) {
	e := newUserEnv(t)
	approve, _ := e.request("site", "test")
	unlock := e.srv.pageLocks.lock("site")
	r, _ := e.tap(alice, approve) // would hang here
	if !strings.Contains(r.Text, "being published right now") || e.live(aliceApp) {
		t.Fatal(r)
	}
	if r := e.say("/share site"); !strings.Contains(r.Text, "probably being published") {
		t.Fatal(r)
	}
	unlock()
	approve, _ = e.request("site", "test")
	if r, _ := e.tap(alice, approve); !strings.Contains(r.Text, "Published") {
		t.Fatal(r)
	}
}

func TestUserShareNewApprover(t *testing.T) {
	e := newUserEnv(t)
	subject := "bluesky:did:plc:" + bobDID
	put := func(id string) { e.do("PUT", "/v1/share-users/"+subject+"?telegram_id="+id, e.adminKey, nil) }
	put("888")
	e.ask(e.agent, "site", "test", subject)
	put("999")
	if r := e.ask(e.agent, "site", "test", subject); r.code != 202 || len(e.tg.messages()) != 2 || e.tg.messages()[1].To != "999" {
		t.Fatal(r.raw, e.tg.messages())
	}
	e.tap(888, e.tg.messages()[0].Buttons[0][0].Data)
	if e.live("test." + bobDID) {
		t.Fatal("the old approver published")
	}
}

func TestUserBotCommands(t *testing.T) {
	e := newUserEnv(t)
	say := func(from int64, text string) (provider.TelegramReply, bool) {
		before := len(e.bot.all())
		e.srv.handleTelegramUpdate(t.Context(), e.bot, tgMessage(text, from, from, "private", e.clock))
		got := e.bot.all()
		if len(got) == before {
			return provider.TelegramReply{}, false
		}
		return got[before], true
	}
	if _, ok := say(999, "/apps"); ok {
		t.Fatal("answered a stranger")
	}
	// A user gets none of the owner's commands.
	for _, c := range []string{"/start", "/shares", "/share site"} {
		if r, ok := say(alice, c); !ok || r.ChatID != alice || r.Text != userUsage {
			t.Fatal(c, r)
		}
	}
	if r, ok := e.tap(alice, "psite"); ok {
		t.Fatal("owner button for a user", r)
	}
	approve, _ := e.request("site", "test")
	e.tap(alice, approve)
	e.ask(e.adminKey, "site", "test", "bluesky:did:plc:"+bobDID)
	r, _ := say(alice, "/apps")
	if len(r.Buttons) != 1 || strings.Contains(r.Text, bobDID) {
		t.Fatal(r)
	}
	remove := r.Buttons[0][0].Data
	bobs, err := e.st.ShareBySlug(t.Context(), "test."+bobDID)
	if err != nil {
		t.Fatal(err)
	}
	e.tap(alice, "v"+bobs.ID)
	e.tap(999, remove)
	if !e.live("test."+bobDID) || !e.live(aliceApp) {
		t.Fatal("removed someone else's app")
	}
	if r, _ := e.tap(alice, remove); !strings.Contains(r.Text, "Removed") || e.live(aliceApp) {
		t.Fatal(r)
	}
	// In a group, nothing.
	before := len(e.bot.all())
	e.srv.handleTelegramUpdate(t.Context(), e.bot, tgMessage("/apps", alice, -5, "group", e.clock))
	if len(e.bot.all()) != before {
		t.Fatal("answered in a group")
	}
}

func TestRemoveShareUser(t *testing.T) {
	e := newUserEnv(t)
	approve, _ := e.request("site", "test")
	e.tap(alice, approve)
	pending, _ := e.request("site", "late")
	if r := e.do("DELETE", "/v1/share-users/telegram:1234567", e.adminKey, nil); r.code != 204 || e.live(aliceApp) {
		t.Fatal(r.raw)
	}
	e.tap(alice, pending)
	if e.live("late.1234567") {
		t.Fatal("published for a removed user")
	}
	if _, err := e.st.GetShareUser(t.Context(), "1234567"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if r := e.do("DELETE", "/v1/share-users/telegram:1234567", e.adminKey, nil); r.code != 404 {
		t.Fatal(r.raw)
	}
	e.tg.fail = []error{errors.New("HTTP 403: bot can't initiate conversation")}
	e.do("PUT", "/v1/share-users/telegram:1234567", e.adminKey, nil)
	if r := e.ask(e.agent, "site", "test", "telegram:1234567"); r.code != 502 || !strings.Contains(r.raw, "Start") {
		t.Fatal(r.raw)
	}
}

func TestUserLink(t *testing.T) {
	e := newUserEnv(t)
	ask := func(token, query string) resp {
		return e.do("POST", "/v1/pages/site/shares?user=telegram:1234567"+query, token, nil)
	}
	// Named or permanent addresses on the share host are not for users, not
	// even when the owner asks by mistake.
	for _, q := range []string{"&slug=home", "&slug=home&permanent=true", "&ttl_days=8", "&ttl_days=30"} {
		for _, token := range []string{e.agent, e.adminKey} {
			if r := ask(token, q); r.code != 400 {
				t.Fatal(q, r.raw)
			}
		}
	}
	r := ask(e.agent, "")
	if r.code != 202 || r.str("url") != "" || ask(e.agent, "").code != 202 || len(e.tg.messages()) != 1 {
		t.Fatal(r.raw)
	}
	m := e.tg.messages()[0]
	if !strings.Contains(m.Body, "7 days") || strings.Contains(m.Body, pagesBase) {
		t.Fatal(m.Body)
	}
	e.tap(999, m.Buttons[0][0].Data)
	if n := len(e.fake.Keys("pages", "shares/")); n != 0 {
		t.Fatal("public without approval", n)
	}
	got, _ := e.tap(alice, m.Buttons[0][0].Data)
	if !strings.Contains(got.Text, "https://share.example.com/") || len(e.fake.Keys("pages", "shares/")) != 1 || e.cert.sets != 0 {
		t.Fatal(got)
	}
	links := e.shares()
	if len(links) != 1 || links[0]["user"] != "1234567" || links[0]["expires_at"] != rfc3339(e.clock.Add(7*24*time.Hour)) {
		t.Fatal(links)
	}
	// Theirs to remove, and nobody else's.
	id := links[0]["id"].(string)
	e.tap(999, "v"+id)
	if len(e.shares()) != 1 {
		t.Fatal("a stranger removed it")
	}
	if r := e.srv.userApps(t.Context(), []store.ShareUser{{Label: "1234567"}}); len(r.Buttons) != 1 || r.Buttons[0][0].Text != "Remove link to site" {
		t.Fatal(r)
	}
	e.tap(alice, "v"+id)
	if len(e.shares()) != 0 || len(e.fake.Keys("pages", "shares/")) != 0 {
		t.Fatal("not removed")
	}
	// The owner's own links are not a user's to remove.
	own := e.do("POST", "/v1/pages/site/shares", e.adminKey, nil)
	e.tap(alice, "v"+own.str("id"))
	if len(e.shares()) != 1 {
		t.Fatal("a user removed the owner's link")
	}
	// Links have their own limit and go with the user.
	for range maxUserLinks {
		if r := ask(e.adminKey, "&ttl_days=2"); r.code != 200 {
			t.Fatal(r.raw)
		}
	}
	if r := ask(e.adminKey, ""); r.code != 409 {
		t.Fatal(r.raw)
	}
	if r := e.ask(e.adminKey, "site", "test", "telegram:1234567"); r.code != 200 {
		t.Fatal(r.raw)
	}
	e.do("DELETE", "/v1/share-users/telegram:1234567", e.adminKey, nil)
	if got := e.shares(); len(got) != 1 || got[0]["id"] != own.str("id") {
		t.Fatal(got)
	}
}

// link gives telegramUser the verified PDS account handle.
func (e *userEnv) link(handle string, telegramUser int64) {
	e.t.Helper()
	now, exp := e.srv.now(), e.srv.now().Add(time.Hour)
	u := store.PDSUser{Handle: handle, DID: "did:plc:" + handle, TelegramUser: telegramUser, LinkHash: handle, LinkExpires: &exp, CreatedAt: now}
	if err := e.srv.st.PutPendingPDSUser(e.t.Context(), u); err != nil {
		e.t.Fatal(err)
	}
	if err := e.srv.st.VerifyPDSUser(e.t.Context(), handle, telegramUser, now); err != nil {
		e.t.Fatal(err)
	}
}

func TestUserShareName(t *testing.T) {
	e := newUserEnv(t)
	e.srv.cfg.PDSHandleDomain = "pds.example.com"
	publish := func(page, app, url string) {
		t.Helper()
		approve, _ := e.request(page, app) // checks that the question shows the same address
		if r, _ := e.tap(alice, approve); !strings.Contains(r.Text, url) {
			t.Fatal(r)
		}
	}
	publish("site", "old", "https://old.1234567.apps.example.com/")

	// Not hers: no account on this PDS, someone else's, and names that look like
	// another user's label or that a certificate cannot have.
	e.link("alice.example.net", alice)
	e.link("carol.pds.example.com", 999)
	e.link("7654321.pds.example.com", alice)
	e.link(bobDID+".pds.example.com", alice)
	e.link("xn--a.pds.example.com", alice)
	publish("site", "test", "https://test.1234567.apps.example.com/")
	if msg := e.tg.messages(); !strings.Contains(msg[len(msg)-1].Body, "contains your user id") {
		t.Fatal(msg[len(msg)-1].Body)
	}

	e.link("alice.pds.example.com", alice)
	e.cert.names = nil
	publish("site", "test", "https://test.alice.apps.example.com/")
	if msg := e.tg.messages(); strings.Contains(msg[len(msg)-1].Body, "user id") || strings.Contains(msg[len(msg)-1].Body, "1234567") {
		t.Fatal(msg[len(msg)-1].Body)
	}
	// The record is where it was, so the old address still works, and the app
	// from before is on the certificate under the name as well.
	if b, ok := e.fake.Object("pages", nameKey("alice")); !ok || !strings.Contains(string(b), `"user":"1234567"`) || !e.live(aliceApp) {
		t.Fatal(string(b))
	}
	for _, app := range []string{"old", "test"} {
		if !slices.Contains(e.cert.names, app+".alice.apps.example.com") {
			t.Fatal(e.cert.names)
		}
	}
	e.srv.handleTelegramUpdate(t.Context(), e.bot, tgMessage("/apps", alice, alice, "private", e.clock))
	r := e.bot.all()[len(e.bot.all())-1]
	if !strings.Contains(r.Text, "https://old.alice.apps.example.com/") || strings.Contains(r.Text, "1234567") {
		t.Fatal(r.Text)
	}

	// The name stays hers when she loses the handle, and when she is removed.
	ctx := t.Context()
	if err := e.srv.st.DeletePDSUser(ctx, "alice.pds.example.com"); err != nil {
		t.Fatal(err)
	}
	publish("site", "test", "https://test.alice.apps.example.com/")
	if r := e.do("DELETE", "/v1/share-users/telegram:1234567", e.adminKey, nil); r.code != 204 {
		t.Fatal(r.raw)
	}
	if e.live(aliceApp) {
		t.Fatal("still public")
	}
	e.link("alice.pds.example.com", 888)
	name, err := e.srv.appNameFor(ctx, store.ShareUser{Label: "888", TelegramID: 888})
	if err != nil || name != "" {
		t.Fatal(name, err)
	}
	if name, err = e.srv.appNameFor(ctx, store.ShareUser{Label: "999", TelegramID: 999}); err != nil || name != "carol" {
		t.Fatal(name, err)
	}
}
