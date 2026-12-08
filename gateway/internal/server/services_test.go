package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/github"
	"agent-platform/gateway/internal/kube"
	"agent-platform/gateway/internal/service"
	"agent-platform/gateway/internal/servicerepo"
)

// ---- fakes ----

type fakePG struct {
	mu      sync.Mutex
	roles   map[string]string // db -> password
	ensures []string          // "db reset=bool"
	drops   []string
	err     error
	n       int
}

func (f *fakePG) Ensure(ctx context.Context, db string, reset bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures = append(f.ensures, fmt.Sprintf("%s reset=%v", db, reset))
	if f.err != nil {
		return "", f.err
	}
	if _, ok := f.roles[db]; ok && !reset {
		return "", nil
	}
	f.n++
	pw := fmt.Sprintf("dbpassword%dXYZ", f.n)
	f.roles[db] = pw
	return "postgres://" + db + ":" + pw + "@postgres.agent-platform.svc.cluster.local:5432/" + db + "?sslmode=disable", nil
}

func (f *fakePG) Drop(ctx context.Context, db string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.drops = append(f.drops, db)
	delete(f.roles, db)
	return nil
}

type fakeCommits struct {
	onDefault map[string]bool // repo@sha
	known     map[string]bool
	err       error
	calls     int
}

func (f *fakeCommits) CommitOnDefaultBranch(ctx context.Context, repo, sha string) (bool, string, error) {
	f.calls++
	if f.err != nil {
		return false, "", f.err
	}
	if !f.known[repo+"@"+sha] {
		return false, "", github.ErrNotFound
	}
	return f.onDefault[repo+"@"+sha], "main", nil
}

type fakePoker struct {
	mu  sync.Mutex
	n   int
	err error
}

func (f *fakePoker) Poke(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return f.err
}

func (f *fakePoker) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// syncBuffer collects log output from concurrent goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ---- harness ----

const svcBase = "https://svc.tail1234.ts.net"

type svcEnv struct {
	*storageEnv
	repo    *servicerepo.Memory
	kube    *kube.Fake
	pg      *fakePG
	commits *fakeCommits
	poker   *fakePoker
	logs    *syncBuffer
}

func newServiceEnv(t *testing.T, opts ...func(*Config)) *svcEnv {
	t.Helper()
	e := &svcEnv{
		repo:    servicerepo.NewMemory(),
		kube:    kube.NewFake(),
		pg:      &fakePG{roles: map[string]string{}},
		commits: &fakeCommits{onDefault: map[string]bool{}, known: map[string]bool{}},
		poker:   &fakePoker{},
		logs:    &syncBuffer{},
	}
	e.storageEnv = newStorageEnv(t, append([]func(*Config){func(c *Config) {
		c.Logger = slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		c.Services = ServicesConfig{
			Repo: e.repo, Receiver: e.poker, Cluster: e.kube, Databases: e.pg, Commits: e.commits,
			ImageAllow: []string{"ghcr.io/owner/"}, BaseURL: svcBase + "/",
		}
	}}, opts...)...)
	t.Cleanup(e.srv.WaitBackground)
	return e
}

func spec(image string, extra ...any) map[string]any {
	m := map[string]any{"image": image, "port": 8080}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i].(string)] = extra[i+1]
	}
	return m
}

func (e *svcEnv) deploy(token, name string, body any) resp {
	e.t.Helper()
	return e.do("PUT", "/v1/services/"+name, token, body)
}

func (e *svcEnv) raw(method, path, token, body string) resp {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, req)
	r := resp{code: w.Code, raw: w.Body.String()}
	_ = json.Unmarshal(w.Body.Bytes(), &r.body)
	return r
}

// releaseSpec reads the committed spec back from the repository.
func (e *svcEnv) releaseSpec(name string) service.Spec {
	e.t.Helper()
	b, ok := e.repo.Raw(name)
	if !ok {
		e.t.Fatalf("no services/%s.yaml", name)
	}
	s, err := service.ParseRelease(name, b)
	if err != nil {
		e.t.Fatalf("parse release: %v\n%s", err, b)
	}
	return s
}

// markReady makes the cluster show the committed spec rolled out.
func (e *svcEnv) markReady(name string) {
	e.t.Helper()
	s := e.releaseSpec(name)
	vals, _ := json.Marshal(service.Values{Name: name, Spec: s})
	e.kube.Mu.Lock()
	defer e.kube.Mu.Unlock()
	e.kube.HelmReleases[name] = &kube.HelmRelease{Generation: 1, ObservedGeneration: 1, Values: vals,
		Conditions: []kube.Condition{{Type: "Ready", Status: "True", Reason: "InstallSucceeded"}}}
	e.kube.Deployments[name] = &kube.Deployment{Generation: 1, ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1,
		ReadyReplicas: 1, AvailableReplicas: 1, Selector: map[string]string{"app": name}}
	e.kube.PodsByService[name] = []kube.Pod{{Name: name + "-abc-1", Created: e.clock, Images: []string{s.Image},
		Containers: []kube.ContainerStatus{{Name: "app", Image: s.Image, Ready: true}}}}
}

func authSA(ns, name string) auth.ServiceAccount {
	return auth.ServiceAccount{Namespace: ns, Name: name}
}

const sha1 = "0123456789abcdef0123456789abcdef01234567"

// ---- tests ----

