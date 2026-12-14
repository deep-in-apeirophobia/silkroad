package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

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

type shareView struct {
	store.Share
	URL string `json:"url"`
}

func (s *Server) shareJSON(v store.Share) shareView {
	base := strings.TrimRight(s.cfg.ShareBaseURL, "/") + "/"
	if v.Slug != "" {
		return shareView{v, base + v.Slug + "/"}
	}
	payload := v.ID + "." + strconv.FormatInt(v.ExpiresAt.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(s.cfg.ShareKey))
	mac.Write([]byte(payload))
	token := payload + "." + hex.EncodeToString(mac.Sum(nil))
	return shareView{v, base + token + "/"}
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
	cmd := "ap share"
	if name == "list" || name == "revoke" {
		cmd += fmt.Sprintf(" --ttl-days %d", days)
		if slug != "" {
			cmd += " --slug " + slug
		}
		cmd += " -- " + name
	} else {
		cmd += " " + name
		if q.Has("ttl_days") {
			cmd += " --ttl-days " + strconv.Itoa(days)
		}
		if slug != "" {
			cmd += " --slug " + slug
		}
	}
	if !s.shareAdmin(w, r, cmd) || !s.sharingReady(w) {
		return
	}
	v, err := s.createShare(context.WithoutCancel(r.Context()), name, days, slug)
	var se storageFailure
	var taken slugInUse
	switch {
	case errors.As(err, &se):
		s.storageError(w, "share_put", err)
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

// createShare links the page's current generation for days, capped at the
// page's expiry. It returns store.ErrNotFound for a missing or expired page.
// The caller has checked that the owner asked for it.
func (s *Server) createShare(ctx context.Context, name string, days int, slug string) (store.Share, error) {
	unlock := s.pageLocks.lock(name)
	defer unlock()
	p, err := s.st.GetPage(ctx, name)
	if err == nil && p.Expired(s.now()) {
		err = store.ErrNotFound
	}
	if err != nil {
		return store.Share{}, err
	}
	expires := s.now().Add(time.Duration(days) * 24 * time.Hour)
	if p.ExpiresAt != nil && p.ExpiresAt.Before(expires) {
		expires = *p.ExpiresAt
	}
	var id [16]byte
	rand.Read(id[:])
	v := store.Share{ID: hex.EncodeToString(id[:]), Page: name, Generation: p.Generation, ExpiresAt: expires.UTC().Truncate(time.Second), Slug: slug}
	data, _ := json.Marshal(v)
	if slug != "" {
		return v, s.putSlugShare(ctx, v, data)
	}
	// Publish before listing the ID: a concurrent revoke must never be
	// followed by a late Put. No signed URL exists until both writes succeed.
	if err := s.cfg.Pages.Put(ctx, shareKey(v.ID), bytes.NewReader(data), int64(len(data))); err != nil {
		return v, storageFailure{err}
	}
	if err := s.st.AddShare(ctx, v); err != nil {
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
func (s *Server) putSlugShare(ctx context.Context, v store.Share, data []byte) error {
	unlock := s.slugLock(v.Slug)
	defer unlock()
	old, err := s.st.ShareBySlug(ctx, v.Slug)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return err
	default:
		// Sharing the same page again replaces its link (a new expiry, or
		// the generation published since). Another page's live link stays.
		if old.Page != v.Page {
			active, err := s.st.ShareActive(ctx, old, s.now())
			if err != nil {
				return err
			}
			if active {
				return slugInUse{old}
			}
		}
		if err := s.removeShareLocked(ctx, old); err != nil {
			return err
		}
	}
	if err := s.st.AddShare(ctx, v); err != nil {
		return err
	}
	if err := s.cfg.Pages.Put(ctx, slugKey(v.Slug), bytes.NewReader(data), int64(len(data))); err != nil {
		// The Put may have landed anyway. Keep the row, so the link stays
		// listed and revocable, unless the record is surely gone.
		if cleanup := s.cfg.Pages.Delete(ctx, slugKey(v.Slug)); cleanup != nil {
			s.log.Error("rollback slug share; it stays listed until revoked or swept", "slug", v.Slug, "err", cleanup)
		} else if err := s.st.DeleteShare(ctx, v.ID); err != nil {
			s.log.Error("rollback slug share row", "err", err)
		}
		return storageFailure{err}
	}
	return nil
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
	// The URL is the bearer credential, recomputed from the key. Only the
	// owner sees it: viewers (the panel) get the records without it.
	if !identityFrom(r.Context()).IsAdmin() || len(s.cfg.ShareKey) < 32 || s.cfg.ShareBaseURL == "" {
		writeJSON(w, 200, map[string]any{"shares": shares})
		return
	}
	views := make([]shareView, len(shares))
	for i, v := range shares {
		views[i] = s.shareJSON(v)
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
	return s.removeShareLocked(ctx, v)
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
}
