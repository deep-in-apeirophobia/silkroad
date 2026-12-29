package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// Users' shares: https://<app>.<user>.<ShareWildcardDomain>/, for people the
// owner registers (docs/pages-api.md, "Users' shares"). Agents of several
// people run under one identity, so which user asked is only the agent's
// claim. The user proves it by pressing Approve in their own Telegram chat.

const (
	// shareRequestTTL is how long a request can be approved.
	shareRequestTTL = time.Hour
	// Requests one user gets per shareRequestTTL, answered or not, so an
	// agent cannot flood them.
	maxShareRequests = 5
	// Live apps per user.
	maxUserShares = 5

	// Every new host is a new certificate. Let's Encrypt puts at most 100
	// names on one and issues 50 a week for the whole registered domain,
	// which the owner's own sites need too.
	maxCertNames          = 100
	maxCertAddsWeekly     = 20
	maxUserCertAddsWeekly = 5
)

// shareSubject is a user as the owner and agents write them.
type shareSubject struct {
	subject string
	label   string
	// telegramID is set for telegram: subjects, who approve for themselves.
	telegramID int64
}

var (
	telegramSubject = regexp.MustCompile(`^telegram:([1-9][0-9]{0,18})$`)
	// The DID, not the handle: a handle can pass to someone else.
	blueskySubject = regexp.MustCompile(`^bluesky:did:plc:([a-z2-7]{24})$`)
	userLabel      = regexp.MustCompile(`^([1-9][0-9]{0,18}|[a-z2-7]{24})$`)
)

func parseShareSubject(v string) (shareSubject, bool) {
	if m := telegramSubject.FindStringSubmatch(v); m != nil {
		id, err := strconv.ParseInt(m[1], 10, 64)
		return shareSubject{subject: v, label: m[1], telegramID: id}, err == nil
	}
	if m := blueskySubject.FindStringSubmatch(v); m != nil {
		return shareSubject{subject: v, label: m[1]}, true
	}
	return shareSubject{}, false
}

// isUserSlug reports whether slug is <app>.<user label>. No other slug has a
// dot, and the share host never looks one with a dot up as a path.
func isUserSlug(slug string) bool {
	app, label, ok := strings.Cut(slug, ".")
	return ok && validSubdomain(app) && userLabel.MatchString(label)
}

// shareRefusal is a reason, fit for the user, why a share was not made.
type shareRefusal string

func (e shareRefusal) Error() string { return string(e) }

// ---- owner API ----

func (s *Server) handleListShareUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.st.ShareUsers(r.Context(), 0)
	if err != nil {
		s.internalError(w, "list share users", err)
		return
	}
	writeJSON(w, 200, map[string]any{"users": users})
}

func (s *Server) pathSubject(w http.ResponseWriter, r *http.Request) (shareSubject, bool) {
	u, ok := parseShareSubject(r.PathValue("subject"))
	if !ok {
		writeError(w, 400, "invalid_request", "user must be telegram:<numeric id> or bluesky:did:plc:<id>", "")
	}
	return u, ok
}

func (s *Server) handlePutShareUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pathSubject(w, r)
	if !ok {
		return
	}
	approver := u.telegramID
	if v := r.URL.Query().Get("telegram_id"); v != "" {
		a, ok := parseShareSubject("telegram:" + v)
		if !ok || (u.telegramID != 0 && a.telegramID != u.telegramID) {
			writeError(w, 400, "invalid_request", "telegram_id must be a numeric Telegram user id, and is only for bluesky users", "")
			return
		}
		approver = a.telegramID
	}
	v := store.ShareUser{Label: u.label, Subject: u.subject, TelegramID: approver, CreatedAt: s.now()}
	if err := s.st.PutShareUser(r.Context(), v); err != nil {
		s.internalError(w, "save share user", err)
		return
	}
	s.log.Info("share user saved", "user", u.subject, "telegram_id", approver)
	writeJSON(w, 200, v)
}

