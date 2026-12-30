package server

import (
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/store"
)

func TestShareWireFormat(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) { c.ShareBaseURL = "https://share.atrin.dev"; c.ShareKey = strings.Repeat("x", 32) })
	v := store.Share{ID: "0123456789abcdef0123456789abcdef", ExpiresAt: new(time.Unix(1800000000, 0))}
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

func TestSlugShares(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.atrin.dev"
		c.ShareKey = strings.Repeat("x", 32)
	})
	agent := e.identity("builder", "agent")
	site := makeTarGz(t, file("index.html", "report"))
	page := e.publish(agent, "site", site, "")
	e.publish(agent, "other", site, "")

	r := e.do("POST", "/v1/pages/site/shares?slug=q4-report", agent, nil)
	if r.code != 403 || r.str("error", "owner_command") != "ap share site --slug q4-report" {
		t.Fatal(r.raw)
	}
	if r := e.do("POST", "/v1/pages/list/shares?slug=x&ttl_days=2", agent, nil); r.str("error", "owner_command") != "ap share --ttl-days 2 --slug x -- list" {
		t.Fatal(r.raw)
	}
	for _, bad := range []string{"", "Q4", "-x", "a.b", "healthz", strings.Repeat("a", 64)} {
		if r := e.do("POST", "/v1/pages/site/shares?slug="+bad, e.adminKey, nil); r.code != 400 {
			t.Fatal(bad, r.raw)
		}
	}

	r = e.do("POST", "/v1/pages/site/shares?slug=q4-report", e.adminKey, nil)
	id := r.str("id")
	if r.code != 200 || r.str("slug") != "q4-report" || r.str("url") != "https://share.atrin.dev/q4-report/" {
		t.Fatal(r.raw)
	}
	if b, ok := e.fake.Object("pages", slugKey("q4-report")); !ok || !strings.Contains(string(b), page.str("generation")) {
		t.Fatal(string(b))
	}
	if _, ok := e.fake.Object("pages", shareKey(id)); ok {
		t.Fatal("a slug share has no token record")
	}
	for _, key := range []string{e.adminKey, e.identity("panel", "viewer")} {
		if l := e.do("GET", "/v1/shares", key, nil); !strings.Contains(l.raw, `"url":"https://share.atrin.dev/q4-report/"`) {
			t.Fatal(l.raw)
		}
	}

	// Another page cannot take a live slug; the same page replaces its link.
	if r := e.do("POST", "/v1/pages/other/shares?slug=q4-report", e.adminKey, nil); r.code != 409 || errCode(r) != "conflict" {
		t.Fatal(r.raw)
	}
	r2 := e.do("POST", "/v1/pages/site/shares?slug=q4-report&ttl_days=1", e.adminKey, nil)
	if r2.code != 200 || r2.str("id") == id {
		t.Fatal(r2.raw)
	}
	if l := e.do("GET", "/v1/shares", e.adminKey, nil); strings.Contains(l.raw, id) || !strings.Contains(l.raw, r2.str("id")) {
		t.Fatal(l.raw)
	}
	// Revoking the replaced share must not touch the slug's new record.
	if del := e.do("DELETE", "/v1/shares/"+id, e.adminKey, nil); del.code != 404 {
		t.Fatal(del.raw)
	}
	if _, ok := e.fake.Object("pages", slugKey("q4-report")); !ok {
		t.Fatal("record removed")
	}

	// Republishing makes the link stale, which frees the slug for any page.
	e.publish(agent, "site", site, "")
	if r := e.do("POST", "/v1/pages/other/shares?slug=q4-report", e.adminKey, nil); r.code != 200 || r.str("page") != "other" {
		t.Fatal(r.raw)
	}
	if del := e.do("DELETE", "/v1/shares/"+e.do("GET", "/v1/shares", e.adminKey, nil).body["shares"].([]any)[0].(map[string]any)["id"].(string), e.adminKey, nil); del.code != 204 {
		t.Fatal(del.raw)
	}
	if keys := e.fake.Keys("pages", "slugs/"); len(keys) != 0 {
		t.Fatal(keys)
	}

	// The sweep removes stale slug records too.
	if r := e.do("POST", "/v1/pages/site/shares?slug=gone", e.adminKey, nil); r.code != 200 {
		t.Fatal(r.raw)
	}
	e.do("DELETE", "/v1/pages/site", agent, nil)
	e.srv.SweepPages(t.Context())
	if keys := e.fake.Keys("pages", "slugs/"); len(keys) != 0 {
		t.Fatal(keys)
	}
}

