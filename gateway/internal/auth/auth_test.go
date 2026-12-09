package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

type fakeReviewer struct {
	calls int
	sa    ServiceAccount
	err   error
}

func (f *fakeReviewer) Review(ctx context.Context, token string) (ServiceAccount, error) {
	f.calls++
	return f.sa, f.err
}

func TestAPIKeys(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	adminKey, _ := NewKey()
	a := NewAuthenticator(st, HashKey(adminKey), nil)

	id, err := a.Authenticate(ctx, adminKey)
	if err != nil || id != (Identity{Name: BootstrapAdminName, Kind: KindAdmin}) {
		t.Fatalf("bootstrap admin: %+v %v", id, err)
	}

	agentKey, _ := NewKey()
	if err := st.CreateIdentity(ctx, "builder", KindAgent, HashKey(agentKey), time.Now()); err != nil {
		t.Fatal(err)
	}
	id, err = a.Authenticate(ctx, agentKey)
	if err != nil || id != (Identity{Name: "builder", Kind: KindAgent}) {
		t.Fatalf("agent key: %+v %v", id, err)
	}

	for _, bad := range []string{"", "ap_nope", agentKey + "x", "not-a-key"} {
		if _, err := a.Authenticate(ctx, bad); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("token %q: want ErrUnauthenticated, got %v", bad, err)
		}
	}

	// Revoking the identity kills the key.
	if err := st.DeleteIdentity(ctx, "builder"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, agentKey); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked key: %v", err)
	}
}

func TestKeyFormatAndHash(t *testing.T) {
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(k, "ap_") || len(k) != 3+64 {
		t.Fatalf("key %q", k)
	}
	// Documented in the README: sha256 of the full key string, lowercase hex.
	if got := HashKey("ap_test"); got != "d9a681000c2a48aacc3ce3c20bc0ee5811ed67c3de7cb0331624be48c4f0a0d5" {
		t.Fatalf("hash %q", got)
	}
}

func TestServiceAccountAuth(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	fr := &fakeReviewer{sa: ServiceAccount{Namespace: "agents", Name: "cluster-main"}}
	a := NewAuthenticator(st, "", fr)

	id, err := a.Authenticate(ctx, "eyJhbGciOi.sa.token")
	if err != nil || id != (Identity{Name: "sa:agents:cluster-main", Kind: KindAgent}) {
		t.Fatalf("sa: %+v %v", id, err)
	}
	// Cached within the TTL.
	if _, err := a.Authenticate(ctx, "eyJhbGciOi.sa.token"); err != nil || fr.calls != 1 {
		t.Fatalf("want cached review, calls=%d err=%v", fr.calls, err)
	}
	// Expired cache reviews again.
	a.now = func() time.Time { return time.Now().Add(2 * saCacheTTL) }
	if _, err := a.Authenticate(ctx, "eyJhbGciOi.sa.token"); err != nil || fr.calls != 2 {
		t.Fatalf("want fresh review, calls=%d err=%v", fr.calls, err)
	}

	fr.err = ErrUnauthenticated
	if _, err := a.Authenticate(ctx, "other.token"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("rejected token: %v", err)
	}
	// ap_ keys never fall through to TokenReview.
	calls := fr.calls
	if _, err := a.Authenticate(ctx, "ap_unknown"); !errors.Is(err, ErrUnauthenticated) || fr.calls != calls {
		t.Fatalf("ap_ key went to TokenReview")
	}

	// SA auth disabled (running outside a cluster).
	off := NewAuthenticator(st, "", nil)
	if _, err := off.Authenticate(ctx, "eyJhbGciOi.sa.token"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("disabled SA auth: %v", err)
	}
}

func TestKubeTokenReviewer(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte("gateway-own-token\n"), 0o600)

	type reply struct {
		authenticated bool
		audiences     []string
		username      string
	}
	replies := map[string]reply{
		"good":     {true, []string{Audience}, "system:serviceaccount:agents:builder"},
		"rejected": {false, nil, ""},
		"wrongaud": {true, []string{"https://kubernetes.default.svc"}, "system:serviceaccount:agents:builder"},
		"notsa":    {true, []string{Audience}, "kubernetes-admin"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
			http.Error(w, "bad path", 404)
			return
		}
		if r.Header.Get("Authorization") != "Bearer gateway-own-token" {
			http.Error(w, "unauthorized", 401)
			return
		}
		var tr tokenReview
		json.NewDecoder(r.Body).Decode(&tr)
		if len(tr.Spec.Audiences) != 1 || tr.Spec.Audiences[0] != Audience {
			http.Error(w, "missing audience", 400)
			return
		}
		rep, ok := replies[tr.Spec.Token]
		if !ok {
			http.Error(w, "boom", 500)
			return
		}
		tr.Status.Authenticated = rep.authenticated
		tr.Status.Audiences = rep.audiences
		tr.Status.User.Username = rep.username
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(tr)
	}))
	defer srv.Close()

	k := &KubeTokenReviewer{APIServer: srv.URL, TokenFile: tokenFile, Client: srv.Client()}
	ctx := context.Background()

	sa, err := k.Review(ctx, "good")
	if err != nil || sa != (ServiceAccount{Namespace: "agents", Name: "builder"}) {
		t.Fatalf("good: %+v %v", sa, err)
	}
	for _, tok := range []string{"rejected", "wrongaud", "notsa"} {
		if _, err := k.Review(ctx, tok); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: want ErrUnauthenticated, got %v", tok, err)
		}
	}
	if _, err := k.Review(ctx, "explode"); err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Errorf("server error should be an internal error, got %v", err)
	}
}

func TestViewerIdentities(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	adminKey, _ := NewKey()
	r := &fakeReviewer{sa: ServiceAccount{Namespace: "agent-platform", Name: "panel"}}
	a := NewAuthenticator(st, HashKey(adminKey), r)
	a.SetViewers([]string{"sa:agent-platform:panel", "admin", "dashboard", ""})

	id, err := a.Authenticate(ctx, "panel-token")
	if err != nil || id != (Identity{Name: "sa:agent-platform:panel", Kind: KindViewer}) || !id.CanReadAll() || id.IsAdmin() {
		t.Fatalf("panel: %+v %v", id, err)
	}
	// The bootstrap admin stays admin even if listed.
	id, err = a.Authenticate(ctx, adminKey)
	if err != nil || id.Kind != KindAdmin {
		t.Fatalf("admin: %+v %v", id, err)
	}
	// A listed API-key identity is a viewer whatever kind it was created with.
	key, _ := NewKey()
	st.CreateIdentity(ctx, "dashboard", KindAdmin, HashKey(key), time.Now())
	id, err = a.Authenticate(ctx, key)
	if err != nil || id.Kind != KindViewer {
		t.Fatalf("listed admin key: %+v %v", id, err)
	}
	// Other ServiceAccounts are agents.
	r.sa = ServiceAccount{Namespace: "agents-main", Name: "agent"}
	id, err = a.Authenticate(ctx, "agent-token")
	if err != nil || id.Kind != KindAgent || id.CanReadAll() {
		t.Fatalf("agent: %+v %v", id, err)
	}
	if got := strings.Join(a.Viewers(), ","); got != "dashboard,sa:agent-platform:panel" {
		t.Fatal(got)
	}
	if !ValidKind(KindViewer) {
		t.Fatal("viewer is not a valid kind")
	}
}