// handleDeleteShareUser takes the user's apps down, then forgets the user.
func (s *Server) handleDeleteShareUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pathSubject(w, r)
	if !ok || !s.storageReady(w) {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	s.shareUserMu.Lock() // no approval in between
	defer s.shareUserMu.Unlock()
	if _, err := s.st.GetShareUser(ctx, u.label); errors.Is(err, store.ErrNotFound) {
		writeError(w, 404, "not_found", "no such user", "")
		return
	} else if err != nil {
		s.internalError(w, "get share user", err)
		return
	}
	shares, err := s.st.UserShares(ctx, u.label)
	if err != nil {
		s.internalError(w, "list user shares", err)
		return
	}
	for _, v := range shares {
		if err := s.removeShare(ctx, v); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.storageError(w, "share_delete", err) // the user stays: run it again
			return
		}
	}
	if err := s.st.DeleteShareUser(ctx, u.label); err != nil {
		s.internalError(w, "delete share user", err)
		return
	}
	s.log.Info("share user removed", "user", u.subject, "shares_revoked", len(shares))
	w.WriteHeader(http.StatusNoContent)
}

// ---- requests ----

// handleUserShareRequest answers a share request for a user, unless the owner
// has to decide or is asking: then it returns false and the caller goes on.
func (s *Server) handleUserShareRequest(w http.ResponseWriter, r *http.Request, page, app string, u shareSubject) bool {
	ctx := r.Context()
	id := identityFrom(ctx)
	if !id.IsAdmin() && !slices.Contains(s.cfg.ShareRequesters, id.Name) {
		return false
	}
	if !s.sharingReady(w) {
		return true
	}
	if s.cfg.ShareWildcardDomain == "" {
		writeError(w, 400, "storage_unavailable", "subdomain shares are not configured on this gateway (AP_SHARE_WILDCARD_DOMAIN)", "")
		return true
	}
	user, err := s.st.GetShareUser(ctx, u.label)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, 403, "forbidden", fmt.Sprintf("%s is not a registered user; the owner adds one with `ap user add`", u.subject), "")
		return true
	}
	if err != nil {
		s.internalError(w, "get share user", err)
		return true
	}
	if id.IsAdmin() {
		return false
	}
	// Only the caller's own pages: the user must not be used to publish
	// something of another identity, which only the owner may share.
	p, ok := s.visiblePage(w, r, page)
	if !ok {
		return true
	}
	if user.TelegramID == 0 || s.cfg.TelegramOwner == 0 {
		return false
	}
	slug := app + "." + u.label
	if old, err := s.st.ShareBySlug(ctx, slug); err == nil && old.Page != page {
		writeError(w, 409, "conflict", fmt.Sprintf("%s already shows page %q; the user can remove it with /apps in the bot", s.shareJSON(old).URL, old.Page), "")
		return true
	}
	now := s.now()
	req, err := s.st.OpenShareRequest(ctx, slug, page, p.Generation, now.Add(-shareRequestTTL))
	if errors.Is(err, store.ErrNotFound) {
		req, ok = s.askUser(w, r, store.ShareRequest{Label: u.label, Slug: slug, Page: page, Generation: p.Generation, Identity: id.Name, CreatedAt: now}, user)
		if !ok {
			return true
		}
	} else if err != nil {
		s.internalError(w, "get share request", err)
		return true
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status": "approval_required", "user": u.subject, "url": s.hostURL(slug), "expires_at": rfc3339(req.CreatedAt.Add(shareRequestTTL)),
	})
	return true
}

