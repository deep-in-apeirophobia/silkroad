package server

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"agent-platform/gateway/internal/bluesky"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// The owner's list of people, from their own chat with the bot: /people and
// /allow. They do what `ap user add` and `ap user rm` do, with the same code.
// Callers check that the message or button is the owner's.

// BlueskyDirectory finds the DID of a handle and the handles of DIDs.
type BlueskyDirectory interface {
	ResolveHandle(ctx context.Context, handle string) (did string, err error)
	Handles(ctx context.Context, dids []string) (map[string]string, error)
}

const (
	peopleOwnerUsage = `
/people - who may use the bot, with buttons to add and remove.
/allow - add someone: pick them in Telegram, or /allow <Telegram ID or Bluesky handle> [name].`

	allowUsage = `Add someone with:
- /allow - pick them from your Telegram chats and contacts.
- /allow <Telegram ID> [name], or /allow me.
- /allow <Bluesky handle> [Telegram ID or "me"] [name].`

	pressStart = "If they have not used this bot before, ask them to open it and press Start. Until then it cannot write to them."

	// How long a picker opened by the bot is good for.
	pickTTL         = 10 * time.Minute
	maxPicked       = 10 // Telegram's limit
	maxListedPeople = 30
	handleTimeout   = 5 * time.Second
)

// inboxOwnerCommands is what the inbox adds to the owner's menu.
var inboxOwnerCommands = []provider.BotCommand{
	{Command: "inbox", Description: "Inbox people and jobs, pause and resume"},
	{Command: "people", Description: "Who may use the bot: add and remove"},
	{Command: "allow", Description: "Add someone: /allow, or /allow <Telegram ID or Bluesky handle>"},
}

var blueskyHandle = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// userPick is a picker the bot opened: for new people, or for the Telegram
// account of one Bluesky user.
type userPick struct {
	bluesky shareSubject
	handle  string
	name    string
	at      time.Time
}

func (s *Server) openPick(p userPick) int32 {
	for id, old := range s.userPicks {
		if s.now().Sub(old.at) > pickTTL {
			delete(s.userPicks, id)
		}
	}
	var b [4]byte
	rand.Read(b[:])
	id := int32(binary.BigEndian.Uint32(b[:]) >> 1)
	p.at = s.now()
	s.userPicks[id] = p
	return id
}

func (s *Server) askForPeople() provider.TelegramReply {
	return provider.TelegramReply{
		Text:         "Press the button below to pick people. Or send /allow <Telegram ID or Bluesky handle> [name].",
		RequestUsers: &provider.RequestUsers{ID: s.openPick(userPick{}), Text: "Pick people", Max: maxPicked},
	}
}

// telegramAllow answers /allow.
func (s *Server) telegramAllow(ctx context.Context, m *provider.TelegramMessage) provider.TelegramReply {
	args := strings.Fields(m.Text)[1:]
	if len(args) == 0 {
		s.mTelegramCommands.Inc("help")
		return s.askForPeople()
	}
	if u, ok := s.telegramArg(args[0]); ok {
		name := strings.Join(args[1:], " ")
		if name == "" && u.telegramID == s.cfg.TelegramOwner {
			name = m.Chat.FirstName
		}
		return tgText(s.allowTelegram(ctx, u, name))
	}

	// The rest is Bluesky.
	who := strings.ToLower(strings.TrimPrefix(args[0], "@"))
	u, ok := parseShareSubject("bluesky:" + strings.TrimPrefix(who, "bluesky:"))
	handle := ""
	if !ok {
		if len(who) > 253 || !blueskyHandle.MatchString(who) {
			s.mTelegramCommands.Inc("invalid")
			text := fmt.Sprintf("%q is neither a Telegram ID nor a Bluesky handle.\n\n", excerpt(args[0], 60))
			if strings.HasPrefix(args[0], "@") {
				text = "Telegram does not tell bots who a @username is. Use the button of /allow instead.\n\n"
			}
			return tgText(text + allowUsage)
		}
		handle = who
		if s.cfg.Bluesky == nil {
			s.mTelegramCommands.Inc("error")
			return tgText("This gateway cannot look up Bluesky handles. Use the DID: /allow did:plc:…")
		}
		rctx, cancel := context.WithTimeout(ctx, handleTimeout)
		did, err := s.cfg.Bluesky.ResolveHandle(rctx, handle)
		cancel()
		if errors.Is(err, bluesky.ErrNotFound) {
			s.mTelegramCommands.Inc("invalid")
			return tgText("There is no Bluesky account with the handle " + handle + ".")
		}
		if err != nil {
			s.log.Error("telegram: look up a Bluesky handle", "err", err)
			s.mTelegramCommands.Inc("error")
			return tgText("Could not look up that handle at Bluesky. Nobody was added; try again later.")
		}
		if u, ok = parseShareSubject("bluesky:" + did); !ok {
			s.mTelegramCommands.Inc("invalid")
			return tgText(fmt.Sprintf("%s is %s. Only did:plc accounts can be added.", handle, excerpt(did, 100)))
		}
	}
	rest := args[1:]
	var account shareSubject
	if len(rest) > 0 {
		if account, ok = s.telegramArg(rest[0]); ok {
			rest = rest[1:]
		}
	}
	name := strings.Join(rest, " ")
	if name == "" && account.telegramID == s.cfg.TelegramOwner {
		name = m.Chat.FirstName
	}
	return s.allowBluesky(ctx, u, handle, account.telegramID, name)
}