func TestPermanentSlugSharesAndSitemap(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.atrin.dev"
		c.ShareKey = strings.Repeat("x", 32)
	})
	agent := e.identity("builder", "agent")
	site := makeTarGz(t, file("index.html", "report"))
	page := e.publish(agent, "site", site, "ttl_days=2")
	gen1 := page.str("generation")
	e.publish(agent, "other", site, "")

	if r := e.do("POST", "/v1/pages/site/shares?slug=home&permanent=true", agent, nil); r.str("error", "owner_command") != "ap share site --slug home --permanent" {
		t.Fatal(r.raw)
	}
	if r := e.do("POST", "/v1/pages/list/shares?slug=home&permanent=1", agent, nil); r.str("error", "owner_command") != "ap share --slug home --permanent -- list" {
		t.Fatal(r.raw)
	}
	for _, q := range []string{"permanent=true", "slug=home&permanent=true&ttl_days=3", "slug=home&permanent=maybe"} {
		if r := e.do("POST", "/v1/pages/site/shares?"+q, e.adminKey, nil); r.code != 400 {
			t.Fatal(q, r.raw)
		}
	}

	r := e.do("POST", "/v1/pages/site/shares?slug=home&permanent=true", e.adminKey, nil)
	if r.code != 200 || r.body["expires_at"] != nil || r.body["holds_generation"] != true || r.str("url") != "https://share.atrin.dev/home/" {
		t.Fatal(r.raw)
	}
	record := func() string {
		t.Helper()
		b, ok := e.fake.Object("pages", slugKey("home"))
		if !ok {
			t.Fatal("no record")
		}
		return string(b)
	}
	if got := record(); !strings.Contains(got, `"expires_at":null`) || !strings.Contains(got, `"holds_generation":true`) {
		t.Fatal(got)
	}
	// The page itself is not pinned: the share holds the generation instead.
	if p := e.do("GET", "/v1/pages/site", e.adminKey, nil); p.body["pinned"] != false {
		t.Fatal(p.raw)
	}
	if r := e.do("POST", "/v1/pages/other/shares?slug=blog&ttl_days=1", e.adminKey, nil); r.code != 200 {
		t.Fatal(r.raw)
	}
	e.do("POST", "/v1/pages/other/shares", e.adminKey, nil) // token links stay out of the sitemap

	sitemap := func() string {
		t.Helper()
		b, ok := e.fake.Object("pages", "sitemap.xml")
		if !ok {
			t.Fatal("no sitemap")
		}
		return string(b)
	}
	if got, want := sitemap(), `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
<url><loc>https://share.atrin.dev/blog/</loc><lastmod>`+page.str("published_at")+`</lastmod></url>
<url><loc>https://share.atrin.dev/home/</loc><lastmod>`+page.str("published_at")+`</lastmod></url>
</urlset>
`; got != want {
		t.Fatal(got)
	}

	// The page expires and is swept; the permanent link and its files stay.
	e.clock = e.clock.Add(3 * 24 * time.Hour)
	e.srv.SweepPages(t.Context())
	if p := e.do("GET", "/v1/pages/site", e.adminKey, nil); p.code != 404 {
		t.Fatal(p.raw)
	}
	if _, ok := e.fake.Object("pages", "sites/site/"+gen1+"/index.html"); !ok {
		t.Fatal("held generation deleted")
	}
	if _, ok := e.fake.Object("pages", "sites/site/current.json"); ok {
		t.Fatal("expired page still current")
	}
	if l := e.do("GET", "/v1/shares", e.adminKey, nil); !strings.Contains(l.raw, `"slug":"home"`) || strings.Contains(l.raw, `"slug":"blog"`) {
		t.Fatal(l.raw)
	}
	if got := sitemap(); !strings.Contains(got, "<url><loc>https://share.atrin.dev/home/</loc></url>") || strings.Contains(got, "blog") {
		t.Fatal(got)
	}

	// Publishing the name again moves the page on: the held generation gets
	// seven days, and keeps being served until then.
	e.publish(agent, "site", site, "")
	if got := record(); !strings.Contains(got, `"expires_at":"`+rfc3339(e.clock.Add(7*24*time.Hour))+`"`) || !strings.Contains(got, gen1) {
		t.Fatal(got)
	}
	if _, ok := e.fake.Object("pages", "sites/site/"+gen1+"/index.html"); !ok {
		t.Fatal("held generation deleted on republish")
	}
	// A second republish changes nothing for it.
	e.publish(agent, "site", site, "")
	if got := record(); !strings.Contains(got, rfc3339(e.clock.Add(7*24*time.Hour))) {
		t.Fatal(got)
	}
	e.clock = e.clock.Add(7*24*time.Hour + time.Second)
	e.srv.SweepPages(t.Context())
	if keys := e.fake.Keys("pages", "slugs/"); len(keys) != 0 {
		t.Fatal(keys)
	}
	if _, ok := e.fake.Object("pages", "sites/site/"+gen1+"/index.html"); ok {
		t.Fatal("released generation kept")
	}
	if got := sitemap(); strings.Contains(got, "<url>") {
		t.Fatal(got)
	}

	// Deleting the page on purpose takes a permanent link down with it.
	if r := e.do("POST", "/v1/pages/site/shares?slug=home&permanent=true", e.adminKey, nil); r.code != 200 {
		t.Fatal(r.raw)
	}
	if d := e.do("DELETE", "/v1/pages/site", agent, nil); d.code != 204 {
		t.Fatal(d.raw)
	}
	if keys := e.fake.Keys("pages", "slugs/"); len(keys) != 0 {
		t.Fatal(keys)
	}
	if keys := e.fake.Keys("pages", "sites/site/"); len(keys) != 0 {
		t.Fatal(keys)
	}
	if l := e.do("GET", "/v1/shares", e.adminKey, nil); strings.Contains(l.raw, "home") {
		t.Fatal(l.raw)
	}
}

