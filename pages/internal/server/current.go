package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"agent-platform/pages/internal/s3"
)

// current is a generation pointer, either current.json or a share record.
type current struct {
	Page       string     `json:"page"` // required for shares
	Generation string     `json:"generation"`
	ExpiresAt  *time.Time `json:"expires_at"` // nil: pinned
	// HoldsGeneration (slug share records only): serve Generation as long
	// as the record lives, whatever current.json says. The gateway keeps
	// its files and removes the record when the page is deleted.
	HoldsGeneration bool `json:"holds_generation"`
	// Subdomain (slug share records only): served at the root of
	// <slug>.<wildcard domain>, and not as a path on the share host.
	Subdomain bool `json:"subdomain"`
	// Download (share records only): visitors may fetch the page as a zip.
	Download bool `json:"download"`
	// User (people/<name>.json only) is the user label that the name is for.
	User string `json:"user"`

	key string // the object this was read from
}

func (c *current) expired(now time.Time) bool {
	return c.ExpiresAt != nil && !now.Before(*c.ExpiresAt)
}

// errBadCurrent means current.json exists but cannot be used.
var errBadCurrent = errors.New("invalid current.json")

const maxCurrentBytes = 64 << 10

// cacheEntry is one name's current.json lookup. While ready is open the
// fetch is in flight and other requests wait on it instead of fetching too.
type cacheEntry struct {
	ready   chan struct{}
	cur     *current // nil with err == nil: no such page
	err     error
	fetched time.Time
}

// currentCache caches current.json per page name for at most ttl. Missing
// pages are cached too, so a burst of requests for an unknown name costs one
// S3 call. Errors are not cached. The map is bounded: names come from
// requests, so a scan of random valid names must not grow it without limit.
type currentCache struct {
	key        func(string) string
	store      Store
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
	onLookup   func(result string)

	mu      sync.Mutex
	entries map[string]*cacheEntry
}

// get returns the page's current.json (nil if there is no such page) and
// whether it was fetched for this call rather than taken from the cache.
func (c *currentCache) get(ctx context.Context, name string) (cur *current, fresh bool, err error) {
	c.mu.Lock()
	if e, ok := c.entries[name]; ok {
		select {
		case <-e.ready:
			if e.err == nil && c.now().Sub(e.fetched) < c.ttl {
				c.mu.Unlock()
				c.onLookup("hit")
				return e.cur, false, nil
			}
		default:
			c.mu.Unlock()
			c.onLookup("wait")
			select {
			case <-e.ready:
				return e.cur, true, e.err
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
	}
	e := &cacheEntry{ready: make(chan struct{})}
	if len(c.entries) >= c.maxEntries {
		c.sweepLocked()
	}
	cached := len(c.entries) < c.maxEntries
	if cached {
		c.entries[name] = e
	}
	c.mu.Unlock()
	c.onLookup("miss")

	// Others may be waiting on this fetch, so it must not die with this
	// request's context.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	e.cur, e.err = c.fetch(fctx, name)
	cancel()
	e.fetched = c.now()
	close(e.ready)
	if e.err != nil && cached {
		c.mu.Lock()
		if c.entries[name] == e {
			delete(c.entries, name)
		}
		c.mu.Unlock()
	}
	return e.cur, true, e.err
}

// invalidate drops name's entry if it still holds generation gen, so the
// next get fetches current.json again.
func (c *currentCache) invalidate(name, gen string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[name]
	if !ok {
		return
	}
	select {
	case <-e.ready:
		if e.cur == nil || e.cur.Generation == gen {
			delete(c.entries, name)
		}
	default:
	}
}

// sweepLocked removes stale entries. c.mu must be held.
func (c *currentCache) sweepLocked() {
	now := c.now()
	for name, e := range c.entries {
		select {
		case <-e.ready:
			if now.Sub(e.fetched) >= c.ttl {
				delete(c.entries, name)
			}
		default:
		}
	}
}

func (c *currentCache) fetch(ctx context.Context, name string) (*current, error) {
	key := c.key(name)
	obj, err := c.store.Get(ctx, key, s3.GetOptions{})
	if errors.Is(err, s3.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer obj.Body.Close()
	data, err := io.ReadAll(io.LimitReader(obj.Body, maxCurrentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	if len(data) > maxCurrentBytes {
		return nil, fmt.Errorf("%w: %s is over %d bytes", errBadCurrent, key, maxCurrentBytes)
	}
	var cur current
	if err := json.Unmarshal(data, &cur); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", errBadCurrent, key, err)
	}
	if !validGeneration(cur.Generation) {
		return nil, fmt.Errorf("%w: %s: unusable generation %q", errBadCurrent, key, cur.Generation)
	}
	cur.key = key
	return &cur, nil
}
