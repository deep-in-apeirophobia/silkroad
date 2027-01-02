package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"strings"
	"testing"

	"agent-platform/gateway/internal/kube"
	"agent-platform/gateway/internal/provider"
)

func TestStorageConfig(t *testing.T) {
	base := config{
		s3Region: "garage", pagesBucket: "pages", artifactsBucket: "artifacts",
	}
	// No endpoint: no storage, and that is not an error.
	got, err := storageConfig(base)
	if err != nil || got.pages != nil || got.artifacts != nil || got.artifactMax != 1<<30 {
		t.Fatalf("no endpoint: %+v %v", got, err)
	}

	full := base
	full.s3Endpoint = "http://garage.garage.svc:3900"
	full.s3AccessKey, full.s3SecretKey = "GKabc", "secret"
	full.pagesBaseURL = "https://pages.tail1234.ts.net"
	full.artifactMax = "1048576"
	got, err = storageConfig(full)
	if err != nil || got.pages == nil || got.artifacts == nil || got.artifactMax != 1<<20 {
		t.Fatalf("full: %+v %v", got, err)
	}

	bad := map[string]func(c *config){
		"AP_S3_ACCESS_KEY":       func(c *config) { c.s3AccessKey = "" },
		"AP_S3_SECRET_KEY":       func(c *config) { c.s3SecretKey = "" },
		"AP_PAGES_BASE_URL":      func(c *config) { c.pagesBaseURL = "" },
		"AP_PAGES_BASE_URL ":     func(c *config) { c.pagesBaseURL = "pages.example" },
		"AP_S3_ENDPOINT":         func(c *config) { c.s3Endpoint = "garage:3900" },
		"AP_ARTIFACT_MAX_BYTES":  func(c *config) { c.artifactMax = "1GiB" },
		"AP_ARTIFACT_MAX_BYTES ": func(c *config) { c.artifactMax = "0" },
		"AP_S3_PAGES_BUCKET":     func(c *config) { c.artifactsBucket = "pages" },
	}
	for want, mutate := range bad {
		c := full
		mutate(&c)
		if _, err := storageConfig(c); err == nil || !strings.Contains(err.Error(), strings.TrimSpace(want)) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}

func TestServicesConfig(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// No repository: no service API, and that is not an error.
	got, err := servicesConfig(config{}, nil, log)
	if err != nil || got.Repo != nil {
		t.Fatalf("no repo: %+v %v", got, err)
	}
	full := config{
		servicesRepo: "owner/services", servicesBranch: "main", servicesToken: "ghp_x",
		fluxReceiverURL: "http://notification-controller.flux-system.svc/hook/abc", imageAllow: "ghcr.io/owner/",
		servicesBaseURL: "https://svc.tail1234.ts.net", postgresAdminURL: "postgres://admin:pw@postgres:5432/postgres",
	}
	got, err = servicesConfig(full, kube.NewFake(), log)
	if err != nil || got.Repo == nil || got.Receiver == nil || got.Databases == nil || got.Commits == nil ||
		got.Cluster == nil || len(got.ImageAllow) != 1 || got.BaseURL == "" {
		t.Fatalf("full: %+v %v", got, err)
	}
	// Optional parts left out switch off only themselves.
	min := config{servicesRepo: "owner/services", servicesBranch: "main", servicesToken: "ghp_x"}
	got, err = servicesConfig(min, nil, log)
	if err != nil || got.Repo == nil || got.Receiver != nil || got.Databases != nil || got.Cluster != nil || len(got.ImageAllow) != 0 {
		t.Fatalf("minimal: %+v %v", got, err)
	}
	bad := map[string]func(c *config){
		"AP_SERVICES_REPO ":       func(c *config) { c.servicesRepo = "just-a-name" },
		"AP_SERVICES_REPO_BRANCH": func(c *config) { c.servicesBranch = "a b" },
		"AP_SERVICES_REPO_TOKEN":  func(c *config) { c.servicesToken = "" },
		"AP_FLUX_RECEIVER_URL":    func(c *config) { c.fluxReceiverURL = "notification-controller/hook" },
		"AP_IMAGE_ALLOW":          func(c *config) { c.imageAllow = "ghcr.io" },
		"AP_PUBLIC_DOMAINS":       func(c *config) { c.publicDomains = "example.com,*.example.org" },
		"AP_SERVICES_BASE_URL":    func(c *config) { c.servicesBaseURL = "svc.example" },
		"AP_POSTGRES_ADMIN_URL":   func(c *config) { c.postgresAdminURL = "mysql://admin:secretpw@db/x" },
	}
	for want, mutate := range bad {
		c := full
		mutate(&c)
		_, err := servicesConfig(c, nil, log)
		if err == nil || !strings.Contains(err.Error(), strings.TrimSpace(want)) || strings.Contains(err.Error(), "secretpw") {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}

func TestGitHubAppConfig(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rk)}))
	const repos = `{"alice/one": 1, "bob/two": 2}`

	// The broker is off without credentials, even if repositories are listed.
	for _, c := range []config{{}, {githubAppRepos: repos}} {
		if got, err := githubAppConfig(c, log); err != nil || got.App != nil {
			t.Fatalf("off: %+v %v", got, err)
		}
	}
	got, err := githubAppConfig(config{githubAppID: "7", githubAppKey: key, githubAppRepos: repos, servicesRepo: "alice/services"}, log)
	if err != nil || got.App == nil || got.Installations["bob/two"] != 2 || !got.Excluded["alice/services"] {
		t.Fatalf("full: %+v %v", got, err)
	}
	// An owner/* entry may cover the services repository; it is excluded.
	got, err = githubAppConfig(config{githubAppID: "7", githubAppKey: key, githubAppRepos: `{"alice/*": 1}`, servicesRepo: "Alice/Services.git"}, log)
	if err != nil || got.Installations["alice/*"] != 1 || !got.Excluded["alice/services"] {
		t.Fatalf("owner/*: %+v %v", got, err)
	}
	if got, err := githubAppConfig(config{githubAppID: "7", githubAppKey: key}, log); err != nil || len(got.Installations) != 0 {
		t.Fatalf("no repositories: %+v %v", got, err)
	}
	for want, c := range map[string]config{
		"AP_GITHUB_APP_PRIVATE_KEY":   {githubAppID: "7", githubAppRepos: repos},
		"AP_GITHUB_APP_ID":            {githubAppKey: key, githubAppRepos: repos},
		"AP_GITHUB_APP_PRIVATE_KEY ":  {githubAppID: "7", githubAppKey: "garbage"},
		"AP_GITHUB_APP_REPOSITORIES":  {githubAppID: "7", githubAppKey: key, githubAppRepos: "alice/one"},
		"must not list AP_SERVICES_R": {githubAppID: "7", githubAppKey: key, githubAppRepos: repos, servicesRepo: "Alice/One"},
		"needs AP_SERVICES_REPO":      {githubAppID: "7", githubAppKey: key, githubAppRepos: `{"alice/*": 1}`},
	} {
		if _, err := githubAppConfig(c, log); err == nil || !strings.Contains(err.Error(), strings.TrimSpace(want)) || strings.Contains(err.Error(), "garbage") {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}

func TestParseViewers(t *testing.T) {
	got, err := parseIdentities(" sa:agent-platform:panel, dashboard ,")
	if err != nil || strings.Join(got, ",") != "sa:agent-platform:panel,dashboard" {
		t.Fatal(got, err)
	}
	for _, v := range []string{"admin", "sa:x", "Panel", "a b"} {
		if _, err := parseIdentities(v); err == nil {
			t.Errorf("parseIdentities(%q) accepted", v)
		}
	}
}

func TestTelegramCommandsOwner(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tg := provider.NewTelegram("1:x")
	for _, c := range []struct {
		chat, user, mode string
		want             int64
		err              bool
	}{
		{"555", "", "on", 555, false},
		{"555", "", "off", 0, false},
		{"-100200", "", "on", 0, false},
		{"@channel", "", "on", 0, false},
		{"@channel", "777", "on", 777, false},
		{"555", "-1", "on", 0, true},
		{"555", "", "yes", 0, true},
	} {
		bot, owner, err := telegramCommands(config{ownerChat: c.chat, ownerTGUser: c.user, tgCommands: c.mode}, tg, log)
		if (err != nil) != c.err || owner != c.want || (bot != nil) != (c.want != 0) {
			t.Error(c, owner, err)
		}
	}
}

func TestCheckInbox(t *testing.T) {
	for _, c := range []struct {
		identity string
		commands bool
		ok       bool
	}{
		{"", false, true},
		{"sa:agents-untrusted:agent", true, true},
		{"inbox-runner", true, true},
		{"sa:agents-untrusted:agent", false, false},
		{"admin", true, false},
		{"sa:x", true, false},
	} {
		if err := checkInbox(c.identity, c.commands); (err == nil) != c.ok {
			t.Error(c, err)
		}
	}
}

func TestParseOwnerEmails(t *testing.T) {
	got, err := parseOwnerEmails(" Hi@Example.dev , other@example.com,hi@example.dev,")
	if err != nil || strings.Join(got, ",") != "hi@example.dev,other@example.com" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, bad := range []string{",", " , ", "hi@example.dev, not an address"} {
		if _, err := parseOwnerEmails(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestShareWildcard(t *testing.T) {
	base := config{shareBaseURL: "https://share.example.com", publicDomains: "example.com,example.org"}
	for d, ok := range map[string]bool{"": true, "shares.example.com": true, "example.page": true,
		"example.com": false, "example.org": false, "share.example.com": false, "*.example.page": false, "https://example.page": false} {
		c := base
		c.shareWildcard = d
		if err := checkShareWildcard(c); (err == nil) != ok {
			t.Errorf("%q: %v", d, err)
		}
	}
}

func TestPDSLoginConfig(t *testing.T) {
	bot := provider.NewTelegram("1:x")
	for _, c := range []struct {
		id      string
		bot     *provider.Telegram
		viewers []string
		on, err bool
	}{
		{"", nil, nil, false, false},
		{"", bot, nil, false, false},
		{"sa:atproto:pds", bot, nil, true, false},
		{"sa:atproto:pds", nil, nil, false, true},
		{"sa:atproto:pds", bot, []string{"sa:atproto:pds"}, false, true},
		{"admin", bot, nil, false, true},
		{"not a name", bot, nil, false, true},
	} {
		got, err := pdsLoginConfig(config{pdsLoginIdentity: c.id}, c.bot, c.viewers)
		if (err != nil) != c.err || (got.Identity != "") != c.on || (got.Bot != nil) != c.on {
			t.Error(c.id, got, err)
		}
	}
	for v, ok := range map[string]bool{
		"http://127.0.0.1:9": true, "http://[::1]:9": true,
		"https://api.telegram.org": false, "http://localhost:9": false, "http://10.0.0.1": false, "x": false,
	} {
		if err := checkTelegramAPI(v); (err == nil) != ok {
			t.Error(v, err)
		}
	}
}
