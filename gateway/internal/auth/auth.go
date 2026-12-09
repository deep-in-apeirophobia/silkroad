// Package auth resolves a bearer token to an identity: either an `ap_` API
// key (stored as a SHA-256 hash) or a Kubernetes ServiceAccount token
// verified through TokenReview.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-platform/gateway/internal/store"
)

// Audience every ServiceAccount token must be issued for.
const Audience = "agent-platform-gateway"

// KeyPrefix marks gateway API keys.
const KeyPrefix = "ap_"

// Identity kinds.
const (
	KindAgent = "agent"
	KindAdmin = "admin"
	KindCI    = "ci"
	// KindViewer may call every GET (and HEAD) endpoint and see what admin
	// sees, and nothing else (docs/deploy-api.md, "Viewer identities").
	KindViewer = "viewer"
)

// BootstrapAdminName is the identity behind AP_ADMIN_KEY_HASH.
const BootstrapAdminName = "admin"

// ErrUnauthenticated means the token is missing, malformed, unknown or
// rejected. Callers answer 401.
var ErrUnauthenticated = errors.New("unauthenticated")

type Identity struct {
	Name string
	Kind string
}

func (i Identity) IsAdmin() bool { return i.Kind == KindAdmin }

// IsViewer reports a read-only identity.
func (i Identity) IsViewer() bool { return i.Kind == KindViewer }

// CanReadAll reports whether the identity sees everything on reads:
// admin and viewer. Only admin may write beyond its own resources.
func (i Identity) CanReadAll() bool { return i.Kind == KindAdmin || i.Kind == KindViewer }

// ValidKind reports whether kind may be assigned to an API-key identity.
func ValidKind(kind string) bool {
	return kind == KindAgent || kind == KindAdmin || kind == KindCI || kind == KindViewer
}

// NewKey returns a fresh API key: "ap_" followed by 32 random bytes in hex.
func NewKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return KeyPrefix + hex.EncodeToString(b), nil
}

// HashKey returns the stored form of an API key: lowercase hex SHA-256 of
// the full key string, including the "ap_" prefix. Keys carry 256 bits of
// randomness, so a fast hash is enough.
func HashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// ServiceAccount is a TokenReview result.
type ServiceAccount struct {
	Namespace string
	Name      string
}

// TokenReviewer verifies a Kubernetes ServiceAccount token for Audience.
// It returns ErrUnauthenticated when the API server rejects the token and
// any other error when the review itself failed.
type TokenReviewer interface {
	Review(ctx context.Context, token string) (ServiceAccount, error)
}

// Authenticator turns bearer tokens into identities.
type Authenticator struct {
	store         *store.Store
	bootstrapHash string        // hex SHA-256; empty disables the bootstrap admin
	reviewer      TokenReviewer // nil disables ServiceAccount auth
	viewers       map[string]bool
	now           func() time.Time

	mu    sync.Mutex
	cache map[string]cachedSA // by token hash
}

type cachedSA struct {
	id      Identity
	expires time.Time
}

// saCacheTTL bounds how long a successful TokenReview is reused. Short, so
// a deleted ServiceAccount stops working quickly.
const saCacheTTL = time.Minute

func NewAuthenticator(st *store.Store, bootstrapHash string, reviewer TokenReviewer) *Authenticator {
	return &Authenticator{
		store:         st,
		bootstrapHash: strings.ToLower(strings.TrimSpace(bootstrapHash)),
		reviewer:      reviewer,
		now:           time.Now,
		cache:         map[string]cachedSA{},
	}
}

// SetViewers makes the named identities viewers (AP_VIEWER_IDENTITIES),
// whatever kind they would otherwise have. The bootstrap admin cannot be
// made a viewer. Call it before serving.
func (a *Authenticator) SetViewers(names []string) {
	a.viewers = map[string]bool{}
	for _, n := range names {
		if n != "" && n != BootstrapAdminName {
			a.viewers[n] = true
		}
	}
}

// Viewers returns the names configured with SetViewers, sorted.
func (a *Authenticator) Viewers() []string {
	out := make([]string, 0, len(a.viewers))
	for n := range a.viewers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// BootstrapEnabled reports whether AP_ADMIN_KEY_HASH is set.
func (a *Authenticator) BootstrapEnabled() bool { return a.bootstrapHash != "" }

// SAEnabled reports whether ServiceAccount tokens are accepted.
func (a *Authenticator) SAEnabled() bool { return a.reviewer != nil }

// Authenticate resolves token. Errors other than ErrUnauthenticated are
// internal failures (database or TokenReview unavailable).
func (a *Authenticator) Authenticate(ctx context.Context, token string) (Identity, error) {
	id, err := a.authenticate(ctx, token)
	if err == nil && a.viewers[id.Name] {
		id.Kind = KindViewer
	}
	return id, err
}

func (a *Authenticator) authenticate(ctx context.Context, token string) (Identity, error) {
	if token == "" {
		return Identity{}, ErrUnauthenticated
	}
	if strings.HasPrefix(token, KeyPrefix) {
		return a.apiKey(ctx, token)
	}
	if a.reviewer == nil {
		return Identity{}, ErrUnauthenticated
	}
	return a.serviceAccount(ctx, token)
}

func (a *Authenticator) apiKey(ctx context.Context, key string) (Identity, error) {
	h := HashKey(key)
	if a.bootstrapHash != "" && subtle.ConstantTimeCompare([]byte(h), []byte(a.bootstrapHash)) == 1 {
		return Identity{Name: BootstrapAdminName, Kind: KindAdmin}, nil
	}
	id, err := a.store.IdentityByKeyHash(ctx, h)
	if errors.Is(err, store.ErrNotFound) {
		return Identity{}, ErrUnauthenticated
	}
	if err != nil {
		return Identity{}, err
	}
	return Identity{Name: id.Name, Kind: id.Kind}, nil
}

func (a *Authenticator) serviceAccount(ctx context.Context, token string) (Identity, error) {
	key := HashKey(token)
	now := a.now()
	a.mu.Lock()
	if c, ok := a.cache[key]; ok {
		if now.Before(c.expires) {
			a.mu.Unlock()
			return c.id, nil
		}
		delete(a.cache, key)
	}
	a.mu.Unlock()

	sa, err := a.reviewer.Review(ctx, token)
	if err != nil {
		return Identity{}, err
	}
	if sa.Namespace == "" || sa.Name == "" {
		return Identity{}, ErrUnauthenticated
	}
	id := Identity{Name: "sa:" + sa.Namespace + ":" + sa.Name, Kind: KindAgent}

	a.mu.Lock()
	if len(a.cache) > 10000 { // crude bound; tokens are few in practice
		a.cache = map[string]cachedSA{}
	}
	a.cache[key] = cachedSA{id: id, expires: now.Add(saCacheTTL)}
	a.mu.Unlock()
	return id, nil
}