func TestServicesUnavailableWithoutRepo(t *testing.T) {
	e := newServiceEnv(t, func(c *Config) { c.Services = ServicesConfig{} })
	n := 0
	for _, rt := range e.srv.Routes() {
		if !strings.HasPrefix(rt.Pattern, "/v1/services") {
			continue
		}
		n++
		path := strings.NewReplacer("{name}", "thing", "{key}", "API_KEY").Replace(rt.Pattern)
		r := e.raw(rt.Method, path, e.adminKey, `{"image":"ghcr.io/owner/x:1","port":8080,"repo":"o/r"}`)
		if r.code != 400 || errCode(r) != "storage_unavailable" {
			t.Errorf("%s %s: %d %s", rt.Method, path, r.code, r.raw)
		}
	}
	if n < 11 {
		t.Fatalf("only %d service routes", n)
	}
	// The rest of the gateway still works.
	if r := e.do("GET", "/v1/whoami", e.adminKey, nil); r.code != 200 {
		t.Fatal(r.raw)
	}
}

func TestDeployLifecycle(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	other := e.identity("other", "agent")

	r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1", "env", map[string]string{"MODE": "prod"}, "volume", "1Gi"))
	if r.code != 202 || r.str("status") != "pending" || r.str("name") != "thing" || r.str("owner") != "builder" {
		t.Fatalf("deploy: %d %s", r.code, r.raw)
	}
	if r.str("url") != svcBase+"/thing/" || r.str("internal_url") != "http://thing.services.svc.cluster.local:8080" ||
		r.body["public"] != false || r.body["protected"] != false || r.str("updated_at") != rfc3339(e.clock) {
		t.Fatalf("deploy view: %s", r.raw)
	}
	if r.str("spec", "size") != "small" || r.str("spec", "image") != "ghcr.io/owner/thing:v1" {
		t.Fatalf("spec: %s", r.raw)
	}
	got := e.releaseSpec("thing")
	if got.Image != "ghcr.io/owner/thing:v1" || got.Env["MODE"] != "prod" || got.Volume != "1Gi" || got.Size != "small" {
		t.Fatalf("committed spec %+v", got)
	}
	if len(e.repo.Commits) != 1 || e.repo.Commits[0] != "create service thing (by builder)" {
		t.Fatalf("commits %v", e.repo.Commits)
	}
	e.srv.WaitBackground()
	if e.poker.count() != 1 {
		t.Fatalf("pokes %d", e.poker.count())
	}

	// Until Flux applies it, status is pending; then ready.
	if r := e.do("GET", "/v1/services/thing", agent, nil); r.code != 200 || r.str("status") != "pending" {
		t.Fatalf("show pending: %d %s", r.code, r.raw)
	}
	e.markReady("thing")
	if r := e.do("GET", "/v1/services/thing", agent, nil); r.str("status") != "ready" || r.str("message") != "" {
		t.Fatalf("show ready: %s", r.raw)
	}

	// The body is the whole desired state: fields left out return to defaults.
	e.clock = e.clock.Add(time.Minute)
	r = e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v2", "size", "medium"))
	if r.code != 202 || r.str("updated_at") != rfc3339(e.clock) {
		t.Fatalf("redeploy: %d %s", r.code, r.raw)
	}
	got = e.releaseSpec("thing")
	if got.Image != "ghcr.io/owner/thing:v2" || len(got.Env) != 0 || got.Volume != "" || got.Size != "medium" {
		t.Fatalf("redeployed spec %+v", got)
	}
	if e.repo.Commits[1] != "update service thing (by builder)" {
		t.Fatalf("commits %v", e.repo.Commits)
	}
	// The cluster still runs v1: pending until the new values arrive.
	if r := e.do("GET", "/v1/services/thing", agent, nil); r.str("status") != "pending" || !strings.Contains(r.str("message"), "latest change") {
		t.Fatalf("stale cluster: %s", r.raw)
	}
	e.markReady("thing")

	// Listing: callers see their own; admin all.
	e.deploy(other, "other-svc", spec("ghcr.io/owner/other:v1"))
	list := func(token string) []string {
		r := e.do("GET", "/v1/services", token, nil)
		if r.code != 200 {
			t.Fatalf("list: %d %s", r.code, r.raw)
		}
		var names []string
		for _, s := range r.body["services"].([]any) {
			names = append(names, s.(map[string]any)["name"].(string))
		}
		return names
	}
	if got := strings.Join(list(agent), ","); got != "thing" {
		t.Fatalf("agent list %q", got)
	}
	if got := strings.Join(list(e.adminKey), ","); got != "other-svc,thing" {
		t.Fatalf("admin list %q", got)
	}

	// Delete: owner may; the release goes, the ownership stays.
	if r := e.do("DELETE", "/v1/services/thing", other, nil); r.code != 403 {
		t.Fatalf("other deletes: %d %s", r.code, r.raw)
	}
	if r := e.do("DELETE", "/v1/services/thing", agent, nil); r.code != 204 {
		t.Fatalf("delete: %d %s", r.code, r.raw)
	}
	if _, ok := e.repo.Raw("thing"); ok {
		t.Fatal("release file still there")
	}
	if r := e.do("GET", "/v1/services/thing", agent, nil); r.code != 404 {
		t.Fatalf("show deleted: %d %s", r.code, r.raw)
	}
	if r := e.do("DELETE", "/v1/services/thing", agent, nil); r.code != 404 {
		t.Fatalf("delete twice: %d %s", r.code, r.raw)
	}
	// Nobody else can take the name and inherit its data.
	if r := e.deploy(other, "thing", spec("ghcr.io/owner/x:1")); r.code != 403 || errCode(r) != "forbidden" {
		t.Fatalf("name taken after delete: %d %s", r.code, r.raw)
	}
	if r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v3")); r.code != 202 {
		t.Fatalf("owner redeploys: %d %s", r.code, r.raw)
	}
}

