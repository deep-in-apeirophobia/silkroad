package ap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// svcGateway is a fake of the step 4 service endpoints. After a PUT, GETs
// walk through statuses (the last one repeats). Logs are served per
// "previous" flag.
type svcGateway struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	services map[string]map[string]any // name -> service object
	statuses []string                  // statuses reported by successive GETs after a PUT
	message  string                    // message reported with "failed"
	step     int
	logs     map[bool]string // previous -> body
	secrets  map[string]string
	putErr   string // if set, PUT answers 403 with this JSON body
	reqs     []string
	puts     []map[string]any
	rawPuts  [][]byte
}

func newSvcGateway(t *testing.T) *svcGateway {
	g := &svcGateway{t: t, services: map[string]map[string]any{}, logs: map[bool]string{}, secrets: map[string]string{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	old := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = old })
	return g
}

func (g *svcGateway) seed(name string, spec map[string]any) {
	g.services[name] = map[string]any{
		"name": name, "owner": "sa:agents-main:agent", "protected": false, "public": false, "spec": spec,
		"url": "https://svc.example.ts.net/" + name + "/", "internal_url": "http://" + name + ".services.svc.cluster.local:8080",
		"status": "ready", "updated_at": "2026-12-08T10:00:00Z",
	}
}

func (g *svcGateway) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reqs = append(g.reqs, r.Method+" "+r.URL.RequestURI())
	body, _ := io.ReadAll(r.Body)
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/services"), "/")
	// parts: ["", name, sub...]
	if len(parts) < 2 || parts[1] == "" {
		if r.Method == "GET" {
			list := []any{}
			for _, s := range g.services {
				list = append(list, s)
			}
			json.NewEncoder(w).Encode(map[string]any{"services": list})
			return
		}
		writeErr(w, 404, `{"error":{"code":"not_found","message":"no route"}}`)
		return
	}
	name := parts[1]
	sub := strings.Join(parts[2:], "/")
	svc, exists := g.services[name]
	switch {
	case sub == "" && r.Method == "GET":
		if !exists {
			writeErr(w, 404, `{"error":{"code":"not_found","message":"no such service"}}`)
			return
		}
		if len(g.statuses) > 0 {
			st := g.statuses[min(g.step, len(g.statuses)-1)]
			g.step++
			svc["status"] = st
			if st == "failed" {
				svc["message"] = g.message
			} else {
				delete(svc, "message")
			}
		}
		json.NewEncoder(w).Encode(svc)
	case sub == "" && r.Method == "PUT":
		var spec map[string]any
		if err := json.Unmarshal(body, &spec); err != nil {
			g.t.Errorf("PUT body: %v", err)
		}
		g.puts = append(g.puts, spec)
		g.rawPuts = append(g.rawPuts, body)
		if g.putErr != "" {
			writeErr(w, 403, g.putErr)
			return
		}
		g.seed(name, spec)
		g.services[name]["status"] = "pending"
		g.step = 0
		w.WriteHeader(202)
		json.NewEncoder(w).Encode(g.services[name])
	case sub == "" && r.Method == "DELETE":
		delete(g.services, name)
		w.WriteHeader(204)
	case sub == "logs" && r.Method == "GET":
		fmt.Fprint(w, g.logs[r.URL.Query().Get("previous") == "true"])
	case strings.HasPrefix(sub, "secrets/") && r.Method == "PUT":
		if ct := r.Header.Get("Content-Type"); ct != "application/octet-stream" {
			g.t.Errorf("secret Content-Type = %q", ct)
		}
		g.secrets[name+"/"+strings.TrimPrefix(sub, "secrets/")] = string(body)
		w.WriteHeader(204)
	default:
		writeErr(w, 404, `{"error":{"code":"not_found","message":"no route"}}`)
	}
}

func (g *svcGateway) run(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	withDefaultTokenFile(t, filepath.Join(t.TempDir(), "absent"))
	var out, errb bytes.Buffer
	env := envFunc(map[string]string{"AP_GATEWAY_URL": g.srv.URL, "AP_API_KEY": "ap_test"})
	code := Run(args, strings.NewReader(stdin), &out, &errb, env)
	return result{code, out.String(), errb.String()}
}

func (g *svcGateway) countPuts() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.puts)
}

