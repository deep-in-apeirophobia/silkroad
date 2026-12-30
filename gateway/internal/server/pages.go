package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent-platform/gateway/internal/storage"
	"agent-platform/gateway/internal/store"
)

// Pages bucket layout (docs/pages-api.md):
//
//	sites/<name>/current.json
//	sites/<name>/<generation>/<path>
//
// A publish uploads a new generation, then overwrites current.json (the
// atomic switch), then deletes every other generation. All writes to one
// name hold that name's lock, so the cleanup never races another publish.
// The gateway runs as a single replica, so an in-process lock is enough.

var pageName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

const (
	defaultTTLDays = 30
	maxTTLDays     = 30
	sitesPrefix    = "sites/"
	currentFile    = "current.json"

	// DefaultSweepInterval is how often expired pages are deleted.
	DefaultSweepInterval = 10 * time.Minute
	// longRequestTimeout bounds uploads and downloads, which outlive the
	// HTTP server's default read and write timeouts.
	longRequestTimeout = time.Hour
)

// reservedPageName: the pages server answers /healthz and /metrics itself.
func reservedPageName(name string) bool { return name == "healthz" || name == "metrics" }

func siteDir(name string) string { return sitesPrefix + name + "/" }

type pageView struct {
	Name        string  `json:"name"`
	URL         string  `json:"url"`
	Generation  string  `json:"generation"`
	Files       int     `json:"files"`
	Bytes       int64   `json:"bytes"`
	PublishedAt string  `json:"published_at"`
	ExpiresAt   *string `json:"expires_at"`
	Pinned      bool    `json:"pinned"`
	Owner       string  `json:"owner,omitempty"`
}

func (s *Server) pageJSON(p store.Page, withOwner bool) pageView {
	v := pageView{
		Name:        p.Name,
		URL:         strings.TrimRight(s.cfg.PagesBaseURL, "/") + "/" + p.Name + "/",
		Generation:  p.Generation,
		Files:       p.Files,
		Bytes:       p.Bytes,
		PublishedAt: rfc3339(p.PublishedAt),
		Pinned:      p.Pinned(),
	}
	if p.ExpiresAt != nil {
		e := rfc3339(*p.ExpiresAt)
		v.ExpiresAt = &e
	}
	if withOwner {
		v.Owner = p.Owner
	}
	return v
}

// currentDoc is sites/<name>/current.json, read by the pages server.
type currentDoc struct {
	Generation  string  `json:"generation"`
	ExpiresAt   *string `json:"expires_at"`
	PublishedAt string  `json:"published_at"`
}

func (s *Server) writeCurrent(ctx context.Context, p store.Page) error {
	doc := currentDoc{Generation: p.Generation, PublishedAt: rfc3339(p.PublishedAt)}
	if p.ExpiresAt != nil {
		e := rfc3339(*p.ExpiresAt)
		doc.ExpiresAt = &e
	}
	b, _ := json.Marshal(doc)
	return s.cfg.Pages.Put(ctx, siteDir(p.Name)+currentFile, bytes.NewReader(b), int64(len(b)))
}

func (s *Server) readCurrent(ctx context.Context, name string) (currentDoc, error) {
	rc, _, err := s.cfg.Pages.Get(ctx, siteDir(name)+currentFile)
	if err != nil {
		return currentDoc{}, err
	}
	defer rc.Close()
	var doc currentDoc
	err = json.NewDecoder(io.LimitReader(rc, 64<<10)).Decode(&doc)
	return doc, err
}

func newGeneration(now time.Time) string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b)
}

// storageReady answers 400 storage_unavailable when the gateway has no
// object storage configured.
func (s *Server) storageReady(w http.ResponseWriter) bool {
	if s.cfg.Pages == nil || s.cfg.Artifacts == nil {
		writeError(w, http.StatusBadRequest, "storage_unavailable",
			"object storage is not configured on this gateway, so pages and artifacts are unavailable", "")
		return false
	}
	return true
}

func (s *Server) storageError(w http.ResponseWriter, op string, err error) {
	s.mStorageErrors.Inc(op)
	s.log.Error("storage", "op", op, "err", err)
	writeError(w, http.StatusServiceUnavailable, "unavailable", "object storage is unavailable; retry later", "")
}

func writeTooLarge(w http.ResponseWriter, msg string) {
	writeError(w, http.StatusRequestEntityTooLarge, "too_large", msg, "")
}

// extendDeadlines lets a long upload or download outlive the server-wide
// read and write timeouts.
func extendDeadlines(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(longRequestTimeout)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
}

