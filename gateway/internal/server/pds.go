package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// Telegram sign-in codes for the AT Protocol PDS (docs/pds-login.md). The
// owner links a PDS account to a numeric Telegram user id; that user proves
// the id by opening a one-time link in a private chat with the bot. The PDS
// then asks for a code per sign-in and checks what the person typed.

// PDSBot is what sign-in codes need of Telegram; *provider.Telegram
// implements it. It is apart from the message queue on purpose: queued
// messages are stored and listed in the panel, and a code must be neither.
type PDSBot interface {
	Username(ctx context.Context) (string, error)
	Reply(ctx context.Context, r provider.TelegramReply) error
	SendCode(ctx context.Context, chatID int64, text string) (int64, error)
	DeleteMessage(ctx context.Context, chatID, messageID int64) error
}

type PDSLoginConfig struct {
	// Identity is the only one that may ask for and check codes. Empty turns
	// the feature off.
	Identity string
	Bot      PDSBot
}

const (
	pdsLinkTTL     = 24 * time.Hour
	pdsCodeTTL     = 5 * time.Minute
	pdsCodeDigits  = 8
	pdsMaxAttempts = 5
	// A person mistypes a handle or loses a message now and then; more than
	// this per account and hour is someone else asking.
	pdsStartsPerHour = 5
	pdsMinInterval   = 20 * time.Second
	// Bounds memory if the PDS misbehaves.
	pdsMaxChallenges = 1000
)

var (
	pdsHandle    = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	pdsDID       = regexp.MustCompile(`^did:(plc:[a-z2-7]{24}|web:[a-z0-9.-]{1,253})$`)
	pdsBinding   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	pdsStartLink = regexp.MustCompile(`^/start(?:@\w+)? ([A-Za-z0-9_-]{32})$`)
	pdsApp       = regexp.MustCompile(`^[a-z0-9.-]{1,100}$`)
)

func (s *Server) isPDS(id auth.Identity) bool {
	return s.cfg.PDSLogin.Identity != "" && id.Name == s.cfg.PDSLogin.Identity
}