func TestDeployBecomesReady(t *testing.T) {
	g := newSvcGateway(t)
	g.statuses = []string{"pending", "progressing", "ready"}
	r := g.run(t, "", "deploy", "thing", "--image", "ghcr.io/o/thing:abc123", "--port", "8080",
		"--env", "LOG_LEVEL=debug", "--secret", "STRIPE_KEY", "--volume", "1Gi", "--health-path", "/healthz", "--metrics")
	if r.code != ExitOK {
		t.Fatalf("exit %d, stderr:\n%s", r.code, r.stderr)
	}
	if r.stdout != "https://svc.example.ts.net/thing/\n" {
		t.Errorf("stdout = %q", r.stdout)
	}
	for _, s := range []string{"progressing", "thing is ready", "without the /thing prefix"} {
		if !strings.Contains(r.stderr, s) {
			t.Errorf("stderr missing %q:\n%s", s, r.stderr)
		}
	}
	spec := g.puts[0]
	want := map[string]any{"image": "ghcr.io/o/thing:abc123", "port": float64(8080), "size": "small", "volume": "1Gi",
		"database": false, "sleep": false, "metrics": true, "health_path": "/healthz"}
	for k, v := range want {
		if spec[k] != v {
			t.Errorf("spec[%s] = %v, want %v", k, spec[k], v)
		}
	}
	if env := spec["env"].(map[string]any); env["LOG_LEVEL"] != "debug" {
		t.Errorf("env = %v", env)
	}
	if s := spec["secrets"].([]any); len(s) != 1 || s[0] != "STRIPE_KEY" {
		t.Errorf("secrets = %v", s)
	}

	// --json: one object with the result.
	g.statuses = []string{"ready"}
	r = g.run(t, "", "deploy", "thing", "--json", "--image", "ghcr.io/o/thing:def456", "--port", "8080",
		"--secret", "STRIPE_KEY", "--volume", "1Gi")
	if r.code != ExitOK {
		t.Fatalf("exit %d, stderr:\n%s", r.code, r.stderr)
	}
	out := decodeJSON(t, r.stdout)
	if out["result"] != "ready" || out["exit_code"] != float64(0) || out["service"].(map[string]any)["status"] != "ready" {
		t.Errorf("json = %v", out)
	}
	ch := fmt.Sprint(out["changes"])
	for _, s := range []string{"image ghcr.io/o/thing:abc123 -> ghcr.io/o/thing:def456", "env removed LOG_LEVEL", "metrics true -> false"} {
		if !strings.Contains(ch, s) {
			t.Errorf("changes missing %q: %s", s, ch)
		}
	}
}

func TestDeployFailsWithMessageAndLogs(t *testing.T) {
	g := newSvcGateway(t)
	g.statuses = []string{"progressing", "failed"}
	g.message = "crash loop: back-off restarting failed container (exit code 1)"
	g.logs[true] = "starting\npanic: DATABASE_URL not set\n"
	g.logs[false] = ""
	r := g.run(t, "", "deploy", "thing", "--image", "ghcr.io/o/thing:abc", "--port", "8080")
	if r.code != ExitDeployFailed {
		t.Fatalf("exit %d, stderr:\n%s", r.code, r.stderr)
	}
	for _, s := range []string{
		"deploy of thing failed", "reason: crash loop", "panic: DATABASE_URL not set",
		"--previous", "what to try:", "Reproduce locally",
	} {
		if !strings.Contains(r.stderr, s) {
			t.Errorf("stderr missing %q:\n%s", s, r.stderr)
		}
	}
	if r.stdout != "" {
		t.Errorf("stdout = %q", r.stdout)
	}

	g.statuses = []string{"failed"}
	r = g.run(t, "", "--json", "deploy", "thing", "--image", "ghcr.io/o/thing:abc", "--port", "8080")
	if r.code != ExitDeployFailed {
		t.Fatalf("exit %d", r.code)
	}
	out := decodeJSON(t, r.stdout)
	if out["result"] != "failed" || out["exit_code"] != float64(ExitDeployFailed) ||
		!strings.Contains(out["reason"].(string), "crash loop") ||
		!strings.Contains(out["logs"].(string), "DATABASE_URL not set") ||
		len(out["hints"].([]any)) == 0 {
		t.Errorf("json = %v", out)
	}
}