// telegramArg reads a Telegram account: its ID, or "me".
func (s *Server) telegramArg(arg string) (shareSubject, bool) {
	arg = strings.ToLower(arg)
	if arg == "me" {
		arg = strconv.FormatInt(s.cfg.TelegramOwner, 10)
	}
	u, ok := parseShareSubject("telegram:" + strings.TrimPrefix(arg, "telegram:"))
	return u, ok
}

// allowTelegram adds the Telegram user u and says how that went.
func (s *Server) allowTelegram(ctx context.Context, u shareSubject, name string) string {
	v, added, err := s.saveShareUser(ctx, u, u.telegramID, name)
	if err != nil {
		return s.allowFailed(u, err)
	}
	s.mTelegramCommands.Inc("ok")
	who := s.personName(ctx, v.TelegramID)
	switch {
	case !added:
		return who + " is already on the list."
	case u.telegramID == s.cfg.TelegramOwner:
		return "Added you. What you write here now goes to an agent, except the bot's commands."
	}
	return "Added " + who + ". " + pressStart
}

func (s *Server) allowFailed(u shareSubject, err error) string {
	s.log.Error("telegram: add a person", "user", u.subject, "err", err)
	s.mTelegramCommands.Inc("error")
	return "Could not add " + u.subject + " (internal error). Try again."
}

// allowBluesky adds the Bluesky user u. handle is how the owner named them, if
// they did; telegramID 0 is not known.
func (s *Server) allowBluesky(ctx context.Context, u shareSubject, handle string, telegramID int64, name string) provider.TelegramReply {
	v, _, err := s.saveShareUser(ctx, u, telegramID, name)
	if err != nil {
		return tgText(s.allowFailed(u, err))
	}
	s.mTelegramCommands.Inc("ok")
	who := strings.TrimPrefix(u.subject, "bluesky:")
	if handle != "" {
		who = handle + " (" + who + ")"
	}
	if v.TelegramID != 0 {
		text := fmt.Sprintf("%s is on the list, with the Telegram account of %s.", who, s.personName(ctx, v.TelegramID))
		if v.TelegramID != s.cfg.TelegramOwner {
			text += " " + pressStart
		}
		return tgText(text)
	}
	return provider.TelegramReply{
		Text: who + " is on the list, but has no Telegram account there, so they cannot write to the bot yet.\n\n" +
			"Press the button below to pick their account.",
		RequestUsers: &provider.RequestUsers{ID: s.openPick(userPick{bluesky: u, handle: handle, name: name}), Text: "Pick their account", Max: 1},
	}
}