// pdsOnly allows the PDS's own identity and nobody else, admin included:
// nothing but the PDS has a sign-in to finish.
func (s *Server) pdsOnly(next http.HandlerFunc) http.HandlerFunc {
	return s.authenticated(func(w http.ResponseWriter, r *http.Request) {
		if id := identityFrom(r.Context()); !s.isPDS(id) || id.IsViewer() {
			writeError(w, http.StatusForbidden, "forbidden", "only the PDS may use this endpoint", "")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	})
}

func (s *Server) pdsReady(w http.ResponseWriter) bool {
	if s.cfg.PDSLogin.Identity == "" || s.cfg.PDSLogin.Bot == nil {
		writeError(w, http.StatusBadRequest, "pds_login_unavailable", "PDS sign-in codes are not configured on this gateway", "")
		return false
	}
	return true
}

// ---- links between accounts and Telegram users ----

type pdsUserView struct {
	Handle         string `json:"handle"`
	DID            string `json:"did,omitempty"`
	TelegramUserID int64  `json:"telegram_user_id"`
	// Status is pending (link not opened), verified (no account yet) or active.
	Status        string `json:"status"`
	VerifiedAt    string `json:"verified_at,omitempty"`
	LinkExpiresAt string `json:"link_expires_at,omitempty"`
	// Link is only in the response that made it.
	Link string `json:"link,omitempty"`
}

func pdsUserJSON(u store.PDSUser) pdsUserView {
	v := pdsUserView{Handle: u.Handle, DID: u.DID, TelegramUserID: u.TelegramUser, Status: "pending"}
	if u.VerifiedAt != nil {
		v.Status, v.VerifiedAt = "verified", rfc3339(*u.VerifiedAt)
		if u.Active() {
			v.Status = "active"
		}
	} else if u.LinkExpires != nil {
		v.LinkExpiresAt = rfc3339(*u.LinkExpires)
	}
	return v
}

func (s *Server) handleListPDSUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.st.ListPDSUsers(r.Context())
	if err != nil {
		s.internalError(w, "list PDS users", err)
		return
	}
	views := make([]pdsUserView, 0, len(users))
	for _, u := range users {
		views = append(views, pdsUserJSON(u))
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": views})
}

// handleCreatePDSUser starts a link: it names the Telegram user who must open
// it. Calling it again before that replaces the link.
func (s *Server) handleCreatePDSUser(w http.ResponseWriter, r *http.Request) {
	if !s.pdsReady(w) {
		return
	}
	var req struct {
		Handle         string `json:"handle"`
		DID            string `json:"did"`
		TelegramUserID int64  `json:"telegram_user_id"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	switch {
	case len(req.Handle) > 253 || !pdsHandle.MatchString(req.Handle):
		writeError(w, http.StatusBadRequest, "invalid_request", "handle must be a full lowercase handle such as alice.pds.example.com", "")
		return
	case req.DID != "" && !pdsDID.MatchString(req.DID):
		writeError(w, http.StatusBadRequest, "invalid_request", "did must be a did:plc or did:web", "")
		return
	case req.TelegramUserID <= 0:
		// Group and channel ids are negative.
		writeError(w, http.StatusBadRequest, "invalid_request", "telegram_user_id must be a positive numeric Telegram user id", "")
		return
	}
	ctx := r.Context()
	old, err := s.st.PDSUser(ctx, req.Handle)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internalError(w, "PDS user lookup", err)
		return
	}
	if err == nil && old.VerifiedAt != nil {
		// Finishes a create that stopped between Telegram and the PDS.
		if old.Active() || old.TelegramUser != req.TelegramUserID {
			writeError(w, http.StatusConflict, "conflict",
				fmt.Sprintf("%s is already linked to a Telegram user; run `ap pds user unlink %s` first", req.Handle, req.Handle), "")
			return
		}
		if req.DID != "" {
			s.setPDSUserDID(w, r, req.Handle, req.DID)
			return
		}
		writeJSON(w, http.StatusOK, pdsUserJSON(old))
		return
	}

	uctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	name, err := s.cfg.PDSLogin.Bot.Username(uctx)
	cancel()
	if err != nil {
		s.log.Error("pds login: bot username", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "could not reach Telegram; retry later", "")
		return
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		s.internalError(w, "make link", err)
		return
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	expires := now.Add(pdsLinkTTL)
	u := store.PDSUser{Handle: req.Handle, DID: req.DID, TelegramUser: req.TelegramUserID,
		LinkHash: sha256Hex(token), LinkExpires: &expires, CreatedAt: now}
	err = s.st.PutPendingPDSUser(ctx, u)
	if errors.Is(err, store.ErrExists) {
		name := req.Handle
		if old, err := s.st.PDSUserByDID(ctx, req.DID); err == nil {
			name = old.Handle // the account had another handle then
		}
		writeError(w, http.StatusConflict, "conflict",
			fmt.Sprintf("that account is already linked to a Telegram user, as %s; run `ap pds user unlink` first", name), "")
		return
	}
	if err != nil {
		s.internalError(w, "save PDS user", err)
		return
	}
	s.log.Info("pds login: link made", "handle", u.Handle, "telegram_user", u.TelegramUser, "by", identityFrom(ctx).Name)
	v := pdsUserJSON(u)
	v.Link = "https://t.me/" + name + "?start=" + token
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) handleSetPDSUserDID(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DID string `json:"did"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !pdsDID.MatchString(req.DID) {
		writeError(w, http.StatusBadRequest, "invalid_request", "did must be a did:plc or did:web", "")
		return
	}
	s.setPDSUserDID(w, r, r.PathValue("handle"), req.DID)
}

func (s *Server) setPDSUserDID(w http.ResponseWriter, r *http.Request, handle, did string) {
	ctx := r.Context()
	err := s.st.SetPDSUserDID(ctx, handle, did)
	if errors.Is(err, store.ErrExists) || errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusConflict, "conflict",
			fmt.Sprintf("%s has no verified Telegram user waiting for an account, or the DID is linked already", handle), "")
		return
	}
	var u store.PDSUser
	if err == nil {
		u, err = s.st.PDSUser(ctx, handle)
	}
	if err != nil {
		s.internalError(w, "save PDS user", err)
		return
	}
	s.log.Info("pds login: account linked", "handle", handle, "did", did, "telegram_user", u.TelegramUser, "by", identityFrom(ctx).Name)
	writeJSON(w, http.StatusOK, pdsUserJSON(u))
}

