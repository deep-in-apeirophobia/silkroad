package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// TelegramBot is the bot's inbound side and its replies; *provider.Telegram
// implements it.
type TelegramBot interface {
	GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]provider.TelegramUpdate, error)
	Reply(ctx context.Context, r provider.TelegramReply) error
	AnswerCallback(ctx context.Context, id, text string) error
	SetCommands(ctx context.Context, chatID int64, cmds []provider.BotCommand) error
}

const (
	telegramPollWait = 10 * time.Second // under the provider client's 15 s timeout
	// Commands older than this are dropped: after downtime, a /share sent
	// hours ago should not suddenly create a link. Presses carry no date, so
	// a duration press is dropped when its question is older than this.
	telegramMaxCommandAge = 10 * time.Minute

	// Buttons offered at once: share buttons under an agent's message, and
	// pages or links in a list.
	telegramMaxShareButtons = 3
	telegramMaxListed       = 8
)

const telegramUsage = `Share a page publicly:
- Press Share under a message that links a page, or reply /share to it (/share 30 for 30 days).
- /share <page> [days] - link a page for 1-30 days (default 7).
- /share - pick one of the latest pages.
- /shares - your public links, with buttons to revoke them.

A link shows the page as it is now; later publishes do not change it.`

var telegramCommands = []provider.BotCommand{
	{Command: "share", Description: "Share a page: reply to its message, or /share <page> [days]"},
	{Command: "shares", Description: "Public links, with buttons to revoke them"},
	{Command: "help", Description: "What the bot can do"},
}

// Button data, at most 64 bytes: one letter, then an argument. Pages come
// from the button's message, which links them, when they do not fit.
const (
	btnPick       = 'p' // p<page>: ask how long to share, in a new message
	btnPickHere   = 'P' // P<page>: the same, replacing the list it sits in
	btnDays       = 'd' // d<days>: share the page the message links
	btnCancel     = 'x' // x: drop the question
	btnRevoke     = 'r' // r<share id>: revoke, under that share's link
	btnRevokeList = 'R' // R<share id>: revoke, then redraw /shares
	btnAllow      = 'w' // w<person id>: let them use the inbox
	btnIgnore     = 'i' // i<person id>: do not
	btnPause      = 'z' // z1 or z0: pause or resume the inbox, then redraw /inbox
	// The owner's list of people (people_telegram.go).
	btnPeople       = 'l' // l: redraw /people
	btnPeopleAdd    = 'A' // A: open Telegram's picker
	btnPeopleMe     = 'm' // m: add the owner
	btnPersonAsk    = 'q' // q<user label>: ask whether to remove them
	btnPersonRemove = 'k' // k<user label>:<Telegram id>: remove them, if that is still their account

	// For registered people (shareusers.go, inbox_telegram.go), not only the
	// owner. handleUserButton takes these first, so no code may be in both lists.
	btnApprove   = 'a' // a<request id>: publish the app
	btnDecline   = 'n' // n<request id>: do not
	btnRevokeApp = 'v' // v<share id>: take one of their apps down
	btnThread    = 't' // t<conversation id>, tnew or tauto: where their messages go
)