// visiblePage loads a page the caller may see: its own, or any for admin
// and viewer.
// Expired pages count as gone even before the sweep deletes them.
func (s *Server) visiblePage(w http.ResponseWriter, r *http.Request, name string) (store.Page, bool) {
	id := identityFrom(r.Context())
	p, err := s.st.GetPage(r.Context(), name)
	if errors.Is(err, store.ErrNotFound) || (err == nil && ((!id.CanReadAll() && p.Owner != id.Name) || p.Expired(s.now()))) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no page %q", name), "")
		return store.Page{}, false
	}
	if err != nil {
		s.internalError(w, "get page", err)
		return store.Page{}, false
	}
	return p, true
}

func (s *Server) handlePublishPage(w http.ResponseWriter, r *http.Request) {
	if !s.storageReady(w) {
		return
	}
	ctx := r.Context()
	id := identityFrom(ctx)
	name := r.PathValue("name")
	result := "invalid"
	defer func() { s.mPagePublishes.Inc(result) }()

	if !pageName.MatchString(name) {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"page name must be 1-63 characters of a-z, 0-9 and '-', starting with a letter or digit", "")
		return
	}
	if reservedPageName(name) {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("%q is reserved by the pages server", name), "")
		return
	}
	ttl := defaultTTLDays
	if v := r.URL.Query().Get("ttl_days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxTTLDays {
			writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("ttl_days must be an integer from 1 to %d", maxTTLDays), "")
			return
		}
		ttl = n
	}
	lim := s.siteLimits
	if r.ContentLength > lim.maxArchive {
		result = "too_large"
		writeTooLarge(w, fmt.Sprintf("archive exceeds %d bytes", lim.maxArchive))
		return
	}

	unlock := s.pageLocks.lock(name)
	defer unlock()

	prev, err := s.st.GetPage(ctx, name)
	exists := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		result = "error"
		s.internalError(w, "get page", err)
		return
	}
	// A page that has expired but not yet been swept is free to take.
	live := exists && !prev.Expired(s.now())
	if live && prev.Owner != id.Name && !id.IsAdmin() {
		result = "forbidden"
		writeError(w, http.StatusForbidden, "forbidden",
			fmt.Sprintf("page %q belongs to another identity; choose another name", name), "")
		return
	}

	extendDeadlines(w)
	gen := newGeneration(s.now())
	genDir := siteDir(name) + gen + "/"
	// Storage work continues if the client goes away mid-request, so a
	// partial generation is always cleaned up.
	sctx := context.WithoutCancel(ctx)
	cleanup := func() {
		if _, err := storage.DeletePrefix(sctx, s.cfg.Pages, genDir); err != nil {
			s.log.Error("delete partial generation; the sweep will retry", "page", name, "err", err)
		}
	}

	body := http.MaxBytesReader(w, r.Body, lim.maxArchive)
	files, total, err := readSite(body, lim, func(path string, rd io.Reader, size int64) error {
		return s.cfg.Pages.Put(ctx, genDir+path, rd, size)
	})
	if err != nil {
		cleanup()
		var ae *archiveError
		switch {
		case errors.Is(err, errTooLarge):
			result = "too_large"
			writeTooLarge(w, fmt.Sprintf("a page may hold at most %d files and %d bytes unpacked", lim.maxFiles, lim.maxBytes))
		case errors.As(err, &ae):
			writeError(w, http.StatusBadRequest, "invalid_request", ae.msg, "")
		case ctx.Err() != nil:
			result = "error"
			writeError(w, http.StatusBadRequest, "invalid_request", "request cancelled", "")
		default:
			result = "error"
			s.storageError(w, "page_put", err)
		}
		return
	}

	now := s.now()
	page := store.Page{
		Name: name, Owner: id.Name, Generation: gen, Files: files, Bytes: total,
		TTLDays: ttl, PublishedAt: now,
	}
	if live {
		page.Owner = prev.Owner // admin overwriting keeps the owner
	}
	if !live || !prev.Pinned() {
		exp := now.AddDate(0, 0, ttl)
		page.ExpiresAt = &exp
	}

	// The switch.
	if err := s.writeCurrent(sctx, page); err != nil {
		cleanup()
		result = "error"
		s.storageError(w, "page_switch", err)
		return
	}
	if err := s.st.PutPage(sctx, page); err != nil {
		// Put current.json back the way it was, then drop the new files.
		var rerr error
		if exists {
			rerr = s.writeCurrent(sctx, prev)
		} else {
			rerr = s.cfg.Pages.Delete(sctx, siteDir(name)+currentFile)
		}
		if rerr == nil {
			cleanup()
		}
		result = "error"
		s.internalError(w, "save page", err)
		return
	}
	if held, err := s.holdGenerations(sctx, page); err != nil {
		s.log.Error("list held generations; the sweep will delete old ones", "page", name, "err", err)
	} else {
		s.deleteOtherGenerations(sctx, name, append(held, gen)...)
	}
	s.writeSitemap(sctx)

	result = "ok"
	s.mPageBytes.Add(float64(total))
	s.log.Info("page published", "page", name, "by", id.Name, "generation", gen, "files", files, "bytes", total)
	writeJSON(w, http.StatusOK, s.pageJSON(page, false))
}

