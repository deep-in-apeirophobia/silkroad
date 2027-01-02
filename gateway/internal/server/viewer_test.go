package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

// The panel holds a viewer identity and is reachable from the internet
// behind a login. A viewer must be able to read everything admin can read
// and must not be able to change anything. These tests walk every
// registered route, so a new route fails them until it is listed here.

// routeSamples gives concrete requests for each route. Reads list the
// paths a viewer must see exactly as admin does.
var routeSamples = map[string][]string{
	"GET /healthz": {"/healthz"},
	"GET /metrics": {"/metrics"},

	"POST /v1/messages":     {"/v1/messages"},
	"GET /v1/messages":      {"/v1/messages", "/v1/messages?limit=1"},
	"GET /v1/messages/{id}": {"/v1/messages/{msg}"},
	"GET /v1/whoami":        {"/v1/whoami"},

	"POST /v1/identities":          {"/v1/identities"},
	"GET /v1/identities":           {"/v1/identities"},
	"DELETE /v1/identities/{name}": {"/v1/identities/builder"},
	"POST /v1/grants":              {"/v1/grants"},
	"DELETE /v1/grants":            {"/v1/grants"},
	"GET /v1/grants":               {"/v1/grants", "/v1/grants?identity=builder"},

	"PUT /v1/pages/{name}":         {"/v1/pages/site"},
	"GET /v1/pages":                {"/v1/pages"},
	"GET /v1/pages/{name}":         {"/v1/pages/site"},
	"DELETE /v1/pages/{name}":      {"/v1/pages/site"},
	"POST /v1/pages/{name}/pin":    {"/v1/pages/site/pin"},
	"DELETE /v1/pages/{name}/pin":  {"/v1/pages/site/pin"},
	"POST /v1/pages/{name}/shares": {"/v1/pages/site/shares"},
	"GET /v1/shares":               {"/v1/shares"},
	"DELETE /v1/shares/{id}":       {"/v1/shares/0123456789abcdef0123456789abcdef"},

	"GET /v1/artifacts":             {"/v1/artifacts?identity=builder", "/v1/artifacts?identity=builder&prefix=no"},
	"PUT /v1/artifacts/{key...}":    {"/v1/artifacts/notes.txt", "/v1/artifacts/notes.txt?identity=builder"},
	"GET /v1/artifacts/{key...}":    {"/v1/artifacts/notes.txt?identity=builder"},
	"HEAD /v1/artifacts/{key...}":   {"/v1/artifacts/notes.txt?identity=builder"},
	"DELETE /v1/artifacts/{key...}": {"/v1/artifacts/notes.txt", "/v1/artifacts/notes.txt?identity=builder"},

	"GET /v1/services":                         {"/v1/services"},
	"PUT /v1/services/{name}":                  {"/v1/services/thing", "/v1/services/fresh"},
	"GET /v1/services/{name}":                  {"/v1/services/thing"},
	"DELETE /v1/services/{name}":               {"/v1/services/thing", "/v1/services/thing?purge=true"},
	"GET /v1/services/{name}/logs":             {"/v1/services/thing/logs", "/v1/services/thing/logs?tail=1"},
	"POST /v1/services/{name}/protect":         {"/v1/services/thing/protect"},
	"DELETE /v1/services/{name}/protect":       {"/v1/services/thing/protect"},
	"PUT /v1/services/{name}/repo":             {"/v1/services/thing/repo"},
	"PUT /v1/services/{name}/public":           {"/v1/services/thing/public"},
	"DELETE /v1/services/{name}/public":        {"/v1/services/thing/public"},
	"GET /v1/services/{name}/secrets":          {"/v1/services/thing/secrets"},
	"PUT /v1/services/{name}/secrets/{key}":    {"/v1/services/thing/secrets/STRIPE_KEY", "/v1/services/thing/secrets/NEW_KEY"},
	"DELETE /v1/services/{name}/secrets/{key}": {"/v1/services/thing/secrets/STRIPE_KEY"},

	"GET /v1/share-users":              {"/v1/share-users"},
	"PUT /v1/share-users/{subject}":    {"/v1/share-users/telegram:123456"},
	"DELETE /v1/share-users/{subject}": {"/v1/share-users/telegram:123456"},

	"POST /v1/github/token": {"/v1/github/token"},

	"GET /v1/pds/users":                        {"/v1/pds/users"},
	"POST /v1/pds/users":                       {"/v1/pds/users"},
	"PUT /v1/pds/users/{handle}/did":           {"/v1/pds/users/alice.pds.example.com/did"},
	"DELETE /v1/pds/users/{handle}":            {"/v1/pds/users/alice.pds.example.com"},
	"POST /v1/pds/login/start":                 {"/v1/pds/login/start"},
	"POST /v1/pds/login/verify":                {"/v1/pds/login/verify"},
	"POST /v1/inbox/claim":                     {"/v1/inbox/claim"},
	"POST /v1/inbox/jobs/{id}/heartbeat":       {"/v1/inbox/jobs/job_1/heartbeat"},
	"POST /v1/inbox/jobs/{id}/route":           {"/v1/inbox/jobs/job_1/route"},
	"POST /v1/inbox/jobs/{id}/thread":          {"/v1/inbox/jobs/job_1/thread"},
	"POST /v1/inbox/jobs/{id}/complete":        {"/v1/inbox/jobs/job_1/complete"},
	"POST /v1/inbox/jobs/{id}/fail":            {"/v1/inbox/jobs/job_1/fail"},
	"POST /v1/inbox/conversations/{id}/shares": {"/v1/inbox/conversations/caaaaaaaaaa/shares"},
	"GET /v1/inbox/people":                     {"/v1/inbox/people"},
	"PUT /v1/inbox/pause":                      {"/v1/inbox/pause"},
	"DELETE /v1/inbox/pause":                   {"/v1/inbox/pause"},
}

