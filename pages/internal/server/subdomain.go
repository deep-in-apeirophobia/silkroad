package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

var domainName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// ParseDomains parses a comma-separated list of lowercase domains.
func ParseDomains(v string) ([]string, error) {
	var out []string
	for d := range strings.SplitSeq(v, ",") {
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		if len(d) > 253 || !domainName.MatchString(d) {
			return nil, fmt.Errorf("%q must be a lowercase domain such as shares.example.com", d)
		}
		out = append(out, d)
	}
	return out, nil
}

// subdomainOf reports whether host is under a wildcard domain, and which
// label or labels it puts in front. The result may not be a valid slug.
func (s *Server) subdomainOf(host string) (string, bool) {
	if len(s.wildcard) == 0 {
		return "", false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, d := range s.wildcard {
		if slug, ok := strings.CutSuffix(host, "."+d); ok {
			return slug, true
		}
	}
	return "", false
}

// userLabel is a Telegram user id or the last part of a did:plc.
var userLabel = regexp.MustCompile(`^([1-9][0-9]{0,18}|[a-z2-7]{24})$`)

// validHostSlug reports whether a host may name a share: <slug>, or
// <app>.<user label> for a user's share. Hosts come from anyone and become a
// bucket key, so nothing else gets that far.
func validHostSlug(v string) bool {
	app, label, dotted := strings.Cut(v, ".")
	return validName(app) && (!dotted || userLabel.MatchString(label))
}

// appName is a readable name that stands in for a user label. What looks like a
// label is one.
var appName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// hostSlug returns the slug that a host names: with <app>.<name>, the one of
// the user who has that name. "" if it names none.
func (s *Server) hostSlug(ctx context.Context, v string) (string, error) {
	if validHostSlug(v) {
		return v, nil
	}
	app, name, _ := strings.Cut(v, ".")
	if !validName(app) || !appName.MatchString(name) {
		return "", nil
	}
	person, _, err := s.shares.get(ctx, "people/"+name+".json")
	if err != nil || person == nil || !userLabel.MatchString(person.User) {
		return "", err
	}
	return app + "." + person.User, nil
}

// serveSubdomain serves a subdomain share: the page is the root of a host of
// its own, so it may register service workers and be installed.
func (s *Server) serveSubdomain(w http.ResponseWriter, r *http.Request, host string) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/")
	slug, err := s.hostSlug(r.Context(), host)
	if !ok || err != nil || slug == "" {
		s.plainError(w, http.StatusNotFound)
		return
	}
	v, _, err := s.shares.get(r.Context(), "slugs/"+slug+".json")
	if err != nil { // not proof that the share is gone: leave its worker alone
		s.plainError(w, http.StatusNotFound)
		return
	}
	if v == nil || !v.Subdomain || !validName(v.Page) || v.expired(s.now()) {
		if isWorkerScript(r) {
			serveRetiredWorker(w, r)
			return
		}
		s.plainError(w, http.StatusNotFound)
		return
	}
	w.Header().Del("X-Robots-Tag") // public by choice, like a slug link
	s.servePage(w, r, v.Page, rest, true, v)
}

// isWorkerScript reports whether the browser is registering or updating a
// service worker. It checks for updates past the installed worker, so this
// request arrives even from an app that otherwise runs offline.
func isWorkerScript(r *http.Request) bool { return r.Header.Get("Service-Worker") == "script" }

// retiredWorker replaces an installed worker whose share is gone, or which the
// page now at this host does not have. Otherwise the browser would keep the
// old one, and it could serve the page from its cache for good. The page's
// other storage is left alone.
const retiredWorker = `self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (event) => event.waitUntil((async () => {
  for (const key of await caches.keys()) await caches.delete(key);
  await self.registration.unregister();
  for (const client of await self.clients.matchAll({ type: "window" })) client.navigate(client.url);
})()));
`

func serveRetiredWorker(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", contentType("sw.js"))
	h.Set("Content-Length", strconv.Itoa(len(retiredWorker)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Robots-Tag", "noindex")
	if r.Method != http.MethodHead {
		io.WriteString(w, retiredWorker)
	}
}