// deleteOtherGenerations removes every generation of name except keep.
// Callers hold the name's lock. Failures are logged; the sweep retries.
func (s *Server) deleteOtherGenerations(ctx context.Context, name string, keep ...string) {
	_, dirs, err := s.cfg.Pages.List(ctx, siteDir(name), "/")
	if err != nil {
		s.log.Error("list generations; the sweep will retry", "page", name, "err", err)
		return
	}
	for _, d := range dirs {
		g := strings.TrimSuffix(strings.TrimPrefix(d, siteDir(name)), "/")
		if g == "" || contains(keep, g) {
			continue
		}
		if _, err := storage.DeletePrefix(ctx, s.cfg.Pages, d); err != nil {
			s.log.Error("delete old generation; the sweep will retry", "page", name, "generation", g, "err", err)
		}
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *Server) handleListPages(w http.ResponseWriter, r *http.Request) {
	if !s.storageReady(w) {
		return
	}
	id := identityFrom(r.Context())
	owner := id.Name
	if id.CanReadAll() {
		owner = ""
	}
	pages, err := s.st.ListPages(r.Context(), owner)
	if err != nil {
		s.internalError(w, "list pages", err)
		return
	}
	now := s.now()
	views := make([]pageView, 0, len(pages))
	for _, p := range pages {
		if !p.Expired(now) {
			views = append(views, s.pageJSON(p, true))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"pages": views})
}

func (s *Server) handleGetPage(w http.ResponseWriter, r *http.Request) {
	if !s.storageReady(w) {
		return
	}
	if p, ok := s.visiblePage(w, r, r.PathValue("name")); ok {
		writeJSON(w, http.StatusOK, s.pageJSON(p, true))
	}
}

func (s *Server) handleDeletePage(w http.ResponseWriter, r *http.Request) {
	if !s.storageReady(w) {
		return
	}
	ctx := r.Context()
	id := identityFrom(ctx)
	name := r.PathValue("name")
	unlock := s.pageLocks.lock(name)
	defer unlock()
	// An expired page not yet swept may still be deleted by its owner.
	p, err := s.st.GetPage(ctx, name)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !id.IsAdmin() && p.Owner != id.Name) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no page %q", name), "")
		return
	}
	if err != nil {
		s.internalError(w, "get page", err)
		return
	}
	sctx := context.WithoutCancel(ctx)
	err = s.removeHoldingShares(sctx, name, id.IsAdmin())
	var held []string
	if err == nil {
		held, err = s.st.HeldGenerations(sctx, name, s.now())
	}
	if err == nil {
		err = s.removePage(sctx, name, held)
	}
	if err != nil {
		var se storageFailure
		if errors.As(err, &se) {
			s.storageError(w, "page_delete", err)
		} else {
			s.internalError(w, "delete page", err)
		}
		return
	}
	s.mPagesRemoved.Inc("deleted")
	s.log.Info("page deleted", "page", name, "by", id.Name)
	w.WriteHeader(http.StatusNoContent)
}

type storageFailure struct{ error }

func (e storageFailure) Unwrap() error { return e.error }

// removePage takes a page down: current.json first, so it stops being
// served at once, then its metadata, then its files except the generations
// in held (kept for permanent shares). Callers hold the name's lock. Files
// left behind by a failure are removed by the sweep.
func (s *Server) removePage(ctx context.Context, name string, held []string) error {
	if err := s.cfg.Pages.Delete(ctx, siteDir(name)+currentFile); err != nil {
		return storageFailure{err}
	}
	if err := s.st.DeletePage(ctx, name); err != nil {
		return err
	}
	if len(held) > 0 {
		s.deleteOtherGenerations(ctx, name, held...)
	} else if _, err := storage.DeletePrefix(ctx, s.cfg.Pages, siteDir(name)); err != nil {
		s.log.Error("delete page files; the sweep will retry", "page", name, "err", err)
	}
	return nil
}