func (s *Server) askUser(w http.ResponseWriter, r *http.Request, q store.ShareRequest, user store.ShareUser) (store.ShareRequest, bool) {
	ctx := context.WithoutCancel(r.Context())
	var id [16]byte
	rand.Read(id[:])
	q.ID = hex.EncodeToString(id[:])
	added, err := s.st.AddShareRequest(ctx, q, q.CreatedAt.Add(-shareRequestTTL), maxShareRequests)
	if err != nil {
		s.internalError(w, "save share request", err)
		return q, false
	}
	if !added {
		writeError(w, 429, "rate_limited", fmt.Sprintf("this user was already asked %d times in the last hour", maxShareRequests), "")
		return q, false
	}
	tg := s.cfg.Providers["telegram"]
	if tg == nil {
		writeError(w, 400, "channel_unavailable", "telegram is not configured on this gateway", "")
		return q, false
	}
	sctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	defer cancel()
	// Nothing in this text is the agent's own words: both names are validated.
	_, err = tg.Send(sctx, provider.Message{
		To: strconv.FormatInt(user.TelegramID, 10),
		Body: fmt.Sprintf("An agent asks to publish an app in your name.\n\nPublic address: %s\nPage: %s (%s)\nAsked by: %s\n\n"+
			"Anyone on the internet could open it, and the address contains your user id. "+
			"Did you ask for this? If not, press Decline. The request expires in an hour.",
			s.hostURL(q.Slug), q.Page, s.pageURL(q.Page), q.Identity),
		Buttons: [][]provider.Button{
			{{Text: "Open the page first", URL: s.pageURL(q.Page)}},
			{{Text: "Approve", Data: string(btnApprove) + q.ID}, {Text: "Decline", Data: string(btnDecline) + q.ID}},
		},
	})
	if err != nil {
		s.log.Warn("share request: message the user", "user", user.Subject, "err", err)
		if _, err := s.st.SetShareRequestOpen(ctx, q.ID, false); err != nil {
			s.log.Error("close share request", "err", err)
		}
		writeError(w, 502, "delivery_failed", "could not message the user in Telegram; they must open the bot and press Start once", "")
		return q, false
	}
	return q, true
}

func (s *Server) hostURL(slug string) string {
	return "https://" + slug + "." + s.cfg.ShareWildcardDomain + "/"
}

// createUserShare publishes page as the user's app. generation, if set, is
// the one the user approved.
func (s *Server) createUserShare(ctx context.Context, label, app, page, generation string) (store.Share, error) {
	s.shareUserMu.Lock()
	defer s.shareUserMu.Unlock()
	if _, err := s.st.GetShareUser(ctx, label); err != nil {
		return store.Share{}, err
	}
	p, err := s.st.GetPage(ctx, page)
	if err == nil && p.Expired(s.now()) {
		err = store.ErrNotFound
	}
	if err != nil {
		return store.Share{}, err
	}
	if generation != "" && p.Generation != generation {
		return store.Share{}, shareRefusal(fmt.Sprintf("page %q changed after the request; ask again", page))
	}
	slug := app + "." + label
	shares, err := s.st.UserShares(ctx, label)
	if err != nil {
		return store.Share{}, err
	}
	others := 0
	for _, v := range shares {
		if v.Slug != slug {
			others++
		}
	}
	if others >= maxUserShares {
		return store.Share{}, shareRefusal(fmt.Sprintf("a user can have %d apps; remove one first", maxUserShares))
	}
	if err := s.ensureCertName(ctx, slug); err != nil {
		return store.Share{}, err
	}
	return s.createShare(ctx, shareRequest{Page: page, Slug: slug, Permanent: true, Subdomain: true, Generation: generation, NoWait: true})
}

