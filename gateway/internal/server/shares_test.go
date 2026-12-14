package server

import (
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/store"
)

func TestShareWireFormat(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) { c.ShareBaseURL = "https://share.atrin.dev"; c.ShareKey = strings.Repeat("x", 32) })
	v := store.Share{ID: "0123456789abcdef0123456789abcdef", ExpiresAt: time.Unix(1800000000, 0)}
	if got := e.srv.shareJSON(v).URL; got != "https://share.atrin.dev/0123456789abcdef0123456789abcdef.1800000000.0d2291ac3f8e5812a542ed08bbf690c0aa49ae78bc4a25bc952518366000a229/" {
		t.Fatal(got)
	}
}

func TestOwnerShares(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.atrin-hojjat.com/"
		c.ShareKey = strings.Repeat("x", 32)
	})
	agent := e.identity("builder", "agent")
	site := makeTarGz(t, file("index.html", "report"))
	page := e.publish(agent, "site", site, "ttl_days=2")
	const path = "/v1/pages/site/shares"
	wall := func(method, path, cmd string) {
		t.Helper()
		r := e.do(method, path, agent, nil)
		if r.code != 403 || errCode(r) != "grant_required" || r.str("error", "owner_command") != cmd || r.body["error"].(map[string]any)["owner_notified"] != true {
			t.Fatal(r.raw)
		}
		e.srv.ProcessDue(t.Context())
		msgs := e.tg.messages()
		if len(msgs) == 0 || !strings.Contains(msgs[len(msgs)-1].Body, cmd) {
			t.Fatal(msgs)
		}
	}
	wall("POST", path+"?ttl_days=3", "ap share site --ttl-days 3")
	if r := e.do("GET", "/v1/shares", agent, nil); r.code != 403 {
		t.Fatal(r.raw)
	}
	if r := e.do("POST", path+"?ttl_days=31", e.adminKey, nil); r.code != 400 {
		t.Fatal(r.raw)
	}
	r := e.do("POST", path, e.adminKey, nil)
	id := r.str("id")
	if r.code != 200 || !shareID.MatchString(id) || r.str("expires_at") != page.str("expires_at") || !strings.HasPrefix(r.str("url"), "https://share.atrin-hojjat.com/"+id+".") {
		t.Fatal(r.raw)
	}
	wall("DELETE", "/v1/shares/"+id, "ap share revoke "+id)
	if b, ok := e.fake.Object("pages", shareKey(id)); !ok || !strings.Contains(string(b), page.str("generation")) {
		t.Fatal(string(b))
	}
	if l := e.do("GET", "/v1/shares?page=site", e.adminKey, nil); !strings.Contains(l.raw, id) || !strings.Contains(l.raw, `"url":"`+r.str("url")+`"`) {
		t.Fatal(l.raw)
	}
	if l := e.do("GET", "/v1/shares?page=site", e.identity("panel", "viewer"), nil); l.code != 200 || !strings.Contains(l.raw, id) || strings.Contains(l.raw, `"url"`) {
		t.Fatal(l.raw)
	}
	if l := e.do("GET", "/v1/shares?page=other", e.adminKey, nil); l.raw != "{\"shares\":[]}\n" {
		t.Fatal(l.raw)
	}
	if del := e.do("DELETE", "/v1/shares/"+id, e.adminKey, nil); del.code != 204 {
		t.Fatal(del.raw)
	}
	if _, ok := e.fake.Object("pages", shareKey(id)); ok {
		t.Fatal("revoked record still present")
	}
	for _, action := range []string{"republish", "expire", "delete"} {
		if r := e.do("POST", path+"?ttl_days=1", e.adminKey, nil); r.code != 200 {
			t.Fatal(r.raw)
		}
		switch action {
		case "republish":
			e.publish(agent, "site", site, "")
		case "expire":
			e.clock = e.clock.Add(24 * time.Hour)
		case "delete":
			e.do("DELETE", "/v1/pages/site", agent, nil)
		}
		if l := e.do("GET", "/v1/shares", e.adminKey, nil); l.raw != "{\"shares\":[]}\n" {
			t.Fatal(action, l.raw)
		}
		e.srv.SweepPages(t.Context())
		if keys := e.fake.Keys("pages", "shares/"); len(keys) != 0 {
			t.Fatal(action, keys)
		}
	}
}
