package server

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// The bot's half of the Telegram inbox: messages from allowed people, access
// requests from others, and the owner's buttons.

const (
	inboxUsage = `Write what you want, and an agent answers; it can take a few minutes. It can also build a web app and publish it at your own address.

Your messages are sorted into threads by topic. Each answer starts with the name of its thread.
- Reply to a message to continue its thread.
- /new [message] - start a new thread, and stay in it.
- /threads - your threads, with buttons to switch, or to go back to sorting.
- /rename <name> - rename the thread you are in.
- /apps - your apps and links, with buttons to remove them.
`
	inboxUsageMobile = "- /mobile - use T3 Code on your phone.\n"
	inboxUsageEnd    = "\nI can only read text for now."

	inboxOwnerUsage = `

/inbox - people using the inbox and their jobs, with Pause and Resume.`

	inboxMaxThreads = 10
	inboxButtonText = 40 // characters

	// A runner with nothing to do asks for work all the time. inboxBusy
	// without that means that all of it is answering, and inboxOffline with
	// nothing running that it is gone.
	inboxBusy    = 15 * time.Second
	inboxOffline = 2 * time.Minute
)

var inboxOwnerCommand = provider.BotCommand{Command: "inbox", Description: "Inbox people and jobs, pause and resume"}

// inboxCommands is the menu of someone who may use the inbox.
var inboxCommands = []provider.BotCommand{
	{Command: "new", Description: "Start a new thread: /new, or /new and your message"},
	{Command: "threads", Description: "Your threads, with buttons to switch"},
	{Command: "rename", Description: "Rename this thread: /rename <name>"},
	{Command: "apps", Description: "Your apps and links, with buttons to remove them"},
	{Command: "help", Description: "What the bot can do"},
}

func (s *Server) inboxUsage() string {
	if s.inboxMobileOn() {
		return inboxUsage + inboxUsageMobile + inboxUsageEnd
	}
	return inboxUsage + inboxUsageEnd
}

func (s *Server) inboxWelcome() store.InboxCompose {
	return s.inboxNotice("You can now use this bot. " + s.inboxIntro())
}

var inboxPersonID = regexp.MustCompile(`^p_[0-9a-f]{16}$`)

func inboxRequestButtons(personID string) [][]provider.Button {
	return [][]provider.Button{{
		{Text: "Allow", Data: string(btnAllow) + personID},
		{Text: "Ignore", Data: string(btnIgnore) + personID},
	}}
}

