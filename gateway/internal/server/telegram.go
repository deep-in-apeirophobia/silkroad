package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// TelegramUpdates is the bot's inbound side; *provider.Telegram implements it.
type TelegramUpdates interface {
	GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]provider.TelegramUpdate, error)
}

const (
	telegramPollWait = 10 * time.Second // under the provider client's 15 s timeout
	// Commands older than this are dropped: after downtime, a /share sent
	// hours ago should not suddenly create a link.
	telegramMaxCommandAge = 10 * time.Minute
)

const telegramUsage = `Commands:
/share <page> [days] - public link to the page's current generation, 1-30 days (default 7)`

// RunTelegramCommands long-polls the bot and answers the owner's commands
// until ctx ends. Only private messages from ownerID are acted on; anyone
// else can message the bot, so everything else is ignored without a reply.
func (s *Server) RunTelegramCommands(ctx context.Context, bot TelegramUpdates, ownerID int64) {
	var offset int64
	backoff := time.Second
	for ctx.Err() == nil {
		updates, err := bot.GetUpdates(ctx, offset, telegramPollWait)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.log.Warn("telegram: polling for commands", "err", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
		for _, u := range updates {
			offset = u.UpdateID + 1
			s.handleTelegramUpdate(ctx, u, ownerID)
		}
	}
}

func (s *Server) handleTelegramUpdate(ctx context.Context, u provider.TelegramUpdate, ownerID int64) {
	m := u.Message
	if m == nil || m.From == nil || m.Text == "" {
		return
	}
	if m.Chat.Type != "private" || m.From.ID != ownerID || m.Chat.ID != ownerID {
		s.mTelegramCommands.Inc("refused")
		s.log.Info("telegram: ignored a message from someone other than the owner", "from", m.From.ID, "chat", m.Chat.ID)
		return
	}
	if s.now().Sub(time.Unix(m.Date, 0)) > telegramMaxCommandAge {
		s.mTelegramCommands.Inc("stale")
		return
	}
	reply := s.telegramCommand(ctx, m.Text)
	tg := s.cfg.Providers["telegram"]
	if tg == nil {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	defer cancel()
	if _, err := tg.Send(sctx, provider.Message{To: strconv.FormatInt(ownerID, 10), Body: reply}); err != nil {
		s.log.Error("telegram: reply to the owner", "err", err)
	}
}

// telegramCommand runs one owner command and returns the reply text.
func (s *Server) telegramCommand(ctx context.Context, text string) string {
	args := strings.Fields(text)
	if len(args) == 0 {
		s.mTelegramCommands.Inc("invalid")
		return telegramUsage
	}
	cmd, _, _ := strings.Cut(args[0], "@") // "/share@SomeBot" in clients that add it
	switch cmd {
	case "/share":
	case "/start", "/help":
		s.mTelegramCommands.Inc("help")
		return telegramUsage
	default:
		s.mTelegramCommands.Inc("invalid")
		return "Unknown command.\n\n" + telegramUsage
	}
	days := 7
	if len(args) == 3 {
		n, err := strconv.Atoi(args[2])
		if err != nil || n < 1 || n > maxTTLDays {
			n = 0
		}
		days = n
	}
	if (len(args) != 2 && len(args) != 3) || days == 0 {
		s.mTelegramCommands.Inc("invalid")
		return "Usage: /share <page> [days], days from 1 to 30."
	}
	name := args[1]
	if !pageName.MatchString(name) || reservedPageName(name) {
		s.mTelegramCommands.Inc("invalid")
		return fmt.Sprintf("%q is not a page name.", name)
	}
	if !s.sharingConfigured() {
		s.mTelegramCommands.Inc("error")
		return "Public sharing is not configured on this gateway."
	}
	v, err := s.createShare(context.WithoutCancel(ctx), shareRequest{Page: name, Days: days})
	var se storageFailure
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.mTelegramCommands.Inc("invalid")
		return fmt.Sprintf("No page %q.", name)
	case errors.As(err, &se):
		s.mStorageErrors.Inc("share_put")
		s.log.Error("storage", "op", "share_put", "err", err)
		s.mTelegramCommands.Inc("error")
		return "Object storage is unavailable; try again later."
	case err != nil:
		s.log.Error("telegram: create share", "err", err)
		s.mTelegramCommands.Inc("error")
		return "Could not create the link (internal error)."
	}
	s.mTelegramCommands.Inc("ok")
	return fmt.Sprintf("%s\n\nPage %s, expires %s.\nRevoke: ap share revoke %s",
		s.shareJSON(v).URL, name, v.ExpiresAt.UTC().Format("2006-01-02 15:04 MST"), v.ID)
}
