package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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

// Users' shares: apps at https://<app>.<user>.<ShareWildcardDomain>/ and token
// links of at most a week on the share host, for people the owner registers (docs/pages-api.md, "Users' shares"). Agents of several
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
	// Live links per user, and how long one lasts.
	maxUserLinks    = 10
	maxUserLinkDays = 7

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
	appName        = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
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

// validAppName reports whether name can stand in for a user label in an
// address. One that looks like a label could be somebody else's.
func validAppName(name string) bool {
	return appName.MatchString(name) && validSubdomain(name) && !userLabel.MatchString(name)
}

// isUserHost is isUserSlug for the address, which may have a name in it.
func isUserHost(host string) bool {
	app, name, ok := strings.Cut(host, ".")
	return isUserSlug(host) || (ok && validSubdomain(app) && validAppName(name))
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
	v, _, err := s.saveShareUser(context.WithoutCancel(r.Context()), u, approver, r.URL.Query().Get("name"))
	if err != nil {
		s.internalError(w, "save share user", err)
		return
	}
	writeJSON(w, 200, v)
}

// lockShareUsers takes shareUserMu, which publishing holds during calls to the
// storage, unless ctx ends first.
func (s *Server) lockShareUsers(ctx context.Context) error {
	for !s.shareUserMu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil
}

// saveShareUser puts u on the owner's list, or changes the entry there: for
// `ap user add` and the bot's /allow. telegramID 0 keeps the account the entry
// has. It reports whether that account may newly write to the inbox. After a
// failure it can be repeated.
func (s *Server) saveShareUser(ctx context.Context, u shareSubject, telegramID int64, name string) (store.ShareUser, bool, error) {
	if err := s.lockShareUsers(ctx); err != nil {
		return store.ShareUser{}, false, err
	}
	defer s.shareUserMu.Unlock()
	old, err := s.st.GetShareUser(ctx, u.label)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return old, false, err
	}
	if telegramID == 0 {
		telegramID = old.TelegramID // a new name only
	}
	if old.TelegramID != telegramID { // before the change, so that a failure can be repeated
		if err := s.dropInboxPerson(ctx, old); err != nil {
			return old, false, fmt.Errorf("deny the old Telegram account: %w", err)
		}
	}
	v := store.ShareUser{Label: u.label, Subject: u.subject, TelegramID: telegramID, CreatedAt: s.now()}
	if err := s.st.PutShareUser(ctx, v); err != nil {
		return v, false, err
	}
	added := false
	if telegramID != 0 {
		// Everyone on the list may write to the inbox.
		welcome := func(store.InboxPerson, store.InboxConversation) []store.Message { return nil }
		if s.inboxConfigured() {
			welcome = s.inboxNotice(inboxWelcome + s.inboxHelp())
		}
		if _, added, err = s.st.AllowInboxPerson(ctx, telegramID, store.CleanLine(name, personNameRunes), s.now(), welcome); err != nil {
			return v, false, fmt.Errorf("allow inbox person: %w", err)
		} else if added {
			s.Wake()
		}
	}
	s.log.Info("share user saved", "user", u.subject, "telegram_id", telegramID)
	return v, added, nil
}

// dropInboxPerson takes the inbox away from the Telegram account of u, who is
// about to lose it, unless someone else on the owner's list has it too.
func (s *Server) dropInboxPerson(ctx context.Context, u store.ShareUser) error {
	if u.TelegramID == 0 {
		return nil
	}
	if with, err := s.st.ShareUsers(ctx, u.TelegramID); err != nil || len(with) > 1 {
		return err
	}
	return s.closeInbox(ctx, u.TelegramID)
}

// closeInbox ends what the Telegram account may do in the inbox, at once.
func (s *Server) closeInbox(ctx context.Context, telegramID int64) error {
	if telegramID == 0 {
		return nil
	}
	cancelled, err := s.st.DenyInboxPerson(ctx, telegramID, s.now())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for kind, n := range cancelled {
		s.mInboxJobs.Add(float64(n), kind, "cancelled")
	}
	return nil
}

