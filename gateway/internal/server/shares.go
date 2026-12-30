package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"agent-platform/gateway/internal/storage"
	"agent-platform/gateway/internal/store"
)

var shareID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func shareKey(id string) string { return "shares/" + id + ".json" }

// slugKey holds a slug share's record. Slugs are page-name shaped, so the
// pages server can tell them from tokens, which always contain dots.
func slugKey(slug string) string { return "slugs/" + slug + ".json" }

func recordKey(v store.Share) string {
	if v.Slug != "" {
		return slugKey(v.Slug)
	}
	return shareKey(v.ID)
}

// slugLock serialises everything that writes a slug's bucket record. Page
// names have no "/", so these keys never meet a page's lock.
func (s *Server) slugLock(slug string) func() { return s.pageLocks.lock("slug/" + slug) }

func validSlug(v string) bool { return pageName.MatchString(v) && !reservedPageName(v) }

// validSubdomain reports whether a slug can also be a host name: no trailing
// hyphen, and no "--" in third place, which marks encoded names (xn--). Let's
// Encrypt refuses those, and one refused name holds up a whole certificate.
func validSubdomain(slug string) bool {
	return validSlug(slug) && !strings.HasSuffix(slug, "-") && (len(slug) < 4 || slug[2:4] != "--")
}

type shareView struct {
	store.Share
	URL string `json:"url,omitempty"`
	// Conversation and Person say for whom an inbox agent made the link.
	Conversation string `json:"conversation,omitempty"`
	Person       string `json:"person,omitempty"`
}

func (s *Server) shareJSON(v store.Share) shareView {
	if v.Subdomain {
		if s.cfg.ShareWildcardDomain == "" { // turned off since: no host serves it
			return shareView{Share: v}
		}
		return shareView{Share: v, URL: "https://" + v.Slug + "." + s.cfg.ShareWildcardDomain + "/"}
	}
	base := strings.TrimRight(s.cfg.ShareBaseURL, "/") + "/"
	if v.Slug != "" {
		return shareView{Share: v, URL: base + v.Slug + "/"}
	}
	payload := v.ID + "." + strconv.FormatInt(v.ExpiresAt.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(s.cfg.ShareKey))
	mac.Write([]byte(payload))
	token := payload + "." + hex.EncodeToString(mac.Sum(nil))
	return shareView{Share: v, URL: base + token + "/"}
}

func (s *Server) sharingConfigured() bool {
	return s.cfg.Pages != nil && s.cfg.Artifacts != nil && len(s.cfg.ShareKey) >= 32 && s.cfg.ShareBaseURL != ""
}