// RunTelegramCommands long-polls the bot and answers the owner's commands
// and button presses until ctx ends. It also takes in messages from the people
// allowed to use the inbox (inbox_telegram.go), the few things registered people
// may do with their apps (shareusers.go), and the PDS sign-in links the owner
// hands out (linkPDSUser). Anyone can message the bot, so everything else is
// ignored without a reply.
func (s *Server) RunTelegramCommands(ctx context.Context, bot TelegramBot) {
	owner := s.cfg.TelegramOwner
	sctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	menu := telegramCommands
	if s.inboxConfigured() {
		menu = append(slices.Clone(menu), inboxOwnerCommands...)
	}
	if err := bot.SetCommands(sctx, owner, menu); err != nil && ctx.Err() == nil {
		s.log.Warn("telegram: set the command menu", "err", err)
	}
	cancel()
	var offset int64
	backoff := time.Second
	for ctx.Err() == nil {
		updates, err := bot.GetUpdates(ctx, offset, telegramPollWait)
		if err == nil {
			s.mTelegramPolls.Inc("ok")
		} else if ctx.Err() == nil {
			s.mTelegramPolls.Inc("error")
		}
		for _, u := range updates {
			// An update the store could not take stays below the offset, so
			// the next poll returns it, and the ones after it, again.
			if err = s.handleTelegramUpdate(ctx, bot, u); err != nil {
				break
			}
			offset = u.UpdateID + 1
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.log.Warn("telegram: polling for updates", "err", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
	}
}

// telegramButtons reports whether a message to the Telegram chat addr can
// carry share buttons: the bot answers them there and sharing works.
func (s *Server) telegramButtons(addr string) bool {
	return s.cfg.TelegramOwner != 0 && addr == strconv.FormatInt(s.cfg.TelegramOwner, 10) &&
		s.sharingConfigured() && s.cfg.PagesBaseURL != ""
}

func (s *Server) fromTelegramOwner(user int64, chat provider.TelegramChat) bool {
	owner := s.cfg.TelegramOwner
	return owner != 0 && user == owner && chat.Type == "private" && chat.ID == owner
}

// handleTelegramUpdate acts on one update. An error means that nothing was
// done and the update must be handled again.
func (s *Server) handleTelegramUpdate(ctx context.Context, bot TelegramBot, u provider.TelegramUpdate) error {
	if q := u.CallbackQuery; q != nil {
		s.handleTelegramButton(ctx, bot, q)
		return nil
	}
	m := u.Message
	if m == nil || m.From == nil {
		return nil
	}
	if m.UsersShared != nil && s.inboxConfigured() && s.fromTelegramOwner(m.From.ID, m.Chat) {
		s.telegramReply(ctx, bot, s.telegramPicked(ctx, m.UsersShared))
		return nil
	}
	// Before the inbox, which would take "/start <link>" from a stranger for a
	// request to be let in.
	if s.linkPDSUser(ctx, m) {
		return nil
	}
	if s.inboxConfigured() && !(s.fromTelegramOwner(m.From.ID, m.Chat) && s.isOwnerCommand(m.Text) && !m.Relayed()) {
		if handled, err := s.telegramInbox(ctx, bot, m); handled || err != nil {
			return err
		}
	}
	if m.Text == "" {
		return nil
	}
	if s.handleUserMessage(ctx, bot, m) {
		return nil
	}
	if !s.fromTelegramOwner(m.From.ID, m.Chat) {
		s.mTelegramCommands.Inc("refused")
		s.log.Info("telegram: ignored a message from someone other than the owner", "from", m.From.ID, "chat", m.Chat.ID)
		return nil
	}
	if s.now().Sub(time.Unix(m.Date, 0)) > telegramMaxCommandAge {
		s.mTelegramCommands.Inc("stale")
		return nil
	}
	var r provider.TelegramReply
	if m.Relayed() { // whoever wrote it must not command the bot through the owner
		s.mTelegramCommands.Inc("refused")
		r = tgText("That is a forwarded message, so I did nothing. Type the command yourself if you want it.")
	} else {
		r = s.telegramCommand(ctx, m)
	}
	r.ReplyTo = m.MessageID // tie the answer to its command
	s.telegramReply(ctx, bot, r)
	return nil
}

func (s *Server) handleTelegramButton(ctx context.Context, bot TelegramBot, q *provider.TelegramCallback) {
	if s.handleUserButton(ctx, bot, q) {
		return
	}
	if q.Message == nil || !s.fromTelegramOwner(q.From.ID, q.Message.Chat) {
		s.mTelegramCommands.Inc("refused")
		s.log.Info("telegram: ignored a button press from someone other than the owner", "from", q.From.ID)
		return
	}
	// The answer only stops the button's spinner. Telegram refuses it for
	// old presses; telegramButton checks age itself where it matters.
	actx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	if err := bot.AnswerCallback(actx, q.ID, ""); err != nil {
		s.log.Info("telegram: could not answer a button press", "err", err)
	}
	cancel()
	s.telegramReply(ctx, bot, s.telegramButton(ctx, q.Data, q.Message))
}

// telegramReply sends r to r.ChatID, or to the owner when that is unset.
func (s *Server) telegramReply(ctx context.Context, bot TelegramBot, r provider.TelegramReply) {
	if r.ChatID == 0 {
		r.ChatID = s.cfg.TelegramOwner
	}
	try := func() error {
		sctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
		defer cancel()
		err := bot.Reply(sctx, r)
		if err != nil && strings.Contains(err.Error(), "message is not modified") {
			return nil // pressed again: it already shows this
		}
		return err
	}
	err := try()
	// Each fallback keeps a link or a revocation from going unseen: first
	// without the buttons, then as a new message if the edit itself failed.
	// None after a timeout: the reply may have landed. A new message refused
	// with a 400 was not delivered, so it is resent without buttons whatever
	// the reason, as agent messages are; an edit only when Telegram refused
	// the buttons, else it falls back to a new message with them.
	dropButtons := func() {
		refused := err != nil && strings.Contains(err.Error(), "HTTP 400")
		if r.Edit != 0 {
			refused = err != nil && buttonsRefused(err)
		}
		if refused && (len(r.Buttons) > 0 || r.RequestUsers != nil) {
			s.log.Warn("telegram: reply refused with buttons, sending it without them", "err", err)
			r.Buttons, r.RequestUsers = nil, nil
			err = try()
		}
	}
	dropButtons()
	if err != nil && r.Edit != 0 && !errors.Is(err, context.DeadlineExceeded) {
		// The message is gone or too old to edit: say it in a new one.
		s.log.Info("telegram: edit failed, sending a new message", "err", err)
		r.Edit = 0
		err = try()
		dropButtons()
	}
	if err != nil {
		s.log.Error("telegram: reply", "chat", r.ChatID, "err", err)
	}
}

// buttonsRefused reports whether Telegram refused a message for its
// keyboard (BUTTON_URL_INVALID, BUTTON_DATA_INVALID, reply markup errors).
func buttonsRefused(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "http 400") && (strings.Contains(msg, "button") || strings.Contains(msg, "markup"))
}

// tgText is a reply without buttons.
func tgText(text string) provider.TelegramReply { return provider.TelegramReply{Text: text} }

// telegramCommand runs one owner command and returns the reply.
func (s *Server) telegramCommand(ctx context.Context, m *provider.TelegramMessage) provider.TelegramReply {
	args := strings.Fields(m.Text)
	if len(args) == 0 {
		s.mTelegramCommands.Inc("invalid")
		return tgText(telegramUsage)
	}
	switch cmd := telegramCommandName(m.Text); cmd {
	case "/share":
		return s.telegramShareCommand(ctx, m, args[1:])
	case "/shares":
		return s.telegramShares(ctx, 0)
	case "/start", "/help":
		s.mTelegramCommands.Inc("help")
		if s.inboxConfigured() {
			return tgText(telegramUsage + inboxOwnerUsage)
		}
		return tgText(telegramUsage)
	case "/inbox":
		if s.inboxConfigured() {
			return s.telegramInboxStatus(ctx, 0)
		}
	case "/people":
		if s.inboxConfigured() {
			return s.telegramPeople(ctx, 0, "")
		}
	case "/allow":
		if s.inboxConfigured() {
			return s.telegramAllow(ctx, m)
		}
	}
	s.mTelegramCommands.Inc("invalid")
	return tgText("Unknown command.\n\n" + telegramUsage)
}

// telegramCommandName returns the first word of text, without the "@SomeBot"
// some clients add: "/share".
func telegramCommandName(text string) string {
	args := strings.Fields(text)
	if len(args) == 0 {
		return ""
	}
	cmd, _, _ := strings.Cut(args[0], "@")
	return cmd
}

// isOwnerCommand reports whether text from the owner is one of the bot's
// commands rather than a message for the inbox.
func (s *Server) isOwnerCommand(text string) bool {
	switch telegramCommandName(text) {
	case "/share", "/shares", "/start", "/help", "/inbox", "/people", "/allow":
		return true
	}
	return false
}

const telegramShareUsage = "Usage: /share <page> [days], days from 1 to 30, or reply /share [days] to a message that links a page."

func parseShareDays(arg string) (int, bool) {
	n, err := strconv.Atoi(arg)
	return n, err == nil && n >= 1 && n <= maxTTLDays
}

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

func (s *Server) telegramShareCommand(ctx context.Context, m *provider.TelegramMessage, args []string) provider.TelegramReply {
	if !s.sharingConfigured() {
		s.mTelegramCommands.Inc("error")
		return tgText("Public sharing is not configured on this gateway.")
	}
	days := 7
	// "/share" or "/share <days>" in reply to a message shares the page
	// that message links.
	if m.ReplyTo != nil && (len(args) == 0 || (len(args) == 1 && isDigits(args[0]))) {
		if len(args) == 1 {
			var ok bool
			if days, ok = parseShareDays(args[0]); !ok {
				s.mTelegramCommands.Inc("invalid")
				return tgText(telegramShareUsage)
			}
		}
		pages := s.linkedPages(m.ReplyTo.Links())
		switch len(pages) {
		case 0:
			s.mTelegramCommands.Inc("invalid")
			return tgText("That message links no page. Reply to a message with a page link (" +
				strings.TrimRight(s.cfg.PagesBaseURL, "/") + "/<page>/), or send /share <page>.")
		case 1:
			r, _ := s.telegramShare(ctx, pages[0], days)
			return r
		default:
			s.mTelegramCommands.Inc("help")
			return provider.TelegramReply{
				Text:    "That message links several pages. Which one do you want to share?",
				Buttons: shareButtons(pages[:min(len(pages), telegramMaxListed)], "P"),
			}
		}
	}
	if len(args) == 0 {
		return s.telegramLatestPages(ctx)
	}
	if len(args) > 2 {
		s.mTelegramCommands.Inc("invalid")
		return tgText(telegramShareUsage)
	}
	if len(args) == 2 {
		var ok bool
		if days, ok = parseShareDays(args[1]); !ok {
			s.mTelegramCommands.Inc("invalid")
			return tgText(telegramShareUsage)
		}
	}
	name := args[0]
	if !validSlug(name) {
		s.mTelegramCommands.Inc("invalid")
		return tgText(fmt.Sprintf("%q is not a page name.", name))
	}
	r, _ := s.telegramShare(ctx, name, days)
	return r
}

// telegramLatestPages offers the most recently published live pages.
func (s *Server) telegramLatestPages(ctx context.Context) provider.TelegramReply {
	pages, err := s.st.ListPages(ctx, "")
	if err != nil {
		s.log.Error("telegram: list pages", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Could not list pages (internal error).")
	}
	now := s.now()
	pages = slices.DeleteFunc(pages, func(p store.Page) bool { return p.Expired(now) })
	slices.SortStableFunc(pages, func(a, b store.Page) int { return b.PublishedAt.Compare(a.PublishedAt) })
	s.mTelegramCommands.Inc("help")
	if len(pages) == 0 {
		return tgText("There are no pages yet.\n\n" + telegramUsage)
	}
	var rows [][]provider.Button
	for _, p := range pages[:min(len(pages), telegramMaxListed)] {
		rows = append(rows, []provider.Button{{
			Text: p.Name + " · " + p.PublishedAt.UTC().Format("Jan 2"),
			Data: string(btnPickHere) + p.Name,
		}})
	}
	return provider.TelegramReply{Text: "Which page do you want to share? The latest:", Buttons: rows}
}

// telegramShare creates a token link to the page and returns the reply
// that shows it, and whether it was created.
func (s *Server) telegramShare(ctx context.Context, name string, days int) (provider.TelegramReply, bool) {
	if !s.sharingConfigured() {
		s.mTelegramCommands.Inc("error")
		return tgText("Public sharing is not configured on this gateway."), false
	}
	v, err := s.createShare(context.WithoutCancel(ctx), shareRequest{Page: name, Days: days})
	var se storageFailure
	var refused shareRefusal
	switch {
	case errors.Is(err, errPageBusy):
		s.mTelegramCommands.Inc("error")
		return tgText(fmt.Sprintf("Page %q is busy, probably being published. Try again when it is done.", name)), false
	case errors.As(err, &refused):
		s.mTelegramCommands.Inc("invalid")
		return tgText("Not shared: " + refused.Error() + "."), false
	case errors.Is(err, store.ErrNotFound):
		s.mTelegramCommands.Inc("invalid")
		return tgText(fmt.Sprintf("No page %q: it may have expired.", name)), false
	case errors.As(err, &se):
		s.mStorageErrors.Inc("share_put")
		s.log.Error("storage", "op", "share_put", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Object storage is unavailable; try again later."), false
	case err != nil:
		s.log.Error("telegram: create share", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Could not create the link (internal error)."), false
	}
	s.mTelegramCommands.Inc("ok")
	link := s.shareJSON(v).URL
	return provider.TelegramReply{
		Text: fmt.Sprintf("%s\n\nPublic link to %s, until %s. It shows the page as it is now.\nPage: %s",
			link, name, v.ExpiresAt.UTC().Format("2006-01-02 15:04 MST"), s.pageURL(name)),
		Buttons: [][]provider.Button{
			{{Text: "Open link", URL: link}},
			{{Text: "Revoke", Data: string(btnRevoke) + v.ID}},
		},
	}, true
}

// telegramDurations asks how long to share a page. Its text links the page,
// which is how its buttons find it.
func (s *Server) telegramDurations(name string) provider.TelegramReply {
	d := func(n int, label string) provider.Button {
		return provider.Button{Text: label, Data: string(btnDays) + strconv.Itoa(n)}
	}
	return provider.TelegramReply{
		Text: fmt.Sprintf("Share %s publicly? Anyone with the link can see the page as it is now.\n%s", name, s.pageURL(name)),
		Buttons: [][]provider.Button{
			{d(1, "1 day"), d(7, "7 days"), d(maxTTLDays, strconv.Itoa(maxTTLDays)+" days")},
			{{Text: "Cancel", Data: string(btnCancel)}},
		},
	}
}

// telegramShares lists the active links, each with a revoke button. Edit,
// if set, is the list message to redraw.
func (s *Server) telegramShares(ctx context.Context, edit int64) provider.TelegramReply {
	if !s.sharingConfigured() {
		s.mTelegramCommands.Inc("error")
		return tgText("Public sharing is not configured on this gateway.")
	}
	shares, err := s.st.Shares(ctx, "", s.now(), true)
	if err != nil {
		s.log.Error("telegram: list shares", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Could not list the links (internal error).")
	}
	// Users' apps last, so they do not push out links with a button here.
	slices.SortStableFunc(shares, func(a, b store.Share) int {
		return strings.Count(a.Slug, ".") - strings.Count(b.Slug, ".")
	})
	names, err := s.st.ShareNames(ctx)
	if err != nil {
		s.log.Error("telegram: list share owners", "err", err) // the list works without
	}
	if edit == 0 { // a redraw after a revoke is counted there
		s.mTelegramCommands.Inc("help")
	}
	r := provider.TelegramReply{Edit: edit}
	if len(shares) == 0 {
		r.Text = "No public links. Share a page with /share."
		return r
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Public links (%d):", len(shares))
	for i, v := range shares {
		if i == telegramMaxListed {
			fmt.Fprintf(&b, "\n\n…and %d more: ap share list", len(shares)-i)
			break
		}
		until := "permanent"
		if v.ExpiresAt != nil {
			until = "until " + v.ExpiresAt.UTC().Format("2006-01-02 15:04 MST")
		}
		if v.ConversationID != "" {
			until += ", from the inbox, for " + cmp.Or(names[v.ID], "someone")
		} else if names[v.ID] != "" {
			until += ", for " + names[v.ID]
		}
		fmt.Fprintf(&b, "\n\n%s, %s\n%s", v.Page, until, s.shareJSON(v).URL)
		if v.Slug != "" {
			// A named link may be printed or linked from elsewhere, and a
			// permanent one may hold a version nothing else has: no
			// one-tap revoke.
			fmt.Fprintf(&b, "\nRevoke with: ap share revoke %s", v.ID)
			continue
		}
		label := "Revoke " + v.Page
		if v.ExpiresAt != nil {
			label += " (" + v.ExpiresAt.UTC().Format("Jan 2") + ")"
		}
		r.Buttons = append(r.Buttons, []provider.Button{{Text: label, Data: string(btnRevokeList) + v.ID}})
	}
	r.Text = b.String()
	return r
}

// telegramButton acts on a press of one of the bot's buttons under m.
func (s *Server) telegramButton(ctx context.Context, data string, m *provider.TelegramMessage) provider.TelegramReply {
	if data == "" {
		s.mTelegramCommands.Inc("invalid")
		return tgText("That button no longer works.\n\n" + telegramUsage)
	}
	arg := data[1:]
	switch data[0] {
	case btnPick, btnPickHere:
		if !validSlug(arg) {
			break
		}
		s.mTelegramCommands.Inc("help")
		r := s.telegramDurations(arg)
		if data[0] == btnPickHere {
			r.Edit = m.MessageID
			// Telegram may not report the bot's own edits (edit_date), so
			// the question's age counts from here.
			s.noteAsked(m.MessageID)
		} else {
			r.ReplyTo = m.MessageID
		}
		return r
	case btnDays:
		days, ok := parseShareDays(arg)
		pages := s.linkedPages(m.Links())
		if !ok || len(pages) != 1 {
			break
		}
		asked := time.Unix(max(m.Date, m.EditDate), 0)
		if at := s.askedAt(m.MessageID); at.After(asked) {
			asked = at
		}
		if s.now().Sub(asked) > telegramMaxCommandAge {
			s.mTelegramCommands.Inc("stale")
			return tgText("That question has expired. Press Share again, or send /share " + pages[0] + ".")
		}
		if !s.claimQuestion(m.MessageID) {
			s.mTelegramCommands.Inc("invalid")
			return tgText("That page is already shared from this question. See /shares.")
		}
		r, ok := s.telegramShare(ctx, pages[0], days)
		if !ok {
			s.releaseQuestion(m.MessageID) // let the owner try again
			return r
		}
		r.Edit = m.MessageID // the question becomes the answer
		return r
	case btnCancel:
		s.mTelegramCommands.Inc("help")
		return provider.TelegramReply{Text: "Not shared.", Edit: m.MessageID}
	case btnRevoke, btnRevokeList:
		if !shareID.MatchString(arg) {
			break
		}
		return s.telegramRevoke(ctx, arg, data[0] == btnRevokeList, m)
	case btnAllow, btnIgnore:
		if !s.inboxConfigured() {
			break
		}
		return s.telegramDecide(ctx, arg, data[0] == btnAllow, m)
	case btnPause:
		if !s.inboxConfigured() || (arg != "0" && arg != "1") {
			break
		}
		return s.telegramPause(ctx, arg == "1", m)
	case btnPeople, btnPeopleAdd, btnPeopleMe:
		if !s.inboxConfigured() || arg != "" {
			break
		}
		switch data[0] {
		case btnPeopleAdd:
			s.mTelegramCommands.Inc("help")
			return s.askForPeople()
		case btnPeopleMe:
			me, _ := s.telegramArg("me")
			return s.telegramPeople(ctx, m.MessageID, s.allowTelegram(ctx, me, "", m.Chat.FirstName))
		}
		return s.telegramPeople(ctx, m.MessageID, "")
	case btnPersonAsk, btnPersonRemove:
		label, account, _ := strings.Cut(arg, ":")
		if !s.inboxConfigured() || !userLabel.MatchString(label) {
			break
		}
		if data[0] == btnPersonRemove {
			return s.telegramRemovePerson(ctx, label, account, m)
		}
		return s.telegramAskRemove(ctx, label, m, "")
	}
	s.mTelegramCommands.Inc("invalid")
	return tgText("That button no longer works.\n\n" + telegramUsage)
}

// claimQuestion marks a duration question answered, and reports false if
// it already was. Entries outlive the questions' own expiry, then go.
func (s *Server) claimQuestion(id int64) bool {
	s.tgMu.Lock()
	defer s.tgMu.Unlock()
	now := s.now()
	if s.tgAnswered == nil {
		s.tgAnswered = map[int64]time.Time{}
	}
	for k, at := range s.tgAnswered {
		if now.Sub(at) > 2*telegramMaxCommandAge {
			delete(s.tgAnswered, k)
		}
	}
	if _, done := s.tgAnswered[id]; done {
		return false
	}
	s.tgAnswered[id] = now
	return true
}

// noteAsked records when a message became a duration question by an edit.
func (s *Server) noteAsked(id int64) {
	s.tgMu.Lock()
	defer s.tgMu.Unlock()
	now := s.now()
	if s.tgAsked == nil {
		s.tgAsked = map[int64]time.Time{}
	}
	for k, at := range s.tgAsked {
		if now.Sub(at) > 2*telegramMaxCommandAge {
			delete(s.tgAsked, k)
		}
	}
	s.tgAsked[id] = now
}

func (s *Server) askedAt(id int64) time.Time {
	s.tgMu.Lock()
	defer s.tgMu.Unlock()
	return s.tgAsked[id]
}

func (s *Server) releaseQuestion(id int64) {
	s.tgMu.Lock()
	defer s.tgMu.Unlock()
	delete(s.tgAnswered, id)
}

func (s *Server) telegramRevoke(ctx context.Context, id string, list bool, m *provider.TelegramMessage) provider.TelegramReply {
	if !s.sharingConfigured() {
		s.mTelegramCommands.Inc("error")
		return tgText("Public sharing is not configured on this gateway.")
	}
	ctx = context.WithoutCancel(ctx)
	v, err := s.st.GetShare(ctx, id)
	if err == nil {
		err = s.removeShare(ctx, v)
	}
	var se storageFailure
	switch {
	case errors.Is(err, store.ErrNotFound):
		// Revoked or expired already: the outcome the owner wants.
	case errors.As(err, &se):
		s.mStorageErrors.Inc("share_delete")
		s.log.Error("storage", "op", "share_delete", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Object storage is unavailable, so the link still works; try again later.")
	case err != nil:
		s.log.Error("telegram: revoke share", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Could not revoke the link (internal error).")
	}
	s.mTelegramCommands.Inc("ok")
	if list {
		return s.telegramShares(ctx, m.MessageID)
	}
	text := "Link revoked."
	if pages := s.linkedPages(m.Links()); len(pages) == 1 {
		text = fmt.Sprintf("Public link to %s revoked.\nPage: %s", pages[0], s.pageURL(pages[0]))
	}
	return provider.TelegramReply{Text: text, Edit: m.MessageID}
}

// shareButtons puts a share button for each page on its own row. kind is
// "p" (ask in a new message) or "P" (ask in place of this message).
func shareButtons(pages []string, kind string) [][]provider.Button {
	var rows [][]provider.Button
	for i, p := range pages {
		if kind == "p" && i == telegramMaxShareButtons {
			break
		}
		text := p
		if kind == "p" {
			text = "Share " + p
		}
		rows = append(rows, []provider.Button{{Text: text, Data: kind + p}})
	}
	return rows
}

func (s *Server) pageURL(name string) string {
	return strings.TrimRight(s.cfg.PagesBaseURL, "/") + "/" + name + "/"
}

// linkedPages finds the pages that text, or any of urls, links:
// <PagesBaseURL>/<name>, then the end or a character that cannot continue a
// URL path segment. It returns each page name once, in order.
func (s *Server) linkedPages(text string, urls []string) []string {
	if s.cfg.PagesBaseURL == "" {
		return nil
	}
	base := strings.TrimRight(s.cfg.PagesBaseURL, "/") + "/"
	var out []string
	for _, t := range append([]string{text}, urls...) {
		for rest := t; ; {
			i := strings.Index(rest, base)
			if i < 0 {
				break
			}
			rest = rest[i+len(base):]
			n := 0
			for n < len(rest) && (rest[n] >= 'a' && rest[n] <= 'z' || rest[n] >= '0' && rest[n] <= '9' || rest[n] == '-') {
				n++
			}
			name := rest[:n]
			if validSlug(name) && pageNameEnds(rest[n:]) && !slices.Contains(out, name) {
				out = append(out, name)
			}
			rest = rest[n:]
		}
	}
	return out
}

// pageNameEnds reports whether a page name followed by rest is the whole
// path segment: "site/", "site", "site?x", "(site)", "site." at the end of
// a sentence; not "Site", "site_2" or "site.html".
func pageNameEnds(rest string) bool {
	if rest == "" {
		return true
	}
	if rest[0] == '.' {
		return len(rest) == 1 || !urlSegmentByte(rest[1])
	}
	return !urlSegmentByte(rest[0])
}

func urlSegmentByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~%+", c) >= 0
}