func TestDeployOwnershipAndAdmin(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	other := e.identity("other", "agent")
	e.reviewer.tokens["sa-tok"] = authSA("agents-main", "agent")

	if r := e.deploy("sa-tok", "thing", spec("ghcr.io/owner/thing:v1")); r.code != 202 || r.str("owner") != "sa:agents-main:agent" {
		t.Fatalf("sa deploy: %d %s", r.code, r.raw)
	}
	for _, tok := range []string{agent, other} {
		if r := e.deploy(tok, "thing", spec("ghcr.io/owner/thing:v2")); r.code != 403 || errCode(r) != "forbidden" {
			t.Fatalf("non-owner deploy: %d %s", r.code, r.raw)
		}
		if r := e.do("GET", "/v1/services/thing", tok, nil); r.code != 403 {
			t.Fatalf("non-owner show: %d %s", r.code, r.raw)
		}
		if r := e.do("GET", "/v1/services/thing/logs", tok, nil); r.code != 403 {
			t.Fatalf("non-owner logs: %d %s", r.code, r.raw)
		}
		if r := e.do("GET", "/v1/services/thing/secrets", tok, nil); r.code != 403 {
			t.Fatalf("non-owner secrets: %d %s", r.code, r.raw)
		}
	}
	if r := e.do("GET", "/v1/services/absent", agent, nil); r.code != 404 {
		t.Fatalf("absent: %d %s", r.code, r.raw)
	}
	// Admin may update any service; the owner stays.
	if r := e.deploy(e.adminKey, "thing", spec("ghcr.io/owner/thing:v2")); r.code != 202 || r.str("owner") != "sa:agents-main:agent" {
		t.Fatalf("admin update: %d %s", r.code, r.raw)
	}
	// A file nobody owns (added by hand) is only the admin's to deploy.
	content, _ := service.RenderRelease("handmade", service.Spec{Image: "ghcr.io/owner/h:1", Port: 8080})
	e.repo.SetRaw("handmade", content)
	if r := e.deploy(agent, "handmade", spec("ghcr.io/owner/h:2")); r.code != 403 {
		t.Fatalf("agent takes over handmade: %d %s", r.code, r.raw)
	}
	if r := e.do("GET", "/v1/services/handmade", e.adminKey, nil); r.code != 200 || r.str("owner") != "" {
		t.Fatalf("admin shows handmade: %d %s", r.code, r.raw)
	}
}

func TestDeployValidation(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	cases := []struct {
		name string
		body string
		code int
		ec   string
	}{
		{"thing", `{"image":"ghcr.io/owner/thing:v1"}`, 400, "invalid_request"},
		{"thing", `{"image":"ghcr.io/owner/thing:v1","port":80}`, 400, "invalid_request"},
		{"thing", `{"image":"ghcr.io/owner/thing:v1","port":8080,"size":"huge"}`, 400, "invalid_request"},
		{"thing", `{"image":"ghcr.io/owner/thing:v1","port":8080,"namespace":"kube-system"}`, 400, "invalid_request"},
		{"thing", `{"image":"ghcr.io/owner/thing:v1","port":8080,"name":"other"}`, 400, "invalid_request"},
		{"thing", `{"image":"ghcr.io/owner/thing:v1","port":8080,"env":{"bad key":"x"}}`, 400, "invalid_request"},
		{"thing", `{"image":"ghcr.io/owner/thing:v1","port":8080,"secrets":["../svc-other"]}`, 400, "invalid_request"},
		{"thing", `{"image":"ghcr.io/owner/thing:v1","port":8080,"volume":"10Gi"}`, 400, "invalid_request"},
		{"thing", `{"image":"ghcr.io/owner/thing:v1","port":8080,"health_path":"x"}`, 400, "invalid_request"},
		{"thing", `{"image":"ghcr.io/owner/thing:v1","port":8080,"env":{"DATABASE_URL":"postgres://x"}}`, 400, "invalid_request"},
		{"thing", `not json`, 400, "invalid_request"},
		{"thing", `{"image":"docker.io/library/nginx:1","port":8080}`, 403, "forbidden"},
		{"thing", `{"image":"ghcr.io/owner-evil/thing:1","port":8080}`, 403, "forbidden"},
		{"Thing", `{"image":"ghcr.io/owner/thing:v1","port":8080}`, 400, "invalid_request"},
		{"healthz", `{"image":"ghcr.io/owner/thing:v1","port":8080}`, 400, "invalid_request"},
		{"postgres", `{"image":"ghcr.io/owner/thing:v1","port":8080}`, 400, "invalid_request"},
		{"thing-", `{"image":"ghcr.io/owner/thing:v1","port":8080}`, 400, "invalid_request"},
		{"a%2Fb", `{"image":"ghcr.io/owner/thing:v1","port":8080}`, 400, "invalid_request"},
	}
	for _, c := range cases {
		r := e.raw("PUT", "/v1/services/"+c.name, agent, c.body)
		if r.code != c.code || errCode(r) != c.ec {
			t.Errorf("%s %s: %d %s", c.name, c.body, r.code, r.raw)
		}
	}
	if len(e.repo.Commits) != 0 {
		t.Fatalf("refused deploys committed: %v", e.repo.Commits)
	}
	if v := e.srv.mDeploys.Value("invalid"); v < 10 {
		t.Fatalf("invalid deploys metric %v", v)
	}
}