func (s *Server) sharingReady(w http.ResponseWriter) bool {
	if !s.storageReady(w) {
		return false
	}
	if !s.sharingConfigured() {
		writeError(w, 400, "storage_unavailable", "public page sharing is not configured on this gateway", "")
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	return true
}

// Only validated page names, IDs and integers may enter the shell command.
func (s *Server) shareAdmin(w http.ResponseWriter, r *http.Request, cmd string) bool {
	id := identityFrom(r.Context())
	if id.IsAdmin() {
		return true
	}
	notified := s.notifyOwner(r.Context(), id.Name, cmd, "Public share request from "+id.Name,
		fmt.Sprintf("%s requests a change to public page access. To approve, run:\n\n%s", id.Name, cmd))
	s.mGrantRequired.Inc()
	writeOwnerCommandError(w, 403, "grant_required", "Only the owner can manage public links. Ask the owner to run the owner_command.", cmd, notified)
	return false
}

func (s *Server) handleCreateShare(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !pageName.MatchString(name) || reservedPageName(name) {
		writeError(w, 400, "invalid_request", "invalid page name", "")
		return
	}
	days := 7
	q := r.URL.Query()
	if q.Has("ttl_days") {
		n, err := strconv.Atoi(q.Get("ttl_days"))
		if err != nil || n < 1 || n > maxTTLDays {
			writeError(w, 400, "invalid_request", "ttl_days must be an integer from 1 to 30", "")
			return
		}
		days = n
	}
	slug := q.Get("slug")
	if q.Has("slug") && !validSlug(slug) {
		writeError(w, 400, "invalid_request", "slug must match ^[a-z0-9][a-z0-9-]{0,62}$ and not be healthz or metrics", "")
		return
	}
	permanent := false
	if q.Has("permanent") {
		b, err := strconv.ParseBool(q.Get("permanent"))
		if err != nil || (b && (slug == "" || q.Has("ttl_days"))) {
			writeError(w, 400, "invalid_request", "permanent=true needs a slug and no ttl_days", "")
			return
		}
		permanent = b
	}
	subdomain := false
	if q.Has("subdomain") {
		b, err := strconv.ParseBool(q.Get("subdomain"))
		if err != nil || (b && !permanent) {
			writeError(w, 400, "invalid_request", "subdomain=true needs a slug and permanent=true", "")
			return
		}
		if b && !validSubdomain(slug) {
			writeError(w, 400, "invalid_request", "a subdomain slug must not end with - or have -- as its third and fourth characters", "")
			return
		}
		subdomain = b
	}
	download := false
	if q.Has("download") {
		b, err := strconv.ParseBool(q.Get("download"))
		if err != nil {
			writeError(w, 400, "invalid_request", "download must be true or false", "")
			return
		}
		download = b
	}
	var user shareSubject
	if q.Has("user") {
		var ok bool
		if user, ok = parseShareSubject(q.Get("user")); !ok {
			writeError(w, 400, "invalid_request", "user must be telegram:<numeric id> or bluesky:did:plc:<id>", "")
			return
		}
		// Permanent and named addresses of a user are only ever under their
		// own subdomain, not on the share host.
		if download {
			writeError(w, 400, "invalid_request", "download is not available for a user's app or link", "")
			return
		}
		if !subdomain && (slug != "" || days > maxUserLinkDays) {
			writeError(w, 400, "invalid_request", fmt.Sprintf("a user gets either an app (slug, permanent=true and subdomain=true) or a link without a slug for at most %d days", maxUserLinkDays), "")
			return
		}
	}
	subcommand := name == "list" || name == "revoke"
	flags := ""
	if q.Has("ttl_days") || (subcommand && !permanent) {
		flags += " --ttl-days " + strconv.Itoa(days)
	}
	if slug != "" {
		flags += " --slug " + slug
	}
	if permanent {
		flags += " --permanent"
	}
	if subdomain {
		flags += " --subdomain"
	}
	if download {
		flags += " --download"
	}
	if user.label != "" {
		flags += " --user " + user.subject
	}
	cmd := "ap share " + name + flags
	if subcommand {
		cmd = "ap share" + flags + " -- " + name
	}
	if user.label != "" && s.handleUserShareRequest(w, r, name, slug, days, user) {
		return
	}
	if !s.shareAdmin(w, r, cmd) || !s.sharingReady(w) {
		return
	}
	if subdomain && s.cfg.ShareWildcardDomain == "" {
		writeError(w, 400, "storage_unavailable", "subdomain shares are not configured on this gateway (AP_SHARE_WILDCARD_DOMAIN)", "")
		return
	}
	req := shareRequest{Page: name, Days: days, Slug: slug, Permanent: permanent, Subdomain: subdomain, Download: download}
	var v store.Share
	var err error
	if user.label != "" {
		q := store.ShareRequest{Label: user.label, Page: name, Days: days}
		if subdomain {
			q.Slug, q.Days = slug+"."+user.label, 0
		}
		v, err = s.createUserShare(context.WithoutCancel(r.Context()), q, shareRequest{})
	} else {
		v, err = s.createShare(context.WithoutCancel(r.Context()), req)
	}
	var refused shareRefusal
	var se storageFailure
	var taken slugInUse
	switch {
	case errors.As(err, &refused):
		writeError(w, 409, "conflict", refused.Error(), "")
	case errors.As(err, &se):
		s.storageError(w, "share_put", err)
	case errors.Is(err, errPageBusy):
		writeError(w, 409, "conflict", fmt.Sprintf("page %q is busy, probably being published; no link was made, try again when it is done", name), "")
	case errors.As(err, &taken):
		writeError(w, 409, "conflict", fmt.Sprintf("slug %q is in use by share %s of page %q; revoke it first", slug, taken.ID, taken.Page), "")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, 404, "not_found", fmt.Sprintf("no page %q", name), "")
	case err != nil:
		s.internalError(w, "create share", err)
	default:
		writeJSON(w, 200, s.shareJSON(v))
	}
}