func TestSlugShareRecovery(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.atrin.dev"
		c.ShareKey = strings.Repeat("x", 32)
	})
	agent := e.identity("builder", "agent")
	site := makeTarGz(t, file("index.html", "report"))
	e.publish(agent, "site", site, "")

	// A failed re-share keeps the working link: row and record restored.
	r := e.do("POST", "/v1/pages/site/shares?slug=home&permanent=true", e.adminKey, nil)
	id := r.str("id")
	before, _ := e.fake.Object("pages", slugKey("home"))
	e.fake.Fail = func(method, key string) bool { return method == "PUT" && key == slugKey("home") }
	if r := e.do("POST", "/v1/pages/site/shares?slug=home&ttl_days=2", e.adminKey, nil); r.code != 503 {
		t.Fatal(r.raw)
	}
	e.fake.Fail = nil
	if l := e.do("GET", "/v1/shares", e.adminKey, nil); !strings.Contains(l.raw, id) || strings.Count(l.raw, `"id"`) != 1 {
		t.Fatal(l.raw)
	}
	if after, _ := e.fake.Object("pages", slugKey("home")); string(after) != string(before) {
		t.Fatal(string(after))
	}

	// A record that disagrees with its row (a late write after a rollback)
	// is rewritten; one that agrees is left alone.
	e.fake.PutObject("pages", slugKey("home"), []byte(`{"page":"site","generation":"late","expires_at":null,"holds_generation":true}`))
	e.srv.SweepPages(t.Context())
	if b, _ := e.fake.Object("pages", slugKey("home")); string(b) != string(before) {
		t.Fatal(string(b))
	}
	reqs := e.fake.Requests()
	e.srv.sweepSlugRecords(t.Context())
	if n := e.fake.Requests() - reqs; n != 2 { // LIST and GET, no PUT (and no row-only slugs yet)
		t.Fatal(n)
	}

	// A live share whose record write failed outright gets it once storage
	// is back.
	e.fake.Fail = func(method, key string) bool { return key == slugKey("later") }
	if r := e.do("POST", "/v1/pages/site/shares?slug=later&permanent=true", e.adminKey, nil); r.code != 503 {
		t.Fatal(r.raw)
	}
	e.fake.Fail = nil
	e.srv.SweepPages(t.Context())
	if b, ok := e.fake.Object("pages", slugKey("later")); !ok || !strings.Contains(string(b), `"slug":"later"`) {
		t.Fatal(string(b))
	}

	// A record with no row (a late write after a rollback) is swept.
	e.fake.PutObject("pages", slugKey("stray"), []byte(`{"page":"site","generation":"x","expires_at":null,"holds_generation":true}`))
	// A republish whose expiry hand-off never happened is finished by the
	// sweep, before the expired page row it is found by goes.
	p, err := e.srv.st.GetPage(t.Context(), "site")
	if err != nil {
		t.Fatal(err)
	}
	p.Generation = "republished-elsewhere"
	gone := e.clock.Add(-time.Hour) // and the new generation has expired too
	p.ExpiresAt = &gone
	if err := e.srv.st.PutPage(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepPages(t.Context())
	if _, ok := e.fake.Object("pages", slugKey("stray")); ok {
		t.Fatal("orphaned slug record kept")
	}
	if b, _ := e.fake.Object("pages", slugKey("home")); !strings.Contains(string(b), `"expires_at":"`+rfc3339(e.clock.Add(holdExpiry))+`"`) {
		t.Fatal(string(b))
	}
}

