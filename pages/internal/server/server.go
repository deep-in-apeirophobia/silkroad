// Package server serves published pages from the pages bucket, as specified
// in the "Pages server" section of docs/pages-api.md.
package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime/metrics"
	"strconv"
	"strings"
	"time"

	pmetrics "agent-platform/pages/internal/metrics"
	"agent-platform/pages/internal/s3"
)

// Store is read access to the pages bucket. *s3.Client implements it; tests
// use an in-memory fake. Get and Head return s3.ErrNotFound for a missing key.
type Store interface {
	Get(ctx context.Context, key string, opt s3.GetOptions) (*s3.Object, error)
	Head(ctx context.Context, key string) (*s3.Object, error)
	List(ctx context.Context, prefix string) ([]s3.ListedObject, error)
}

// Config wires the server's dependencies.
type Config struct {
	Public   bool
	ShareKey string
	// WildcardDomains are the parents of subdomain shares, which are served
	// at <slug>.<domain>. Public mode only.
	WildcardDomains []string
	Store           Store
	Logger          *slog.Logger
	// CacheTTL bounds how long current.json is cached. The contract caps it
	// at 5 seconds, which is the default.
	CacheTTL time.Duration
	// MaxCacheEntries bounds the current.json cache. Default 4096.
	MaxCacheEntries int
	// Now is overridable for tests.
	Now func() time.Time
}

type Server struct {
	store    Store
	log      *slog.Logger
	now      func() time.Time
	cache    *currentCache
	shares   *currentCache // share records by bucket key; non-nil only on the public listener
	shareKey string
	wildcard []string      // see Config.WildcardDomains
	zips     chan struct{} // one slot per zip download in progress

	metrics  *pmetrics.Registry
	mHTTP    *pmetrics.CounterVec
	mBytes   *pmetrics.CounterVec
	mS3      *pmetrics.CounterVec
	mCurrent *pmetrics.CounterVec
}

const maxCacheTTL = 5 * time.Second

func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.CacheTTL <= 0 || cfg.CacheTTL > maxCacheTTL {
		cfg.CacheTTL = maxCacheTTL
	}
	if cfg.MaxCacheEntries <= 0 {
		cfg.MaxCacheEntries = 4096
	}
	s := &Server{store: cfg.Store, log: cfg.Logger, now: cfg.Now, metrics: pmetrics.NewRegistry(),
		zips: make(chan struct{}, maxZips)}
	if cfg.Public {
		s.zips = make(chan struct{}, maxPublicZips)
	}
	m := s.metrics
	s.mHTTP = m.Counter("ap_pages_http_requests_total", "HTTP requests by route and status code.", "route", "code")
	s.mBytes = m.Counter("ap_pages_response_bytes_total", "Page body bytes sent.")
	s.mS3 = m.Counter("ap_pages_s3_requests_total", "S3 requests by operation and result.", "op", "result")
	s.mCurrent = m.Counter("ap_pages_current_lookups_total", "current.json lookups: hit (cached), miss (fetched), wait (joined a fetch in flight).", "result")
	runtimeGauge(m, "ap_pages_go_memory_bytes", "Memory mapped by the Go runtime.", "/memory/classes/total:bytes")
	runtimeGauge(m, "ap_pages_go_heap_objects_bytes", "Heap memory occupied by live and unswept objects.", "/memory/classes/heap/objects:bytes")
	runtimeGauge(m, "ap_pages_go_goroutines", "Live goroutines.", "/sched/goroutines:goroutines")
	s.cache = &currentCache{
		key:        currentKey,
		store:      countingStore{s},
		ttl:        cfg.CacheTTL,
		maxEntries: cfg.MaxCacheEntries,
		now:        cfg.Now,
		onLookup:   func(r string) { s.mCurrent.Inc(r) },
		entries:    map[string]*cacheEntry{},
	}
	if cfg.Public {
		s.shareKey = cfg.ShareKey
		s.wildcard = cfg.WildcardDomains
		lookups := m.Counter("ap_pages_share_lookups_total", "Share record cache lookups.", "result")
		s.shares = &currentCache{
			key:        func(key string) string { return key }, // shares/<id>.json or slugs/<slug>.json
			store:      countingStore{s},
			ttl:        cfg.CacheTTL,
			maxEntries: cfg.MaxCacheEntries,
			now:        cfg.Now,
			onLookup:   func(r string) { lookups.Inc(r) },
			entries:    map[string]*cacheEntry{},
		}
	}
	return s
}