// telegramInbox handles a private message that is not an owner command. It
// reports false when the sender has no business with the inbox, so the
// message gets the treatment it had without one. After an error nothing was
// stored and the update must be handled again.
func (s *Server) telegramInbox(ctx context.Context, bot TelegramBot, m *provider.TelegramMessage) (bool, error) {
	if m.Chat.Type != "private" || m.Chat.ID != m.From.ID {
		return false, nil
	}
	p, err := s.st.InboxPersonByTelegram(ctx, m.From.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if telegramCommandName(m.Text) == "/start" {
			return s.requestInboxAccess(ctx, m)
		}
		return s.refuseInbox(m), nil
	case err != nil:
		return false, err
	case p.Status != store.PersonAllowed:
		return s.refuseInbox(m), nil
	}

	s.inboxMenu(ctx, bot, p.TelegramID)
	answer := func(result string, r provider.TelegramReply) (bool, error) {
		s.mInboxMessages.Inc(result)
		r.ChatID, r.ReplyTo = m.Chat.ID, m.MessageID
		s.telegramReply(ctx, bot, r)
		return true, nil
	}
	reply := func(result, text string) (bool, error) { return answer(result, tgText(text)) }
	if strings.TrimSpace(m.Text) == "" {
		return reply("unsupported", "I can only read text for now.")
	}
	in := store.InboxIncoming{PersonID: p.ID, ChatID: m.Chat.ID, MessageID: m.MessageID, Text: m.Text, SentAt: time.Unix(m.Date, 0)}
	if m.ReplyTo != nil {
		in.ReplyTo = m.ReplyTo.MessageID
	}
	switch telegramCommandName(m.Text) {
	case "/start", "/help":
		return reply("command", s.inboxIntro())
	case "/threads":
		r, err := s.inboxThreads(ctx, p)
		if err != nil {
			return false, err
		}
		return answer("command", r)
	case "/rename":
		_, title := commandText(m.Text)
		if title = store.CleanLine(title, 60); title == "" {
			return reply("command", "Usage: /rename <name>. It renames the thread you are in, or else the last one used.")
		}
		c, err := s.st.RenameInboxConversation(ctx, p.ID, title, s.now())
		if errors.Is(err, store.ErrNotFound) {
			return reply("command", "You have no threads yet. Write something to start one.")
		}
		if err != nil {
			return false, err
		}
		return reply("command", fmt.Sprintf("“%s” is now “%s”.", c.Title, title))
	case "/mobile":
		if s.inboxMobileOn() {
			text, err := s.inboxMobile(ctx, p)
			if err != nil {
				return false, err
			}
			return reply("command", text)
		}
	case "/apps":
		users, err := s.st.ShareUsers(ctx, p.TelegramID)
		if err != nil {
			return false, err
		}
		return answer("command", s.userApps(ctx, users))
	case "/new":
		in.New = true
		_, in.Text = commandText(m.Text)
		if in.Text == "" {
			if err := s.st.StartNewConversation(ctx, p.ID, m.Chat.ID, m.MessageID); err != nil {
				return false, err
			}
			return reply("command", "Your next message starts a new thread.")
		}
	}

	result, err := s.st.ReceiveInboxMessage(ctx, in, s.now(),
		s.inboxNotice("You have sent too many messages, so I did not take this one. Please try again later."))
	if errors.Is(err, store.ErrNotAllowed) || errors.Is(err, store.ErrNotFound) {
		return s.refuseInbox(m), nil // denied a moment ago
	}
	if err != nil {
		return false, err
	}
	s.mInboxMessages.Inc(result)
	switch result {
	case store.InboxAccepted:
		s.inboxNotify()
		if text := s.inboxDelay(ctx, p.ID); text != "" {
			s.telegramReply(ctx, bot, provider.TelegramReply{ChatID: m.Chat.ID, Text: text, ReplyTo: m.MessageID})
		}
	case store.InboxLimited:
		s.Wake()
	}
	return true, nil
}

// refuseInbox counts a message from someone who is not allowed. The owner's
// go on to the bot's own commands.
func (s *Server) refuseInbox(m *provider.TelegramMessage) bool {
	if !s.fromTelegramOwner(m.From.ID, m.Chat) {
		s.mInboxMessages.Inc("refused")
	}
	return false
}

// requestInboxAccess asks the owner about an unknown person, once. The
// question goes to the private chat whose buttons the bot answers.
func (s *Server) requestInboxAccess(ctx context.Context, m *provider.TelegramMessage) (bool, error) {
	name := store.CleanLine(m.From.FirstName+" "+m.From.LastName, personNameRunes)
	if name == "" {
		name = "(no name)"
	}
	asked, err := s.st.RequestInboxAccess(ctx, m.From.ID, name, s.now(), func(p store.InboxPerson, c store.InboxConversation) []store.Message {
		ask := s.inboxMessage(store.InboxRequest, p, c, fmt.Sprintf("Name: %s\nTelegram ID: %d\n\nThey sent /start to the bot. "+
			"The name is their own choice. If you allow them, an agent answers their messages and can publish apps at an address of their own.", name, p.TelegramID))
		ask.Recipient, ask.Address, ask.ToOwner = "owner", fmt.Sprint(s.cfg.TelegramOwner), true
		ask.Subject = "Someone asks to use the inbox"
		return []store.Message{ask, s.inboxMessage(store.InboxNotice, p, c, "Your request was sent to the bot's owner.")}
	})
	if err != nil {
		return false, err
	}
	if !asked {
		return s.refuseInbox(m), nil
	}
	s.mInboxMessages.Inc("requested")
	s.Wake()
	return true, nil
}