func (s *Server) handleDeleteShareUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pathSubject(w, r)
	if !ok {
		return
	}
	others, err := s.removeShareUser(context.WithoutCancel(r.Context()), u.label)
	var se storageFailure
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, 404, "not_found", "no such user", "")
	case errors.Is(err, errNoStorage):
		s.storageReady(w)
	case errors.As(err, &se):
		s.storageError(w, "share_delete", err)
	case err != nil:
		s.internalError(w, "remove share user", err)
	case len(others) > 0: // someone listed twice can still write to the inbox
		writeJSON(w, 200, map[string]any{"still_listed": others})
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

var errNoStorage = errors.New("object storage is not configured")

// removeShareUser closes the inbox to the user label, takes their apps and links
// down, and then forgets them: for `ap user rm` and the bot's Remove button. The
// first comes first because it needs no storage. After a failure the user is
// still listed: repeat the call. It returns the other entries on the list with
// the same Telegram account.
func (s *Server) removeShareUser(ctx context.Context, label string) ([]store.ShareUser, error) {
	if err := s.lockShareUsers(ctx); err != nil { // no new app or link in between
		return nil, err
	}
	defer s.shareUserMu.Unlock()
	user, err := s.st.GetShareUser(ctx, label)
	if err != nil {
		return nil, err
	}
	if err := s.dropInboxPerson(ctx, user); err != nil {
		return nil, fmt.Errorf("deny inbox person: %w", err)
	}
	if err := s.st.CloseShareRequests(ctx, label); err != nil {
		return nil, fmt.Errorf("close share requests: %w", err)
	}
	shares, err := s.st.UserShares(ctx, label)
	if err != nil {
		return nil, fmt.Errorf("list user shares: %w", err)
	}
	if len(shares) > 0 && (s.cfg.Pages == nil || s.cfg.Artifacts == nil) {
		return nil, errNoStorage
	}
	for _, v := range shares {
		// Gone already is what we want, but it must not read as "no such user".
		if err := s.removeShare(ctx, v); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	if err := s.st.DeleteShareUser(ctx, label); err != nil {
		return nil, fmt.Errorf("delete share user: %w", err)
	}
	s.log.Info("share user removed", "user", user.Subject, "shares_revoked", len(shares))
	if user.TelegramID == 0 {
		return nil, nil
	}
	others, err := s.st.ShareUsers(ctx, user.TelegramID)
	if err != nil {
		return nil, fmt.Errorf("list share users: %w", err)
	}
	return others, nil
}

// beingRemoved reports whether the inbox is closed to a user who is still
// listed: `ap user rm` could not finish and has to be repeated. Until then
// nothing new may be published for them.
func (s *Server) beingRemoved(ctx context.Context, u store.ShareUser) (bool, error) {
	if u.TelegramID == 0 {
		return false, nil
	}
	p, err := s.st.InboxPersonByTelegram(ctx, u.TelegramID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return p.Status == store.PersonDenied, err
}

// ---- requests ----

// handleUserShareRequest answers a share request for a user, unless the owner
// has to decide or is asking: then it returns false and the caller goes on.
func (s *Server) handleUserShareRequest(w http.ResponseWriter, r *http.Request, page, app string, days int, u shareSubject) bool {
	ctx := r.Context()
	id := identityFrom(ctx)
	if !id.IsAdmin() && !slices.Contains(s.cfg.ShareRequesters, id.Name) {
		return false
	}
	if !s.sharingReady(w) {
		return true
	}
	if app != "" && s.cfg.ShareWildcardDomain == "" {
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
	if removed, err := s.beingRemoved(ctx, user); err != nil {
		s.internalError(w, "get inbox person", err)
		return true
	} else if removed {
		writeError(w, 403, "forbidden", fmt.Sprintf("the owner is removing %s", u.subject), "")
		return true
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
	now := s.now()
	q := store.ShareRequest{Label: u.label, Page: page, Generation: p.Generation, Days: days, Identity: id.Name, CreatedAt: now}
	if app != "" {
		q.Slug, q.Days = app+"."+u.label, 0
	}
	if old, err := s.st.ShareBySlug(ctx, q.Slug); app != "" && err == nil && old.Page != page {
		writeError(w, 409, "conflict", fmt.Sprintf("%s already shows page %q; the user can remove it with /apps in the bot", s.shareJSON(old).URL, old.Page), "")
		return true
	}
	req, err := s.st.OpenShareRequest(ctx, q, now.Add(-shareRequestTTL))
	if errors.Is(err, store.ErrNotFound) {
		req, ok = s.askUser(w, r, q, user)
		if !ok {
			return true
		}
	} else if err != nil {
		s.internalError(w, "get share request", err)
		return true
	}
	out := map[string]any{"status": "approval_required", "user": u.subject, "expires_at": rfc3339(req.CreatedAt.Add(shareRequestTTL))}
	if q.Slug != "" { // a link has no address before it exists
		out["url"] = s.askedURL(ctx, q.Slug, user)
	}
	writeJSON(w, http.StatusAccepted, out)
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
	url := s.askedURL(ctx, q.Slug, user)
	contains := ""
	if strings.Contains(url, "."+q.Label+".") {
		contains = ", and the address contains your user id"
	}
	what := fmt.Sprintf("An agent asks to publish an app in your name.\n\nPublic address: %s\n"+
		"Anyone on the internet could open it%s. It stays until you remove it.", url, contains)
	if q.Slug == "" {
		what = fmt.Sprintf("An agent asks to make a public link for you.\n\nAnyone with the link could open the page, for %d days at most.", q.Days)
	}
	// Nothing here is the agent's own words: the names are validated. No link to
	// the page itself: it is on the tailnet, which users are not on.
	_, err = tg.Send(sctx, provider.Message{
		To: strconv.FormatInt(user.TelegramID, 10),
		Body: fmt.Sprintf("%s\n\nPage: %s\nAsked by: %s\n\nDid you ask for this? If not, press Decline. The request expires in an hour.",
			what, q.Page, q.Identity),
		Buttons: [][]provider.Button{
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

// slugHost is the host of a subdomain share. Everything else knows a user's app
// by its slug, <app>.<user label>; only the address has their name, if they
// have one. The pages server finds the label in nameKey.
func (s *Server) slugHost(slug string) string {
	if app, label, ok := strings.Cut(slug, "."); ok {
		name, err := s.st.AppName(context.Background(), label)
		if err != nil {
			s.log.Error("get a user's app name", "err", err)
		} else if name != "" {
			slug = app + "." + name
		}
	}
	return slug + "." + s.cfg.ShareWildcardDomain
}

func nameKey(name string) string { return "people/" + name + ".json" }

// appNameFor returns the name of user in addresses, or the one they get with
// their next app: the first part of their handle on the PDS. "" if none.
func (s *Server) appNameFor(ctx context.Context, user store.ShareUser) (name string, err error) {
	if name, err = s.st.AppName(ctx, user.Label); err != nil || name != "" {
		return name, err
	}
	if s.cfg.PDSHandleDomain == "" || user.TelegramID == 0 {
		return "", nil
	}
	handles, err := s.st.PDSHandles(ctx, user.TelegramID)
	if err != nil {
		return "", err
	}
	for _, h := range handles {
		name, ok := strings.CutSuffix(h, "."+s.cfg.PDSHandleDomain)
		if !ok || !validAppName(name) {
			continue
		}
		if label, err := s.st.AppNameLabel(ctx, name); err != nil {
			return "", err
		} else if label == "" {
			return name, nil
		}
	}
	return "", nil
}

// askedURL is the address an app gets if user approves it.
func (s *Server) askedURL(ctx context.Context, slug string, user store.ShareUser) string {
	name, err := s.appNameFor(ctx, user)
	if app, _, _ := strings.Cut(slug, "."); err == nil && name != "" {
		slug = app + "." + name
	}
	return "https://" + slug + "." + s.cfg.ShareWildcardDomain + "/"
}

// giveAppName makes user's apps reachable at their name, including those from
// before they had one. The caller holds shareUserMu.
func (s *Server) giveAppName(ctx context.Context, user store.ShareUser) error {
	name, err := s.appNameFor(ctx, user)
	if err != nil || name == "" {
		return err
	}
	// The record first: no address is shown before it works. Also when they
	// have the name already, in case the record was lost. The pages server
	// takes no record without a generation.
	data, _ := json.Marshal(map[string]string{"user": user.Label, "generation": "1"})
	if err := s.cfg.Pages.Put(ctx, nameKey(name), bytes.NewReader(data), int64(len(data))); err != nil {
		return storageFailure{err}
	}
	if err := s.st.AddAppName(ctx, name, user.Label); err != nil && !errors.Is(err, store.ErrExists) {
		return err
	}
	return nil
}

// createUserShare makes the app or link q asks for. q.Generation, if set, is
// the one the user approved. Of inbox, only Conversation, Owner and Replace
// count; they are set when an inbox agent publishes (handleInboxShare).
func (s *Server) createUserShare(ctx context.Context, q store.ShareRequest, inbox shareRequest) (store.Share, error) {
	s.shareUserMu.Lock()
	defer s.shareUserMu.Unlock()
	user, err := s.st.GetShareUser(ctx, q.Label)
	if err != nil {
		return store.Share{}, err
	}
	if removed, err := s.beingRemoved(ctx, user); err != nil {
		return store.Share{}, err
	} else if removed { // also for an Approve pressed just before
		return store.Share{}, shareRefusal("the owner removed this person's access")
	}
	p, err := s.st.GetPage(ctx, q.Page)
	if err == nil && p.Expired(s.now()) {
		err = store.ErrNotFound
	}
	if err != nil {
		return store.Share{}, err
	}
	if q.Generation != "" && p.Generation != q.Generation {
		return store.Share{}, shareRefusal(fmt.Sprintf("page %q changed after the request; ask again", q.Page))
	}
	shares, err := s.st.UserShares(ctx, q.Label)
	if err != nil {
		return store.Share{}, err
	}
	apps, links := 0, 0
	for _, v := range shares {
		if v.Slug == "" {
			if live, err := s.st.ShareActive(ctx, v, s.now()); err != nil {
				return store.Share{}, err
			} else if live {
				links++
			}
		} else if v.Slug != q.Slug {
			apps++
		}
	}
	if q.Slug == "" {
		if links >= maxUserLinks {
			return store.Share{}, shareRefusal(fmt.Sprintf("a user can have %d links; remove one first", maxUserLinks))
		}
		return s.createShare(ctx, shareRequest{Page: q.Page, Days: q.Days, Generation: q.Generation, User: q.Label})
	}
	if apps >= maxUserShares {
		return store.Share{}, shareRefusal(fmt.Sprintf("a user can have %d apps; remove one first", maxUserShares))
	}
	if err := s.giveAppName(ctx, user); err != nil {
		return store.Share{}, err
	}
	if err := s.ensureCertName(ctx, q.Slug); err != nil {
		return store.Share{}, err
	}
	return s.createShare(ctx, shareRequest{Page: q.Page, Slug: q.Slug, Permanent: true, Subdomain: true, Generation: q.Generation,
		Conversation: inbox.Conversation, Owner: inbox.Owner, Replace: inbox.Replace})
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
	host := s.slugHost(slug)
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
			needed = append(needed, s.slugHost(v.Slug))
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
			h, ok := strings.CutSuffix(n, "."+s.cfg.ShareWildcardDomain)
			return ok && isUserHost(h)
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

/apps - your apps and links, with buttons to remove them.`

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
	r := tgText("Your apps and links:")
	live, err := s.st.Shares(ctx, "", s.now(), true)
	if err != nil {
		s.log.Error("telegram: list user shares", "err", err)
		return tgText("Could not list your apps (internal error).")
	}
	for _, u := range users {
		for _, v := range live {
			if !v.OwnedBy(u.Label) {
				continue
			}
			r.Text += "\n\n" + s.shareJSON(v).URL + "\nPage: " + v.Page
			app, _, _ := strings.Cut(v.Slug, ".")
			if len(users) > 1 && v.Slug != "" { // the same app name may be there twice
				app = v.Slug
			}
			if v.Slug == "" {
				app = "link to " + v.Page
				r.Text += "\nUntil " + v.ExpiresAt.UTC().Format("2006-01-02 15:04 MST")
			}
			r.Buttons = append(r.Buttons, []provider.Button{{Text: "Remove " + app, Data: string(btnRevokeApp) + v.ID}})
		}
	}
	if len(r.Buttons) == 0 {
		return tgText("You have no apps or links.")
	}
	return r
}

// handleUserButton acts on Approve, Decline and Remove, and reports whether
// the press was one of them. Telegram vouches for who pressed.
func (s *Server) handleUserButton(ctx context.Context, bot TelegramBot, q *provider.TelegramCallback) bool {
	if q.Data == "" || !strings.ContainsRune(string([]rune{btnApprove, btnDecline, btnRevokeApp, btnThread}), rune(q.Data[0])) {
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
	if q.Data[0] == btnThread {
		text, result = s.inboxThreadButton(ctx, q.From.ID, arg)
	} else if !shareID.MatchString(arg) {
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
	v, err := s.createUserShare(ctx, q, shareRequest{})
	var refused shareRefusal
	var taken slugInUse
	switch {
	case errors.As(err, &refused):
		return "Not published: " + refused.Error() + ".", "invalid"
	case errors.As(err, &taken):
		return fmt.Sprintf("Not published: that address shows page %q. Remove it with /apps first.", taken.Page), "invalid"
	case errors.Is(err, errPageBusy):
		return "Not published: the page is being published right now. Ask your agent to request it again.", "invalid"
	case errors.Is(err, store.ErrNotFound):
		return "Not published: the page is gone.", "invalid"
	case err != nil:
		s.log.Error("publish a user's app", "slug", q.Slug, "err", err)
		// If undoing a half-made share failed too, the sweep completes it.
		return "Something went wrong. Check /apps to see whether it was published, or ask your agent to request it again later.", "error"
	}
	s.log.Info("share request approved", "user", q.Label, "page", q.Page, "identity", q.Identity, "share", v.ID)
	if v.Slug == "" {
		return fmt.Sprintf("Published: %s\n\nIt works until %s, or until the page changes. Remove it with /apps.",
			s.shareJSON(v).URL, v.ExpiresAt.UTC().Format("2006-01-02 15:04 MST")), "ok"
	}
	return fmt.Sprintf("Published: %s\n\nA new address can take a few minutes until browsers accept it. Remove it with /apps.", s.shareJSON(v).URL), "ok"
}

func (s *Server) userRemoveApp(ctx context.Context, from int64, id string) (text, result string) {
	ctx = context.WithoutCancel(ctx)
	v, err := s.st.GetShare(ctx, id)
	label := v.User
	if isUserSlug(v.Slug) {
		_, label, _ = strings.Cut(v.Slug, ".")
	}
	if err != nil || label == "" || !s.approves(ctx, from, label) {
		return "That is already gone. See /apps.", "stale"
	}
	if err := s.removeShare(ctx, v); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("remove a user's app", "slug", v.Slug, "err", err)
		return "Could not remove it, so it is still public. Try /apps again later.", "error"
	}
	return "Removed: " + s.shareJSON(v).URL, "ok"
}
