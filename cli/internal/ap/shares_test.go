package ap

import (
	"strings"
	"testing"
)

func TestShareCommands(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	const one = `{"id":"` + id + `","page":"site","url":"https://share.example/token/","expires_at":"2027-01-03T00:00:00Z"}`
	g := newFakeGateway(t, map[string]response{
		"POST /v1/pages/site/shares": {200, one}, "POST /v1/pages/list/shares": {200, one},
		"POST /v1/pages/slugged/shares": {200, `{"id":"` + id + `","page":"slugged","slug":"q4-report","url":"https://share.example/q4-report/","expires_at":"2027-01-03T00:00:00Z"}`},
		"POST /v1/pages/held/shares":    {200, `{"id":"` + id + `","page":"held","slug":"home","url":"https://share.example/home/","expires_at":null,"holds_generation":true}`},
		"GET /v1/shares":                {200, `{"shares":[` + one + `]}`}, "DELETE /v1/shares/" + id: {204, ""},
		"POST /v1/pages/app/shares":   {200, `{"id":"` + id + `","page":"app","slug":"app","url":"https://app.shares.example/","expires_at":null,"holds_generation":true,"subdomain":true}`},
		"POST /v1/pages/zip/shares":   {200, `{"id":"` + id + `","page":"zip","url":"https://share.example/zip/","expires_at":"2027-01-03T00:00:00Z","download":true}`},
		"POST /v1/pages/other/shares": {403, `{"error":{"code":"grant_required","message":"owner only","owner_command":"ap share other --ttl-days 7","owner_notified":true}}`},
	})
	if r := g.run(t, "", "share", "site", "--ttl-days", "2"); r.code != ExitOK || r.stdout != "https://share.example/token/\n" || g.requests[0].Query != "ttl_days=2" {
		t.Fatal(r)
	}
	if r := g.run(t, "", "share", "list", "site"); r.code != ExitOK || !strings.Contains(r.stdout, id) || !strings.Contains(r.stdout, "https://share.example/token/") || g.requests[1].Query != "page=site" {
		t.Fatal(r)
	}
	if r := g.run(t, "", "share", "slugged", "--slug", "q4-report"); r.code != ExitOK || r.stdout != "https://share.example/q4-report/\n" || g.requests[2].Query != "ttl_days=7&slug=q4-report" {
		t.Fatal(r, g.requests[2].Query)
	}
	if r := g.run(t, "", "share", "held", "--slug", "home", "--permanent"); r.code != ExitOK || !strings.Contains(r.stderr, "never expires") || g.requests[3].Query != "permanent=true&slug=home" {
		t.Fatal(r, g.requests[3].Query)
	}
	if r := g.run(t, "", "share", "app", "--slug", "app", "--permanent", "--subdomain"); r.code != ExitOK || r.stdout != "https://app.shares.example/\n" || g.requests[4].Query != "permanent=true&slug=app&subdomain=true" {
		t.Fatal(r, g.requests[4].Query)
	}
	if r := g.run(t, "", "share", "zip", "--download"); r.code != ExitOK || r.stdout != "https://share.example/zip/\n" || !strings.Contains(r.stderr, "https://share.example/zip/?__zip_download") || g.requests[5].Query != "ttl_days=7&download=true" {
		t.Fatal(r, g.requests[5].Query)
	}
	// An old gateway ignores download: refused.
	if r := g.run(t, "", "share", "site", "--download"); r.code == ExitOK || r.stdout != "" || !strings.Contains(r.stderr, "ap share revoke "+id) {
		t.Fatal(r)
	}
	// An old gateway ignores subdomain and answers with a path: refused.
	if r := g.run(t, "", "share", "held", "--slug", "home", "--permanent", "--subdomain"); r.code == ExitOK || r.stdout != "" || !strings.Contains(r.stderr, "ap share revoke "+id) {
		t.Fatal(r)
	}
	// An old gateway ignores slug and answers with a token share: refused.
	if r := g.run(t, "", "share", "site", "--slug", "home"); r.code == ExitOK || r.stdout != "" || !strings.Contains(r.stderr, "ap share revoke "+id) {
		t.Fatal(r)
	}
	if r := g.run(t, "", "share", "--json", "revoke", id); r.code != ExitOK || decodeJSON(t, r.stdout)["ok"] != true {
		t.Fatal(r)
	}
	if r := g.run(t, "", "share", "--", "list"); r.code != ExitOK {
		t.Fatal(r)
	}
	if r := g.run(t, "", "share", "other"); r.code != ExitForbidden || !strings.Contains(r.stderr, "ap share other --ttl-days 7") {
		t.Fatal(r)
	}
	for _, args := range [][]string{{"share", "site", "--ttl-days", "31"}, {"share", "revoke", "../id"}, {"share", "list", "../site"}, {"share", "site", "--slug", "Q4"}, {"share", "site", "--slug", "a/b"}, {"share", "site", "--slug", "metrics"}, {"share", "site", "--permanent"}, {"share", "site", "--slug", ""}, {"share", "site", "--slug", "x", "--subdomain"}, {"share", "site", "--slug", "x-", "--permanent", "--subdomain"}, {"share", "site", "--slug", "x", "--permanent", "--ttl-days", "3"}} {
		if r := g.run(t, "", args...); r.code != ExitUsage {
			t.Fatal(r)
		}
	}
}

