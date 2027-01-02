package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// T3 Code on a phone, for people of the inbox (docs/inbox.md, "T3 Code on a
// phone"): /mobile gives them a pairing code, and `ap user rm` signs their
// devices out. T3 knows about neither, so both are jobs for the runner.

const (
	// inboxNoAccessPoll is how long the runner may be silent before /mobile
	// says that it cannot help, instead of leaving the person waiting.
	inboxNoAccessPoll = time.Minute

	inboxSeenByOthers = "Others who use this bot can read your conversations too, in the T3 Code app."
)

var (
	inboxMobileCommand = provider.BotCommand{Command: "mobile", Description: "Use T3 Code on your phone"}

	inboxPairingCode = regexp.MustCompile(`^[A-Z0-9]{8,64}$`)
)

func (s *Server) inboxMobileOn() bool { return s.cfg.InboxT3URL != "" }

// inboxIntro says who answers and who can read along.
func (s *Server) inboxIntro() string {
	text := "An AI agent answers your messages, and the bot's owner can read the conversation."
	if s.inboxMobileOn() {
		text += " " + inboxSeenByOthers
	}
	return text + "\n\n" + s.inboxUsage()
}

// inboxMobile answers /mobile. The code itself comes later, from the runner.
func (s *Server) inboxMobile(ctx context.Context, p store.InboxPerson) (string, error) {
	s.inboxMu.Lock()
	quiet := s.now().Sub(s.inboxAccessPolled)
	s.inboxMu.Unlock()
	if quiet > inboxNoAccessPoll {
		return "The agent is offline right now, so I cannot make a code. Please try again later.", nil
	}
	result, err := s.st.RequestInboxPairing(ctx, p.ID, s.now())
	if err != nil {
		return "", err
	}
	switch result {
	case store.InboxDuplicate:
		return "I am still working on your last request. Please wait a minute.", nil
	case store.InboxLimited:
		return "You have asked for too many codes today. Please try again tomorrow.", nil
	}
	s.inboxNotify()
	return "I am making a code to connect the T3 Code app. It takes up to a minute.", nil
}

// handleInboxAccessClaim is handleInboxClaim for pair and unpair jobs.
func (s *Server) handleInboxAccessClaim(w http.ResponseWriter, r *http.Request) {
	s.inboxPoll(w, r, &s.inboxAccessPolled, func(ctx context.Context) (any, error) {
		claim, dead, err := s.st.ClaimInboxAccess(ctx, s.now(), s.inboxLeaseRanOut)
		if err != nil {
			return nil, err
		}
		s.inboxClaimed(claim, dead)
		if claim == nil {
			return nil, nil
		}
		return inboxClaimJSON(claim), nil
	})
}

// handleInboxAccess finishes a pair job, with the code it made, or an unpair
// job, without one.
func (s *Server) handleInboxAccess(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Attempt   int       `json:"attempt"`
		Code      string    `json:"code"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if !s.decodeInboxJob(w, r, &req, &req.Attempt) {
		return
	}
	kind := store.JobUnpair
	if req.Code != "" {
		kind = store.JobPair
		if !inboxPairingCode.MatchString(req.Code) || !req.ExpiresAt.After(s.now()) {
			writeError(w, http.StatusBadRequest, "invalid_request", "code must be a T3 pairing code with an expires_at in the future", "")
			return
		}
	}
	id := r.PathValue("id")
	p, err := s.st.FinishInboxAccess(r.Context(), id, kind, req.Attempt, s.now())
	if err != nil {
		s.inboxJobError(w, "finish inbox access job", err)
		return
	}
	s.mInboxJobs.Inc(kind, "done")
	s.log.Info("inbox access job done", "job", id, "kind", kind, "person", p.ID)
	if kind == store.JobPair {
		s.sendPairingCode(r.Context(), p, req.Code, req.ExpiresAt)
	}
	w.WriteHeader(http.StatusNoContent)
}

// sendPairingCode sends the code at once instead of queueing it, so that it is
// in no table and never arrives after it expired.
func (s *Server) sendPairingCode(ctx context.Context, p store.InboxPerson, code string, expires time.Time) {
	tg := s.cfg.Providers["telegram"]
	if tg == nil || !s.inboxMobileOn() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.SendTimeout)
	defer cancel()
	body := fmt.Sprintf(`T3 Code on your phone:

1. Install T3 Code from the App Store or Google Play.
2. In the app: Settings, Environments, Add environment.
3. Enter
Address: %s
Code: %s

The code works once, for the next %d minutes. Keep it to yourself. For another device, send /mobile again.

Your project in the app is “%s”: start your threads there. The app shows everyone's threads. %s

Threads you start in the app stay in the app. They are deleted about once a week, and then you need a new code. To publish a page or an app, ask here in Telegram.`,
		s.cfg.InboxT3URL, code, max(1, int(expires.Sub(s.now()).Minutes())), p.Name, inboxSeenByOthers)
	if _, err := tg.Send(ctx, provider.Message{To: strconv.FormatInt(p.TelegramID, 10), Body: body}); err != nil {
		s.log.Warn("inbox: send a pairing code", "person", p.ID, "err", err)
	}
}

// ValidInboxT3URL reports whether v is an HTTPS origin, the only kind of
// address the app keeps as entered.
func ValidInboxT3URL(v string) error {
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Scheme+"://"+u.Host != v {
		return errors.New("must be an HTTPS origin, such as https://t3.example.com")
	}
	return nil
}
