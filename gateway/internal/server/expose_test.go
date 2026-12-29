package server

import (
	"strings"
	"testing"
)

func TestPublicServices(t *testing.T) {
	e := newServiceEnv(t, func(c *Config) { c.Services.PublicDomains = []string{"example.com"} })
	agent := e.identity("builder", "agent")
	const img = "ghcr.io/owner/thing:" + sha1
	const host = "thing.example.com"
	public := spec(img, "public_host", host)
	approve := func(name, h, repo string) resp {
		t.Helper()
		return e.do("PUT", "/v1/services/"+name+"/public", e.adminKey, map[string]string{"host": h, "repo": repo})
	}
	want := func(r resp, code int, errc, msg string) {
		t.Helper()
		if r.code != code || errCode(r) != errc || !strings.Contains(r.str("error", "message"), msg) {
			t.Fatalf("want %d %s %q: %d %s", code, errc, msg, r.code, r.raw)
		}
	}

	// Not approved: the owner gets the command, and nothing is recorded.
	r := e.deploy(agent, "thing", public)
	want(r, 403, "grant_required", "not approved")
	if cmd := r.str("error", "owner_command"); cmd != "ap expose thing --host thing.example.com --repo owner/thing" {
		t.Fatal(cmd)
	}
	if _, ok := e.repo.Raw("thing"); ok {
		t.Fatal("release written")
	}
	// Only the owner approves, and only sane hosts.
	if r := e.do("PUT", "/v1/services/thing/public", agent, map[string]string{"host": host, "repo": "owner/thing"}); r.code != 403 {
		t.Fatal(r.raw)
	}
	for _, h := range []string{"", "example.com", "a.b.example.com", "x.example.org", "xexample.com", "share.example.com", "tinyapps.example.com", "X.example.com", "x`.example.com"} {
		if r := approve("thing", h, "owner/thing"); r.code != 400 {
			t.Errorf("host %q: %d %s", h, r.code, r.raw)
		}
	}
	if r := approve("thing", host, "owner/thing"); r.code != 200 {
		t.Fatal(r.raw)
	}
	want(approve("other", host, "owner/other"), 409, "conflict", "another service")

	// Approved, but the image must be on the repository's default branch,
	// though the service was never protected.
	want(e.deploy(agent, "thing", spec("ghcr.io/owner/thing:main", "public_host", host)), 403, "protected", "commit SHA")
	e.commits.known["owner/thing@"+sha1] = true
	want(e.deploy(agent, "thing", public), 403, "protected", "not on the default branch")
	e.commits.onDefault["owner/thing@"+sha1] = true
	r = e.deploy(agent, "thing", public)
	if r.code != 202 || r.body["public"] != true || r.str("public_url") != "https://thing.example.com/" {
		t.Fatal(r.code, r.raw)
	}
	if e.releaseSpec("thing").PublicHost != host {
		t.Fatal("host not in the release")
	}
	// An approval is for one host, and a live service keeps its own.
	want(e.deploy(agent, "thing", spec(img, "public_host", "x.example.com")), 403, "grant_required", "x.example.com")
	want(approve("thing", "x.example.com", "owner/thing"), 409, "conflict", "ap unexpose thing")
	want(approve("thing", host, "owner/else"), 403, "protected", "does not know commit")

	// Unexpose removes the route and the approval, not the service.
	if r := e.do("DELETE", "/v1/services/thing/public", agent, nil); r.code != 403 {
		t.Fatal(r.raw)
	}
	if r := e.do("DELETE", "/v1/services/thing/public", e.adminKey, nil); r.code != 204 {
		t.Fatal(r.raw)
	}
	if s := e.releaseSpec("thing"); s.PublicHost != "" || s.Image != img {
		t.Fatalf("%+v", s)
	}
	if r := e.do("GET", "/v1/services/thing", agent, nil); r.body["public"] != false || strings.Contains(r.raw, "public_url") {
		t.Fatal(r.raw)
	}
	want(e.deploy(agent, "thing", public), 403, "grant_required", "not approved")
	if r := approve("other", host, "owner/other"); r.code != 200 {
		t.Fatal(r.raw)
	}
	// Purge frees the host.
	if r := e.do("DELETE", "/v1/services/other?purge=true", e.adminKey, nil); r.code != 204 {
		t.Fatal(r.raw)
	}
	if r := approve("thing", host, "owner/thing"); r.code != 200 {
		t.Fatal(r.raw)
	}
}

func TestPublicServicesNotConfigured(t *testing.T) {
	e := newServiceEnv(t)
	agent := e.identity("builder", "agent")
	r := e.deploy(agent, "thing", spec("ghcr.io/owner/thing:"+sha1, "public_host", "thing.example.com"))
	if r.code != 400 || !strings.Contains(r.raw, "AP_PUBLIC_DOMAINS") {
		t.Fatal(r.code, r.raw)
	}
}