// handleDeletePDSUser stops codes for an account at once, including those
// already sent. Sessions on the PDS are the PDS's to end.
func (s *Server) handleDeletePDSUser(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	handle := r.PathValue("handle")
	u, err := s.st.PDSUser(ctx, handle)
	if err == nil {
		err = s.st.DeletePDSUser(ctx, handle)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s is not linked to a Telegram user", handle), "")
		return
	}
	if err != nil {
		s.internalError(w, "delete PDS user", err)
		return
	}
	s.forgetPDSMessages(s.pdsLogins.dropDID(u.DID))
	s.log.Info("pds login: unlinked", "handle", handle, "did", u.DID, "by", identityFrom(ctx).Name)
	w.WriteHeader(http.StatusNoContent)
}

// linkPDSUser handles "/start <token>" and reports whether m was one. The
// token alone is not enough: it must arrive in a private chat from the user
// the owner named. Anything else falls through to the owner check, so that
// strangers still get no answer.
func (s *Server) linkPDSUser(ctx context.Context, m *provider.TelegramMessage) bool {
	bot := s.cfg.PDSLogin.Bot
	if s.cfg.PDSLogin.Identity == "" || bot == nil || m.Chat.Type != "private" || m.Chat.ID != m.From.ID {
		return false
	}
	match := pdsStartLink.FindStringSubmatch(m.Text)
	if match == nil {
		return false
	}
	hash := sha256Hex(match[1])
	u, err := s.st.PDSUserByLink(ctx, hash)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.log.Error("pds login: link lookup", "err", err)
		}
		return false
	}
	var text string
	switch err := s.st.VerifyPDSUser(ctx, hash, m.From.ID, s.now()); {
	case err == nil:
		s.mTelegramCommands.Inc("ok")
		s.log.Info("pds login: Telegram user verified", "handle", u.Handle, "telegram_user", m.From.ID)
		text = fmt.Sprintf("Linked. Sign-in codes for %s will come to this chat.\n\nDelete this chat or block the bot and you can no longer sign in.", u.Handle)
	case !errors.Is(err, store.ErrNotFound):
		s.mTelegramCommands.Inc("error")
		s.log.Error("pds login: verify link", "err", err)
		text = "Could not save the link. Open it again in a minute."
	case u.TelegramUser != m.From.ID:
		s.mTelegramCommands.Inc("invalid")
		s.log.Warn("pds login: link opened by another Telegram user", "handle", u.Handle, "want", u.TelegramUser, "from", m.From.ID)
		text = fmt.Sprintf("This link is for another Telegram account. Yours has the ID %d.", m.From.ID)
	default:
		s.mTelegramCommands.Inc("stale")
		text = "This link has expired. Ask for a new one."
	}
	sctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	defer cancel()
	if err := bot.Reply(sctx, provider.TelegramReply{ChatID: m.From.ID, Text: text}); err != nil {
		s.log.Error("pds login: reply to a link", "err", err)
	}
	return true
}

// ---- codes ----

// pdsLogins holds the sign-ins in progress, in memory only: a code is never
// written to disk, and a restart just means asking for a new one.
type pdsLogins struct {
	mu     sync.Mutex
	open   map[string]*pdsChallenge
	starts map[string][]time.Time // by DID, within the last hour
}

type pdsChallenge struct {
	did      string // empty: the account is not linked, and no code matches
	telegram int64  // whom the code was for
	binding  string
	codeHash [sha256.Size]byte
	expires  time.Time
	attempts int
	msg      pdsMessage
}

type pdsMessage struct{ chat, id int64 }

func (l *pdsLogins) allow(did string, now time.Time) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.starts == nil {
		l.starts = map[string][]time.Time{}
	}
	for k, v := range l.starts {
		for len(v) > 0 && now.Sub(v[0]) >= time.Hour {
			v = v[1:]
		}
		if len(v) == 0 {
			delete(l.starts, k)
		} else {
			l.starts[k] = v
		}
	}
	v := l.starts[did]
	if n := len(v); n > 0 {
		if wait := pdsMinInterval - now.Sub(v[n-1]); wait > 0 {
			return wait, false
		}
		if n >= pdsStartsPerHour {
			return time.Hour - now.Sub(v[0]), false
		}
	}
	l.starts[did] = append(v, now)
	return 0, true
}