// commandText splits "/new@SomeBot text" into /new and text, which may start on
// the next line.
func commandText(text string) (cmd, rest string) {
	text = strings.TrimSpace(text)
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		rest = strings.TrimSpace(text[i:])
	}
	return telegramCommandName(text), rest
}

// inboxMenu shows the commands in the person's chat, once per run of the
// gateway. The owner keeps their own too.
func (s *Server) inboxMenu(ctx context.Context, bot TelegramBot, telegramID int64) {
	if s.inboxMenus[telegramID] {
		return
	}
	s.inboxMenus[telegramID] = true
	last := len(inboxCommands) - 1
	menu := inboxCommands
	if s.inboxMobileOn() {
		menu = slices.Concat(inboxCommands[:last], []provider.BotCommand{inboxMobileCommand}, inboxCommands[last:])
	}
	if telegramID == s.cfg.TelegramOwner {
		menu = slices.Concat(menu[:len(menu)-1], []provider.BotCommand{inboxOwnerCommand}, telegramCommands)
	}
	sctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	defer cancel()
	if err := bot.SetCommands(sctx, telegramID, menu); err != nil {
		s.log.Warn("telegram: set a person's command menu", "err", err)
	}
}

// inboxDelay says why a message just stored is not being answered yet, or "".
// It is said once, not for every message that waits.
func (s *Server) inboxDelay(ctx context.Context, personID string) string {
	s.inboxMu.Lock()
	quiet := s.now().Sub(s.inboxPolled)
	s.inboxMu.Unlock()
	if quiet <= inboxBusy {
		return ""
	}
	waiting, running, err := s.st.InboxLoad(ctx, personID)
	switch {
	case err != nil:
		s.log.Error("inbox: count the load", "err", err)
	case waiting != 1:
	case running > 0:
		return "The agent is busy with another message. Yours is next in line."
	case quiet > inboxOffline:
		return "The agent is offline right now. Your message is saved and will be answered when it is back."
	}
	return ""
}

func (s *Server) inboxThreads(ctx context.Context, p store.InboxPerson) (provider.TelegramReply, error) {
	convs, err := s.st.OpenInboxConversations(ctx, p.ID, s.now(), 1000)
	if err != nil {
		return provider.TelegramReply{}, err
	}
	if len(convs) > inboxMaxThreads {
		// The latest, and the pinned one wherever it is.
		pin := slices.IndexFunc(convs, func(c store.InboxConversation) bool { return c.ID == p.Pinned })
		if pin >= inboxMaxThreads {
			convs[inboxMaxThreads-1] = convs[pin]
		}
		convs = convs[:inboxMaxThreads]
	}
	if len(convs) == 0 {
		return tgText("You have no open threads. Write something to start one."), nil
	}
	r := tgText("Your messages are sorted by topic. Press a thread to stay in it:")
	pinned := false
	for _, c := range convs {
		label := excerpt(c.Title, inboxButtonText)
		if c.ID == p.Pinned {
			pinned = true
			label = "• " + label
			r.Text = "You are in “" + c.Title + "”, and your messages stay there. Switch to:"
		}
		r.Buttons = append(r.Buttons, []provider.Button{{Text: label, Data: string(btnThread) + c.ID}})
	}
	last := []provider.Button{{Text: "+ New thread", Data: string(btnThread) + "new"}}
	if pinned {
		last = append(last, provider.Button{Text: "Sort by topic", Data: string(btnThread) + "auto"})
	}
	r.Buttons = append(r.Buttons, last)
	return r, nil
}

