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
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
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
		"permissions":  map[string]any{"actions": "read", "checks": "read", "contents": "write", "issues": "write", "pull_requests": "write"},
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