func TestDeployFailedImagePullSkipsLogs(t *testing.T) {
	g := newSvcGateway(t)
	g.statuses = []string{"failed"}
	g.message = "image cannot be pulled: ErrImagePull: manifest unknown"
	r := g.run(t, "", "deploy", "thing", "--image", "ghcr.io/o/thing:nope", "--port", "8080")
	if r.code != ExitDeployFailed {
		t.Fatalf("exit %d", r.code)
	}
	if !strings.Contains(r.stderr, "never started") || !strings.Contains(r.stderr, "GitHub Actions") {
		t.Errorf("stderr:\n%s", r.stderr)
	}
	for _, q := range g.reqs {
		if strings.Contains(q, "/logs") {
			t.Errorf("fetched logs for an image pull failure: %s", q)
		}
	}
}

func TestDeployTimeout(t *testing.T) {
	g := newSvcGateway(t)
	g.statuses = []string{"progressing"}
	r := g.run(t, "", "deploy", "thing", "--image", "ghcr.io/o/thing:abc", "--port", "8080", "--timeout", "50ms")
	if r.code != ExitTimeout {
		t.Fatalf("exit %d, stderr:\n%s", r.code, r.stderr)
	}
	for _, s := range []string{"timed out", "last status: progressing", "not a failure", "ap status thing"} {
		if !strings.Contains(r.stderr, s) {
			t.Errorf("stderr missing %q:\n%s", s, r.stderr)
		}
	}
	r = g.run(t, "", "deploy", "--json", "thing", "--image", "ghcr.io/o/thing:abc", "--port", "8080", "--timeout", "30ms")
	out := decodeJSON(t, r.stdout)
	if r.code != ExitTimeout || out["result"] != "timeout" || out["exit_code"] != float64(ExitTimeout) {
		t.Errorf("exit %d json = %v", r.code, out)
	}
}

func TestDeployNoWait(t *testing.T) {
	g := newSvcGateway(t)
	r := g.run(t, "", "deploy", "thing", "--image", "ghcr.io/o/thing:abc", "--port", "8080", "--no-wait", "--json")
	if r.code != ExitOK || decodeJSON(t, r.stdout)["result"] != "submitted" {
		t.Fatalf("exit %d stdout %s", r.code, r.stdout)
	}
	if len(g.reqs) != 2 { // GET (absent) + PUT
		t.Errorf("requests = %v", g.reqs)
	}
}

func TestDeployMissingSecretGrantRequired(t *testing.T) {
	g := newSvcGateway(t)
	g.putErr = `{"error":{"code":"grant_required","message":"secret STRIPE_KEY is not set for thing",` +
		`"owner_command":"ap secret set thing STRIPE_KEY","owner_notified":true}}`
	r := g.run(t, "", "deploy", "thing", "--image", "ghcr.io/o/thing:abc", "--port", "8080", "--secret", "STRIPE_KEY")
	if r.code != ExitForbidden {
		t.Fatalf("exit %d, stderr:\n%s", r.code, r.stderr)
	}
	for _, s := range []string{"grant_required", "ap secret set thing STRIPE_KEY", "has been notified", "Do not retry"} {
		if !strings.Contains(r.stderr, s) {
			t.Errorf("stderr missing %q:\n%s", s, r.stderr)
		}
	}
	r = g.run(t, "", "--json", "deploy", "thing", "--image", "ghcr.io/o/thing:abc", "--port", "8080", "--secret", "STRIPE_KEY")
	e := decodeJSON(t, r.stdout)["error"].(map[string]any)
	if r.code != ExitForbidden || e["owner_command"] != "ap secret set thing STRIPE_KEY" || e["retryable"] != false {
		t.Errorf("exit %d json error = %v", r.code, e)
	}
}

func TestDeployProtectedHint(t *testing.T) {
	g := newSvcGateway(t)
	g.putErr = `{"error":{"code":"protected","message":"thing is protected; image tag is not a default-branch commit"}}`
	r := g.run(t, "", "deploy", "thing", "--image", "ghcr.io/o/thing:feature-x", "--port", "8080")
	if r.code != ExitForbidden || !strings.Contains(r.stderr, "40-character commit SHA") {
		t.Errorf("exit %d stderr:\n%s", r.code, r.stderr)
	}
}

