package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// Chat: registered users (shareusers.go) write to agents through the bot
// (docs/gateway-api.md, "Chat"). The gateway queues their messages; a bridge
// in the agent environment (`ap chat-bridge`) fetches them, runs them in T3
// threads and returns the answers. The gateway never connects to T3.

const (
	chatPollWait = 20 * time.Second // under the CLI's 30 s timeout
	// chatRunLimit is a little over what the bridge allows one answer.
	chatRunLimit = 35 * time.Minute
	// A free bridge polls all the time. chatBusy without a poll means that all
	// of it is answering, and chatOffline with nothing running that it is gone.
	chatBusy    = 30 * time.Second
	chatOffline = 2 * time.Minute
	// chatDeliver bounds one delivery, under the CLI's timeout. The next call
	// goes on where it stopped.
	chatDeliver = 25 * time.Second

	maxChatDaily   = 50 // messages a person can send in 24 hours
	maxChatWaiting = 5  // of them unanswered at once
	maxChatTitle   = 40 // characters
	// A long answer comes in parts of at most this many UTF-16 units, under
	// Telegram's 4096 with room for a thread name and a notice, and at most this many parts.
	chatPart     = 3900
	maxChatParts = 5
)

var t3ThreadID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:%._-]{0,199}$`)

func (s *Server) chatConfigured() bool { return s.cfg.ChatIdentity != "" && s.cfg.TelegramOwner != 0 }

var chatCommands = []provider.BotCommand{
	{Command: "new", Description: "Start a new thread: /new, or /new and your message"},
	{Command: "threads", Description: "Your threads, with buttons to switch"},
	{Command: "rename", Description: "Rename this thread: /rename <name>"},
	{Command: "apps", Description: "Your apps and links, with buttons to remove them"},
	{Command: "help", Description: "What the bot can do"},
}

const chatUsage = `Write what you want, and an agent answers. It can build a web app and publish it at your own address.

Each thread remembers only its own messages.
/new - start a new thread. /new and a message starts it right away.
/threads - your threads, with buttons to switch.
/rename <name> - rename this thread.
/apps - your apps and links, with buttons to remove them.