// ownerOnlyReads are the GET routes a viewer may not see (docs/inbox.md):
// who uses the inbox is not the panel's business.
var ownerOnlyReads = map[string]bool{"GET /v1/inbox/people": true, "GET /v1/share-users": true}

// Bodies that admin would get accepted, so a refusal is about the caller.
var writeBodies = map[string]string{
	"POST /v1/messages":                     `{"body":"hi"}`,
	"POST /v1/identities":                   `{"name":"newbie","kind":"admin"}`,
	"POST /v1/grants":                       `{"identity":"builder","channel":"email","to":"x@example.com"}`,
	"DELETE /v1/grants":                     `{"identity":"builder","channel":"email","to":"bob@example.com"}`,
	"PUT /v1/services/{name}":               `{"image":"ghcr.io/owner/thing:v9","port":8080}`,
	"PUT /v1/services/{name}/repo":          `{"repo":"owner/thing"}`,
	"PUT /v1/services/{name}/public":        `{"host":"thing.example.com","repo":"owner/thing"}`,
	"PUT /v1/services/{name}/secrets/{key}": `stolen`,
	"POST /v1/github/token":                 `{"repository":"owner/repo"}`,
}

type viewerFixture struct {
	*svcEnv
	agent  string
	msgID  string
	tokens map[string]string // label -> viewer token
}

func newViewerFixture(t *testing.T) *viewerFixture {
	t.Helper()
	e := newServiceEnv(t, func(c *Config) {
		c.Auth.SetViewers([]string{"sa:agent-platform:panel", "listed-key"})
		c.TelegramOwner, c.InboxIdentity = tgOwner, inboxAgent
	})
	f := &viewerFixture{svcEnv: e, tokens: map[string]string{}}
	f.agent = e.identity("builder", "agent")
	e.reviewer.tokens["panel-token"] = authSA("agent-platform", "panel")
	f.tokens["sa viewer from AP_VIEWER_IDENTITIES"] = "panel-token"
	f.tokens["api-key viewer"] = e.identity("panel-key", "viewer")
	// Created as admin, demoted by AP_VIEWER_IDENTITIES.
	f.tokens["listed admin key"] = e.identity("listed-key", "admin")

	// Something of every kind, owned by the agent.
	r := e.do("POST", "/v1/messages", f.agent, send("hello owner"))
	f.msgID = r.str("id")
	if r := e.do("POST", "/v1/grants", e.adminKey, map[string]string{"identity": "builder", "channel": "email", "to": "bob@example.com"}); r.code != 201 {
		t.Fatal(r.raw)
	}
	if r := e.publish(f.agent, "site", makeTarGz(t, file("index.html", "hi")), ""); r.code != 200 {
		t.Fatal(r.raw)
	}
	if r := e.doRaw("PUT", "/v1/artifacts/notes.txt", f.agent, strings.NewReader("notes"), 5); r.code != 200 {
		t.Fatal(r.raw)
	}
	e.raw("PUT", "/v1/services/thing/secrets/STRIPE_KEY", e.adminKey, "sk_value")
	if r := e.deploy(f.agent, "thing", spec("ghcr.io/owner/thing:v1", "secrets", []string{"STRIPE_KEY"})); r.code != 202 {
		t.Fatal(r.raw)
	}
	e.markReady("thing")
	e.kube.Logs["thing-abc-1"] = "log line\n"
	e.srv.WaitBackground()
	return f
}

