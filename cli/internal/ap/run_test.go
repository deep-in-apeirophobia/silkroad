package ap

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGateway records requests and answers each "METHOD /path" with a
// canned status and body.
type fakeGateway struct {
	t        *testing.T
	srv      *httptest.Server
	routes   map[string]response
	requests []recorded
}

type response struct {
	status int
	body   string
}

type recorded struct {
	Method, Path, Query, Auth string
	Body                      map[string]any
}

func newFakeGateway(t *testing.T, routes map[string]response) *fakeGateway {
	g := &fakeGateway{t: t, routes: routes}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := recorded{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Auth: r.Header.Get("Authorization")}
		if b, _ := io.ReadAll(r.Body); len(b) > 0 {
			if err := json.Unmarshal(b, &rec.Body); err != nil {
				t.Errorf("request body is not JSON: %s", b)
			}
			if ct := r.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
		}
		g.requests = append(g.requests, rec)
		resp, ok := g.routes[r.Method+" "+r.URL.Path]
		if !ok {
			resp = response{404, `{"error":{"code":"not_found","message":"no route"}}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.status)
		io.WriteString(w, resp.body)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGateway) only() recorded {
	g.t.Helper()
	if len(g.requests) != 1 {
		g.t.Fatalf("want 1 request, got %d: %+v", len(g.requests), g.requests)
	}
	return g.requests[0]
}

type result struct {
	code           int
	stdout, stderr string
}

func (g *fakeGateway) run(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	env := map[string]string{"AP_GATEWAY_URL": g.srv.URL, "AP_API_KEY": "ap_test"}
	return runWith(t, env, stdin, args...)
}

func runWith(t *testing.T, env map[string]string, stdin string, args ...string) result {
	t.Helper()
	withDefaultTokenFile(t, filepath.Join(t.TempDir(), "absent"))
	var out, errb bytes.Buffer
	code := Run(args, strings.NewReader(stdin), &out, &errb, envFunc(env))
	return result{code, out.String(), errb.String()}
}

func decodeJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, s)
	}
	return m
}

const ownerCmd = "ap grant add sa:agents:builder --channel email --to email:bob@example.com"

var forbidden = response{403, `{"error":{"code":"grant_required","message":"sa:agents:builder may not send to email:bob@example.com","owner_command":"` + ownerCmd + `"}}`}

func TestNotifySuccess(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"POST /v1/messages": {202, `{"id":"msg_1","status":"sent"}`}})
	r := g.run(t, "", "notify", "--channel", "email", "build", "--to", "owner", "finished", "--subject", "CI",
		"--thread-url", "https://t3.example/t/1", "--idempotency-key", "k1")
	if r.code != ExitOK {
		t.Fatalf("exit %d, stderr %s", r.code, r.stderr)
	}
	if r.stdout != "msg_1 sent\n" {
		t.Errorf("stdout = %q", r.stdout)
	}
	req := g.only()
	if req.Method != "POST" || req.Path != "/v1/messages" || req.Auth != "Bearer ap_test" {
		t.Errorf("request = %+v", req)
	}
	want := map[string]any{"channel": "email", "to": "owner", "subject": "CI", "body": "build finished",
		"thread_url": "https://t3.example/t/1", "idempotency_key": "k1"}
	for k, v := range want {
		if req.Body[k] != v {
			t.Errorf("body[%s] = %v, want %v", k, req.Body[k], v)
		}
	}
}

func TestNotifyOmitsUnsetFieldsAndReadsStdin(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"POST /v1/messages": {202, `{"id":"msg_2","status":"queued"}`}})
	r := g.run(t, "line one\nline two\n", "notify", "--json")
	if r.code != ExitOK {
		t.Fatalf("exit %d, stderr %s", r.code, r.stderr)
	}
	out := decodeJSON(t, r.stdout)
	if out["id"] != "msg_2" || out["status"] != "queued" {
		t.Errorf("json = %v", out)
	}
	body := g.only().Body
	if body["body"] != "line one\nline two" {
		t.Errorf("body = %q", body["body"])
	}
	for _, k := range []string{"channel", "to", "subject", "thread_url", "idempotency_key"} {
		if _, ok := body[k]; ok {
			t.Errorf("unset field %q was sent", k)
		}
	}
}

func TestNotifyUsageErrors(t *testing.T) {
	g := newFakeGateway(t, nil)
	for _, args := range [][]string{
		{"notify"},                          // empty stdin
		{"notify", "--channel", "sms", "x"}, // bad channel
		{"notify", "--bogus", "x"},
	} {
		r := g.run(t, "", args...)
		if r.code != ExitUsage {
			t.Errorf("%v: exit %d, want %d", args, r.code, ExitUsage)
		}
	}
	if len(g.requests) != 0 {
		t.Errorf("usage errors reached the gateway: %+v", g.requests)
	}
}

func TestUnauthorized(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"GET /v1/whoami": {401, `{"error":{"code":"unauthenticated","message":"invalid token"}}`}})

	r := g.run(t, "", "whoami")
	if r.code != ExitAuth {
		t.Fatalf("exit %d, want %d", r.code, ExitAuth)
	}
	if !strings.Contains(r.stderr, "authentication failed") || !strings.Contains(r.stderr, "invalid token") {
		t.Errorf("stderr = %q", r.stderr)
	}

	r = g.run(t, "", "whoami", "--json")
	if r.code != ExitAuth {
		t.Fatalf("exit %d", r.code)
	}
	e := decodeJSON(t, r.stdout)["error"].(map[string]any)
	if e["code"] != "unauthenticated" || e["status"] != float64(401) || e["retryable"] != false {
		t.Errorf("json error = %v", e)
	}
}

func TestForbiddenWithOwnerCommand(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"POST /v1/messages": forbidden})

	r := g.run(t, "", "notify", "--to", "email:bob@example.com", "hi")
	if r.code != ExitForbidden {
		t.Fatalf("exit %d, want %d", r.code, ExitForbidden)
	}
	for _, s := range []string{"grant_required", "owner must run", ownerCmd, "has been notified", "Do not retry"} {
		if !strings.Contains(r.stderr, s) {
			t.Errorf("stderr missing %q:\n%s", s, r.stderr)
		}
	}
	if r.stdout != "" {
		t.Errorf("stdout = %q", r.stdout)
	}

	r = g.run(t, "", "--json", "notify", "--to", "email:bob@example.com", "hi")
	if r.code != ExitForbidden {
		t.Fatalf("exit %d", r.code)
	}
	out := decodeJSON(t, r.stdout)
	e := out["error"].(map[string]any)
	if e["code"] != "grant_required" || e["owner_command"] != ownerCmd || e["owner_notified"] != true ||
		e["retryable"] != false || out["exit_code"] != float64(ExitForbidden) {
		t.Errorf("json = %v", out)
	}
}

func TestForbiddenWithoutOwnerCommand(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"GET /v1/identities": {403, `{"error":{"code":"admin_required","message":"admin only"}}`}})
	r := g.run(t, "", "identity", "list")
	if r.code != ExitForbidden {
		t.Fatalf("exit %d", r.code)
	}
	if strings.Contains(r.stderr, "notified") {
		t.Errorf("claims owner was notified without owner_command: %s", r.stderr)
	}
}

func TestServerErrorNotEnvelope(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"GET /v1/whoami": {502, "Bad Gateway"}})
	r := g.run(t, "", "whoami", "--json")
	if r.code != ExitError {
		t.Fatalf("exit %d", r.code)
	}
	e := decodeJSON(t, r.stdout)["error"].(map[string]any)
	if e["code"] != "http_502" || e["message"] != "Bad Gateway" || e["retryable"] != true {
		t.Errorf("json error = %v", e)
	}
}

func TestNoCredentials(t *testing.T) {
	r := runWith(t, map[string]string{"AP_GATEWAY_URL": "http://127.0.0.1:1"}, "", "whoami")
	if r.code != ExitAuth {
		t.Fatalf("exit %d", r.code)
	}
	if !strings.Contains(r.stderr, "AP_API_KEY") || !strings.Contains(r.stderr, "AP_SA_TOKEN_FILE") {
		t.Errorf("stderr = %q", r.stderr)
	}
}

func TestServiceAccountTokenIsSent(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"GET /v1/whoami": {200, `{"name":"sa:agents:main","kind":"agent","grants":[]}`}})
	tok := writeFile(t, "eyJsa.token\n")
	r := runWith(t, map[string]string{"AP_GATEWAY_URL": g.srv.URL, "AP_SA_TOKEN_FILE": tok}, "", "whoami")
	if r.code != ExitOK {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if got := g.only().Auth; got != "Bearer eyJsa.token" {
		t.Errorf("Authorization = %q", got)
	}
	if !strings.Contains(r.stdout, "sa:agents:main") || !strings.Contains(r.stdout, AuthSAToken) {
		t.Errorf("stdout = %q", r.stdout)
	}
}

func TestWhoamiJSON(t *testing.T) {
	body := `{"name":"builder","kind":"agent","grants":[{"channel":"email","to":"email:bob@example.com"}]}`
	g := newFakeGateway(t, map[string]response{"GET /v1/whoami": {200, body}})
	r := g.run(t, "", "whoami", "--json")
	if r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	out := decodeJSON(t, r.stdout)
	if out["name"] != "builder" || len(out["grants"].([]any)) != 1 {
		t.Errorf("json = %v", out)
	}
}

func TestMessageStatus(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"GET /v1/messages/msg_9": {200,
		`{"id":"msg_9","status":"failed","error":"telegram: chat not found","created_at":"2026-12-05T10:00:00Z"}`}})
	r := g.run(t, "", "message", "status", "msg_9")
	if r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	for _, s := range []string{"msg_9 failed", "chat not found", "2026-12-05"} {
		if !strings.Contains(r.stdout, s) {
			t.Errorf("stdout missing %q: %q", s, r.stdout)
		}
	}
	if r := g.run(t, "", "message", "status"); r.code != ExitUsage {
		t.Errorf("missing id: exit %d", r.code)
	}
	if r := g.run(t, "", "message", "status", "msg_404"); r.code != ExitError {
		t.Errorf("not found: exit %d", r.code)
	}
}

func TestIdentityCommands(t *testing.T) {
	g := newFakeGateway(t, map[string]response{
		"POST /v1/identities":            {201, `{"name":"builder","api_key":"ap_secret"}`},
		"GET /v1/identities":             {200, `{"identities":[{"name":"builder","kind":"agent","created_at":"2026-12-05T10:00:00Z"}]}`},
		"DELETE /v1/identities/sa:a:b c": {204, ""},
	})

	r := g.run(t, "", "identity", "create", "builder", "--kind", "ci")
	if r.code != ExitOK || !strings.Contains(r.stdout, "ap_secret") || !strings.Contains(r.stderr, "shown once") {
		t.Fatalf("create: %+v", r)
	}
	if b := g.requests[0].Body; b["name"] != "builder" || b["kind"] != "ci" {
		t.Errorf("create body = %v", b)
	}

	r = g.run(t, "", "identity", "list")
	if r.code != ExitOK || !strings.Contains(r.stdout, "builder") || !strings.Contains(r.stdout, "agent") {
		t.Fatalf("list: %+v", r)
	}

	r = g.run(t, "", "identity", "revoke", "sa:a:b c", "--json")
	if r.code != ExitOK || decodeJSON(t, r.stdout)["ok"] != true {
		t.Fatalf("revoke: %+v", r)
	}
	if p := g.requests[2].Path; p != "/v1/identities/sa:a:b%20c" {
		t.Errorf("revoke path = %q", p)
	}

	if r := g.run(t, "", "identity", "create", "x", "--kind", "root"); r.code != ExitUsage {
		t.Errorf("bad kind: exit %d", r.code)
	}
	if r := g.run(t, "", "identity", "frobnicate"); r.code != ExitUsage {
		t.Errorf("unknown subcommand: exit %d", r.code)
	}
}

func TestGrantCommands(t *testing.T) {
	g := newFakeGateway(t, map[string]response{
		"POST /v1/grants":   {201, `{"identity":"builder","channel":"telegram","to":"telegram:42"}`},
		"DELETE /v1/grants": {204, ""},
		"GET /v1/grants":    {200, `{"grants":[{"identity":"builder","channel":"telegram","to":"telegram:42"}]}`},
	})

	// --channel inferred from the --to prefix.
	r := g.run(t, "", "grant", "add", "builder", "--to", "telegram:42")
	if r.code != ExitOK {
		t.Fatalf("add: %+v", r)
	}
	want := map[string]any{"identity": "builder", "channel": "telegram", "to": "telegram:42"}
	for k, v := range want {
		if g.requests[0].Body[k] != v {
			t.Errorf("add body[%s] = %v", k, g.requests[0].Body[k])
		}
	}

	r = g.run(t, "", "grant", "remove", "builder", "--channel", "telegram", "--to", "telegram:42")
	if r.code != ExitOK || g.requests[1].Method != "DELETE" || g.requests[1].Body["to"] != "telegram:42" {
		t.Fatalf("remove: %+v %+v", r, g.requests[1])
	}

	r = g.run(t, "", "grant", "list", "--identity", "sa:agents:x")
	if r.code != ExitOK || !strings.Contains(r.stdout, "telegram:42") {
		t.Fatalf("list: %+v", r)
	}
	if q := g.requests[2].Query; q != "identity=sa%3Aagents%3Ax" {
		t.Errorf("list query = %q", q)
	}

	for _, args := range [][]string{
		{"grant", "add", "builder"},                  // no --to
		{"grant", "add", "--to", "telegram:1"},       // no identity
		{"grant", "add", "builder", "--to", "owner"}, // channel not inferable
		{"grant", "add", "b", "--channel", "sms", "--to", "x:1"},
	} {
		if r := g.run(t, "", args...); r.code != ExitUsage {
			t.Errorf("%v: exit %d", args, r.code)
		}
	}
}

func TestGrantAddAcceptsGatewayOwnerCommand(t *testing.T) {
	// The owner_command the gateway emits must parse as a valid ap command.
	g := newFakeGateway(t, map[string]response{"POST /v1/grants": {201, `{}`}})
	r := g.run(t, "", strings.Fields(ownerCmd)[1:]...)
	if r.code != ExitOK {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if b := g.only().Body; b["identity"] != "sa:agents:builder" || b["channel"] != "email" || b["to"] != "email:bob@example.com" {
		t.Errorf("body = %v", b)
	}
}

func TestDoubleDashAndHelp(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"POST /v1/messages": {202, `{"id":"m","status":"sent"}`}})
	r := g.run(t, "", "notify", "--", "--json", "-5 degrees")
	if r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	if b := g.only().Body["body"]; b != "--json -5 degrees" {
		t.Errorf("body = %q", b)
	}
	if r := g.run(t, "", "help"); r.code != ExitOK || !strings.Contains(r.stdout, "ap notify") {
		t.Errorf("help: %+v", r)
	}
	if r := g.run(t, ""); r.code != ExitUsage {
		t.Errorf("no args: exit %d", r.code)
	}
	if r := g.run(t, "", "publish"); r.code != ExitUsage {
		t.Errorf("later-step command should be unknown: exit %d", r.code)
	}
}