func TestRedeployRefusesToDropState(t *testing.T) {
	g := newSvcGateway(t)
	g.seed("thing", map[string]any{"image": "ghcr.io/o/thing:old", "port": 8080, "size": "small",
		"volume": "1Gi", "database": true, "secrets": []any{"STRIPE_KEY", "SMTP_PASS"}, "env": map[string]any{"MODE": "prod"}})
	g.statuses = []string{"ready"}

	// Only the image changes: refused, nothing sent.
	r := g.run(t, "", "deploy", "thing", "--image", "ghcr.io/o/thing:new", "--port", "8080")
	if r.code != ExitUsage {
		t.Fatalf("exit %d, stderr:\n%s", r.code, r.stderr)
	}
	if g.countPuts() != 0 {
		t.Fatalf("a PUT was sent")
	}
	keep := "ap deploy thing --image ghcr.io/o/thing:new --port 8080 --volume 1Gi --database --secret STRIPE_KEY --secret SMTP_PASS"
	for _, s := range []string{"refusing to deploy thing", "volume 1Gi", "database", "secret SMTP_PASS", keep,
		"--drop volume --drop database --drop secret:STRIPE_KEY --drop secret:SMTP_PASS"} {
		if !strings.Contains(r.stderr, s) {
			t.Errorf("stderr missing %q:\n%s", s, r.stderr)
		}
	}
	r = g.run(t, "", "--json", "deploy", "thing", "--image", "ghcr.io/o/thing:new", "--port", "8080")
	if e := decodeJSON(t, r.stdout)["error"].(map[string]any); r.code != ExitUsage || e["code"] != "would_drop" {
		t.Errorf("exit %d json error = %v", r.code, e)
	}

	// The suggested command goes through; env is not guarded, only reported.
	r = g.run(t, "", strings.Fields(keep)[1:]...)
	if r.code != ExitOK {
		t.Fatalf("keep command: exit %d, stderr:\n%s", r.code, r.stderr)
	}
	if !strings.Contains(r.stderr, "env removed MODE") {
		t.Errorf("stderr does not report the env change:\n%s", r.stderr)
	}

	// Explicit removal goes through and sends the reduced spec.
	r = g.run(t, "", "deploy", "thing", "--image", "ghcr.io/o/thing:new", "--port", "8080",
		"--drop", "volume", "--drop", "database", "--secret", "STRIPE_KEY", "--drop", "secret:SMTP_PASS")
	if r.code != ExitOK {
		t.Fatalf("drop: exit %d, stderr:\n%s", r.code, r.stderr)
	}
	last := g.puts[len(g.puts)-1]
	if _, ok := last["volume"]; ok || last["database"] != false || fmt.Sprint(last["secrets"]) != "[STRIPE_KEY]" {
		t.Errorf("spec after drop = %v", last)
	}

	// Contradictory or unknown --drop values are usage errors.
	for _, args := range [][]string{
		{"--volume", "1Gi", "--drop", "volume"},
		{"--drop", "everything"},
		{"--secret", "A", "--drop", "secret:A"},
	} {
		r = g.run(t, "", append([]string{"deploy", "thing", "--image", "ghcr.io/o/thing:x", "--port", "8080"}, args...)...)
		if r.code != ExitUsage {
			t.Errorf("%v: exit %d", args, r.code)
		}
	}
}

func TestDeployUsageErrors(t *testing.T) {
	g := newSvcGateway(t)
	for _, args := range [][]string{
		{"thing", "--port", "8080"},
		{"thing", "--image", "ghcr.io/o/x:1"},
		{"Thing", "--image", "ghcr.io/o/x:1", "--port", "8080"},
		{"metrics", "--image", "ghcr.io/o/x:1", "--port", "8080"},
		{"thing", "--image", "ghcr.io/o/x:1", "--port", "80"},
		{"thing", "--image", "ghcr.io/o/x:1", "--port", "8080", "--size", "large"},
		{"thing", "--image", "ghcr.io/o/x:1", "--port", "8080", "--env", "lower=1"},
		{"thing", "--image", "ghcr.io/o/x:1", "--port", "8080", "--secret", "KEY=value"},
		{"thing", "--image", "ghcr.io/o/x:1", "--port", "8080", "--volume", "10Gi"},
		{"thing", "--image", "ghcr.io/o/x:1", "--port", "8080", "--health-path", "healthz"},
	} {
		r := g.run(t, "", append([]string{"deploy"}, args...)...)
		if r.code != ExitUsage {
			t.Errorf("%v: exit %d", args, r.code)
		}
	}
	if len(g.reqs) != 0 {
		t.Errorf("requests sent: %v", g.reqs)
	}
}