About once a week the agent forgets all threads and its files. Your published apps stay.`

// botCommand splits "/new@SomeBot text" into /new and text. The text may start
// on the next line.
func botCommand(text string) (cmd, rest string) {
	text = strings.TrimSpace(text)
	cmd = text
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		cmd, rest = text[:i], strings.TrimSpace(text[i:])
	}
	cmd, _, _ = strings.Cut(cmd, "@")
	return cmd, rest
}

func chatTitle(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	r := []rune(strings.Join(strings.Fields(line), " "))
	if len(r) > maxChatTitle {
		return string(r[:maxChatTitle-1]) + "…"
	}
	return string(r)
}

// chatMessage handles what a registered user wrote, other than /apps.
func (s *Server) chatMessage(ctx context.Context, from, update int64, text string) provider.TelegramReply {
	cmd, rest := botCommand(text)
	fail := func(what string, err error) provider.TelegramReply {
		s.log.Error("chat: "+what, "err", err)
		return tgText("Something went wrong. Try again.")
	}
	if known, err := s.st.ChatMessageKnown(ctx, from, update); err != nil {
		return fail("look up message", err)
	} else if known {
		return provider.TelegramReply{}
	}
	switch {
	case cmd == "/new":
		if _, err := s.st.SetCurrentChat(ctx, from, 0); err != nil {
			return fail("new thread", err)
		}
		if rest == "" {
			return tgText("New thread. Send its first message.")
		}
		text = rest
	case cmd == "/threads":
		return s.chatThreads(ctx, from)
	case cmd == "/rename":
		t, err := s.st.CurrentChat(ctx, from)
		if errors.Is(err, store.ErrNotFound) || rest == "" {
			return tgText("Usage: /rename <name>, inside a thread.")
		}
		if err == nil {
			err = s.st.RenameChatThread(ctx, t.ID, chatTitle(rest))
		}
		if err != nil {
			return fail("rename", err)
		}
		return tgText("This thread is now “" + chatTitle(rest) + "”.")
	case strings.HasPrefix(cmd, "/"):
		return tgText(chatUsage)
	}

	now := s.now()
	sent, waiting, err := s.st.ChatLoad(ctx, from, now.Add(-24*time.Hour))
	switch {
	case err != nil:
		return fail("count messages", err)
	case sent >= maxChatDaily:
		return tgText(fmt.Sprintf("You have sent %d messages in the last 24 hours, which is the limit. Try again later.", maxChatDaily))
	case waiting >= maxChatWaiting:
		return tgText(fmt.Sprintf("%d of your messages are still waiting for an answer. Try again when one has arrived.", maxChatWaiting))
	}
	t, err := s.st.CurrentChat(ctx, from)
	started := errors.Is(err, store.ErrNotFound)
	if started {
		t, err = s.st.AddChatThread(ctx, from, chatTitle(text), now)
	}
	if err == nil {
		err = s.st.AddChatMessage(ctx, t, update, text, now)
	}
	if err != nil {
		return fail("queue message", err)
	}
	s.chatWake()
	if quiet := now.Sub(s.chatSeen()); quiet > chatBusy {
		running, err := s.st.ChatRunning(ctx, 0, now.Add(-chatRunLimit))
		if err != nil {
			return fail("count runs", err)
		}
		if running > 0 {
			return tgText("The agent is busy with another message. Yours is waiting in “" + t.Title + "”.")
		}
		if quiet > chatOffline {
			return tgText("The agent is offline right now. Your message is saved and will be answered when it is back.")
		}
	}
	if started {
		return tgText("Working on it, in a new thread: “" + t.Title + "”.")
	}
	return provider.TelegramReply{} // the answer is the reply
}

func (s *Server) chatThreads(ctx context.Context, from int64) provider.TelegramReply {
	threads, err := s.st.ChatThreads(ctx, from, telegramMaxListed)
	if err != nil {
		s.log.Error("chat: list threads", "err", err)
		return tgText("Something went wrong. Try again.")
	}
	current, err := s.st.CurrentChat(ctx, from)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("chat: current thread", "err", err)
	}
	r := tgText("You have no threads yet. Write something to start one.")
	if len(threads) == 0 {
		return r
	}
	r.Text = "Your next message starts a new thread. Or switch to:"
	for _, t := range threads {
		label := t.Title
		if t.ID == current.ID {
			r.Text = "You are in “" + t.Title + "”. Switch to:"
			label = "• " + label
		}
		r.Buttons = append(r.Buttons, []provider.Button{{Text: label, Data: string(btnThread) + strconv.FormatInt(t.ID, 10)}})
	}
	r.Buttons = append(r.Buttons, []provider.Button{{Text: "+ New thread", Data: string(btnThread) + "0"}})
	return r
}

func (s *Server) chatSwitch(ctx context.Context, from int64, arg string) string {
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		return "That button no longer works. See /threads."
	}
	t, err := s.st.SetCurrentChat(ctx, from, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "That thread is gone. See /threads."
	case err != nil:
		s.log.Error("chat: switch thread", "err", err)
		return "Something went wrong. Try again."
	case id == 0:
		return "New thread. Send its first message."
	}
	return "You are now in “" + t.Title + "”."
}

// ---- the bridge's API ----

func (s *Server) chatSeen() time.Time {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	return s.chatLastPoll
}

func (s *Server) chatWake() {
	select {
	case s.chatNew <- struct{}{}:
	default:
	}
}

func (s *Server) chatBridge(w http.ResponseWriter, r *http.Request) bool {
	if !s.chatConfigured() || identityFrom(r.Context()).Name != s.cfg.ChatIdentity {
		writeError(w, 403, "forbidden", "this identity does not answer chats", "")
		return false
	}
	return true
}

type chatJob struct {
	ID         int64  `json:"id"`
	TelegramID int64  `json:"telegram_id"`
	Chat       int64  `json:"chat"` // the person's thread; Title need not be unique
	Title      string `json:"title"`
	// Thread is the T3 thread to continue; empty: start one, with Intro
	// before Text.
	Thread string `json:"thread"`
	Intro  string `json:"intro"`
	Text   string `json:"text"`
	// Key lets the person's agents publish while they are being answered.
	Key string `json:"key"`
}

// handleChatNext waits a while for a message to answer: 200 with a chatJob, or
// 204. A new instance means that the last one died with its runs.
func (s *Server) handleChatNext(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Instance string `json:"instance"`
	}
	if !s.chatBridge(w, r) || !decodeJSON(w, r, &req) {
		return
	}
	if !shareID.MatchString(req.Instance) {
		writeError(w, 400, "invalid_request", "instance must be 32 hex digits", "")
		return
	}
	deadline := time.NewTimer(s.chatWait)
	defer deadline.Stop()
	for {
		now := s.now()
		s.chatMu.Lock()
		s.chatLastPoll = now
		s.chatMu.Unlock()
		dropped, err := s.st.DropChatRuns(r.Context(), req.Instance, now.Add(-chatRunLimit))
		if err != nil {
			s.internalError(w, "drop chat runs", err)
			return
		}
		for _, t := range dropped {
			s.chatSend(context.WithoutCancel(r.Context()), t, "The agent was interrupted. Send your message again.", true)
		}
		m, err := s.st.NextChatMessage(r.Context(), req.Instance, now)
		if err == nil {
			users, uerr := s.st.ShareUsers(r.Context(), m.Thread.TelegramID)
			if uerr != nil {
				s.internalError(w, "list share users", uerr)
				return
			}
			if len(users) == 0 { // removed since
				if _, err := s.st.FinishChatMessage(r.Context(), m.ID); err != nil {
					s.internalError(w, "finish chat message", err)
					return
				}
				continue
			}
			writeJSON(w, 200, chatJob{ID: m.ID, TelegramID: m.Thread.TelegramID, Chat: m.Thread.ID, Title: m.Thread.Title, Thread: m.Thread.T3, Intro: s.chatIntro(users), Text: m.Text, Key: s.chatKey(m.Thread.TelegramID)})
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			s.internalError(w, "next chat message", err)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-s.chatNew:
		}
	}
}

// chatIntro tells a new thread's agent who it works for.
func (s *Server) chatIntro(users []store.ShareUser) string {
	names := make([]string, len(users))
	for i, u := range users {
		names[i] = u.Subject
	}
	// telegram: first, as the address to use unless they ask for the other.
	slices.SortFunc(names, func(a, b string) int { return strings.Compare(b, a) })
	id := strconv.FormatInt(users[0].TelegramID, 10)
	return fmt.Sprintf(`You are answering a person who writes to you through a Telegram bot. They are the platform user %s.