func (f *viewerFixture) path(p string) string { return strings.ReplaceAll(p, "{msg}", f.msgID) }

func (f *viewerFixture) request(method, path, token, body string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func TestEveryRouteHasViewerSamples(t *testing.T) {
	e := newEnv(t)
	seen := map[string]bool{}
	for _, rt := range e.srv.Routes() {
		k := rt.Method + " " + rt.Pattern
		seen[k] = true
		if len(routeSamples[k]) == 0 {
			t.Errorf("route %s has no viewer test sample; add it to routeSamples", k)
		}
	}
	for k := range routeSamples {
		if !seen[k] {
			t.Errorf("routeSamples lists %s, which is not a route", k)
		}
	}
}

func TestViewerReadsWhatAdminReads(t *testing.T) {
	f := newViewerFixture(t)
	for _, rt := range f.srv.Routes() {
		if rt.Method != "GET" && rt.Method != "HEAD" {
			continue
		}
		for _, p := range routeSamples[rt.Method+" "+rt.Pattern] {
			p = f.path(p)
			adminCode, adminBody := f.request(rt.Method, p, f.adminKey, "")
			if adminCode != 200 {
				t.Fatalf("admin %s %s: %d %s", rt.Method, p, adminCode, adminBody)
			}
			for label, tok := range f.tokens {
				code, body := f.request(rt.Method, p, tok, "")
				if ownerOnlyReads[rt.Method+" "+rt.Pattern] {
					if code != 403 {
						t.Errorf("%s: %s %s: %d %s", label, rt.Method, p, code, body)
					}
					continue
				}
				if code != 200 {
					t.Errorf("%s: %s %s: %d %s", label, rt.Method, p, code, body)
					continue
				}
				switch rt.Pattern {
				case "/v1/whoami":
					if !strings.Contains(body, `"kind":"viewer"`) {
						t.Errorf("%s: whoami %s", label, body)
					}
				case "/metrics":
					// Counters move between the two requests.
				default:
					if body != adminBody {
						t.Errorf("%s: %s %s differs from admin's:\nviewer %s\nadmin  %s", label, rt.Method, p, body, adminBody)
					}
				}
			}
		}
	}
	// Spot checks that the reads above really saw other identities' data.
	_, body := f.request("GET", "/v1/services", f.tokens["api-key viewer"], "")
	if !strings.Contains(body, `"name":"thing"`) || !strings.Contains(body, `"owner":"builder"`) {
		t.Fatalf("services: %s", body)
	}
	_, body = f.request("GET", "/v1/services/thing/secrets", f.tokens["api-key viewer"], "")
	if body != "{\"secrets\":[\"STRIPE_KEY\"]}\n" {
		t.Fatalf("secrets: %q", body)
	}
	_, body = f.request("GET", "/v1/identities", f.tokens["api-key viewer"], "")
	for _, want := range []string{`{"name":"sa:agent-platform:panel","kind":"viewer"}`, `"name":"listed-key","kind":"viewer"`, `"name":"panel-key","kind":"viewer"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("identities lack %s: %s", want, body)
		}
	}
	_, body = f.request("GET", "/v1/messages", f.tokens["api-key viewer"], "")
	if !strings.Contains(body, `"identity":"builder"`) || !strings.Contains(body, `"body":"hello owner"`) {
		t.Fatalf("messages: %s", body)
	}
}

// snapshot captures every piece of state a write could change.
func (f *viewerFixture) snapshot() string {
	ctx := context.Background()
	var b strings.Builder
	ids, _ := f.st.ListIdentities(ctx)
	fmt.Fprintf(&b, "identities %v\n", ids)
	grants, _ := f.st.ListGrants(ctx, "")
	fmt.Fprintf(&b, "grants %v\n", grants)
	people, _ := f.st.InboxPeople(ctx)
	paused, _ := f.st.InboxPaused(ctx)
	fmt.Fprintf(&b, "inbox %v %v\n", people, paused)
	pages, _ := f.st.ListPages(ctx, "")
	fmt.Fprintf(&b, "pages %+v\n", pages)
	svcs, _ := f.st.ListServices(ctx)
	fmt.Fprintf(&b, "services %+v\n", svcs)
	msgs, _ := f.st.ListMessages(ctx, "", 1000)
	fmt.Fprintf(&b, "messages %d\n", len(msgs))
	fmt.Fprintf(&b, "s3 %v %v\n", f.fake.Keys("pages", ""), f.fake.Keys("artifacts", ""))
	art, _ := f.fake.Object("artifacts", "builder/notes.txt")
	fmt.Fprintf(&b, "artifact %q\n", art)
	files, _ := f.repo.List(ctx)
	for _, fl := range files {
		fmt.Fprintf(&b, "file %s %s %q\n", fl.Name, fl.Version, fl.Content)
	}
	fmt.Fprintf(&b, "commits %v\n", f.repo.Commits)
	f.kube.Mu.Lock()
	var keys []string
	for svc, m := range f.kube.Secrets {
		for k, v := range m {
			keys = append(keys, svc+"/"+k+"="+string(v))
		}
	}
	sort.Strings(keys)
	fmt.Fprintf(&b, "secrets %v restarts %v pvcs %v\n", keys, f.kube.Restarts, f.kube.VolumeClaims)
	f.kube.Mu.Unlock()
	fmt.Fprintf(&b, "pg %v %v\n", f.pg.ensures, f.pg.drops)
	f.srv.WaitBackground()
	fmt.Fprintf(&b, "pokes %d\n", f.poker.count())
	return b.String()
}

func TestViewerCannotWrite(t *testing.T) {
	f := newViewerFixture(t)
	before := f.snapshot()
	n := 0
	for _, rt := range f.srv.Routes() {
		if rt.Method == "GET" || rt.Method == "HEAD" {
			continue
		}
		key := rt.Method + " " + rt.Pattern
		for _, p := range routeSamples[key] {
			for label, tok := range f.tokens {
				body := writeBodies[key]
				if rt.Pattern == "/v1/pages/{name}" && rt.Method == "PUT" {
					body = string(makeTarGz(t, file("index.html", "defaced")))
				}
				code, resp := f.request(rt.Method, f.path(p), tok, body)
				n++
				if code != 403 || !strings.Contains(resp, `"code":"forbidden"`) {
					t.Errorf("%s: %s %s: %d %s", label, rt.Method, p, code, resp)
				}
			}
		}
	}
	if n < 60 {
		t.Fatalf("only %d write attempts", n)
	}
	if after := f.snapshot(); after != before {
		t.Fatalf("a viewer changed state:\nbefore %s\nafter  %s", before, after)
	}
	// The same requests from admin do change things, so the refusals above
	// are about the viewer, not about bad samples.
	code, _ := f.request("PUT", "/v1/services/thing/secrets/NEW_KEY", f.adminKey, "v")
	if code != 204 || f.snapshot() == before {
		t.Fatalf("admin write did not apply: %d", code)
	}
}

// A viewer may not create identities or grants that would give it more.
func TestViewerKindCanBeCreatedButNotEscalate(t *testing.T) {
	e := newEnv(t)
	r := e.do("POST", "/v1/identities", e.adminKey, map[string]string{"name": "panel", "kind": "viewer"})
	if r.code != 201 || r.str("kind") != "viewer" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	viewer := r.str("api_key")
	for _, body := range []map[string]string{{"name": "evil", "kind": "admin"}, {"name": "evil2", "kind": "viewer"}} {
		if r := e.do("POST", "/v1/identities", viewer, body); r.code != 403 {
			t.Fatalf("%d %s", r.code, r.raw)
		}
	}
	// Messages: a viewer sends nothing, even to the owner.
	if r := e.do("POST", "/v1/messages", viewer, send("hi")); r.code != 403 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if len(e.tg.messages()) != 0 {
		t.Fatal("viewer message sent")
	}
	// Agents still cannot read admin listings.
	agent := e.identity("builder", "agent")
	for _, p := range []string{"/v1/identities", "/v1/grants"} {
		if r := e.do("GET", p, agent, nil); r.code != 403 {
			t.Fatalf("agent %s: %d", p, r.code)
		}
	}
}