func runtimeGauge(m *pmetrics.Registry, name, help, metric string) {
	m.GaugeFunc(name, help, func() (float64, error) {
		sample := []metrics.Sample{{Name: metric}}
		metrics.Read(sample)
		if sample[0].Value.Kind() != metrics.KindUint64 {
			return 0, errors.New("unsupported runtime metric")
		}
		return float64(sample[0].Value.Uint64()), nil
	})
}

// countingStore wraps the store to count S3 calls by result.
type countingStore struct{ s *Server }

func (c countingStore) Get(ctx context.Context, key string, opt s3.GetOptions) (*s3.Object, error) {
	obj, err := c.s.store.Get(ctx, key, opt)
	result := s3Result(err)
	if err == nil && obj.NotModified {
		result = "not_modified"
	}
	c.s.mS3.Inc("get", result)
	return obj, err
}

func (c countingStore) Head(ctx context.Context, key string) (*s3.Object, error) {
	obj, err := c.s.store.Head(ctx, key)
	c.s.mS3.Inc("head", s3Result(err))
	return obj, err
}

func (c countingStore) List(ctx context.Context, prefix string) ([]s3.ListedObject, error) {
	objs, err := c.s.store.List(ctx, prefix)
	c.s.mS3.Inc("list", s3Result(err))
	return objs, err
}

func s3Result(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, s3.ErrNotFound):
		return "not_found"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the real writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// publicCSP keeps shared pages from registering a service worker, which
// could go on serving a page after its link expires or is revoked. It also
// blocks Web Workers. Subdomain shares go without it: each is its own origin,
// and serveSubdomain retires their workers.
const publicCSP = "worker-src 'none'"

// ServeHTTP routes without http.ServeMux on purpose: the mux cleans and
// redirects paths, and the page path rules must not depend on that.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	slug, onSubdomain := s.subdomainOf(r.Host)
	if s.shares != nil {
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Robots-Tag", "noindex")
		w.Header().Set("Cache-Control", "no-store")
		// Shared pages run in the share host's own origin, so that cookies
		// and browser storage work. The owner chose this over isolation: all
		// shared pages on a host share one origin and its storage.
		if !onSubdomain {
			w.Header().Set("Content-Security-Policy", publicCSP)
		}
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
	start := time.Now()
	route := "page"
	if !onSubdomain { // there every path is the page's own
		switch r.URL.Path {
		case "/healthz":
			route = "healthz"
		case "/metrics":
			route = "metrics"
		case "/robots.txt", "/sitemap.xml":
			if s.shares != nil { // tailnet pages are never crawled
				route = strings.TrimPrefix(r.URL.Path, "/")
			}
		}
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if s.shares == nil {
			rec.Header().Set("Allow", "GET, HEAD")
		}
		s.plainError(rec, http.StatusMethodNotAllowed)
	} else if route == "metrics" && s.shares != nil {
		s.plainError(rec, http.StatusNotFound)
	} else {
		switch route {
		case "healthz":
			s.handleHealthz(rec, r)
		case "metrics":
			s.Metrics(rec, r)
		case "robots.txt":
			s.handleRobots(rec, r)
		case "sitemap.xml":
			s.handleSitemap(rec, r)
		default:
			if onSubdomain {
				s.serveSubdomain(rec, r, slug)
			} else {
				s.handlePage(rec, r)
			}
		}
	}
	s.mHTTP.Inc(route, strconv.Itoa(rec.code))
	if route == "page" && s.shares == nil {
		p := r.URL.Path
		if len(p) > 256 {
			p = p[:256]
		}
		s.log.Info("request", "method", r.Method, "path", p, "code", rec.code,
			"duration_ms", time.Since(start).Milliseconds())
	}
}