func TestDBCreateKeepsSpec(t *testing.T) {
	g := newSvcGateway(t)
	g.seed("thing", map[string]any{"image": "ghcr.io/o/thing:1", "port": 8080, "volume": "1Gi",
		"secrets": []any{"K"}, "future_field": "kept"})
	g.statuses = []string{"ready"}
	r := g.run(t, "", "db", "create", "thing")
	if r.code != ExitOK {
		t.Fatalf("exit %d, stderr:\n%s", r.code, r.stderr)
	}
	p := g.puts[0]
	if p["database"] != true || p["volume"] != "1Gi" || p["future_field"] != "kept" || fmt.Sprint(p["secrets"]) != "[K]" {
		t.Errorf("PUT = %v", p)
	}
	r = g.run(t, "", "db", "create", "thing")
	if r.code != ExitOK || !strings.Contains(r.stdout, "already has a database") || len(g.puts) != 1 {
		t.Errorf("second db create: exit %d stdout %q puts %d", r.code, r.stdout, len(g.puts))
	}
	r = g.run(t, "", "db", "create", "nope")
	if r.code != ExitError || !strings.Contains(r.stderr, "deploy it first") {
		t.Errorf("missing service: exit %d stderr %s", r.code, r.stderr)
	}
}

func TestStatusLogsRm(t *testing.T) {
	g := newSvcGateway(t)
	g.seed("thing", map[string]any{"image": "ghcr.io/o/thing:1", "port": 8080, "database": true, "secrets": []any{"K"}})
	g.logs[false] = "line 1\nline 2\n"

	r := g.run(t, "", "status")
	if r.code != ExitOK || !strings.Contains(r.stdout, "thing") || !strings.Contains(r.stdout, "ready") {
		t.Errorf("status list: exit %d stdout %s", r.code, r.stdout)
	}
	r = g.run(t, "", "status", "thing")
	for _, s := range []string{"status:", "ready", "database:", "secrets:", "K", "https://svc.example.ts.net/thing/"} {
		if !strings.Contains(r.stdout, s) {
			t.Errorf("status thing missing %q:\n%s", s, r.stdout)
		}
	}
	r = g.run(t, "", "logs", "thing", "--tail", "2", "--since", "10m", "--previous")
	if r.stdout != "" || r.code != ExitOK { // previous logs are empty in the fake
		t.Errorf("logs --previous: exit %d stdout %q", r.code, r.stdout)
	}
	if q := g.reqs[len(g.reqs)-1]; !strings.Contains(q, "tail=2") || !strings.Contains(q, "since=10m") || !strings.Contains(q, "previous=true") {
		t.Errorf("logs query = %s", q)
	}
	r = g.run(t, "", "logs", "thing")
	if r.stdout != "line 1\nline 2\n" {
		t.Errorf("logs = %q", r.stdout)
	}
	if r = g.run(t, "", "logs", "thing", "--tail", "6000"); r.code != ExitUsage {
		t.Errorf("--tail 6000: exit %d", r.code)
	}
	r = g.run(t, "", "service", "rm", "thing", "--purge")
	if r.code != ExitOK || g.reqs[len(g.reqs)-1] != "DELETE /v1/services/thing?purge=true" {
		t.Errorf("rm --purge: exit %d reqs %v", r.code, g.reqs)
	}
}

func TestSecretSetRefusesArgumentValue(t *testing.T) {
	g := newSvcGateway(t)
	const value = "sk_live_supersecret"
	for _, args := range [][]string{
		{"secret", "set", "thing", "STRIPE_KEY", value},
		{"secret", "set", "thing", "STRIPE_KEY=" + value},
		{"secret", "set", "thing", "STRIPE_KEY", "--value=" + value},
		{"--json", "secret", "set", "thing", "STRIPE_KEY", value},
	} {
		r := g.run(t, "", args...)
		if r.code != ExitUsage {
			t.Errorf("%v: exit %d", args, r.code)
		}
		if strings.Contains(r.stdout+r.stderr, value) {
			t.Errorf("%v: output echoes the value:\n%s%s", args, r.stdout, r.stderr)
		}
	}
	if len(g.reqs) != 0 {
		t.Errorf("requests sent: %v", g.reqs)
	}
}

