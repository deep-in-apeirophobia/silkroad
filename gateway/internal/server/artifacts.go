package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/storage"
)

// Artifacts live at <identity>/<key> in the artifacts bucket. Identity
// names never contain '/', so one namespace can't reach into another. The
// bucket is the only record: no metadata is kept in SQLite.

// DefaultArtifactMaxBytes is the default AP_ARTIFACT_MAX_BYTES (1 GiB).
const DefaultArtifactMaxBytes = 1 << 30

const maxArtifactKeyBytes = 512

var artifactSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func validArtifactKey(key string) bool {
	if len(key) < 1 || len(key) > maxArtifactKeyBytes {
		return false
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "." || seg == ".." || !artifactSegment.MatchString(seg) {
			return false
		}
	}
	return true
}

const artifactKeyRule = "key must be 1-512 bytes of segments of A-Z, a-z, 0-9, '.', '_' or '-' joined by '/', " +
	"with no empty, '.' or '..' segment"

// artifactNamespace resolves whose artifacts the request acts on: the
// caller's own, or with ?identity= another's: admin for any call, viewer
// for reads.
func (s *Server) artifactNamespace(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := identityFrom(r.Context())
	other := r.URL.Query().Get("identity")
	if other == "" || other == id.Name {
		return id.Name, true
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if !id.IsAdmin() && !(read && id.IsViewer()) {
		writeError(w, http.StatusForbidden, "forbidden", "only the owner's admin key may act on another identity's artifacts", "")
		return "", false
	}
	if !identityName.MatchString(other) && !saName.MatchString(other) && other != auth.BootstrapAdminName {
		writeError(w, http.StatusBadRequest, "invalid_request", "identity must be an identity name or sa:<namespace>:<serviceaccount>", "")
		return "", false
	}
	return other, true
}

// artifactTarget validates storage, namespace and key.
func (s *Server) artifactTarget(w http.ResponseWriter, r *http.Request, op string) (key, object string, ok bool) {
	if !s.storageReady(w) {
		return "", "", false
	}
	ns, ok := s.artifactNamespace(w, r)
	if !ok {
		return "", "", false
	}
	key = r.PathValue("key")
	if !validArtifactKey(key) {
		s.mArtifactOps.Inc(op, "invalid")
		writeError(w, http.StatusBadRequest, "invalid_request", artifactKeyRule, "")
		return "", "", false
	}
	return key, ns + "/" + key, true
}

// hashingReader counts and hashes what passes through it and fails with
// errTooLarge past max bytes. It remembers the first read error so a
// failed upload can be blamed on the client rather than on storage.
type hashingReader struct {
	r   io.Reader
	h   hash.Hash
	n   int64
	max int64
	err error
}

func (h *hashingReader) Read(p []byte) (int, error) {
	if h.err != nil {
		return 0, h.err
	}
	if int64(len(p)) > h.max-h.n+1 {
		p = p[:h.max-h.n+1]
	}
	n, err := h.r.Read(p)
	h.n += int64(n)
	if h.n > h.max {
		h.err = errTooLarge
		return 0, h.err
	}
	h.h.Write(p[:n])
	if err != nil && err != io.EOF {
		h.err = err
	}
	return n, err
}

func (s *Server) handlePutArtifact(w http.ResponseWriter, r *http.Request) {
	key, object, ok := s.artifactTarget(w, r, "put")
	if !ok {
		return
	}
	max := s.cfg.ArtifactMaxBytes
	if r.ContentLength > max {
		s.mArtifactOps.Inc("put", "too_large")
		writeTooLarge(w, fmt.Sprintf("artifacts are limited to %d bytes", max))
		return
	}
	extendDeadlines(w)
	body := &hashingReader{r: r.Body, h: sha256.New(), max: max}
	// r.ContentLength is -1 for a chunked body; storage then uploads in
	// parts, so memory use stays bounded either way.
	err := s.cfg.Artifacts.Put(r.Context(), object, body, r.ContentLength)
	if err == nil && r.ContentLength >= 0 && body.n != r.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		switch {
		case errors.Is(body.err, errTooLarge):
			s.mArtifactOps.Inc("put", "too_large")
			writeTooLarge(w, fmt.Sprintf("artifacts are limited to %d bytes", max))
		case body.err != nil || r.Context().Err() != nil:
			s.mArtifactOps.Inc("put", "invalid")
			writeError(w, http.StatusBadRequest, "invalid_request", "could not read the request body", "")
		default:
			s.mArtifactOps.Inc("put", "error")
			s.storageError(w, "artifact_put", err)
		}
		return
	}
	s.mArtifactOps.Inc("put", "ok")
	s.mArtifactBytes.Add(float64(body.n), "in")
	s.log.Info("artifact stored", "object", object, "bytes", body.n, "by", identityFrom(r.Context()).Name)
	writeJSON(w, http.StatusOK, map[string]any{
		"key":        key,
		"bytes":      body.n,
		"sha256":     hex.EncodeToString(body.h.Sum(nil)),
		"updated_at": rfc3339(s.now()),
	})
}