// An agent that read hostile content controls every spec field. Whatever
// it sends, the committed file is one release in namespace services with
// the fixed chart and ServiceAccount, and its values hold exactly the
// spec.
func TestDeployHostileInputs(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	hostile := map[string]string{
		"A": "x\nnamespace: kube-system",
		"B": "\n---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: svc-other\n  namespace: services\n",
		"C": "{{ .Values.secrets }} ${X} $(id)",
		"D": "*alias <<: &anchor !!binary",
		"E": "  serviceAccountName: cluster-admin\n  chart:\n    spec:\n      chart: ./evil",
	}
	r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1", "env", hostile))
	if r.code != 202 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	b, _ := e.repo.Raw("thing")
	s, err := service.ParseRelease("thing", b) // refuses anything off-shape
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	for k, v := range hostile {
		if s.Env[k] != v {
			t.Fatalf("env %s changed: %q\n%s", k, s.Env[k], b)
		}
	}
	// Exactly one YAML document, whose fixed fields are untouched.
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var docs []map[string]any
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			break
		}
		docs = append(docs, d)
	}
	hrSpec := docs[0]["spec"].(map[string]any)
	if len(docs) != 1 || hrSpec["serviceAccountName"] != service.InstallerAccount ||
		docs[0]["metadata"].(map[string]any)["namespace"] != "services" ||
		hrSpec["chart"].(map[string]any)["spec"].(map[string]any)["chart"] != service.ChartPath {
		t.Fatalf("file:\n%s", b)
	}
	// A secret name that tries to reach another service's Secret is not a
	// valid name, so it never reaches the cluster.
	r = e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1", "secrets", []string{"svc-other/KEY"}))
	if r.code != 400 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
}

func TestSecretsAPI(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	other := e.identity("other", "agent")
	viewer := e.identity("panel", "viewer")

	// Works before the service exists, admin only.
	if r := e.raw("PUT", "/v1/services/thing/secrets/STRIPE_KEY", agent, "sk_live"); r.code != 403 || errCode(r) != "forbidden" {
		t.Fatalf("agent sets: %d %s", r.code, r.raw)
	}
	if r := e.raw("PUT", "/v1/services/thing/secrets/STRIPE_KEY", e.adminKey, "sk_live_1"); r.code != 204 {
		t.Fatalf("admin sets: %d %s", r.code, r.raw)
	}
	if v, ok := e.kube.Secret("thing", "STRIPE_KEY"); !ok || string(v) != "sk_live_1" {
		t.Fatalf("stored %q", v)
	}
	for _, c := range []struct{ key, body string }{
		{"lower", "x"}, {"DATABASE_URL", "postgres://evil"}, {"A-B", "x"},
	} {
		if r := e.raw("PUT", "/v1/services/thing/secrets/"+c.key, e.adminKey, c.body); r.code != 400 {
			t.Errorf("key %s: %d %s", c.key, r.code, r.raw)
		}
	}
	if r := e.raw("PUT", "/v1/services/thing/secrets/BIG", e.adminKey, strings.Repeat("x", maxSecretBytes+1)); r.code != 413 {
		t.Fatalf("too large: %d %s", r.code, r.raw)
	}
	if r := e.raw("PUT", "/v1/services/thing/secrets/MAX", e.adminKey, strings.Repeat("x", maxSecretBytes)); r.code != 204 {
		t.Fatalf("at the limit: %d %s", r.code, r.raw)
	}

	if r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1", "secrets", []string{"STRIPE_KEY"})); r.code != 202 {
		t.Fatalf("deploy: %d %s", r.code, r.raw)
	}
	e.markReady("thing")
	// Names only, for owner, admin and viewer.
	for _, tok := range []string{agent, e.adminKey, viewer} {
		r := e.do("GET", "/v1/services/thing/secrets", tok, nil)
		if r.code != 200 || !strings.Contains(r.raw, `"secrets":["MAX","STRIPE_KEY"]`) || strings.Contains(r.raw, "sk_live") {
			t.Fatalf("list: %d %s", r.code, r.raw)
		}
	}
	if r := e.do("GET", "/v1/services/thing/secrets", other, nil); r.code != 403 {
		t.Fatalf("other lists: %d %s", r.code, r.raw)
	}
	// Changing a secret restarts the service.
	e.raw("PUT", "/v1/services/thing/secrets/STRIPE_KEY", e.adminKey, "sk_live_2")
	if strings.Join(e.kube.Restarts, ",") != "thing" {
		t.Fatalf("restarts %v", e.kube.Restarts)
	}
	if r := e.raw("DELETE", "/v1/services/thing/secrets/MAX", agent, ""); r.code != 403 {
		t.Fatalf("agent deletes: %d %s", r.code, r.raw)
	}
	if r := e.raw("DELETE", "/v1/services/thing/secrets/MAX", e.adminKey, ""); r.code != 204 {
		t.Fatalf("delete: %d %s", r.code, r.raw)
	}
	if r := e.raw("DELETE", "/v1/services/thing/secrets/MAX", e.adminKey, ""); r.code != 404 {
		t.Fatalf("delete twice: %d %s", r.code, r.raw)
	}
	if r := e.raw("DELETE", "/v1/services/thing/secrets/DATABASE_URL", e.adminKey, ""); r.code != 400 {
		t.Fatalf("delete DATABASE_URL: %d %s", r.code, r.raw)
	}
	if len(e.kube.Restarts) != 2 {
		t.Fatalf("restarts %v", e.kube.Restarts)
	}
}