// handleHealthz is a liveness check. It does not call S3: a Garage outage
// should show as 503s on pages, not as restarts of this pod.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, "ok\n")
}

func (s *Server) Metrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = s.metrics.Write(w)
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	name, rest, hasSlash, ok := splitRequestPath(r.URL.Path)
	var share *current
	if s.shares != nil && strings.HasPrefix(r.URL.Path, "/") {
		share = s.resolveShare(r.Context(), name)
		ok = share != nil
		if ok {
			if validName(name) {
				// A slug link is public by choice, so search engines may
				// index it. Token links and every error stay noindex.
				// The gateway lists live slugs in /sitemap.xml.
				w.Header().Del("X-Robots-Tag")
			}
			name = share.Page
		}
	}
	if !ok {
		s.plainError(w, http.StatusNotFound)
		return
	}
	s.servePage(w, r, name, rest, hasSlash, share)
}

// servePage serves the file rest of page name. share is nil on the tailnet.
func (s *Server) servePage(w http.ResponseWriter, r *http.Request, name, rest string, hasSlash bool, share *current) {
	if !hasSlash && share == nil {
		// "/<name>" -> "/<name>/". name is [a-z0-9-] so it needs no escaping
		// and the target can't be read as a scheme-relative URL.
		redirect(w, r, "/"+name+"/")
		return
	}
	if (share == nil || share.Download) && r.URL.Query().Has(zipParam) {
		s.serveZip(w, r, name, share)
		return
	}
	file, ok := filePath(rest)
	if !ok {
		s.plainError(w, http.StatusNotFound)
		return
	}

	cur, fresh := share, false
	if share == nil || !share.HoldsGeneration {
		var err error
		if cur, fresh, err = s.cache.get(r.Context(), name); err != nil {
			s.lookupFailed(w, r, name, err)
			return
		}
	}
	if cur == nil || cur.expired(s.now()) || (share != nil && (cur.Generation != share.Generation || share.expired(s.now()))) {
		s.plainError(w, http.StatusNotFound)
		return
	}
	if !hasSlash {
		redirect(w, r, r.URL.EscapedPath()+"/")
		return
	}
	key, ok := objectKey(name, cur.Generation, file)
	if !ok {
		s.plainError(w, http.StatusNotFound)
		return
	}

	obj, err := s.fetch(r, key)
	if errors.Is(err, s3.ErrNotFound) && !fresh && share == nil {
		// The page may have been republished since current.json was cached,
		// and the gateway may already have deleted the old generation. Look
		// again once before answering 404.
		s.cache.invalidate(name, cur.Generation)
		if cur2, _, err2 := s.cache.get(r.Context(), name); err2 == nil && cur2 != nil &&
			cur2.Generation != cur.Generation && !cur2.expired(s.now()) {
			if key2, ok := objectKey(name, cur2.Generation, file); ok {
				cur, key = cur2, key2
				obj, err = s.fetch(r, key)
			}
		}
	}
	if errors.Is(err, s3.ErrNotFound) {
		if !strings.HasSuffix(rest, "/") && rest != "" && s.isDir(r.Context(), name, cur.Generation, file) {
			// "/<name>/docs" where docs/index.html exists: redirect to the
			// directory so the page's relative links resolve.
			redirect(w, r, r.URL.EscapedPath()+"/")
			return
		}
		if share != nil && share.Subdomain && isWorkerScript(r) {
			serveRetiredWorker(w, r)
			return
		}
		s.plainError(w, http.StatusNotFound)
		return
	}
	if err != nil {
		if r.Context().Err() == nil {
			s.log.Error("s3 read failed", "key", key, "err", err)
		}
		s.plainError(w, http.StatusServiceUnavailable)
		return
	}
	s.writeObject(w, r, key, file, obj)
}