// telegramPicked adds the people the owner picked.
func (s *Server) telegramPicked(ctx context.Context, shared *provider.UsersShared) provider.TelegramReply {
	pick, ok := s.userPicks[shared.RequestID]
	delete(s.userPicks, shared.RequestID)
	if !ok || s.now().Sub(pick.at) > pickTTL {
		s.mTelegramCommands.Inc("stale")
		return provider.TelegramReply{Text: "That button has expired, and nobody was added. Send /allow again.", RemoveKeyboard: true}
	}
	var lines []string
	for _, p := range shared.Users {
		u, ok := parseShareSubject("telegram:" + strconv.FormatInt(p.ID, 10))
		if !ok {
			continue
		}
		name := strings.TrimSpace(p.FirstName + " " + p.LastName)
		if pick.bluesky.subject != "" {
			if pick.name != "" {
				name = pick.name
			}
			r := s.allowBluesky(ctx, pick.bluesky, pick.handle, u.telegramID, name)
			r.RemoveKeyboard = true
			return r
		}
		lines = append(lines, s.allowTelegram(ctx, u, name))
	}
	if len(lines) == 0 {
		s.mTelegramCommands.Inc("invalid")
		lines = append(lines, "Nobody was picked.")
	}
	return provider.TelegramReply{Text: strings.Join(lines, "\n\n"), RemoveKeyboard: true}
}

// listedPerson is everything on the list that belongs to one person: the
// entries with the same Telegram account, or one Bluesky user without any.
type listedPerson struct {
	entries []store.ShareUser
	name    string
}

func (p listedPerson) telegramID() int64 { return p.entries[0].TelegramID }

func groupPeople(users []store.ShareUser) []listedPerson {
	var out []listedPerson
	for _, u := range users {
		i := slices.IndexFunc(out, func(p listedPerson) bool { return u.TelegramID != 0 && p.telegramID() == u.TelegramID })
		if i < 0 {
			out = append(out, listedPerson{})
			i = len(out) - 1
		}
		out[i].entries = append(out[i].entries, u)
	}
	return out
}

func (s *Server) personName(ctx context.Context, telegramID int64) string {
	p, err := s.st.InboxPersonByTelegram(ctx, telegramID)
	if err != nil {
		return strconv.FormatInt(telegramID, 10)
	}
	return fmt.Sprintf("%s (%d)", p.Name, telegramID)
}

// describe names the people for the owner. Handles come from Bluesky, and the
// DID stands in when that does not answer.
func (s *Server) describe(ctx context.Context, people []listedPerson) {
	var dids []string
	for _, p := range people {
		for _, u := range p.entries {
			if did, ok := strings.CutPrefix(u.Subject, "bluesky:"); ok {
				dids = append(dids, did)
			}
		}
	}
	var handles map[string]string
	if len(dids) > 0 && s.cfg.Bluesky != nil {
		hctx, cancel := context.WithTimeout(ctx, handleTimeout)
		defer cancel()
		var err error
		if handles, err = s.cfg.Bluesky.Handles(hctx, dids); err != nil {
			s.log.Warn("telegram: look up Bluesky handles", "err", err)
		}
	}
	for i := range people {
		p := &people[i]
		if id := p.telegramID(); id != 0 {
			p.name = s.personName(ctx, id)
		}
		for _, u := range p.entries {
			did, ok := strings.CutPrefix(u.Subject, "bluesky:")
			if !ok {
				continue
			}
			if h := handles[did]; h != "" {
				did = h
			}
			if p.name == "" {
				p.name = did
			} else {
				p.name += ", Bluesky " + did
			}
		}
	}
}

