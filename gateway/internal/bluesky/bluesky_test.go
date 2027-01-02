package bluesky

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.String() {
		case "/xrpc/com.atproto.identity.resolveHandle?handle=a.example.com":
			fmt.Fprint(w, `{"did":"did:plc:a"}`)
		case "/xrpc/com.atproto.identity.resolveHandle?handle=none.example.com":
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"InvalidRequest","message":"Unable to resolve handle"}`)
		case "/xrpc/app.bsky.actor.getProfiles?actors=did%3Aplc%3Aa&actors=did%3Aplc%3Ab":
			fmt.Fprint(w, `{"profiles":[{"did":"did:plc:a","handle":"a.example.com"},{"did":"did:plc:b","handle":"handle.invalid"}]}`)
		default:
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	c := New()
	c.BaseURL = srv.URL
	if did, err := c.ResolveHandle(t.Context(), "a.example.com"); did != "did:plc:a" || err != nil {
		t.Fatal(did, err)
	}
	if _, err := c.ResolveHandle(t.Context(), "none.example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := c.ResolveHandle(t.Context(), "down.example.com"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	h, err := c.Handles(t.Context(), []string{"did:plc:a", "did:plc:b"})
	if err != nil || len(h) != 1 || h["did:plc:a"] != "a.example.com" {
		t.Fatal(h, err)
	}
}