func (s *Server) lookupFailed(w http.ResponseWriter, r *http.Request, name string, err error) {
	if errors.Is(err, errBadCurrent) {
		s.log.Error("page has an invalid current.json", "page", name, "err", err)
		s.plainError(w, http.StatusInternalServerError)
		return
	}
	if r.Context().Err() == nil {
		s.log.Error("current.json lookup failed", "page", name, "err", err)
	}
	s.plainError(w, http.StatusServiceUnavailable)
}

// fetch GETs or HEADs key. For GET, the client's If-None-Match goes to S3
// so an unchanged file comes back as a bodyless 304.
func (s *Server) fetch(r *http.Request, key string) (*s3.Object, error) {
	st := countingStore{s}
	if r.Method == http.MethodHead {
		return st.Head(r.Context(), key)
	}
	inm := r.Header.Get("If-None-Match")
	if len(inm) > 1024 {
		inm = ""
	}
	return st.Get(r.Context(), key, s3.GetOptions{IfNoneMatch: inm})
}

// isDir reports whether file is a directory of the page, judged by whether
// it has an index.html.
func (s *Server) isDir(ctx context.Context, name, gen, file string) bool {
	key, ok := objectKey(name, gen, file+"/index.html")
	if !ok {
		return false
	}
	_, err := countingStore{s}.Head(ctx, key)
	return err == nil
}

func (s *Server) writeObject(w http.ResponseWriter, r *http.Request, key, file string, obj *s3.Object) {
	if obj.Body != nil {
		defer obj.Body.Close()
	}
	etag := entityTag(key, obj)
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("X-Content-Type-Options", "nosniff")
	if !obj.LastModified.IsZero() {
		h.Set("Last-Modified", obj.LastModified.UTC().Format(http.TimeFormat))
	}
	// S3 may ignore If-None-Match, so check it here as well.
	if obj.NotModified || etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", contentType(file))
	if obj.Size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead || obj.Body == nil {
		return
	}
	n, err := io.Copy(w, obj.Body)
	s.mBytes.Add(float64(n))
	if err != nil && r.Context().Err() == nil {
		// Headers are gone, so all we can do is cut the response short.
		s.log.Warn("streaming page file failed", "key", key, "sent", n, "err", err)
		panic(http.ErrAbortHandler)
	}
}

// entityTag is S3's ETag, which is a hash of the content. If S3 sent none,
// fall back to one derived from the key (which includes the generation),
// size and modification time.
func entityTag(key string, obj *s3.Object) string {
	if t := obj.ETag; t != "" {
		if strings.HasPrefix(t, `"`) || strings.HasPrefix(t, `W/"`) {
			return t
		}
		return `"` + t + `"`
	}
	sum := sha256.Sum256([]byte(key + "\x00" + strconv.FormatInt(obj.Size, 10) + "\x00" +
		strconv.FormatInt(obj.LastModified.UnixNano(), 10)))
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// etagMatches implements If-None-Match's weak comparison.
func etagMatches(header, etag string) bool {
	if header == "" || len(header) > 1024 {
		return false
	}
	want := strings.TrimPrefix(etag, "W/")
	for t := range strings.SplitSeq(header, ",") {
		t = strings.TrimSpace(t)
		if t == "*" || strings.TrimPrefix(t, "W/") == want {
			return true
		}
	}
	return false
}

func redirect(w http.ResponseWriter, r *http.Request, target string) {
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusMovedPermanently)
}

func (s *Server) plainError(w http.ResponseWriter, code int) {
	h := w.Header()
	if s.shares != nil {
		code = http.StatusNotFound
		h.Set("X-Robots-Tag", "noindex") // a slug request may have dropped it
	}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	io.WriteString(w, strconv.Itoa(code)+" "+strings.ToLower(http.StatusText(code))+"\n")
}