func (s *Server) handlePinPage(w http.ResponseWriter, r *http.Request) {
	s.setPinned(w, r, true)
}

func (s *Server) handleUnpinPage(w http.ResponseWriter, r *http.Request) {
	s.setPinned(w, r, false)
}

func (s *Server) setPinned(w http.ResponseWriter, r *http.Request, pin bool) {
	if !s.storageReady(w) {
		return
	}
	ctx := r.Context()
	id := identityFrom(ctx)
	name := r.PathValue("name")
	if !id.IsAdmin() {
		p, ok := s.visiblePage(w, r, name)
		if !ok {
			return
		}
		if !pin {
			writeError(w, http.StatusForbidden, "forbidden", "only the owner can unpin a page", "")
			return
		}
		if p.Pinned() { // nothing to ask for
			writeJSON(w, http.StatusOK, s.pageJSON(p, true))
			return
		}
		cmd := "ap page pin " + p.Name // page names are shell-safe by construction
		expires := "never"
		if p.ExpiresAt != nil {
			expires = rfc3339(*p.ExpiresAt)
		}
		notified := s.notifyOwner(ctx, id.Name, cmd,
			fmt.Sprintf("Pin requested by %s", id.Name),
			fmt.Sprintf("%s wants page %q kept past its expiry (%s). Only you can pin pages.\n\nTo pin it, run:\n\n%s",
				id.Name, p.Name, expires, cmd))
		msg := fmt.Sprintf("only the owner can pin pages; page %q expires at %s. Ask the owner to run the owner_command; ", p.Name, expires)
		if notified {
			msg += "the owner has been notified."
		} else {
			msg += "the gateway could not notify the owner, so pass the command on yourself."
		}
		s.mGrantRequired.Inc()
		writeOwnerCommandError(w, http.StatusForbidden, "grant_required", msg, cmd, notified)
		return
	}

	unlock := s.pageLocks.lock(name)
	defer unlock()
	p, ok := s.visiblePage(w, r, name)
	if !ok {
		return
	}
	updated := p
	if pin {
		updated.ExpiresAt = nil
	} else if p.Pinned() {
		exp := s.now().AddDate(0, 0, p.TTLDays)
		updated.ExpiresAt = &exp
	}
	if err := s.setPageExpiry(context.WithoutCancel(ctx), p, updated); err != nil {
		var se storageFailure
		if errors.As(err, &se) {
			s.storageError(w, "page_pin", err)
		} else {
			s.internalError(w, "set page expiry", err)
		}
		return
	}
	s.log.Info("page pin changed", "page", name, "pinned", pin, "by", id.Name)
	writeJSON(w, http.StatusOK, s.pageJSON(updated, true))
}

// setPageExpiry changes p's expiry to updated's in SQLite and current.json.
// The caller holds the page's lock.
func (s *Server) setPageExpiry(ctx context.Context, p, updated store.Page) error {
	if err := s.st.SetPageExpiry(ctx, p.Name, updated.ExpiresAt); err != nil {
		return err
	}
	if err := s.writeCurrent(ctx, updated); err != nil {
		if rerr := s.st.SetPageExpiry(ctx, p.Name, p.ExpiresAt); rerr != nil {
			s.log.Error("restore page expiry", "page", p.Name, "err", rerr)
		}
		return storageFailure{err}
	}
	return nil
}

// ---- sweep ----

// SweepPages deletes expired pages, then removes files no live page
// references: generations left by failed publishes or deletes, and sites
// with no metadata. It returns how many expired pages it deleted.
func (s *Server) SweepPages(ctx context.Context) int {
	if s.cfg.Pages == nil {
		return 0
	}
	// Before expired pages go: their rows are how a permanent share left
	// behind by a republish is found.
	s.sweepHeldShares(ctx)
	expired, err := s.st.ExpiredPages(ctx, s.now())
	if err != nil {
		s.mSweepErrors.Inc()
		s.log.Error("sweep: list expired pages", "err", err)
		return 0
	}
	n := 0
	for _, p := range expired {
		if ctx.Err() != nil {
			return n
		}
		unlock, ok := s.pageLocks.tryLock(p.Name)
		if !ok {
			continue // being published or deleted right now
		}
		// Re-check under the lock: it may have been republished or pinned.
		held, herr := s.st.HeldGenerations(ctx, p.Name, s.now())
		if herr != nil {
			s.mSweepErrors.Inc()
			s.log.Error("sweep: list held generations", "page", p.Name, "err", herr)
		} else if cur, err := s.st.GetPage(ctx, p.Name); err == nil && cur.Expired(s.now()) {
			if err := s.removePage(ctx, p.Name, held); err != nil {
				s.mSweepErrors.Inc()
				s.log.Error("sweep: delete expired page", "page", p.Name, "err", err)
			} else {
				n++
				s.mPagesRemoved.Inc("expired")
				s.log.Info("page expired", "page", p.Name, "owner", p.Owner)
			}
		}
		unlock()
	}
	s.sweepShares(ctx)
	s.sweepOrphans(ctx)
	return n
}