func (l *pdsLogins) add(id string, c *pdsChallenge) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open == nil {
		l.open = map[string]*pdsChallenge{}
	}
	if len(l.open) >= pdsMaxChallenges {
		return false
	}
	l.open[id] = c
	return true
}

// sent notes a challenge's message, and reports false if the challenge is
// already over, so that the caller deletes the message.
func (l *pdsLogins) sent(id string, msg pdsMessage) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.open[id]
	if ok {
		c.msg = msg
	}
	return ok
}

// check spends one attempt. The challenge is gone after a match or the last
// attempt; over is its message to delete then.
func (l *pdsLogins) check(id, binding, code string, now time.Time) (did string, telegram int64, over []pdsMessage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.open[id]
	if !ok || !now.Before(c.expires) {
		return "", 0, nil // the sweep deletes the message
	}
	c.attempts++
	got := pdsCodeHash(id, code)
	match := subtle.ConstantTimeCompare(got[:], c.codeHash[:]) &
		subtle.ConstantTimeCompare([]byte(binding), []byte(c.binding))
	if match == 1 {
		did, telegram = c.did, c.telegram
	}
	if did != "" || c.attempts >= pdsMaxAttempts {
		delete(l.open, id)
		over = []pdsMessage{c.msg}
	}
	return did, telegram, over
}

func (l *pdsLogins) drop(gone func(*pdsChallenge) bool) (over []pdsMessage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, c := range l.open {
		if gone(c) {
			delete(l.open, id)
			over = append(over, c.msg)
		}
	}
	return over
}

func (l *pdsLogins) dropDID(did string) []pdsMessage {
	return l.drop(func(c *pdsChallenge) bool { return did != "" && c.did == did })
}

func (l *pdsLogins) dropExpired(now time.Time) []pdsMessage {
	return l.drop(func(c *pdsChallenge) bool { return !now.Before(c.expires) })
}

func sha256Hex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func pdsCodeHash(challenge, code string) [sha256.Size]byte {
	return sha256.Sum256([]byte(challenge + ":" + code))
}

func newPDSCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(100_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%0*d", pdsCodeDigits, n), nil
}