// inboxThreadButton acts on a button of /threads.
func (s *Server) inboxThreadButton(ctx context.Context, from int64, arg string) (text, result string) {
	const failed = "Something went wrong. Try again."
	p, err := s.st.InboxPersonByTelegram(ctx, from)
	if !s.inboxConfigured() || errors.Is(err, store.ErrNotFound) || (err == nil && p.Status != store.PersonAllowed) {
		return "That button no longer works.", "invalid"
	}
	if err == nil && arg == "new" {
		if err = s.st.StartNewConversationNow(ctx, p.ID); err == nil {
			return "New thread. Send its first message.", "ok"
		}
	}
	if err != nil {
		s.log.Error("inbox: thread button", "err", err)
		return failed, "error"
	}
	if arg == "auto" {
		arg = ""
	}
	c, err := s.st.PinInboxConversation(ctx, p.ID, arg, s.now())
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "That thread is gone. See /threads.", "stale"
	case err != nil:
		s.log.Error("inbox: switch thread", "err", err)
		return failed, "error"
	case arg == "":
		return "Your messages are sorted by topic again.", "ok"
	}
	return "You are now in “" + c.Title + "”. Your messages stay there until you switch with /threads.", "ok"
}

// telegramDecide answers an Allow or Ignore button.
func (s *Server) telegramDecide(ctx context.Context, personID string, allow bool, m *provider.TelegramMessage) provider.TelegramReply {
	if !inboxPersonID.MatchString(personID) {
		s.mTelegramCommands.Inc("invalid")
		return tgText("That button no longer works.")
	}
	p, err := s.st.DecideInboxRequest(ctx, personID, allow, s.now(), s.inboxWelcome())
	if errors.Is(err, store.ErrNotFound) {
		s.mTelegramCommands.Inc("invalid")
		return tgText("That button no longer works.")
	}
	if err != nil {
		s.log.Error("telegram: decide an inbox request", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Could not save that (internal error). Press the button again.")
	}
	s.mTelegramCommands.Inc("ok")
	s.Wake()
	who := fmt.Sprintf("%s (%d)", p.Name, p.TelegramID)
	var text string
	switch p.Status {
	case store.PersonAllowed:
		text = fmt.Sprintf("%s can use the inbox and publish apps. To stop that and take their apps down: ap user rm telegram:%d", who, p.TelegramID)
	case store.PersonDenied:
		text = who + " was removed since. To allow them: ap user add telegram:" + fmt.Sprint(p.TelegramID)
	default:
		text = fmt.Sprintf("Ignored %s. To allow them later: ap user add telegram:%d", who, p.TelegramID)
	}
	return provider.TelegramReply{Text: text, Edit: m.MessageID}
}

// telegramPause answers a Pause or Resume button.
func (s *Server) telegramPause(ctx context.Context, pause bool, m *provider.TelegramMessage) provider.TelegramReply {
	if err := s.setInboxPaused(ctx, pause); err != nil {
		s.log.Error("telegram: pause the inbox", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Could not change that (internal error). Press the button again.")
	}
	return s.telegramInboxStatus(ctx, m.MessageID)
}

// telegramInboxStatus lists the people and their work. Edit, if set, is the
// message to redraw.
func (s *Server) telegramInboxStatus(ctx context.Context, edit int64) provider.TelegramReply {
	people, err := s.st.InboxPeople(ctx)
	var paused bool
	if err == nil {
		paused, err = s.st.InboxPaused(ctx)
	}
	if err != nil {
		s.log.Error("telegram: list the inbox", "err", err)
		s.mTelegramCommands.Inc("error")
		return tgText("Could not read the inbox (internal error).")
	}
	s.mTelegramCommands.Inc("ok")
	r := provider.TelegramReply{Edit: edit}
	var b strings.Builder
	if paused {
		b.WriteString("Inbox: paused. Messages are queued.")
		r.Buttons = [][]provider.Button{{{Text: "Resume", Data: string(btnPause) + "0"}}}
	} else {
		b.WriteString("Inbox: running.")
		r.Buttons = [][]provider.Button{{{Text: "Pause", Data: string(btnPause) + "1"}}}
	}
	b.WriteString("\n")
	allowed := 0
	for _, p := range people {
		if p.Status == store.PersonAllowed {
			allowed++
			fmt.Fprintf(&b, "\n%s (%d): %d queued, %d running", p.Name, p.TelegramID, p.Queued, p.Running)
		}
	}
	if allowed == 0 {
		b.WriteString("\nNobody is allowed yet: ap user add telegram:<numeric id> --name <name>")
	}
	r.Text = b.String()
	return r
}
