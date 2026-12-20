package ap

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The expiry is far away because Git ignores a credential that has expired.
var githubOK = map[string]response{"POST /v1/github/token": {200,
	`{"repository":"alice/one","token":"ghs_abc","expires_at":"2099-12-01T13:00:00Z"}`}}

func TestGitHubToken(t *testing.T) {
	g := newFakeGateway(t, githubOK)
	r := g.run(t, "", "github", "token", "alice/one")
	if r.code != ExitOK || r.stdout != "ghs_abc\n" || r.stderr != "" {
		t.Fatalf("%+v", r)
	}
	if req := g.only(); req.Body["repository"] != "alice/one" {
		t.Errorf("request %+v", req)
	}
	if r := g.run(t, "", "github", "token", "alice/one", "--json"); decodeJSON(t, r.stdout)["expires_at"] != "2099-12-01T13:00:00Z" {
		t.Errorf("json %+v", r)
	}
	for _, args := range [][]string{{}, {"alice"}, {"https://github.com/alice/one"}, {"alice/one", "x"},
		{"--owner", "alice/one"}, {"--owner", "alice", "alice/one"}, {"--owner", "-x"}} {
		if r := g.run(t, "", append([]string{"github", "token"}, args...)...); r.code != ExitUsage || r.stdout != "" {
			t.Errorf("%v: %+v", args, r)
		}
	}
	g = newFakeGateway(t, map[string]response{"POST /v1/github/token": {403, `{"error":{"code":"forbidden","message":"no"}}`}})
	if r := g.run(t, "", "github", "token", "alice/one"); r.code != ExitForbidden || r.stdout != "" {
		t.Errorf("forbidden: %+v", r)
	}
	g = newFakeGateway(t, map[string]response{"POST /v1/github/token": {200, `{"token":"a\nurl=https://evil.example"}`}})
	if r := g.run(t, "", "github", "token", "alice/one"); r.code != ExitError || r.stdout != "" {
		t.Errorf("token with a newline: %+v", r)
	}
}

func TestGitHubOwnerToken(t *testing.T) {
	g := newFakeGateway(t, map[string]response{"POST /v1/github/token": {200,
		`{"owner":"alice","repositories":["alice/one","alice/two"],"token":"ghs_own","expires_at":"2099-12-01T13:00:00Z"}`}})
	r := g.run(t, "", "github", "token", "--owner", "alice")
	if r.code != ExitOK || r.stdout != "ghs_own\n" || r.stderr != "" {
		t.Fatalf("%+v", r)
	}
	if req := g.only(); req.Body["owner"] != "alice" || req.Body["repository"] != nil {
		t.Errorf("request %+v", req)
	}
}

func TestGitHubCredential(t *testing.T) {
	const want = "username=x-access-token\npassword=ghs_abc\npassword_expiry_utc=4099813200\n"
	for _, path := range []string{"alice/one.git", "alice/one", "/alice/one.git/"} {
		g := newFakeGateway(t, githubOK)
		r := g.run(t, "capability[]=authtype\nprotocol=https\nhost=github.com\npath="+path+"\nwwwauth[]=Basic realm=\"GitHub\"\n\n",
			"github", "credential", "get")
		if r.code != ExitOK || r.stdout != want {
			t.Fatalf("%s: %+v", path, r)
		}
		if req := g.only(); req.Body["repository"] != "alice/one" {
			t.Errorf("%s: request %+v", path, req)
		}
	}

	// Nothing here may reach the gateway or print a credential.
	for name, c := range map[string]struct {
		stdin, op string
		code      int
	}{
		"plain http":  {"protocol=http\nhost=github.com\npath=alice/one.git\n\n", "get", ExitOK},
		"other host":  {"protocol=https\nhost=github.com.evil.example\npath=alice/one.git\n\n", "get", ExitOK},
		"no path":     {"protocol=https\nhost=github.com\n\n", "get", ExitUsage},
		"odd path":    {"protocol=https\nhost=github.com\npath=alice/one/two\n\n", "get", ExitUsage},
		"store":       {"protocol=https\nhost=github.com\npassword=x\n\n", "store", ExitOK},
		"erase":       {"protocol=https\nhost=github.com\n\n", "erase", ExitOK},
		"unknown":     {"", "capability", ExitOK},
		"empty input": {"", "get", ExitOK},
	} {
		g := newFakeGateway(t, githubOK)
		if r := g.run(t, c.stdin, "github", "credential", c.op); r.code != c.code || r.stdout != "" || len(g.requests) != 0 {
			t.Errorf("%s: %+v, %d requests", name, r, len(g.requests))
		}
	}

	// Errors never land on stdout, where Git would parse them.
	g := newFakeGateway(t, map[string]response{"POST /v1/github/token": {503, `{"error":{"code":"unavailable","message":"later"}}`}})
	if r := g.run(t, "protocol=https\nhost=github.com\npath=alice/one\n\n", "github", "credential", "get", "--json"); r.code != ExitError || r.stdout != "" || !strings.Contains(r.stderr, "unavailable") {
		t.Errorf("error: %+v", r)
	}
}

// The real Git runs the real binary with the configuration from
// docs/github-app.md.
func TestGitHubCredentialWithGit(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	for _, tool := range []string{"git", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "ap")
	if out, err := exec.Command("go", "build", "-o", bin, "agent-platform/cli/cmd/ap").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	g := newFakeGateway(t, githubOK)
	git := func(stdin string, args ...string) string {
		cmd := exec.Command("git", append([]string{
			"-c", "credential.https://github.com.helper=",
			"-c", "credential.https://github.com.helper=!" + bin + " github credential",
			"-c", "credential.https://github.com.useHttpPath=true",
		}, args...)...)
		path, _ := exec.LookPath("git")
		cmd.Env = []string{"PATH=" + filepath.Dir(path) + ":/usr/bin:/bin", "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0", "AP_GATEWAY_URL=" + g.srv.URL, "AP_API_KEY=ap_test"}
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	out := git("url=https://github.com/alice/one.git\n\n", "credential", "fill")
	if !strings.Contains(out, "username=x-access-token\npassword=ghs_abc\n") {
		t.Fatalf("git credential fill:\n%s", out)
	}
	if req := g.only(); req.Body["repository"] != "alice/one" {
		t.Errorf("request %+v", req)
	}
	git(out+"\n", "credential", "approve")
	git(out+"\n", "credential", "reject")
	if len(g.requests) != 1 {
		t.Errorf("approve and reject made requests: %+v", g.requests)
	}
}