func (s *Server) sweepOrphans(ctx context.Context) {
	_, dirs, err := s.cfg.Pages.List(ctx, sitesPrefix, "/")
	if err != nil {
		s.mSweepErrors.Inc()
		s.log.Error("sweep: list sites", "err", err)
		return
	}
	for _, d := range dirs {
		if ctx.Err() != nil {
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(d, sitesPrefix), "/")
		unlock, ok := s.pageLocks.tryLock(name)
		if !ok {
			continue
		}
		held, herr := s.st.HeldGenerations(ctx, name, s.now())
		p, err := s.st.GetPage(ctx, name)
		switch {
		case herr != nil:
			s.mSweepErrors.Inc()
			s.log.Error("sweep: list held generations", "page", name, "err", herr)
		case errors.Is(err, store.ErrNotFound) && len(held) > 0:
			// Only permanent shares need this site now.
			if err := s.cfg.Pages.Delete(ctx, d+currentFile); err != nil {
				s.mSweepErrors.Inc()
				s.log.Error("sweep: delete orphaned current.json", "page", name, "err", err)
			} else {
				s.deleteOtherGenerations(ctx, name, held...)
			}
		case errors.Is(err, store.ErrNotFound):
			if _, err := storage.DeletePrefix(ctx, s.cfg.Pages, d); err != nil {
				s.mSweepErrors.Inc()
				s.log.Error("sweep: delete orphaned site", "page", name, "err", err)
			} else {
				s.log.Info("sweep: deleted orphaned site files", "page", name)
			}
		case err != nil:
			s.mSweepErrors.Inc()
			s.log.Error("sweep: get page", "page", name, "err", err)
		default:
			// Keep the generation the metadata names and, should a crash
			// have left them disagreeing, the one current.json serves.
			keep := append([]string{p.Generation}, held...)
			if doc, err := s.readCurrent(ctx, name); err == nil {
				keep = append(keep, doc.Generation)
			} else if !errors.Is(err, storage.ErrNotFound) {
				s.mSweepErrors.Inc()
				s.log.Error("sweep: read current.json", "page", name, "err", err)
				unlock()
				continue
			}
			s.deleteOtherGenerations(ctx, name, keep...)
		}
		unlock()
	}
}

// RunSweeper deletes expired pages and old inbox conversations every
// interval until ctx is done.
func (s *Server) RunSweeper(ctx context.Context) {
	t := time.NewTicker(s.cfg.SweepInterval)
	defer t.Stop()
	for {
		s.SweepPages(ctx)
		s.SweepInbox(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---- per-name locks ----

type keyedLocks struct {
	mu sync.Mutex
	m  map[string]*keyedLock
}

type keyedLock struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedLocks) acquire(name string) *keyedLock {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[string]*keyedLock{}
	}
	l := k.m[name]
	if l == nil {
		l = &keyedLock{}
		k.m[name] = l
	}
	l.refs++
	return l
}

func (k *keyedLocks) release(name string, l *keyedLock) {
	k.mu.Lock()
	defer k.mu.Unlock()
	l.refs--
	if l.refs == 0 {
		delete(k.m, name)
	}
}

func (k *keyedLocks) lock(name string) func() {
	l := k.acquire(name)
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.release(name, l)
	}
}

// tryLockFor is tryLock, retried until d has passed.
func (k *keyedLocks) tryLockFor(name string, d time.Duration) (func(), bool) {
	for end := time.Now().Add(d); ; time.Sleep(20 * time.Millisecond) {
		if unlock, ok := k.tryLock(name); ok || time.Now().After(end) {
			return unlock, ok
		}
	}
}

func (k *keyedLocks) tryLock(name string) (func(), bool) {
	l := k.acquire(name)
	if !l.mu.TryLock() {
		k.release(name, l)
		return nil, false
	}
	return func() {
		l.mu.Unlock()
		k.release(name, l)
	}, true
}
