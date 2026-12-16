package ap

import (
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// inRepo moves the test into a git checkout with one commit and ap.yaml.
func inRepo(t *testing.T, file string) (sha string) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.WriteFile(deployFile, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "x"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Skipf("git %v: %v %s", args, err, out)
		}
	}
	out, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

const thingFile = `name: thing
image: ghcr.io/o/thing
port: 8080
health_path: /healthz
env: {LOG_LEVEL: info, WORKERS: 4}
secrets: [STRIPE_KEY]
public_host: thing.example.com
`

func TestDeployFile(t *testing.T) {
	sha := inRepo(t, thingFile)
	g := newSvcGateway(t)
	g.statuses = []string{"ready"}
	if r := g.run(t, "", "deploy"); r.code != ExitOK {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	want := map[string]any{"image": "ghcr.io/o/thing:" + sha, "port": float64(8080), "size": "small",
		"env": map[string]any{"LOG_LEVEL": "info", "WORKERS": "4"}, "secrets": []any{"STRIPE_KEY"},
		"database": false, "sleep": false, "metrics": false, "health_path": "/healthz", "public_host": "thing.example.com"}
	if !reflect.DeepEqual(g.puts[0], want) {
		t.Errorf("PUT %v\nwant %v", g.puts[0], want)
	}
	// --image replaces the file's, and a dirty checkout is called out.
	os.WriteFile("new", nil, 0o600)
	if r := g.run(t, "", "deploy", "-f", deployFile); r.code != ExitOK || !strings.Contains(r.stderr, "uncommitted changes") {
		t.Errorf("dirty: exit %d: %s", r.code, r.stderr)
	}
	if r := g.run(t, "", "deploy", "--image", "ghcr.io/o/thing:abc"); r.code != ExitOK || g.puts[2]["image"] != "ghcr.io/o/thing:abc" {
		t.Errorf("--image: exit %d: %s", r.code, r.stderr)
	}
}

func TestDeployFileRefusals(t *testing.T) {
	g := newSvcGateway(t)
	inRepo(t, thingFile)
	for _, c := range []struct {
		file, want string
		args       []string
	}{
		{thingFile, "set public_host in ap.yaml", []string{"--public-host", "x.example.com"}},
		{thingFile + "hostNetwork: true\n", "hostNetwork", nil},
		{thingFile + "---\nname: other\n", "single YAML document", nil},
		{"name: thing\nport: 8080\n", "must set name, image and port", nil},
		{strings.Replace(thingFile, "STRIPE_KEY", "bad-key", 1), "invalid key", nil},
		{strings.Replace(thingFile, "LOG_LEVEL", "log", 1), "invalid key", nil},
		{strings.Replace(thingFile, "name: thing", "name: Thing", 1), "invalid service name", nil},
	} {
		os.WriteFile(deployFile, []byte(c.file), 0o600)
		if r := g.run(t, "", append([]string{"deploy"}, c.args...)...); r.code != ExitUsage || !strings.Contains(r.stderr, c.want) {
			t.Errorf("want %q: exit %d: %s", c.want, r.code, r.stderr)
		}
	}
	// State in the running service that the file leaves out.
	os.WriteFile(deployFile, []byte(thingFile), 0o600)
	g.seed("thing", map[string]any{"image": "x", "port": 8080, "volume": "1Gi", "secrets": []any{"OLD_KEY"}})
	r := g.run(t, "", "deploy")
	if r.code != ExitUsage || !strings.Contains(r.stderr, "    volume: 1Gi\n    secrets: [OLD_KEY, STRIPE_KEY]") {
		t.Errorf("would drop: exit %d: %s", r.code, r.stderr)
	}
	t.Chdir(t.TempDir())
	if r := g.run(t, "", "deploy"); r.code != ExitUsage || !strings.Contains(r.stderr, "no ap.yaml here") {
		t.Errorf("no file: exit %d: %s", r.code, r.stderr)
	}
	if g.countPuts() != 0 {
		t.Error("a PUT was sent")
	}
}

func TestExposeRequests(t *testing.T) {
	g := newFakeGateway(t, map[string]response{
		"PUT /v1/services/thing/public":    {200, `{"name":"thing"}`},
		"DELETE /v1/services/thing/public": {204, ``},
	})
	if r := g.run(t, "", "expose", "thing", "--host", "thing.example.com", "--repo", "o/thing"); r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	if b := g.requests[0].Body; b["host"] != "thing.example.com" || b["repo"] != "o/thing" {
		t.Error(b)
	}
	if r := g.run(t, "", "unexpose", "thing"); r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	if r := g.run(t, "", "expose", "thing", "--host", "thing.example.com"); r.code != ExitUsage {
		t.Errorf("no repo: exit %d", r.code)
	}
}