// telegramPeople answers /people. Edit, if set, is the message to redraw, and
// above goes before the list.
func (s *Server) telegramPeople(ctx context.Context, edit int64, above string) provider.TelegramReply {
	users, err := s.st.ShareUsers(ctx, 0)
	if err != nil {
		s.log.Error("telegram: list people", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Could not read the list (internal error).")
	}
	s.mTelegramCommands.Inc("ok")
	people := groupPeople(users)
	total := len(people)
	owner := slices.ContainsFunc(people, func(p listedPerson) bool { return p.telegramID() == s.cfg.TelegramOwner })
	people = people[:min(total, maxListedPeople)]
	s.describe(ctx, people)

	r := provider.TelegramReply{Edit: edit}
	var b strings.Builder
	if above != "" {
		b.WriteString(above + "\n\n")
	}
	if total == 0 {
		b.WriteString("Nobody is on the list yet.")
	} else {
		fmt.Fprintf(&b, "People who may use the bot (%d):\n", total)
	}
	for _, p := range people {
		b.WriteString("\n" + p.name)
		if p.telegramID() == 0 {
			b.WriteString(" - no Telegram account, so they cannot write to the bot")
		}
		r.Buttons = append(r.Buttons, []provider.Button{{
			Text: "Remove " + excerpt(p.name, inboxButtonText), Data: string(btnPersonAsk) + p.entries[0].Label,
		}})
	}
	if total > len(people) {
		fmt.Fprintf(&b, "\n\n…and %d more: ap user list", total-len(people))
	}
	add := []provider.Button{{Text: "Add someone", Data: string(btnPeopleAdd)}}
	if !owner {
		add = append(add, provider.Button{Text: "Add me", Data: string(btnPeopleMe)})
	}
	r.Buttons = append(r.Buttons, add)
	r.Text = b.String()
	return r
}

// person finds everyone on the list who goes with label.
func (s *Server) person(ctx context.Context, label string) (listedPerson, error) {
	u, err := s.st.GetShareUser(ctx, label)
	if err != nil {
		return listedPerson{}, err
	}
	p := []listedPerson{{entries: []store.ShareUser{u}}}
	if u.TelegramID != 0 {
		if p[0].entries, err = s.st.ShareUsers(ctx, u.TelegramID); err != nil {
			return listedPerson{}, err
		}
		if len(p[0].entries) == 0 {
			return listedPerson{}, store.ErrNotFound
		}
	}
	s.describe(ctx, p)
	return p[0], nil
}

// telegramPersonButton answers the Remove button of /people, and the question
// that follows it.
func (s *Server) telegramPersonButton(ctx context.Context, label string, remove bool, m *provider.TelegramMessage) provider.TelegramReply {
	p, err := s.person(ctx, label)
	if errors.Is(err, store.ErrNotFound) {
		return s.telegramPeople(ctx, m.MessageID, "They are not on the list any more.")
	}
	if err != nil {
		s.log.Error("telegram: find a person", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Could not read the list (internal error). Press the button again.")
	}
	if remove {
		return s.telegramRemovePerson(ctx, p, m)
	}
	apps := 0
	for _, u := range p.entries {
		shares, err := s.st.UserShares(ctx, u.Label)
		if err != nil {
			s.log.Error("telegram: list a person's apps", "err", err)
			s.mTelegramCommands.Inc("error")
			return tgText("Could not read their apps (internal error). Press the button again.")
		}
		apps += len(shares)
	}
	s.mTelegramCommands.Inc("help")
	return provider.TelegramReply{
		Edit: m.MessageID,
		Text: fmt.Sprintf("Remove %s?\n\nThe agent stops answering them, messages that wait are deleted, and their apps and links (%d) go offline.", p.name, apps),
		Buttons: [][]provider.Button{{
			{Text: "Remove", Data: string(btnPersonRemove) + label},
			{Text: "Keep", Data: string(btnPeople)},
		}},
	}
}

func (s *Server) telegramRemovePerson(ctx context.Context, p listedPerson, m *provider.TelegramMessage) provider.TelegramReply {
	ctx = context.WithoutCancel(ctx)
	// First, and whatever happens to their apps: an entry that cannot be removed
	// would keep the inbox open for the others.
	err := s.closeInbox(ctx, p.telegramID())
	left := p.entries[0].Label // what Remove has to name if this fails
	for _, u := range p.entries {
		if err != nil {
			break
		}
		left = u.Label
		if _, err = s.removeShareUser(ctx, u.Label); errors.Is(err, store.ErrNotFound) {
			err = nil
		}
	}
	if err != nil {
		s.log.Error("telegram: remove a person", "err", err)
		s.mTelegramCommands.Inc("error")
		return provider.TelegramReply{
			Edit: m.MessageID,
			Text: fmt.Sprintf("Could not remove %s completely: some of their apps or links may still be online. Press Remove again.", p.name),
			Buttons: [][]provider.Button{{
				{Text: "Remove", Data: string(btnPersonRemove) + left},
			}},
		}
	}
	return s.telegramPeople(ctx, m.MessageID, "Removed "+p.name+".")
}