func TestDeployNamesUnsetSecret(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	e.raw("PUT", "/v1/services/thing/secrets/SET_KEY", e.adminKey, "v")

	r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1", "secrets", []string{"SET_KEY", "STRIPE_KEY", "OTHER_KEY"}))
	if r.code != 403 || errCode(r) != "grant_required" || r.str("error", "owner_command") != "ap secret set thing OTHER_KEY" ||
		r.body["error"].(map[string]any)["owner_notified"] != true {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if !strings.Contains(r.str("error", "message"), "OTHER_KEY, STRIPE_KEY") {
		t.Fatalf("message %s", r.raw)
	}
	if len(e.repo.Commits) != 0 {
		t.Fatal("committed a deploy with unset secrets")
	}
	e.srv.ProcessDue(context.Background())
	msgs := e.tg.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "ap secret set thing OTHER_KEY") {
		t.Fatalf("owner notice %+v", msgs)
	}
	// Once set, the deploy goes through.
	e.raw("PUT", "/v1/services/thing/secrets/STRIPE_KEY", e.adminKey, "v")
	e.raw("PUT", "/v1/services/thing/secrets/OTHER_KEY", e.adminKey, "v")
	if r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1", "secrets", []string{"SET_KEY", "STRIPE_KEY", "OTHER_KEY"})); r.code != 202 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	// Without the Kubernetes API, secrets cannot be checked.
	e2 := newServiceEnv(t, func(c *Config) { c.Services.Cluster = nil })
	a2 := e2.identity("builder", "agent")
	if r := e2.deploy(a2, "thing", spec("ghcr.io/owner/thing:v1", "secrets", []string{"K"})); r.code != 400 || errCode(r) != "storage_unavailable" {
		t.Fatalf("no cluster: %d %s", r.code, r.raw)
	}
	if r := e2.deploy(a2, "thing", spec("ghcr.io/owner/thing:v1")); r.code != 202 || r.str("status") != "pending" {
		t.Fatalf("no cluster, no secrets: %d %s", r.code, r.raw)
	}
	if r := e2.do("GET", "/v1/services/thing", a2, nil); r.str("status") != "pending" || !strings.Contains(r.str("message"), "not available") {
		t.Fatalf("no cluster status: %s", r.raw)
	}
}

func TestDatabases(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")

	if r := e.deploy(agent, "my-thing", spec("ghcr.io/owner/thing:v1", "database", true)); r.code != 202 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	url, ok := e.kube.Secret("my-thing", "DATABASE_URL")
	if !ok || !strings.HasPrefix(string(url), "postgres://svc_my_thing:dbpassword1XYZ@") {
		t.Fatalf("DATABASE_URL %q", url)
	}
	// Idempotent: the URL exists, so the password is kept.
	e.deploy(agent, "my-thing", spec("ghcr.io/owner/thing:v2", "database", true))
	if strings.Join(e.pg.ensures, ";") != "svc_my_thing reset=true;svc_my_thing reset=false" {
		t.Fatalf("ensures %v", e.pg.ensures)
	}
	if again, _ := e.kube.Secret("my-thing", "DATABASE_URL"); string(again) != string(url) {
		t.Fatal("DATABASE_URL changed")
	}
	// Turning it off, or deleting, keeps the data.
	e.deploy(agent, "my-thing", spec("ghcr.io/owner/thing:v3"))
	if r := e.do("DELETE", "/v1/services/my-thing", agent, nil); r.code != 204 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if len(e.pg.drops) != 0 {
		t.Fatal("dropped on delete")
	}
	if _, ok := e.kube.Secret("my-thing", "DATABASE_URL"); !ok {
		t.Fatal("secret removed on delete")
	}
	// Purge is admin only, and removes database, secrets and volume.
	if r := e.do("DELETE", "/v1/services/my-thing?purge=true", agent, nil); r.code != 403 {
		t.Fatalf("agent purge: %d %s", r.code, r.raw)
	}
	e.kube.VolumeClaims["my-thing"] = true
	if r := e.do("DELETE", "/v1/services/my-thing?purge=true", e.adminKey, nil); r.code != 204 {
		t.Fatalf("purge: %d %s", r.code, r.raw)
	}
	if strings.Join(e.pg.drops, ",") != "svc_my_thing" || len(e.kube.Secrets["my-thing"]) != 0 || e.kube.VolumeClaims["my-thing"] {
		t.Fatalf("purge left drops=%v secrets=%v pvc=%v", e.pg.drops, e.kube.Secrets, e.kube.VolumeClaims)
	}
	// The name is free again.
	other := e.identity("other", "agent")
	if r := e.deploy(other, "my-thing", spec("ghcr.io/owner/x:1")); r.code != 202 || r.str("owner") != "other" {
		t.Fatalf("after purge: %d %s", r.code, r.raw)
	}
	if r := e.do("DELETE", "/v1/services/my-thing?purge=yes", e.adminKey, nil); r.code != 400 {
		t.Fatalf("bad purge value: %d %s", r.code, r.raw)
	}

	// A lost DATABASE_URL gets a new password.
	e.kube.DeleteSecretKey(context.Background(), "my-thing", "DATABASE_URL")
	e.deploy(other, "my-thing", spec("ghcr.io/owner/x:1", "database", true))
	if last := e.pg.ensures[len(e.pg.ensures)-1]; last != "svc_my_thing reset=true" {
		t.Fatalf("ensures %v", e.pg.ensures)
	}

	// Postgres failing: 503, nothing committed.
	e.pg.err = errors.New("connection refused")
	n := len(e.repo.Commits)
	if r := e.deploy(agent, "db-two", spec("ghcr.io/owner/x:1", "database", true)); r.code != 503 {
		t.Fatalf("pg down: %d %s", r.code, r.raw)
	}
	if len(e.repo.Commits) != n {
		t.Fatal("committed despite database failure")
	}
	// Without Postgres configured: storage_unavailable.
	e2 := newServiceEnv(t, func(c *Config) { c.Services.Databases = nil })
	a2 := e2.identity("builder", "agent")
	if r := e2.deploy(a2, "thing", spec("ghcr.io/owner/thing:v1", "database", true)); r.code != 400 || errCode(r) != "storage_unavailable" {
		t.Fatalf("no postgres: %d %s", r.code, r.raw)
	}
}

