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

type shareView struct {
	store.Share
	URL string `json:"url"`
}

func (s *Server) shareJSON(v store.Share) shareView {
	payload := v.ID + "." + strconv.FormatInt(v.ExpiresAt.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(s.cfg.ShareKey))
	mac.Write([]byte(payload))
	token := payload + "." + hex.EncodeToString(mac.Sum(nil))
	return shareView{v, strings.TrimRight(s.cfg.ShareBaseURL, "/") + "/" + token + "/"}
}

func (s *Server) sharingReady(w http.ResponseWriter) bool {
	if !s.storageReady(w) {
		return false
	}
	if len(s.cfg.ShareKey) < 32 || s.cfg.ShareBaseURL == "" {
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
	cmd := "ap share"
	q := r.URL.Query()
	if q.Has("ttl_days") {
		n, err := strconv.Atoi(q.Get("ttl_days"))
		if err != nil || n < 1 || n > maxTTLDays {
			writeError(w, 400, "invalid_request", "ttl_days must be an integer from 1 to 30", "")
			return
		}
		days = n
	}
	if name == "list" || name == "revoke" {
		cmd += fmt.Sprintf(" --ttl-days %d -- %s", days, name)
	} else {
		cmd += " " + name
		if q.Has("ttl_days") {
			cmd += " --ttl-days " + strconv.Itoa(days)
		}
	}
	if !s.shareAdmin(w, r, cmd) || !s.sharingReady(w) {
		return
	}
	unlock := s.pageLocks.lock(name)
	defer unlock()
	p, ok := s.visiblePage(w, r, name)
	if !ok {
		return
	}
	expires := s.now().Add(time.Duration(days) * 24 * time.Hour)
	if p.ExpiresAt != nil && p.ExpiresAt.Before(expires) {
		expires = *p.ExpiresAt
	}
	var id [16]byte
	rand.Read(id[:])
	v := store.Share{ID: hex.EncodeToString(id[:]), Page: name, Generation: p.Generation, ExpiresAt: expires.UTC().Truncate(time.Second)}
	ctx := context.WithoutCancel(r.Context())
	// Publish before listing the ID: a concurrent revoke must never be
	// followed by a late Put. No signed URL exists until both writes succeed.
	data, _ := json.Marshal(v)
	if err := s.cfg.Pages.Put(ctx, shareKey(v.ID), bytes.NewReader(data), int64(len(data))); err != nil {
		s.storageError(w, "share_put", err)
		return
	}
	if err := s.st.AddShare(ctx, v); err != nil {
		if cleanup := s.cfg.Pages.Delete(ctx, shareKey(v.ID)); cleanup != nil {
			s.log.Error("rollback share", "err", cleanup)
		}
		s.internalError(w, "save share", err)
		return
	}
	writeJSON(w, 200, s.shareJSON(v))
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

func (s *Server) removeShare(ctx context.Context, id string) error {
	if err := s.cfg.Pages.Delete(ctx, shareKey(id)); err != nil {
		return storageFailure{err}
	}
	return s.st.DeleteShare(ctx, id)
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
	err := s.removeShare(context.WithoutCancel(r.Context()), id)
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
		if err := s.removeShare(ctx, v.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.mSweepErrors.Inc()
			s.log.Error("sweep: delete share", "err", err)
		}
	}
}