func TestSecretSetFromStdin(t *testing.T) {
	g := newSvcGateway(t)
	r := g.run(t, "sk_live_abc\n", "secret", "set", "thing", "STRIPE_KEY")
	if r.code != ExitOK {
		t.Fatalf("exit %d, stderr:\n%s", r.code, r.stderr)
	}
	if g.secrets["thing/STRIPE_KEY"] != "sk_live_abc" {
		t.Errorf("stored = %q", g.secrets["thing/STRIPE_KEY"])
	}
	if strings.Contains(r.stdout+r.stderr, "sk_live_abc") {
		t.Errorf("output echoes the value")
	}
	if r = g.run(t, "", "secret", "set", "thing", "STRIPE_KEY"); r.code != ExitUsage {
		t.Errorf("empty value: exit %d", r.code)
	}
	if r = g.run(t, strings.Repeat("x", maxSecretBytes+1), "secret", "set", "thing", "STRIPE_KEY"); r.code != ExitUsage {
		t.Errorf("oversized value: exit %d", r.code)
	}
	// A full-size value, CRLF, then more input: refused, not stored cut short.
	g.reqs = nil
	if r = g.run(t, strings.Repeat("x", maxSecretBytes)+"\r\nmore", "secret", "set", "thing", "STRIPE_KEY"); r.code != ExitUsage {
		t.Errorf("oversized value hidden behind CRLF: exit %d", r.code)
	}
	if len(g.reqs) != 0 {
		t.Errorf("a truncated value was sent")
	}
	if r = g.run(t, strings.Repeat("x", maxSecretBytes)+"\r\n", "secret", "set", "thing", "STRIPE_KEY"); r.code != ExitOK {
		t.Errorf("largest value with CRLF: exit %d %s", r.code, r.stderr)
	}
}

func TestOwnerCommandsRequests(t *testing.T) {
	g := newFakeGateway(t, map[string]response{
		"POST /v1/services/thing/protect":     {200, `{"name":"thing","protected":true}`},
		"DELETE /v1/services/thing/protect":   {200, `{"name":"thing","protected":false}`},
		"PUT /v1/services/thing/repo":         {200, `{"name":"thing"}`},
		"GET /v1/services/thing/secrets":      {200, `{"secrets":["A","B"]}`},
		"DELETE /v1/services/thing/secrets/A": {204, ``},
	})
	for _, args := range [][]string{
		{"protect", "thing"}, {"unprotect", "thing"}, {"service", "repo", "thing", "o/thing"},
		{"secret", "list", "thing"}, {"secret", "rm", "thing", "A"},
	} {
		if r := g.run(t, "", args...); r.code != ExitOK {
			t.Errorf("%v: exit %d stderr %s", args, r.code, r.stderr)
		}
	}
	if got := g.requests[2].Body["repo"]; got != "o/thing" {
		t.Errorf("repo body = %v", got)
	}

	nonAdmin := newFakeGateway(t, map[string]response{"POST /v1/services/thing/protect": {403, `{"error":{"code":"admin_required","message":"admin only"}}`}})
	if r := nonAdmin.run(t, "", "protect", "thing"); r.code != ExitForbidden {
		t.Errorf("non-admin protect: exit %d", r.code)
	}
}

func TestServiceNameAndPromptLimits(t *testing.T) {
	for _, name := range []string{"kustomization", "postgres", "thing-", "Thing", ""} {
		if err := checkServiceName(name); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	if err := checkServiceName("thing-2"); err != nil {
		t.Errorf("thing-2: %v", err)
	}
	if err := checkPromptLength([]byte(strings.Repeat("x", maxPromptBytes) + "\r\n")); err != nil {
		t.Errorf("longest prompt value: %v", err)
	}
	// What a terminal hands over after cutting a long line.
	for _, n := range []int{1023, 4095} {
		if err := checkPromptLength([]byte(strings.Repeat("x", n) + "\n")); err == nil {
			t.Errorf("%d bytes from a prompt accepted", n)
		}
	}
}