// Secret values and database passwords never reach logs or responses.
func TestSecretValuesNeverLeak(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	viewer := e.identity("panel", "viewer")
	const value = "sk_live_SUPERSECRETVALUE"
	e.raw("PUT", "/v1/services/thing/secrets/STRIPE_KEY", e.adminKey, value)
	e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1", "secrets", []string{"STRIPE_KEY"}, "database", true))
	e.markReady("thing")
	url, _ := e.kube.Secret("thing", "DATABASE_URL")
	password := "dbpassword1XYZ"
	if !strings.Contains(string(url), password) {
		t.Fatalf("url %s", url)
	}
	// A cluster failure on set, with an error that echoes the value.
	e.kube.Err = errors.New("admission webhook denied: data " + value)
	r := e.raw("PUT", "/v1/services/thing/secrets/STRIPE_KEY", e.adminKey, value)
	e.kube.Err = nil
	if r.code != 503 {
		t.Fatalf("%d %s", r.code, r.raw)
	}

	var bodies []string
	for _, tok := range []string{agent, e.adminKey, viewer} {
		for _, p := range []string{"/v1/services", "/v1/services/thing", "/v1/services/thing/secrets", "/v1/messages", "/v1/whoami"} {
			bodies = append(bodies, e.do("GET", p, tok, nil).raw)
		}
	}
	bodies = append(bodies, r.raw)
	m := e.do("GET", "/metrics", "", nil).raw
	b, _ := e.repo.Raw("thing")
	for _, secret := range []string{value, password} {
		for _, where := range append(bodies, e.logs.String(), m, string(b), strings.Join(e.repo.Commits, "\n")) {
			if strings.Contains(where, secret) {
				t.Fatalf("%q leaked into:\n%s", secret, where)
			}
		}
	}
	if !strings.Contains(e.logs.String(), "[redacted]") {
		t.Fatalf("expected the echoed value to be redacted in logs:\n%s", e.logs.String())
	}
}

func TestProtectedServices(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	img := "ghcr.io/owner/thing:" + sha1

	if r := e.do("POST", "/v1/services/thing/protect", e.adminKey, nil); r.code != 404 {
		t.Fatalf("protect before deploy: %d %s", r.code, r.raw)
	}
	e.deploy(agent, "thing", spec("ghcr.io/owner/thing:feature-x"))
	if r := e.do("POST", "/v1/services/thing/protect", agent, nil); r.code != 403 || errCode(r) != "forbidden" {
		t.Fatalf("agent protects: %d %s", r.code, r.raw)
	}
	// Protecting checks the image already deployed: a service must not be
	// marked protected while it runs something the rule refuses.
	protectRefused := func(want string) {
		t.Helper()
		r := e.do("POST", "/v1/services/thing/protect", e.adminKey, nil)
		if r.code != 403 || errCode(r) != "protected" || !strings.Contains(r.str("error", "message"), want) {
			t.Fatalf("want protect refused %q: %d %s", want, r.code, r.raw)
		}
		if g := e.do("GET", "/v1/services/thing", e.adminKey, nil); g.body["protected"] != false {
			t.Fatalf("refused protect set the flag: %s", g.raw)
		}
	}
	protectRefused("no repository on record")
	if r := e.do("PUT", "/v1/services/thing/repo", agent, map[string]string{"repo": "owner/thing"}); r.code != 403 {
		t.Fatalf("agent sets repo: %d %s", r.code, r.raw)
	}
	if r := e.do("PUT", "/v1/services/thing/repo", e.adminKey, map[string]string{"repo": "owner/../x"}); r.code != 400 {
		t.Fatalf("bad repo: %d %s", r.code, r.raw)
	}
	if r := e.do("PUT", "/v1/services/thing/repo", e.adminKey, map[string]string{"repo": "owner/thing"}); r.code != 200 || r.str("repo") != "owner/thing" {
		t.Fatalf("set repo: %d %s", r.code, r.raw)
	}
	protectRefused("40-character commit SHA")
	e.commits.known["owner/thing@"+sha1] = true
	e.commits.onDefault["owner/thing@"+sha1] = true
	// An approved tag with a digest: the runtime would pull the digest.
	if r := e.deploy(agent, "thing", spec(img+"@sha256:"+strings.Repeat("a", 64))); r.code != 202 {
		t.Fatalf("unprotected digest deploy: %d %s", r.code, r.raw)
	}
	protectRefused("40-character commit SHA")
	if r := e.deploy(agent, "thing", spec(img)); r.code != 202 {
		t.Fatalf("qualifying deploy: %d %s", r.code, r.raw)
	}
	e.commits.err = errors.New("github down")
	if r := e.do("POST", "/v1/services/thing/protect", e.adminKey, nil); r.code != 503 {
		t.Fatalf("protect with github down: %d %s", r.code, r.raw)
	}
	e.commits.err = nil
	if r := e.do("POST", "/v1/services/thing/protect", e.adminKey, nil); r.code != 200 || r.body["protected"] != true {
		t.Fatalf("protect: %d %s", r.code, r.raw)
	}
	refused := func(body map[string]any, want string) {
		t.Helper()
		r := e.deploy(agent, "thing", body)
		if r.code != 403 || errCode(r) != "protected" || !strings.Contains(r.str("error", "message"), want) {
			t.Fatalf("want protected %q: %d %s", want, r.code, r.raw)
		}
	}
	refused(spec("ghcr.io/owner/thing:main"), "40-character commit SHA")
	refused(spec(img+"@sha256:"+strings.Repeat("a", 64)), "40-character commit SHA")
	delete(e.commits.known, "owner/thing@"+sha1)
	delete(e.commits.onDefault, "owner/thing@"+sha1)
	refused(spec(img), "does not know commit")
	e.commits.known["owner/thing@"+sha1] = true
	refused(spec(img), "not on the default branch (main)")
	e.commits.onDefault["owner/thing@"+sha1] = true
	if r := e.deploy(agent, "thing", spec(img)); r.code != 202 || r.body["protected"] != true {
		t.Fatalf("protected deploy: %d %s", r.code, r.raw)
	}
	e.commits.err = errors.New("github down")
	if r := e.deploy(agent, "thing", spec(img)); r.code != 503 {
		t.Fatalf("github down: %d %s", r.code, r.raw)
	}
	e.commits.err = nil
	if r := e.do("DELETE", "/v1/services/thing/protect", e.adminKey, nil); r.code != 200 || r.body["protected"] != false {
		t.Fatalf("unprotect: %d %s", r.code, r.raw)
	}
	if r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:feature-y")); r.code != 202 {
		t.Fatalf("after unprotect: %d %s", r.code, r.raw)
	}
	if e.srv.mCommitChecks.Value("on_default_branch") != 2 || e.srv.mCommitChecks.Value("refused") < 4 {
		t.Fatal("commit check metrics")
	}
}

