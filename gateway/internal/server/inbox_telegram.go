package server

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// The bot's half of the Telegram inbox: messages from allowed people, access
// requests from others, and the owner's buttons.

const (
	inboxWelcome = "You can now use this bot. An AI agent answers your messages, and the bot's owner can read the conversation.\n\n" + inboxUsage

	inboxUsage = `Send a message to get an answer; it can take a few minutes. Each answer starts with the title of its conversation.
- To continue a conversation, reply to a message in it.
- /new [text] - start a new conversation.
- /topics - your open conversations.

I can only read text for now.`

	inboxOwnerUsage = `

/inbox - people using the inbox and their jobs, with Pause and Resume.`

	inboxMaxTopics = 20
)

var inboxOwnerCommand = provider.BotCommand{Command: "inbox", Description: "Inbox people and jobs, pause and resume"}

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

	reply := func(result, text string) (bool, error) {
		s.mInboxMessages.Inc(result)
		s.telegramReply(ctx, bot, provider.TelegramReply{ChatID: m.Chat.ID, Text: text, ReplyTo: m.MessageID})
		return true, nil
	}
	if strings.TrimSpace(m.Text) == "" {
		return reply("unsupported", "I can only read text for now.")
	}
	in := store.InboxIncoming{PersonID: p.ID, ChatID: m.Chat.ID, MessageID: m.MessageID, Text: m.Text, SentAt: time.Unix(m.Date, 0)}
	if m.ReplyTo != nil {
		in.ReplyTo = m.ReplyTo.MessageID
	}
	switch telegramCommandName(m.Text) {
	case "/start", "/help":
		return reply("command", "An AI agent answers here, and the bot's owner can read the conversation.\n\n"+inboxUsage)
	case "/topics":
		text, err := s.inboxTopics(ctx, p.ID)
		if err != nil {
			return false, err
		}
		return reply("command", text)
	case "/new":
		word := strings.Fields(m.Text)[0]
		in.New, in.Text = true, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Text), word))
		if in.Text == "" {
			if err := s.st.StartNewConversation(ctx, p.ID, m.Chat.ID, m.MessageID); err != nil {
				return false, err
			}
			return reply("command", "Your next message starts a new conversation.")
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
			"The name is their own choice. If you allow them, an agent answers their messages.", name, p.TelegramID))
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

func (s *Server) inboxTopics(ctx context.Context, personID string) (string, error) {
	convs, err := s.st.OpenInboxConversations(ctx, personID, s.now(), inboxMaxTopics)
	if err != nil {
		return "", err
	}
	if len(convs) == 0 {
		return "You have no open conversations. Send a message to start one.", nil
	}
	var b strings.Builder
	b.WriteString("Your open conversations:\n")
	for _, c := range convs {
		fmt.Fprintf(&b, "\n- %s (%s)", c.Title, c.ActiveAt.Format("Jan 2, 15:04 MST"))
	}
	b.WriteString("\n\nTo continue one, reply to a message in it.")
	return b.String(), nil
}

// telegramDecide answers an Allow or Ignore button.
func (s *Server) telegramDecide(ctx context.Context, personID string, allow bool, m *provider.TelegramMessage) provider.TelegramReply {
	if !inboxPersonID.MatchString(personID) {
		s.mTelegramCommands.Inc("invalid")
		return tgText("That button no longer works.")
	}
	p, err := s.st.DecideInboxRequest(ctx, personID, allow, s.now(), s.inboxNotice(inboxWelcome))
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
		text = fmt.Sprintf("%s can use the inbox. To stop that: ap inbox deny %d", who, p.TelegramID)
	case store.PersonDenied:
		text = who + " was denied since. To allow them: ap inbox allow " + fmt.Sprint(p.TelegramID) + " --name <name>"
	default:
		text = fmt.Sprintf("Ignored %s. To allow them later: ap inbox allow %d --name <name>", who, p.TelegramID)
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
		b.WriteString("\nNobody is allowed yet: ap inbox allow <telegram-user-id> --name <name>")
	}
	r.Text = b.String()
	return r
}