// slugInUse is the active share of another page that holds the slug.
type slugInUse struct{ store.Share }

func (e slugInUse) Error() string { return "slug " + e.Slug + " is in use by share " + e.ID }

type shareRequest struct {
	Page string
	Days int    // ignored when Permanent
	Slug string // "" for a token share
	// Permanent (slug shares only) never expires and holds its generation:
	// the files stay and the link serves them past the page's expiry. A
	// republish gives it holdExpiry (see holdGenerations).
	Permanent bool
	// Subdomain (permanent shares only) makes the slug a host of its own.
	Subdomain bool
	// Download lets visitors fetch the whole page as a zip.
	Download bool
	// Generation, if set, is the only one that may be shared: what a user saw
	// when they were asked.
	Generation string
	User       string // the label of the user a token link is for
	// Conversation is set for a share made by the inbox identity Owner, who
	// must own the page (else errNotPageOwner).
	Conversation string
	Owner        string
	// Replace lets the slug move here from another page. Only for a user's
	// app, whose slug is that user's alone.
	Replace bool
}

var errNotPageOwner = errors.New("not the page's owner")

// errPageBusy means something else, most likely a publish, still held the
// page after shareLockWait.
var errPageBusy = errors.New("page is busy")

// shareLockWait is long enough for a sweep or a small publish to finish. A
// share must not wait for a long publish (up to longRequestTimeout): it would
// stop the Telegram bot, which handles one command at a time, and could make a
// public link after an HTTP caller had given up and reported a failure.
const shareLockWait = 2 * time.Second

// createShare links the page's current generation for req.Days, capped at
// the page's expiry. It returns store.ErrNotFound for a missing or expired
// page and errPageBusy while it is being published. The caller has checked that the owner asked for it,
// or for the inbox that the page is named after its conversation.
func (s *Server) createShare(ctx context.Context, req shareRequest) (store.Share, error) {
	unlock, ok := s.pageLocks.tryLockFor(req.Page, shareLockWait)
	if !ok {
		return store.Share{}, errPageBusy
	}
	defer unlock()
	p, err := s.st.GetPage(ctx, req.Page)
	if err == nil && p.Expired(s.now()) {
		err = store.ErrNotFound
	}
	if err != nil {
		return store.Share{}, err
	}
	if req.Generation != "" && req.Generation != p.Generation {
		return store.Share{}, shareRefusal(fmt.Sprintf("page %q changed after the request; ask again", req.Page))
	}
	if req.Conversation != "" {
		if p.Owner != req.Owner {
			return store.Share{}, errNotPageOwner
		}
		if req.Slug == "" {
			// Checked again with the insert; here it saves the bucket write.
			if err := s.st.InboxShareAllowed(ctx, req.Conversation, s.now()); err != nil {
				return store.Share{}, err
			}
		}
	}
	var expires *time.Time
	if !req.Permanent {
		t := s.now().Add(time.Duration(req.Days) * 24 * time.Hour)
		if p.ExpiresAt != nil && p.ExpiresAt.Before(t) {
			t = *p.ExpiresAt
		}
		t = t.UTC().Truncate(time.Second)
		expires = &t
	}
	var id [16]byte
	rand.Read(id[:])
	v := store.Share{ID: hex.EncodeToString(id[:]), Page: req.Page, Generation: p.Generation, ExpiresAt: expires,
		Slug: req.Slug, HoldsGeneration: req.Permanent, Subdomain: req.Subdomain, Download: req.Download, User: req.User, ConversationID: req.Conversation}
	data, _ := json.Marshal(v)
	if req.Slug != "" {
		return v, s.putSlugShare(ctx, v, data, req.Replace)
	}
	// Publish before listing the ID: a concurrent revoke must never be
	// followed by a late Put. No signed URL exists until both writes succeed.
	if err := s.cfg.Pages.Put(ctx, shareKey(v.ID), bytes.NewReader(data), int64(len(data))); err != nil {
		return v, storageFailure{err}
	}
	add := s.st.AddShare
	if v.ConversationID != "" {
		add = func(ctx context.Context, v store.Share) error { return s.st.AddInboxShare(ctx, v, s.now()) }
	}
	if err := add(ctx, v); err != nil {
		if cleanup := s.cfg.Pages.Delete(ctx, shareKey(v.ID)); cleanup != nil {
			s.log.Error("rollback share", "err", cleanup)
		}
		return v, err
	}
	return v, nil
}