func TestSetRepoOnProtectedService(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	img := "ghcr.io/owner/thing:" + sha1
	setRepo := func(repo string) resp {
		return e.do("PUT", "/v1/services/thing/repo", e.adminKey, map[string]string{"repo": repo})
	}
	repoIs := func(want string) {
		t.Helper()
		rec, err := e.srv.loadRecord(context.Background(), "thing")
		if err != nil || rec == nil || rec.Repo != want || !rec.Protected {
			t.Fatalf("want repo %s, protected: %+v %v", want, rec, err)
		}
	}
	for _, repo := range []string{"owner/a", "owner/c"} {
		e.commits.known[repo+"@"+sha1], e.commits.onDefault[repo+"@"+sha1] = true, true
	}
	e.deploy(agent, "thing", spec(img))
	// Unprotected: any repository, and no commit check.
	if r := setRepo("owner/b"); r.code != 200 || e.commits.calls != 0 {
		t.Fatalf("unprotected set repo: %d %s, %d checks", r.code, r.raw, e.commits.calls)
	}
	setRepo("owner/a")
	if r := e.do("POST", "/v1/services/thing/protect", e.adminKey, nil); r.code != 200 {
		t.Fatalf("protect: %d %s", r.code, r.raw)
	}
	// Protected: the running image must qualify against the new repository.
	if r := setRepo("owner/b"); r.code != 403 || errCode(r) != "protected" {
		t.Fatalf("repo where the commit is unknown: %d %s", r.code, r.raw)
	}
	repoIs("owner/a")
	e.commits.err = errors.New("github down")
	if r := setRepo("owner/c"); r.code != 503 {
		t.Fatalf("github down: %d %s", r.code, r.raw)
	}
	e.commits.err = nil
	repoIs("owner/a")
	if r := setRepo("owner/c"); r.code != 200 {
		t.Fatalf("repo where the commit qualifies: %d %s", r.code, r.raw)
	}
	repoIs("owner/c")
	// No release: nothing is running, so nothing to check.
	if r := e.do("DELETE", "/v1/services/thing", agent, nil); r.code >= 300 {
		t.Fatalf("delete: %d %s", r.code, r.raw)
	}
	if r := setRepo("owner/b"); r.code != 200 {
		t.Fatalf("set repo without a release: %d %s", r.code, r.raw)
	}
}

func TestProtectWithoutRelease(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	e.deploy(agent, "thing", spec("ghcr.io/owner/thing:feature-x"))
	if r := e.do("DELETE", "/v1/services/thing", agent, nil); r.code >= 300 {
		t.Fatalf("delete: %d %s", r.code, r.raw)
	}
	// Nothing is running, so there is nothing to refuse; the next deploy is checked.
	if r := e.do("POST", "/v1/services/thing/protect", e.adminKey, nil); r.code != 200 || r.body["protected"] != true {
		t.Fatalf("protect without a release: %d %s", r.code, r.raw)
	}
	if r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:feature-x")); r.code != 403 || errCode(r) != "protected" {
		t.Fatalf("deploy to protected name: %d %s", r.code, r.raw)
	}
}