// handlePDSLoginStart sends a code to the Telegram user linked to a DID. The
// answer does not say whether there is one: an account without a link gets a
// challenge that no code matches.
func (s *Server) handlePDSLoginStart(w http.ResponseWriter, r *http.Request) {
	if !s.pdsReady(w) {
		return
	}
	var req struct {
		DID string `json:"did"`
		// Binding ties the challenge to one browser and OAuth request; the PDS
		// makes it and repeats it on verify.
		Binding string `json:"binding"`
		App     string `json:"app"` // host of the app asking, shown to the person
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !pdsDID.MatchString(req.DID) || !pdsBinding.MatchString(req.Binding) {
		writeError(w, http.StatusBadRequest, "invalid_request", "did and a 64-digit hex binding are required", "")
		return
	}
	now := s.now()
	if wait, ok := s.pdsLogins.allow(req.DID, now); !ok {
		s.mPDSLogins.Inc("throttled")
		w.Header().Set("Retry-After", fmt.Sprint(int(wait/time.Second)+1))
		writeError(w, http.StatusTooManyRequests, "throttled", "too many codes for this account; wait before asking again", "")
		return
	}
	u, err := s.st.PDSUserByDID(r.Context(), req.DID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internalError(w, "PDS user lookup", err)
		return
	}
	code, err := newPDSCode()
	raw := make([]byte, 16)
	if err == nil {
		_, err = rand.Read(raw)
	}
	if err != nil {
		s.internalError(w, "make code", err)
		return
	}
	id := hex.EncodeToString(raw)
	c := &pdsChallenge{binding: req.Binding, codeHash: pdsCodeHash(id, code), expires: now.Add(pdsCodeTTL)}
	if u.Active() {
		c.did, c.telegram = u.DID, u.TelegramUser
	}
	if !s.pdsLogins.add(id, c) {
		s.log.Error("pds login: too many sign-ins in progress")
		writeError(w, http.StatusServiceUnavailable, "unavailable", "too many sign-ins in progress; retry later", "")
		return
	}
	if u.Active() {
		// After the answer, so that its timing says nothing either.
		s.bg.Add(1)
		go func() {
			defer s.bg.Done()
			s.sendPDSCode(id, u, code, req.App)
		}()
	} else {
		s.mPDSLogins.Inc("unlinked")
	}
	writeJSON(w, http.StatusOK, map[string]any{"challenge": id, "expires_in": int(pdsCodeTTL / time.Second)})
}

func (s *Server) sendPDSCode(id string, u store.PDSUser, code, app string) {
	if !pdsApp.MatchString(app) {
		app = "an app"
	}
	text := fmt.Sprintf("%s %s is your sign-in code for %s.\n\nRequested by %s. It works once, for %d minutes, in the browser that asked for it. "+
		"Never give it to anyone. If this was not you, ignore it.",
		code[:4], code[4:], u.Handle, app, int(pdsCodeTTL/time.Minute))
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.SendTimeout)
	defer cancel()
	msgID, err := s.cfg.PDSLogin.Bot.SendCode(ctx, u.TelegramUser, text)
	if err != nil {
		s.mPDSLogins.Inc("send_failed")
		msg := strings.NewReplacer(code, "<code>", code[:4]+" "+code[4:], "<code>").Replace(err.Error())
		s.log.Error("pds login: send code", "did", u.DID, "err", msg)
		return
	}
	s.mPDSLogins.Inc("sent")
	if msg := (pdsMessage{u.TelegramUser, msgID}); !s.pdsLogins.sent(id, msg) {
		s.forgetPDSMessages([]pdsMessage{msg})
	}
}

// handlePDSLoginVerify checks a code and answers with the DID it signs in.
func (s *Server) handlePDSLoginVerify(w http.ResponseWriter, r *http.Request) {
	if !s.pdsReady(w) {
		return
	}
	var req struct {
		Challenge string `json:"challenge"`
		Binding   string `json:"binding"`
		Code      string `json:"code"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	did, telegram, over := s.pdsLogins.check(req.Challenge, req.Binding, req.Code, s.now())
	s.forgetPDSMessages(over)
	if did != "" {
		// An unlink in the middle of handlePDSLoginStart misses its code.
		u, err := s.st.PDSUserByDID(r.Context(), did)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.internalError(w, "PDS user lookup", err)
			return
		}
		if !u.Active() || u.TelegramUser != telegram {
			did = ""
		}
	}
	if did == "" {
		s.mPDSLogins.Inc("wrong")
		writeError(w, http.StatusUnprocessableEntity, "invalid_code", "the code is wrong, used or expired", "")
		return
	}
	s.mPDSLogins.Inc("ok")
	s.log.Info("pds login: signed in", "did", did)
	writeJSON(w, http.StatusOK, map[string]string{"did": did})
}

// forgetPDSMessages deletes code messages from their chats, in the
// background and at most once: a code that is over opens nothing.
func (s *Server) forgetPDSMessages(msgs []pdsMessage) {
	for _, m := range msgs {
		if m.id == 0 {
			continue // still being sent, or no code was sent
		}
		s.bg.Add(1)
		go func() {
			defer s.bg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), s.cfg.SendTimeout)
			defer cancel()
			if err := s.cfg.PDSLogin.Bot.DeleteMessage(ctx, m.chat, m.id); err != nil {
				s.log.Warn("pds login: delete a code message", "err", err)
			}
		}()
	}
}

// RunPDSLogins drops expired sign-ins and their messages until ctx ends, and
// then all of them, since a restart forgets the codes anyway. Call
// WaitBackground after it.
func (s *Server) RunPDSLogins(ctx context.Context) {
	if s.cfg.PDSLogin.Identity == "" {
		return
	}
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.forgetPDSMessages(s.pdsLogins.drop(func(*pdsChallenge) bool { return true }))
			return
		case <-t.C:
			s.forgetPDSMessages(s.pdsLogins.dropExpired(s.now()))
		}
	}
}