// putSlugShare writes the row before the bucket record, the reverse of a
// token share. Anyone can guess a slug URL, so a record must never outlive
// its row; the slug lock keeps revocations and the sweep out meanwhile.
func (s *Server) putSlugShare(ctx context.Context, v store.Share, data []byte, replace bool) error {
	unlock := s.slugLock(v.Slug)
	defer unlock()
	old, err := s.st.ShareBySlug(ctx, v.Slug)
	switch {
	case errors.Is(err, store.ErrNotFound):
		err = s.st.AddShare(ctx, v)
	case err != nil:
		return err
	case old.Page == v.Page || replace:
		// Sharing the same page again (or another, with replace) replaces its link (a new expiry, or
		// the generation published since). The rows swap at once, so the
		// old link can be put back if the new record cannot be written.
		err = s.st.ReplaceShare(ctx, old.ID, v)
	default:
		// Another page's live link stays; a stale one gives way.
		var active bool
		if active, err = s.st.ShareActive(ctx, old, s.now()); err == nil && active {
			return slugInUse{old}
		}
		if err == nil {
			err = s.removeShareLocked(ctx, old)
		}
		old = store.Share{}
		if err == nil {
			err = s.st.AddShare(ctx, v)
		}
	}
	if err != nil {
		return err
	}
	if err := s.cfg.Pages.Put(ctx, slugKey(v.Slug), bytes.NewReader(data), int64(len(data))); err != nil {
		s.rollbackSlugShare(ctx, v, old)
		return storageFailure{err}
	}
	s.writeSitemap(ctx)
	return nil
}

// rollbackSlugShare undoes putSlugShare after its record write failed:
// back to old (zero for none). The write may still land late; the sweep
// then removes a record whose slug has no row (sweepSlugRecords).
func (s *Server) rollbackSlugShare(ctx context.Context, v, old store.Share) {
	if old.ID != "" {
		if err := s.st.ReplaceShare(ctx, v.ID, old); err != nil {
			s.log.Error("restore replaced slug share row", "slug", v.Slug, "err", err)
			return
		}
		data, _ := json.Marshal(old)
		if err := s.cfg.Pages.Put(ctx, slugKey(old.Slug), bytes.NewReader(data), int64(len(data))); err != nil {
			s.log.Error("restore replaced slug share record", "slug", v.Slug, "err", err)
		}
		return
	}
	if err := s.cfg.Pages.Delete(ctx, slugKey(v.Slug)); err != nil {
		// Keep the row, so the link stays listed and revocable.
		s.log.Error("rollback slug share; it stays listed until revoked or swept", "slug", v.Slug, "err", err)
	} else if err := s.st.DeleteShare(ctx, v.ID); err != nil {
		s.log.Error("rollback slug share row", "err", err)
	}
}