func TestServiceLogs(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	viewer := e.identity("panel", "viewer")
	e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1"))
	if r := e.do("GET", "/v1/services/thing/logs", agent, nil); r.code != 404 {
		t.Fatalf("no pods: %d %s", r.code, r.raw)
	}
	e.markReady("thing")
	e.kube.Logs["thing-abc-1"] = "<script>alert(1)</script>\nline two\n"
	for _, tok := range []string{agent, viewer, e.adminKey} {
		req := httptest.NewRequest("GET", "/v1/services/thing/logs?tail=10&since=90s&previous=true", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, req)
		if w.Code != 200 || w.Body.String() != e.kube.Logs["thing-abc-1"] ||
			w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("logs: %d %q %v", w.Code, w.Body.String(), w.Header())
		}
	}
	if o := e.kube.LastLogOpts; o.TailLines != 10 || o.SinceSeconds != 90 || !o.Previous || o.Container != "app" {
		t.Fatalf("options %+v", o)
	}
	e.do("GET", "/v1/services/thing/logs", agent, nil)
	if o := e.kube.LastLogOpts; o.TailLines != 200 || o.SinceSeconds != 0 || o.Previous {
		t.Fatalf("defaults %+v", o)
	}
	for _, q := range []string{"tail=0", "tail=5001", "tail=x", "since=-1m", "since=forever", "previous=maybe"} {
		if r := e.do("GET", "/v1/services/thing/logs?"+q, agent, nil); r.code != 400 {
			t.Errorf("%s: %d %s", q, r.code, r.raw)
		}
	}
	if r := e.do("GET", "/v1/services/thing/logs?tail=5000", agent, nil); r.code != 200 {
		t.Fatalf("tail=5000: %d", r.code)
	}
}

func TestStatusThroughAPI(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1"))
	e.markReady("thing")
	e.kube.Mu.Lock()
	e.kube.PodsByService["thing"][0].Containers[0].Ready = false
	e.kube.PodsByService["thing"][0].Containers[0].Waiting = &kube.State{Reason: "ImagePullBackOff", Message: "Back-off pulling image"}
	e.kube.EventList = []kube.Event{{Type: "Warning", Reason: "Failed", Message: "manifest unknown", Kind: "Pod", Name: "thing-abc-1", Last: e.clock}}
	e.kube.Mu.Unlock()
	for _, p := range []string{"/v1/services/thing", "/v1/services"} {
		r := e.do("GET", p, agent, nil)
		if !strings.Contains(r.raw, `"status":"failed"`) || !strings.Contains(r.raw, "image cannot be pulled") || !strings.Contains(r.raw, "manifest unknown") {
			t.Fatalf("%s: %s", p, r.raw)
		}
	}
	// A cluster error is not a failure: the CLI keeps polling.
	e.kube.Err = errors.New("timeout")
	if r := e.do("GET", "/v1/services/thing", agent, nil); r.code != 200 || r.str("status") != "pending" {
		t.Fatalf("cluster error: %d %s", r.code, r.raw)
	}
}

func TestFluxPokeAndRepoFailures(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	e.poker.err = errors.New("flux receiver: HTTP 500")
	if r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:v1")); r.code != 202 {
		t.Fatalf("poke failure fails deploy: %d %s", r.code, r.raw)
	}
	e.srv.WaitBackground()
	if e.srv.mFluxPokes.Value("error") != 1 {
		t.Fatal("poke error not counted")
	}
	// Repository down: 503 and the new name is not claimed.
	e.repo.Err = errors.New("github: HTTP 502")
	if r := e.deploy(agent, "new-svc", spec("ghcr.io/owner/thing:v1")); r.code != 503 || errCode(r) != "unavailable" {
		t.Fatalf("repo down: %d %s", r.code, r.raw)
	}
	if r := e.do("GET", "/v1/services", agent, nil); r.code != 503 {
		t.Fatalf("list with repo down: %d %s", r.code, r.raw)
	}
	e.repo.Err = nil
	other := e.identity("other", "agent")
	if r := e.deploy(other, "new-svc", spec("ghcr.io/owner/thing:v1")); r.code != 202 {
		t.Fatalf("name claimed by failed deploy: %d %s", r.code, r.raw)
	}
	// The write landed but its response was lost: the deployer keeps the
	// name, can retry, and nobody else can take it.
	e.repo.PutLost = errors.New("github: connection reset")
	if r := e.deploy(agent, "lost", spec("ghcr.io/owner/thing:v1")); r.code != 503 {
		t.Fatalf("lost response: %d %s", r.code, r.raw)
	}
	e.repo.PutLost = nil
	if r := e.deploy(other, "lost", spec("ghcr.io/owner/thing:v1")); r.code != 403 {
		t.Fatalf("lost response released the name: %d %s", r.code, r.raw)
	}
	if r := e.deploy(agent, "lost", spec("ghcr.io/owner/thing:v2")); r.code != 202 {
		t.Fatalf("owner retry after lost response: %d %s", r.code, r.raw)
	}
	m := e.do("GET", "/metrics", "", nil).raw
	for _, want := range []string{
		`ap_gateway_service_deploys_total{result="ok"} 3`,
		`ap_gateway_services_repo_errors_total{op="put"} 1`,
		`ap_gateway_flux_receiver_pokes_total{result="error"}`,
		`ap_gateway_services 3`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics missing %q\n%s", want, m)
		}
	}
}