- Only your last message of each turn reaches them, as plain text. Keep it short, with no Markdown, tables or file paths.
- They cannot see this thread, your files or the tailnet. Never send them a tailnet link. If you need an answer, ask in your last message and end the turn; do not use question tools.
- To give them an app, publish it with a page name that starts with %s, such as "ap publish dist --name %s<app>", then run: ap share %s<app> --slug <app> --permanent --subdomain --user %s
  Run it from this project's folder. While you are answering them it goes public at once, under their own address only. The bot sends them the address.
- For a link that lasts a few days, leave out --slug, --permanent and --subdomain. The bot asks them to approve that.
- If you go on for more than 30 minutes they get no answer from this turn, and publishing needs their approval again.
- Your files are deleted about once a week. After each change to an app, save its source: tar cz <folder> | ap artifact put - %s<app>.tgz
- The skill "ap" has the details. Do not publish secrets, or anything of another person.

Their first message:

`, strings.Join(names, " or "), chatPagePrefix(id), chatPagePrefix(id), chatPagePrefix(id), names[0], chatPagePrefix(id))
}

// chatPagePrefix starts the page names a person's agents may publish without
// approval. Page names are shared by everyone in the environment, so without it
// two people's "notes" would replace each other.
func chatPagePrefix(telegramID string) string { return "telegram-" + telegramID + "-" }

func (s *Server) chatRun(w http.ResponseWriter, r *http.Request) (store.ChatMessage, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, 400, "invalid_request", "invalid message id", "")
		return store.ChatMessage{}, false
	}
	m, err := s.st.RunningChatMessage(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, 404, "not_found", "that message is not being answered", "")
		return m, false
	}
	if err != nil {
		s.internalError(w, "get chat message", err)
		return m, false
	}
	return m, true
}

// handleChatDone delivers the answer and records the T3 thread it came from. 502 if Telegram could not take it now;
// the bridge then tries again.
func (s *Server) handleChatDone(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text   string `json:"text"`
		Thread string `json:"thread"` // empty: unknown, keep what there is
	}
	if !s.chatBridge(w, r) || !decodeJSON(w, r, &req) {
		return
	}
	if req.Thread != "" && !t3ThreadID.MatchString(req.Thread) {
		writeError(w, 400, "invalid_request", "invalid thread", "")
		return
	}
	// One delivery at a time, or a repeated call would send parts twice.
	unlock, ok := s.chatLocks.tryLock(r.PathValue("id"))
	if !ok {
		writeError(w, 502, "delivery_failed", "this answer is being delivered", "")
		return
	}
	defer unlock()
	m, ok := s.chatRun(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), chatDeliver)
	defer cancel()
	if strings.TrimSpace(req.Text) == "" {
		req.Text = "The agent finished without an answer."
	}
	lost := req.Thread != "" && m.Thread.T3 != "" && req.Thread != m.Thread.T3
	parts := splitMessage(req.Text)
	for i := m.SentParts; i < len(parts); i++ {
		text := parts[i]
		if i == 0 && lost {
			text = "(The agent's memory of this thread was cleared, so it started over with your last message.)\n\n" + text
		}
		err := s.chatSend(ctx, m.Thread, text, i == 0)
		if err != nil && !provider.IsPermanent(err) {
			writeError(w, 502, "delivery_failed", "could not deliver the answer", "")
			return
		}
		if err != nil {
			break // they blocked the bot
		}
		if err := s.st.SetChatSentParts(context.WithoutCancel(ctx), m.ID, i+1); err != nil {
			s.internalError(w, "save delivery", err)
			return
		}
	}
	ctx = context.WithoutCancel(ctx)
	if req.Thread != "" && req.Thread != m.Thread.T3 {
		if err := s.st.SetChatT3Thread(ctx, m.Thread.ID, req.Thread); err != nil {
			s.internalError(w, "save chat thread", err)
			return
		}
	}
	if _, err := s.st.FinishChatMessage(ctx, m.ID); err != nil {
		s.internalError(w, "finish chat message", err)
		return
	}
	s.chatWake() // the thread's next message may be waiting
	w.WriteHeader(http.StatusNoContent)
}

// chatSend writes one message to the person. With named it starts with the
// thread's name if they are in another.
func (s *Server) chatSend(ctx context.Context, t store.ChatThread, text string, named bool) error {
	tg := s.cfg.Providers["telegram"]
	if tg == nil {
		return errors.New("telegram is not configured")
	}
	if current, err := s.st.CurrentChat(ctx, t.TelegramID); named && (err != nil || current.ID != t.ID) {
		text = "[" + t.Title + "]\n" + text
	}
	sctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	defer cancel()
	_, err := tg.Send(sctx, provider.Message{To: strconv.FormatInt(t.TelegramID, 10), Body: text})
	if err != nil {
		s.log.Warn("chat: message a user", "telegram_id", t.TelegramID, "err", err)
	}
	return err
}

// splitMessage cuts text into parts Telegram accepts, at line ends if it can.
func splitMessage(text string) []string {
	var parts []string
	for text != "" {
		if len(parts) == maxChatParts-1 && len(utf16.Encode([]rune(text))) > chatPart {
			head, _ := cutUTF16(text, chatPart-40)
			return append(parts, head+"\n\n… (the rest was cut)")
		}
		head, rest := cutUTF16(text, chatPart)
		if i := strings.LastIndexByte(head, '\n'); rest != "" && i > len(head)/2 {
			head, rest = head[:i], head[i+1:]+rest
		}
		parts, text = append(parts, head), rest
	}
	return parts
}

func cutUTF16(s string, n int) (head, rest string) {
	for i, r := range s {
		if n -= utf16.RuneLen(r); n < 0 {
			return s[:i], s[i:]
		}
	}
	return s, ""
}

// chatKey is the person's key. The bridge keeps it where `ap` finds it when it
// runs in that person's project.
func (s *Server) chatKey(telegramID int64) string {
	mac := hmac.New(sha256.New, []byte(s.cfg.ShareKey))
	mac.Write([]byte("chat:" + strconv.FormatInt(telegramID, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// chatMayPublish reports whether key is user's and an agent is answering them
// right now. All agents of the environment run as one Unix user, so this stops
// mistakes and most injected instructions, not a process that goes looking for
// another person's key.
func (s *Server) chatMayPublish(ctx context.Context, user store.ShareUser, key string) bool {
	if !s.chatConfigured() || user.TelegramID == 0 || !hmac.Equal([]byte(key), []byte(s.chatKey(user.TelegramID))) {
		return false
	}
	n, err := s.st.ChatRunning(ctx, user.TelegramID, s.now().Add(-chatRunLimit))
	if err != nil {
		s.log.Error("chat: look up a run", "err", err)
	}
	return err == nil && n > 0
}

// chatPublished tells the person about an app they were not asked about.
func (s *Server) chatPublished(ctx context.Context, user store.ShareUser, v store.Share) {
	tg := s.cfg.Providers["telegram"]
	if tg == nil {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	defer cancel()
	if _, err := tg.Send(sctx, provider.Message{
		To:      strconv.FormatInt(user.TelegramID, 10),
		Body:    "Published: " + s.shareJSON(v).URL + "\n\nAnyone can open it. A new address can take a few minutes until browsers accept it.",
		Buttons: [][]provider.Button{{{Text: "Remove", Data: string(btnRevokeApp) + v.ID}}},
	}); err != nil {
		s.log.Warn("chat: tell a user about their app", "user", user.Subject, "err", err)
	}
}