// ensureCertName puts slug's host on the users' certificate. Names of apps
// that are gone stay until the room is needed: a browser must still reach the
// host over TLS to learn that an installed app was removed. The caller holds
// shareUserMu.
func (s *Server) ensureCertName(ctx context.Context, slug string) error {
	cert := s.cfg.ShareCertificate
	if cert == nil {
		return nil
	}
	names, version, err := cert.Names(ctx)
	if err != nil {
		s.mKubeErrors.Inc("get_certificate")
		return fmt.Errorf("read the users' certificate: %w", err)
	}
	host := slug + "." + s.cfg.ShareWildcardDomain
	if slices.Contains(names, host) {
		return nil
	}
	now := s.now()
	_, label, _ := strings.Cut(slug, ".")
	byUser, added, err := s.st.CertAdds(ctx, label, now.AddDate(0, 0, -7))
	if err != nil {
		return err
	}
	if byUser >= maxUserCertAddsWeekly {
		return shareRefusal(fmt.Sprintf("a user can add %d new addresses a week; use one you had before, or try again in a few days", maxUserCertAddsWeekly))
	}
	if added >= maxCertAddsWeekly {
		return shareRefusal(fmt.Sprintf("all users together can add %d new addresses a week, and that is used up; use one you had before, or try again in a few days", maxCertAddsWeekly))
	}
	live, err := s.st.Shares(ctx, "", now, true)
	if err != nil {
		return err
	}
	needed := []string{host}
	for _, v := range live {
		if isUserSlug(v.Slug) && v.Slug != slug {
			needed = append(needed, v.Slug+"."+s.cfg.ShareWildcardDomain)
		}
	}
	// Every live name, so that this also repairs a certificate that was
	// created anew.
	add := func(names []string) []string {
		for _, n := range needed {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
		return names
	}
	want := add(slices.Clone(names))
	if len(want) > maxCertNames {
		want = add(slices.DeleteFunc(names, func(n string) bool {
			slug, ok := strings.CutSuffix(n, "."+s.cfg.ShareWildcardDomain)
			return ok && isUserSlug(slug)
		}))
	}
	if len(want) > maxCertNames {
		return shareRefusal("there is no room for more apps; ask the owner")
	}
	if err := cert.SetNames(ctx, want, version); err != nil {
		s.mKubeErrors.Inc("patch_certificate")
		return fmt.Errorf("add %s to the users' certificate: %w", host, err)
	}
	return s.st.NoteCertAdd(ctx, label, now)
}

// ---- the user's side of the bot ----

const userUsage = `This bot asks you before an agent publishes an app in your name.

/apps - your apps, with buttons to remove them.`

func privateChat(user int64, chat provider.TelegramChat) bool {
	return user > 0 && chat.Type == "private" && chat.ID == user
}

// handleUserMessage answers a registered user, and reports whether it did.
// The owner gets here only with /apps.
func (s *Server) handleUserMessage(ctx context.Context, bot TelegramBot, m *provider.TelegramMessage) bool {
	owner := s.fromTelegramOwner(m.From.ID, m.Chat)
	cmd, _, _ := strings.Cut(strings.TrimSpace(m.Text), " ")
	cmd, _, _ = strings.Cut(cmd, "@")
	if !privateChat(m.From.ID, m.Chat) || (owner && cmd != "/apps") {
		return false
	}
	users, err := s.st.ShareUsers(ctx, m.From.ID)
	if err != nil {
		s.log.Error("telegram: list share users", "err", err)
	}
	if len(users) == 0 {
		return false
	}
	if s.now().Sub(time.Unix(m.Date, 0)) > telegramMaxCommandAge {
		s.mTelegramCommands.Inc("stale")
		return true
	}
	s.mTelegramCommands.Inc("help")
	r := tgText(userUsage)
	if cmd == "/apps" {
		r = s.userApps(ctx, users)
	}
	r.ChatID, r.ReplyTo = m.From.ID, m.MessageID
	s.telegramReply(ctx, bot, r)
	return true
}

func (s *Server) userApps(ctx context.Context, users []store.ShareUser) provider.TelegramReply {
	r := tgText("Your apps:")
	for _, u := range users {
		shares, err := s.st.UserShares(ctx, u.Label)
		if err != nil {
			s.log.Error("telegram: list user shares", "err", err)
			return tgText("Could not list your apps (internal error).")
		}
		for _, v := range shares {
			r.Text += "\n\n" + s.shareJSON(v).URL + "\nPage: " + v.Page
			app, _, _ := strings.Cut(v.Slug, ".")
			if len(users) > 1 { // the same app name may be there twice
				app = v.Slug
			}
			r.Buttons = append(r.Buttons, []provider.Button{{Text: "Remove " + app, Data: string(btnRevokeApp) + v.ID}})
		}
	}
	if len(r.Buttons) == 0 {
		return tgText("You have no apps.")
	}
	return r
}

// handleUserButton acts on Approve, Decline and Remove, and reports whether
// the press was one of them. Telegram vouches for who pressed.
func (s *Server) handleUserButton(ctx context.Context, bot TelegramBot, q *provider.TelegramCallback) bool {
	if q.Data == "" || !strings.ContainsRune(string([]rune{btnApprove, btnDecline, btnRevokeApp}), rune(q.Data[0])) {
		return false
	}
	if q.Message == nil || !privateChat(q.From.ID, q.Message.Chat) {
		s.mTelegramCommands.Inc("refused")
		return true
	}
	actx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	if err := bot.AnswerCallback(actx, q.ID, ""); err != nil {
		s.log.Info("telegram: could not answer a button press", "err", err)
	}
	cancel()
	arg := q.Data[1:]
	var text, result string
	if !shareID.MatchString(arg) {
		text, result = "That button no longer works.", "invalid"
	} else if q.Data[0] == btnRevokeApp {
		text, result = s.userRemoveApp(ctx, q.From.ID, arg)
	} else {
		text, result = s.userAnswer(ctx, q.From.ID, arg, q.Data[0] == btnApprove)
	}
	s.mTelegramCommands.Inc(result)
	s.telegramReply(ctx, bot, provider.TelegramReply{ChatID: q.From.ID, Text: text, Edit: q.Message.MessageID})
	return true
}

// approves reports whether telegramID speaks for the user label.
func (s *Server) approves(ctx context.Context, telegramID int64, label string) bool {
	u, err := s.st.GetShareUser(ctx, label)
	return err == nil && telegramID != 0 && u.TelegramID == telegramID
}

func (s *Server) userAnswer(ctx context.Context, from int64, id string, approve bool) (text, result string) {
	ctx = context.WithoutCancel(ctx)
	const gone = "That request has expired or was already answered."
	q, err := s.st.GetShareRequest(ctx, id)
	if err != nil || !s.approves(ctx, from, q.Label) || s.now().Sub(q.CreatedAt) >= shareRequestTTL {
		return gone, "stale"
	}
	won, err := s.st.SetShareRequestOpen(ctx, id, false)
	if err != nil || !won {
		return gone, "stale"
	}
	if !approve {
		s.log.Info("share request declined", "user", q.Label, "page", q.Page, "identity", q.Identity)
		return "Declined. Nothing was published.", "ok"
	}
	app, _, _ := strings.Cut(q.Slug, ".")
	v, err := s.createUserShare(ctx, q.Label, app, q.Page, q.Generation)
	var refused shareRefusal
	var taken slugInUse
	switch {
	case errors.As(err, &refused):
		return "Not published: " + refused.Error() + ".", "invalid"
	case errors.As(err, &taken):
		return fmt.Sprintf("Not published: that address shows page %q. Remove it with /apps first.", taken.Page), "invalid"
	case errors.Is(err, store.ErrNotFound):
		return "Not published: the page is gone.", "invalid"
	case err != nil:
		s.log.Error("publish a user's app", "slug", q.Slug, "err", err)
		// If undoing a half-made share failed too, the sweep completes it.
		return "Something went wrong. Check /apps to see whether it was published, or ask your agent to request it again later.", "error"
	}
	s.log.Info("share request approved", "user", q.Label, "page", q.Page, "identity", q.Identity, "share", v.ID)
	return fmt.Sprintf("Published: %s\n\nA new address can take a few minutes until browsers accept it. Remove it with /apps.", s.shareJSON(v).URL), "ok"
}

func (s *Server) userRemoveApp(ctx context.Context, from int64, id string) (text, result string) {
	ctx = context.WithoutCancel(ctx)
	v, err := s.st.GetShare(ctx, id)
	_, label, _ := strings.Cut(v.Slug, ".")
	if err != nil || !isUserSlug(v.Slug) || !s.approves(ctx, from, label) {
		return "That app is already gone. See /apps.", "stale"
	}
	if err := s.removeShare(ctx, v); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("remove a user's app", "slug", v.Slug, "err", err)
		return "Could not remove it, so it is still public. Try /apps again later.", "error"
	}
	return "Removed: " + s.hostURL(v.Slug), "ok"
}
