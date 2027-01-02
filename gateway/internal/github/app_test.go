package github_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/github"
)

func testKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func TestAppRepoToken(t *testing.T) {
	key, keyPEM := testKey(t)
	now := time.Now()
	var body map[string]any
	status, answer := 201, `{"token":"ghs_abc","expires_at":"2026-12-01T13:00:00Z","repositories":[{"full_name":"Alice/Repo"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/app/installations/42/access_tokens" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		if len(parts) != 3 {
			t.Fatalf("not a JWT: %d parts", len(parts))
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
			t.Errorf("JWT signature: %v", err)
		}
		var claims struct {
			Iss      string
			Iat, Exp int64
		}
		b, _ := base64.RawURLEncoding.DecodeString(parts[1])
		if err := json.Unmarshal(b, &claims); err != nil || claims.Iss != "7" ||
			claims.Iat > now.Unix() || claims.Exp <= now.Unix() || claims.Exp-claims.Iat > 600 {
			t.Errorf("claims %s %v", b, err)
		}
		body = nil
		json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(status)
		io.WriteString(w, answer)
	}))
	defer srv.Close()
	app, err := github.NewApp(srv.URL, "7", keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	app.Now = func() time.Time { return now }
	ctx := context.Background()

	tok, err := app.RepoToken(ctx, "alice/repo", 42)
	if err != nil || tok.Token != "ghs_abc" || tok.Repository != "Alice/Repo" || tok.ExpiresAt.Hour() != 13 {
		t.Fatalf("%+v %v", tok, err)
	}
	want := map[string]any{
		"repositories": []any{"repo"},
		"permissions":  map[string]any{"actions": "read", "checks": "read", "contents": "write", "issues": "write", "pull_requests": "write", "workflows": "write"},
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("request body %v", body)
	}

	for _, c := range []struct {
		name    string
		status  int
		answer  string
		refused bool
	}{
		{"same name, other owner", 201, `{"token":"ghs_abc","expires_at":"2026-12-01T13:00:00Z","repositories":[{"full_name":"mallory/repo"}]}`, true},
		{"more than one repository", 201, `{"token":"ghs_abc","expires_at":"2026-12-01T13:00:00Z","repositories":[{"full_name":"alice/repo"},{"full_name":"alice/b"}]}`, true},
		{"all repositories", 201, `{"token":"ghs_abc","expires_at":"2026-12-01T13:00:00Z"}`, true},
		{"not installed", 404, `{"message":"Not Found"}`, true},
		{"bad key", 401, `{"message":"A JSON web token could not be decoded"}`, true},
		{"permission missing", 422, `{"message":"The permissions requested are not granted to this installation."}`, true},
		{"suspended", 403, `{"message":"This installation has been suspended"}`, true},
		{"rate limited", 403, `{"message":"API rate limit exceeded"}`, false},
		{"throttled", 429, `{}`, false},
		{"down", 502, `bad gateway`, false},
		{"no token", 201, `{"repositories":[{"full_name":"alice/repo"}]}`, false},
	} {
		status, answer = c.status, c.answer
		tok, err := app.RepoToken(ctx, "alice/repo", 42)
		if err == nil || tok.Token != "" || errors.Is(err, github.ErrRefused) != c.refused {
			t.Errorf("%s: %+v %v", c.name, tok, err)
		} else if strings.Contains(err.Error(), "ghs_abc") {
			t.Errorf("%s: token in error: %v", c.name, err)
		}
	}
}

func TestNewApp(t *testing.T) {
	key, pkcs1 := testKey(t)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	if _, err := github.NewApp("", "7", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))); err != nil {
		t.Errorf("PKCS#8: %v", err)
	}
	for _, c := range [][2]string{
		{"", pkcs1}, {"0", pkcs1}, {"my-app", pkcs1}, {"7", "SECRETMATERIAL"},
		{"7", "-----BEGIN RSA PRIVATE KEY-----\nU0VDUkVU\n-----END RSA PRIVATE KEY-----\n"},
	} {
		if _, err := github.NewApp("", c[0], c[1]); err == nil || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "U0VD") {
			t.Errorf("id %q: %v", c[0], err)
		}
	}
}

func TestParseInstallations(t *testing.T) {
	got, err := github.ParseInstallations(`{"Alice/Repo": 1, "bob/repo": 2, "bob/x.y": 2, "Carol/*": 3}`)
	if err != nil || !reflect.DeepEqual(got, map[string]int64{"alice/repo": 1, "bob/repo": 2, "bob/x.y": 2, "carol/*": 3}) {
		t.Fatal(got, err)
	}
	if got, err := github.ParseInstallations(" "); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	for _, v := range []string{
		`null`, `[]`, `alice/repo=1`, `{"alice/repo":"1"}`, `{"alice/repo":0}`, `{"alice/repo":1.5}`, `{"alice":1}`,
		`{"*/*":1}`, `{"/*":1}`, `{"alice/*x":1}`, `{"-alice/*":1}`, `{"a/*":1,"A/*":2}`, `{"alice/..":1}`, `{"alice/repo.git":1}`, `{"https://github.com/alice/repo":1}`, `{"a/r":1,"A/r":2}`, `{"a/r":1} x`,
	} {
		if got, err := github.ParseInstallations(v); err == nil {
			t.Errorf("%s accepted: %v", v, got)
		}
	}
}

func TestInstallationFor(t *testing.T) {
	m, err := github.ParseInstallations(`{"alice/one": 1, "alice/*": 2, "bob/two": 3}`)
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]int64{"Alice/One": 1, "alice/other": 2, "ALICE/x.y": 2, "bob/two": 3, "bob/other": 0, "carol/one": 0, "alice": 0} {
		if got, ok := github.InstallationFor(m, repo); got != want || ok != (want != 0) {
			t.Errorf("%s: %d %v, want %d", repo, got, ok, want)
		}
	}
}

// ownerGitHub fakes the three calls OwnerToken makes: two access token
// requests and the installation's repository list, which it pages.
type ownerGitHub struct {
	t        *testing.T
	repos    []string // the installation's repositories
	answer   func(names []string) string
	requests []string
	bodies   []map[string]any
}

func (g *ownerGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.requests = append(g.requests, r.Method+" "+r.URL.Path)
	auth := r.Header.Get("Authorization")
	switch {
	case r.Method == "POST" && r.URL.Path == "/app/installations/42/access_tokens":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		g.bodies = append(g.bodies, body)
		if _, ok := body["repositories"]; !ok {
			io.WriteString(w, `{"token":"ghs_list","expires_at":"2026-12-01T13:00:00Z"}`)
			return
		}
		var names []string
		for _, n := range body["repositories"].([]any) {
			names = append(names, n.(string))
		}
		w.WriteHeader(201)
		io.WriteString(w, g.answer(names))
	case r.URL.Path == "/installation/repositories" && auth == "Bearer ghs_list":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		var list []map[string]string
		for i := (page - 1) * per; i < page*per && i < len(g.repos); i++ {
			list = append(list, map[string]string{"full_name": g.repos[i]})
		}
		json.NewEncoder(w).Encode(map[string]any{"total_count": len(g.repos), "repositories": list})
	case r.Method == "DELETE" && r.URL.Path == "/installation/token" && auth == "Bearer ghs_list":
		w.WriteHeader(204)
	default:
		g.t.Errorf("unexpected %s %s (%s)", r.Method, r.URL.Path, auth)
		w.WriteHeader(404)
	}
}

// An answer that covers exactly the repositories asked for.
func exactly(owner string) func([]string) string {
	return func(names []string) string {
		var rs []string
		for _, n := range names {
			rs = append(rs, `{"full_name":"`+owner+`/`+n+`"}`)
		}
		return `{"token":"ghs_owner","expires_at":"2026-12-01T13:00:00Z","repositories":[` + strings.Join(rs, ",") + `]}`
	}
}

func TestAppOwnerToken(t *testing.T) {
	_, keyPEM := testKey(t)
	g := &ownerGitHub{t: t, answer: exactly("Alice")}
	for i := 0; i < 150; i++ {
		g.repos = append(g.repos, fmt.Sprintf("Alice/r%03d", i))
	}
	g.repos = append(g.repos, "Alice/Services")
	srv := httptest.NewServer(g)
	defer srv.Close()
	app, err := github.NewApp(srv.URL, "7", keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	excluded := map[string]bool{"alice/services": true}

	tok, err := app.OwnerToken(ctx, "alice", 42, excluded)
	if err != nil || tok.Token != "ghs_owner" || len(tok.Repositories) != 150 || tok.Repositories[0] != "Alice/r000" || tok.ExpiresAt.Hour() != 13 {
		t.Fatalf("%d repositories, %v", len(tok.Repositories), err)
	}
	for _, r := range tok.Repositories {
		if strings.EqualFold(r, "alice/services") {
			t.Fatal("services repository in the token")
		}
	}
	want := []string{
		"POST /app/installations/42/access_tokens",
		"GET /installation/repositories", "GET /installation/repositories",
		"POST /app/installations/42/access_tokens",
		"DELETE /installation/token",
	}
	if !reflect.DeepEqual(g.requests, want) {
		t.Errorf("requests %v", g.requests)
	}
	if !reflect.DeepEqual(g.bodies[0], map[string]any{"permissions": map[string]any{"metadata": "read"}}) {
		t.Errorf("listing token request %v", g.bodies[0])
	}
	if p := g.bodies[1]["permissions"].(map[string]any); p["contents"] != "write" || p["pull_requests"] != "write" || p["workflows"] != "write" || len(p) != 6 {
		t.Errorf("permissions %v", p)
	}

	for name, c := range map[string]struct {
		repos  []string
		answer func([]string) string
	}{
		"another owner's installation": {[]string{"alice/one", "mallory/two"}, exactly("alice")},
		"nothing left":                 {[]string{"alice/services"}, exactly("alice")},
		"answer covers everything": {[]string{"alice/one"}, func([]string) string {
			return `{"token":"ghs_owner","expires_at":"2026-12-01T13:00:00Z"}`
		}},
		"answer covers another": {[]string{"alice/one"}, func([]string) string {
			return `{"token":"ghs_owner","expires_at":"2026-12-01T13:00:00Z","repositories":[{"full_name":"alice/services"}]}`
		}},
		"answer covers more": {[]string{"alice/one"}, func([]string) string {
			return `{"token":"ghs_owner","expires_at":"2026-12-01T13:00:00Z","repositories":[{"full_name":"alice/one"},{"full_name":"alice/services"}]}`
		}},
	} {
		g.repos, g.answer, g.requests = c.repos, c.answer, nil
		tok, err := app.OwnerToken(ctx, "alice", 42, excluded)
		if !errors.Is(err, github.ErrRefused) || tok.Token != "" || strings.Contains(err.Error(), "ghs_") {
			t.Errorf("%s: %+v %v", name, tok, err)
		}
		if g.requests[len(g.requests)-1] != "DELETE /installation/token" {
			t.Errorf("%s: listing token not revoked: %v", name, g.requests)
		}
	}
	if _, err := app.OwnerToken(ctx, "alice/x", 42, nil); err == nil {
		t.Error("owner with a slash accepted")
	}
}