func (s *Server) artifactNotFound(w http.ResponseWriter, op, key string) {
	s.mArtifactOps.Inc(op, "not_found")
	writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no artifact %q", key), "")
}

func setObjectHeaders(w http.ResponseWriter, o storage.Object) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if o.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(o.Size, 10))
	}
	if !o.LastModified.IsZero() {
		w.Header().Set("Last-Modified", o.LastModified.UTC().Format(http.TimeFormat))
	}
}

func (s *Server) handleGetArtifact(w http.ResponseWriter, r *http.Request) {
	key, object, ok := s.artifactTarget(w, r, "get")
	if !ok {
		return
	}
	rc, o, err := s.cfg.Artifacts.Get(r.Context(), object)
	if errors.Is(err, storage.ErrNotFound) {
		s.artifactNotFound(w, "get", key)
		return
	}
	if err != nil {
		s.mArtifactOps.Inc("get", "error")
		s.storageError(w, "artifact_get", err)
		return
	}
	defer rc.Close()
	extendDeadlines(w)
	setObjectHeaders(w, o)
	w.WriteHeader(http.StatusOK)
	n, err := io.Copy(w, rc)
	s.mArtifactBytes.Add(float64(n), "out")
	if err != nil {
		s.mArtifactOps.Inc("get", "error")
		s.log.Warn("artifact download interrupted", "object", object, "sent", n, "err", err)
		return
	}
	s.mArtifactOps.Inc("get", "ok")
}

func (s *Server) handleHeadArtifact(w http.ResponseWriter, r *http.Request) {
	key, object, ok := s.artifactTarget(w, r, "head")
	if !ok {
		return
	}
	o, err := s.cfg.Artifacts.Head(r.Context(), object)
	if errors.Is(err, storage.ErrNotFound) {
		s.artifactNotFound(w, "head", key)
		return
	}
	if err != nil {
		s.mArtifactOps.Inc("head", "error")
		s.storageError(w, "artifact_head", err)
		return
	}
	s.mArtifactOps.Inc("head", "ok")
	setObjectHeaders(w, o)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleDeleteArtifact(w http.ResponseWriter, r *http.Request) {
	key, object, ok := s.artifactTarget(w, r, "delete")
	if !ok {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	_, err := s.cfg.Artifacts.Head(ctx, object)
	if errors.Is(err, storage.ErrNotFound) {
		s.artifactNotFound(w, "delete", key)
		return
	}
	if err == nil {
		err = s.cfg.Artifacts.Delete(ctx, object)
	}
	if err != nil {
		s.mArtifactOps.Inc("delete", "error")
		s.storageError(w, "artifact_delete", err)
		return
	}
	s.mArtifactOps.Inc("delete", "ok")
	s.log.Info("artifact deleted", "object", object, "by", identityFrom(r.Context()).Name)
	w.WriteHeader(http.StatusNoContent)
}

type artifactView struct {
	Key       string `json:"key"`
	Bytes     int64  `json:"bytes"`
	UpdatedAt string `json:"updated_at"`
}

func (s *Server) handleListArtifacts(w http.ResponseWriter, r *http.Request) {
	if !s.storageReady(w) {
		return
	}
	ns, ok := s.artifactNamespace(w, r)
	if !ok {
		return
	}
	prefix := r.URL.Query().Get("prefix")
	if len(prefix) > maxArtifactKeyBytes {
		s.mArtifactOps.Inc("list", "invalid")
		writeError(w, http.StatusBadRequest, "invalid_request", "prefix is too long", "")
		return
	}
	base := ns + "/"
	objs, _, err := s.cfg.Artifacts.List(r.Context(), base+prefix, "")
	if err != nil {
		s.mArtifactOps.Inc("list", "error")
		s.storageError(w, "artifact_list", err)
		return
	}
	views := make([]artifactView, 0, len(objs))
	for _, o := range objs {
		views = append(views, artifactView{
			Key:       strings.TrimPrefix(o.Key, base),
			Bytes:     o.Size,
			UpdatedAt: rfc3339(o.LastModified),
		})
	}
	s.mArtifactOps.Inc("list", "ok")
	writeJSON(w, http.StatusOK, map[string]any{"artifacts": views})
}
