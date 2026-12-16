package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"agent-platform/pages/internal/s3"
)

var publicHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)

// ParseAppHosts reads "host=slug,host=slug". A host may appear once, and so
// may a slug: an app's origin is its identity in the browser.
func ParseAppHosts(v string) (map[string]string, error) {
	hosts, slugs := map[string]string{}, map[string]bool{}
	for entry := range strings.SplitSeq(v, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		host, slug, _ := strings.Cut(entry, "=")
		if !publicHost.MatchString(host) || !validName(slug) {
			return nil, fmt.Errorf("app host %q must be host=slug", entry)
		}
		if hosts[host] != "" || slugs[slug] {
			return nil, fmt.Errorf("app host %q repeats a host or slug", entry)
		}
		hosts[host], slugs[slug] = slug, true
	}
	return hosts, nil
}

// handleRobots allows crawling and points at this host's sitemap. Token
// links are still kept out of indexes by X-Robots-Tag: noindex.
func (s *Server) handleRobots(w http.ResponseWriter, r *http.Request) {
	body := "User-agent: *\nAllow: /\n"
	if host := strings.ToLower(r.Host); publicHost.MatchString(host) {
		body += "Sitemap: https://" + host + "/sitemap.xml\n"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method != http.MethodHead {
		io.WriteString(w, body)
	}
}

// handleSitemap serves the gateway's sitemap of live slug shares.
func (s *Server) handleSitemap(w http.ResponseWriter, r *http.Request) {
	const key = "sitemap.xml"
	obj, err := s.fetch(r, key)
	if err != nil {
		if !errors.Is(err, s3.ErrNotFound) && r.Context().Err() == nil {
			s.log.Error("s3 read failed", "key", key, "err", err)
		}
		s.plainError(w, http.StatusNotFound)
		return
	}
	s.writeObject(w, r, key, key, obj)
}

var tokenPattern = regexp.MustCompile(`^[0-9a-f]{32}\.[1-9][0-9]{0,18}\.[0-9a-f]{64}$`)

// No bucket lookup until the token authenticates and is still in date.
func verifyToken(token, key string, now time.Time) (string, int64, bool) {
	if len(key) < 32 || !tokenPattern.MatchString(token) {
		return "", 0, false
	}
	payload := token[:len(token)-65]
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(payload))
	sig, _ := hex.DecodeString(token[len(payload)+1:])
	if !hmac.Equal(mac.Sum(nil), sig) {
		return "", 0, false
	}
	id, exp, _ := strings.Cut(payload, ".")
	expires, err := strconv.ParseInt(exp, 10, 64)
	return id, expires, err == nil && now.Unix() < expires
}

// resolveShare finds the share named by the first path segment: a signed
// token, or a slug the owner chose. Slugs are page-name shaped and tokens
// always contain dots, so one segment is never both.
func (s *Server) resolveShare(ctx context.Context, segment string) *current {
	if validName(segment) {
		// A slug record's expires_at may be null: a permanent share.
		v, _, err := s.shares.get(ctx, "slugs/"+segment+".json")
		if err != nil || v == nil || !validName(v.Page) || v.expired(s.now()) {
			return nil
		}
		return v
	}
	id, expires, ok := verifyToken(segment, s.shareKey, s.now())
	if !ok {
		return nil
	}
	v, _, err := s.shares.get(ctx, "shares/"+id+".json")
	if err != nil || v == nil || !validName(v.Page) || v.ExpiresAt == nil || v.ExpiresAt.Unix() != expires || v.expired(s.now()) {
		return nil
	}
	if v.HoldsGeneration { // never set on token records; don't trust it there
		c := *v
		c.HoldsGeneration = false
		v = &c
	}
	return v
}