func TestDownloadShares(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.example.com"
		c.ShareKey = strings.Repeat("x", 32)
	})
	agent := e.identity("builder", "agent")
	site := makeTarGz(t, file("index.html", "app"))
	e.publish(agent, "site", site, "")

	const q = "/v1/pages/site/shares?"
	if r := e.do("POST", q+"ttl_days=3&download=true", agent, nil); r.str("error", "owner_command") != "ap share site --ttl-days 3 --download" {
		t.Fatal(r.raw)
	}
	if r := e.do("POST", q+"download=maybe", e.adminKey, nil); r.code != 400 {
		t.Fatal(r.raw)
	}
	record := func(key string) string {
		b, _ := e.fake.Object("pages", key)
		return string(b)
	}

	// Opt-in, for token and slug links.
	r := e.do("POST", q, e.adminKey, nil)
	if r.code != 200 || strings.Contains(r.raw+record(shareKey(r.str("id"))), "download") {
		t.Fatal(r.raw)
	}
	r = e.do("POST", q+"download=true", e.adminKey, nil)
	if r.body["download"] != true || !strings.Contains(record(shareKey(r.str("id"))), `"download":true`) {
		t.Fatal(r.raw)
	}
	r = e.do("POST", q+"slug=app&permanent=true&download=true", e.adminKey, nil)
	if r.body["download"] != true || !strings.Contains(record(slugKey("app")), `"download":true`) {
		t.Fatal(r.raw)
	}
	if l := e.do("GET", "/v1/shares", e.adminKey, nil); strings.Count(l.raw, `"download":true`) != 2 {
		t.Fatal(l.raw)
	}
	// It survives the rewrite that a republish makes, and sharing the page
	// again without it turns it off.
	e.publish(agent, "site", site, "")
	if got := record(slugKey("app")); !strings.Contains(got, `"download":true`) || strings.Contains(got, `"expires_at":null`) {
		t.Fatal(got)
	}
	e.do("POST", q+"slug=app&permanent=true", e.adminKey, nil)
	if got := record(slugKey("app")); got == "" || strings.Contains(got, "download") {
		t.Fatal(got)
	}
}

func TestSubdomainShares(t *testing.T) {
	e := newStorageEnv(t, func(c *Config) {
		c.ShareBaseURL = "https://share.example.com"
		c.ShareKey = strings.Repeat("x", 32)
		c.ShareWildcardDomain = "shares.example.com"
	})
	agent := e.identity("builder", "agent")
	site := makeTarGz(t, file("index.html", "app"))
	e.publish(agent, "site", site, "")

	const q = "/v1/pages/site/shares?slug=app&permanent=true"
	if r := e.do("POST", q+"&subdomain=true", agent, nil); r.str("error", "owner_command") != "ap share site --slug app --permanent --subdomain" {
		t.Fatal(r.raw)
	}
	for _, bad := range []string{"subdomain=true", "slug=app&subdomain=true", "slug=app&subdomain=true&ttl_days=3",
		"slug=app-&permanent=true&subdomain=true", "slug=xn--a&permanent=true&subdomain=true", "slug=app&permanent=true&subdomain=maybe"} {
		if r := e.do("POST", "/v1/pages/site/shares?"+bad, e.adminKey, nil); r.code != 400 {
			t.Fatal(bad, r.raw)
		}
	}
	record := func() string {
		b, _ := e.fake.Object("pages", slugKey("app"))
		return string(b)
	}
	sitemap := func() string {
		b, _ := e.fake.Object("pages", sitemapKey)
		return string(b)
	}

	// Opt-in: a permanent slug share is a path unless asked otherwise.
	if r := e.do("POST", q, e.adminKey, nil); r.str("url") != "https://share.example.com/app/" || strings.Contains(r.raw+record(), "subdomain") || !strings.Contains(sitemap(), "/app/") {
		t.Fatal(r.raw, record(), sitemap())
	}
	r := e.do("POST", q+"&subdomain=true", e.adminKey, nil)
	if r.code != 200 || r.str("url") != "https://app.shares.example.com/" || r.body["subdomain"] != true ||
		!strings.Contains(record(), `"subdomain":true`) || strings.Contains(sitemap(), "app") {
		t.Fatal(r.raw, record(), sitemap())
	}
	if l := e.do("GET", "/v1/shares", e.identity("panel", "viewer"), nil); !strings.Contains(l.raw, `"url":"https://app.shares.example.com/"`) {
		t.Fatal(l.raw)
	}
	// A republish keeps it on its host while it runs out.
	e.publish(agent, "site", site, "")
	if got := record(); !strings.Contains(got, `"subdomain":true`) || strings.Contains(got, `"expires_at":null`) {
		t.Fatal(got)
	}

	e.srv.cfg.ShareWildcardDomain = ""
	if r := e.do("POST", q+"&subdomain=true", e.adminKey, nil); r.code != 400 || errCode(r) != "storage_unavailable" {
		t.Fatal(r.raw)
	}
	if l := e.do("GET", "/v1/shares", e.adminKey, nil); strings.Contains(l.raw, `"url"`) {
		t.Fatal(l.raw)
	}
}