func (s *Server) handleListShares(w http.ResponseWriter, r *http.Request) {
	if !s.storageReady(w) {
		return
	}
	page := r.URL.Query().Get("page")
	if page != "" && (!pageName.MatchString(page) || reservedPageName(page)) {
		writeError(w, 400, "invalid_request", "invalid page name", "")
		return
	}
	shares, err := s.st.Shares(r.Context(), page, s.now(), true)
	if err != nil {
		s.internalError(w, "list shares", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// A token URL is the bearer credential, recomputed from the key. Only
	// the owner sees it; viewers (the panel) get those records without it.
	// A slug URL is public by design, so viewers get it too.
	admin := identityFrom(r.Context()).IsAdmin()
	names := map[string]string{}
	if admin {
		if names, err = s.st.InboxShareNames(r.Context()); err != nil {
			s.internalError(w, "list share owners", err)
			return
		}
	}
	views := make([]shareView, len(shares))
	for i, v := range shares {
		views[i] = shareView{Share: v}
		if s.sharingConfigured() && (admin || v.Slug != "") {
			views[i] = s.shareJSON(v)
		}
		if admin {
			views[i].Conversation, views[i].Person = v.ConversationID, names[v.ConversationID]
		}
	}
	writeJSON(w, 200, map[string]any{"shares": views})
}

// removeShare deletes the bucket record first, so the link dies even if the
// row survives a failure.
func (s *Server) removeShare(ctx context.Context, v store.Share) error {
	if v.Slug == "" {
		return s.removeShareLocked(ctx, v)
	}
	unlock := s.slugLock(v.Slug)
	defer unlock()
	// The slug may have been handed to a newer share since v was read: its
	// record must stay.
	if _, err := s.st.GetShare(ctx, v.ID); err != nil {
		return err
	}
	if err := s.removeShareLocked(ctx, v); err != nil {
		return err
	}
	s.writeSitemap(ctx)
	return nil
}

// removeShareLocked needs the slug lock for a slug share.
func (s *Server) removeShareLocked(ctx context.Context, v store.Share) error {
	if err := s.cfg.Pages.Delete(ctx, recordKey(v)); err != nil {
		return storageFailure{err}
	}
	return s.st.DeleteShare(ctx, v.ID)
}

func (s *Server) handleRevokeShare(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !shareID.MatchString(id) {
		writeError(w, 400, "invalid_request", "invalid share ID", "")
		return
	}
	if !s.shareAdmin(w, r, "ap share revoke "+id) || !s.storageReady(w) {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	v, err := s.st.GetShare(ctx, id)
	if err == nil {
		err = s.removeShare(ctx, v)
	}
	var se storageFailure
	switch {
	case errors.As(err, &se):
		s.storageError(w, "share_delete", err)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, 404, "not_found", "no such share", "")
	case err != nil:
		s.internalError(w, "revoke share", err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) sweepShares(ctx context.Context) {
	defer s.sweepSlugRecords(ctx)
	stale, err := s.st.Shares(ctx, "", s.now(), false)
	if err != nil {
		s.mSweepErrors.Inc()
		s.log.Error("sweep: list stale shares", "err", err)
		return
	}
	for _, v := range stale {
		if err := s.removeShare(ctx, v); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.mSweepErrors.Inc()
			s.log.Error("sweep: delete share", "err", err)
		}
	}
	s.revokeDeniedShares(ctx)
	// Also catches slug shares made stale by a republish, page expiry or
	// deletion, which change no share row.
	s.writeSitemap(ctx)
}

// holdExpiry is what a permanent share gets once the page moves on: the
// share default, counted from the republish.
const holdExpiry = 7 * 24 * time.Hour

// holdGenerations runs after the page's generation changes to current: each
// permanent share of an older generation gets holdExpiry and keeps serving
// that generation until then. It returns the generations live shares hold,
// which must not be deleted. Callers hold the page's lock; on error they
// delete nothing.
func (s *Server) holdGenerations(ctx context.Context, p store.Page) ([]string, error) {
	page, current := p.Name, p.Generation
	holding, err := s.st.HoldingShares(ctx, page)
	if err != nil {
		return nil, err
	}
	for _, v := range holding {
		// A user's app stays on the version they approved: the page belongs to
		// an identity they share with others, who could republish it.
		if v.ExpiresAt != nil || v.Generation == current || v.Slug == "" || isUserSlug(v.Slug) {
			continue
		}
		// Counted from the republish, also when the sweep finishes the
		// hand-off later; a deadline already past ends the link at once.
		exp := p.PublishedAt.Add(holdExpiry).UTC().Truncate(time.Second)
		if err := s.expireHeldShare(ctx, v, exp); err != nil {
			// The record still says permanent; the row's expiry is what the
			// sweep acts on, and it removes the record then.
			s.log.Error("give a held share its expiry", "share", v.ID, "err", err)
		}
	}
	return s.st.HeldGenerations(ctx, page, s.now())
}

func (s *Server) expireHeldShare(ctx context.Context, v store.Share, exp time.Time) error {
	unlock := s.slugLock(v.Slug)
	defer unlock()
	if err := s.st.SetShareExpiry(ctx, v.ID, exp); err != nil {
		return err
	}
	v.ExpiresAt = &exp
	data, _ := json.Marshal(v)
	if err := s.cfg.Pages.Put(ctx, slugKey(v.Slug), bytes.NewReader(data), int64(len(data))); err != nil {
		s.mStorageErrors.Inc("share_put")
		return err
	}
	s.log.Info("permanent share now expires: the page was republished", "share", v.ID, "slug", v.Slug, "expires_at", rfc3339(exp))
	return nil
}

// removeHoldingShares revokes the page's permanent shares when the page is
// deleted on purpose; expiry alone leaves them serving. Users' shares go only
// if the owner deletes the page: other users' agents could delete it too.
func (s *Server) removeHoldingShares(ctx context.Context, page string, users bool) error {
	holding, err := s.st.HoldingShares(ctx, page)
	if err != nil {
		return err
	}
	for _, v := range holding {
		if isUserSlug(v.Slug) && !users {
			continue
		}
		if err := s.removeShare(ctx, v); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// sweepHeldShares finishes republishes whose hand-off to holdGenerations
// did not happen or failed: a permanent share whose page has moved on gets
// its expiry now.
func (s *Server) sweepHeldShares(ctx context.Context) {
	pages, err := s.st.PagesWithHeldPermanentShares(ctx)
	if err != nil {
		s.mSweepErrors.Inc()
		s.log.Error("sweep: list held permanent shares", "err", err)
		return
	}
	for _, name := range pages {
		unlock, ok := s.pageLocks.tryLock(name)
		if !ok {
			continue // being published: that publish hands off itself
		}
		if p, err := s.st.GetPage(ctx, name); err == nil {
			if _, err := s.holdGenerations(ctx, p); err != nil {
				s.mSweepErrors.Inc()
				s.log.Error("sweep: expire held shares", "page", name, "err", err)
			}
		}
		unlock()
	}
}

// sweepSlugRecords deletes slug records with no row: a record write that
// landed after its share was rolled back. Slugs are guessable, so such a
// record must not stay public.
func (s *Server) sweepSlugRecords(ctx context.Context) {
	objs, _, err := s.cfg.Pages.List(ctx, "slugs/", "")
	if err != nil {
		s.mSweepErrors.Inc()
		s.log.Error("sweep: list slug records", "err", err)
		return
	}
	// Every record, plus every live slug row: a row whose record write
	// failed outright gets its record once storage is back.
	slugs := map[string]bool{}
	for _, o := range objs {
		if slug, ok := strings.CutSuffix(strings.TrimPrefix(o.Key, "slugs/"), ".json"); ok && (validSlug(slug) || isUserSlug(slug)) {
			slugs[slug] = true
		}
	}
	live, err := s.st.Shares(ctx, "", s.now(), true)
	if err != nil {
		s.mSweepErrors.Inc()
		s.log.Error("sweep: list shares", "err", err)
		return
	}
	for _, v := range live {
		if v.Slug != "" {
			slugs[v.Slug] = true
		}
	}
	for slug := range slugs {
		unlock := s.slugLock(slug)
		s.reconcileSlugRecord(ctx, slug)
		unlock()
	}
}

// reconcileSlugRecord makes slug's record match its row: deleted when
// there is no row, written when missing, rewritten when a late write left
// another share's data. The row is the source of truth.
// The caller holds the slug lock.
func (s *Server) reconcileSlugRecord(ctx context.Context, slug string) {
	key := slugKey(slug)
	v, err := s.st.ShareBySlug(ctx, slug)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if err := s.cfg.Pages.Delete(ctx, key); err != nil {
			s.mSweepErrors.Inc()
			s.log.Error("sweep: delete orphaned slug record", "slug", slug, "err", err)
		} else {
			s.log.Warn("sweep: deleted a slug record with no share", "slug", slug)
		}
		return
	case err != nil:
		s.mSweepErrors.Inc()
		s.log.Error("sweep: get slug share", "slug", slug, "err", err)
		return
	}
	want, _ := json.Marshal(v)
	rc, _, err := s.cfg.Pages.Get(ctx, key)
	var have []byte
	switch {
	case errors.Is(err, storage.ErrNotFound):
	case err != nil:
		s.mSweepErrors.Inc()
		s.log.Error("sweep: read slug record", "slug", slug, "err", err)
		return
	default:
		have, err = io.ReadAll(io.LimitReader(rc, 64<<10))
		rc.Close()
		if err != nil || bytes.Equal(have, want) {
			return
		}
	}
	if err := s.cfg.Pages.Put(ctx, key, bytes.NewReader(want), int64(len(want))); err != nil {
		s.mSweepErrors.Inc()
		s.log.Error("sweep: rewrite slug record", "slug", slug, "err", err)
		return
	}
	s.log.Warn("sweep: rewrote a slug record that disagreed with its share", "slug", slug)
}

// sitemapKey is outside slugs/ so no slug can name it.
const sitemapKey = "sitemap.xml"

// writeSitemap renders the live path slug shares into the pages bucket, where
// the public pages server serves it at /sitemap.xml. Token links never
// appear in it. URLs use AP_SHARE_BASE_URL, the host links are printed for.
func (s *Server) writeSitemap(ctx context.Context) {
	if !s.sharingConfigured() {
		return
	}
	s.sitemapMu.Lock()
	defer s.sitemapMu.Unlock()
	entries, err := s.st.SitemapEntries(ctx, s.now())
	if err != nil {
		s.log.Error("sitemap: list slug shares", "err", err)
		return
	}
	var b bytes.Buffer
	b.WriteString(xml.Header + `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	base := strings.TrimRight(s.cfg.ShareBaseURL, "/") + "/"
	for _, e := range entries {
		b.WriteString("<url><loc>")
		xml.EscapeText(&b, []byte(base+e.Slug+"/"))
		b.WriteString("</loc>")
		if e.PublishedAt != nil { // unknown once a republish leaves a held generation behind
			b.WriteString("<lastmod>" + e.PublishedAt.UTC().Format(time.RFC3339) + "</lastmod>")
		}
		b.WriteString("</url>\n")
	}
	b.WriteString("</urlset>\n")
	if bytes.Equal(b.Bytes(), s.sitemapLast) {
		return
	}
	if err := s.cfg.Pages.Put(ctx, sitemapKey, bytes.NewReader(b.Bytes()), int64(b.Len())); err != nil {
		s.mStorageErrors.Inc("sitemap_put")
		s.log.Error("sitemap: write", "err", err)
		s.sitemapLast = nil
		return
	}
	s.sitemapLast = b.Bytes()
}