func TestUserShares(t *testing.T) {
	const did = "bluesky:did:plc:ewvi7nxzyoun6zhxrhs64oiz"
	g := newFakeGateway(t, map[string]response{
		"POST /v1/pages/asked/shares":        {202, `{"status":"approval_required","user":"telegram:42","url":"https://test.42.apps.example/","expires_at":"2027-01-03T00:00:00Z"}`},
		"POST /v1/pages/made/shares":         {200, `{"id":"0123456789abcdef0123456789abcdef","page":"made","slug":"test.42","url":"https://test.42.apps.example/","expires_at":null,"subdomain":true}`},
		"PUT /v1/share-users/telegram:42":    {200, `{"label":"42","subject":"telegram:42","telegram_id":42}`},
		"PUT /v1/share-users/" + did:         {200, `{"label":"ewvi7nxzyoun6zhxrhs64oiz","subject":"` + did + `"}`},
		"GET /v1/share-users":                {200, `{"users":[{"subject":"telegram:42","telegram_id":42},{"subject":"` + did + `"}]}`},
		"DELETE /v1/share-users/telegram:42": {204, ""},
	})
	flags := []string{"--slug", "test", "--permanent", "--subdomain", "--user"}
	r := g.run(t, "", append([]string{"share", "asked"}, append(flags, "telegram:42")...)...)
	if r.code != ExitForbidden || r.stdout != "" || !strings.Contains(r.stderr, "not public until they press Approve") ||
		g.requests[0].Query != "permanent=true&slug=test&subdomain=true&user=telegram:42" {
		t.Fatal(r, g.requests[0].Query)
	}
	if r := g.run(t, "", append([]string{"share", "made"}, append(flags, "telegram:42")...)...); r.code != ExitOK || r.stdout != "https://test.42.apps.example/\n" {
		t.Fatal(r)
	}
	if r := g.run(t, "", "share", "asked", "--user", "telegram:42"); r.code != ExitForbidden || g.requests[2].Query != "ttl_days=7&user=telegram:42" {
		t.Fatal(r, g.requests[2].Query)
	}
	// A gateway that ignores user made some other share.
	if r := g.run(t, "", append([]string{"share", "made"}, append(flags, "telegram:43")...)...); r.code == ExitOK || r.stdout != "" {
		t.Fatal(r)
	}
	if r := g.run(t, "", "user", "add", did, "--telegram", "42"); r.code != ExitOK || g.requests[4].Query != "telegram_id=42" {
		t.Fatal(r)
	}
	if r := g.run(t, "", "user", "add", "telegram:42"); r.code != ExitOK || !strings.Contains(r.stderr, "Start") {
		t.Fatal(r)
	}
	if r := g.run(t, "", "user", "list"); r.code != ExitOK || !strings.Contains(r.stdout, "owner") {
		t.Fatal(r)
	}
	g2 := newFakeGateway(t, map[string]response{"DELETE /v1/share-users/telegram:42": {200, `{"still_listed":[{"label":"x","subject":"` + did + `","telegram_id":42}]}`}})
	if r := g2.run(t, "", "user", "rm", "telegram:42"); r.code != ExitOK || !strings.Contains(r.stderr, "ap user rm "+did) {
		t.Fatal(r)
	}
	if r := g.run(t, "", "user", "rm", "telegram:42"); r.code != ExitOK {
		t.Fatal(r)
	}
	for _, args := range [][]string{{"user", "add", "alice"}, {"user", "add", "bluesky:alice.bsky.social"}, {"user", "add", "telegram:01"},
		{"user", "rm"}, {"user", "add", did, "--telegram", "x"}, {"share", "made", "--slug", "test", "--permanent", "--user", "telegram:42"},
		{"share", "made", "--slug", "test", "--user", "telegram:42"}, {"share", "made", "--ttl-days", "8", "--user", "telegram:42"},
		append([]string{"share", "made"}, append(flags, "telegram:42&x=1")...)} {
		if r := g.run(t, "", args...); r.code != ExitUsage {
			t.Fatal(args, r)
		}
	}
}
