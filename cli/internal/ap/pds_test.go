package ap

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// fakePDS and a gateway that verifies the Telegram user on the second poll.
type pdsFixture struct {
	t        *testing.T
	env      map[string]string
	calls    []string // both servers, in order
	password string
	exists   bool   // the handle has an account
	claim    string // a handle elsewhere that names the same account
	renamed  string // the account's handle on the PDS, if not the linked one
	status   string // what the gateway has on it, "" for nothing
	fail     string // XRPC method or gateway call that fails
	polls    int
	unproven bool // the DID document names another handle
}

func newPDSFixture(t *testing.T) *pdsFixture {
	f := &pdsFixture{t: t}
	old := pdsPoll
	pdsPoll = time.Millisecond
	t.Cleanup(func() { pdsPoll = old })
	reply := func(w http.ResponseWriter, code int, v any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := strings.TrimPrefix(r.URL.Path, "/xrpc/com.atproto.")
		f.calls = append(f.calls, m)
		b, _ := io.ReadAll(r.Body)
		if m == f.fail {
			reply(w, 500, map[string]string{"error": "Broken", "message": string(b)})
			return
		}
		_, pw, basic := r.BasicAuth()
		switch m {
		case "server.describeServer":
			reply(w, 200, map[string]any{"availableUserDomains": []string{".pds.test"}})
		case "identity.resolveHandle":
			switch h := r.URL.Query().Get("handle"); {
			case f.renamed != "" && h == "alice.pds.test":
				reply(w, 200, map[string]string{"did": "did:plc:new"})
			case f.exists && (h == "alice.pds.test" || h == f.claim || h == f.renamed):
				reply(w, 200, map[string]string{"did": "did:plc:x"})
			default:
				reply(w, 400, map[string]string{"error": "InvalidRequest"})
			}
		case "repo.describeRepo":
			if r.URL.Query().Get("repo") != "did:plc:x" {
				reply(w, 400, map[string]string{"error": "RepoNotFound"})
				return
			}
			handle := f.renamed
			if handle == "" {
				handle = "alice.pds.test"
			}
			reply(w, 200, map[string]any{"handle": handle, "handleIsCorrect": !f.unproven})
		case "server.createInviteCode", "admin.disableInviteCodes":
			if !basic || pw != "adminpw" {
				t.Errorf("%s without admin auth", m)
			}
			reply(w, 200, map[string]string{"code": "inv"})
		case "server.createAccount":
			if basic {
				t.Error("admin password sent to createAccount")
			}
			var in map[string]string
			_ = json.Unmarshal(b, &in)
			f.password = in["password"]
			if in["handle"] != "alice.pds.test" || in["inviteCode"] != "inv" || len(f.password) < 40 {
				t.Errorf("createAccount %s", b)
			}
			reply(w, 200, map[string]string{"did": "did:plc:x", "refreshJwt": "rjwt"})
		case "server.deleteSession":
			if r.Header.Get("Authorization") != "Bearer rjwt" {
				t.Error("deleteSession auth")
			}
		default:
			t.Error("unexpected", m)
		}
	}))
	t.Cleanup(pds.Close)
	view := func() pdsUser {
		u := pdsUser{Handle: "alice.pds.test", TelegramUserID: 7, Status: f.status}
		if f.status == "active" {
			u.DID = "did:plc:x"
		}
		return u
	}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := r.Method + " " + r.URL.Path
		f.calls = append(f.calls, call)
		if call == f.fail {
			reply(w, 500, map[string]any{"error": map[string]string{"code": "internal"}})
			return
		}
		switch call {
		case "POST /v1/pds/users":
			if f.status == "" {
				f.status = "pending"
				u := view()
				u.Link = "https://t.me/bot?start=tok"
				reply(w, 201, u)
				return
			}
			reply(w, 200, view())
		case "GET /v1/pds/users":
			if f.polls++; f.polls == 2 {
				f.status = "verified"
			}
			reply(w, 200, map[string]any{"users": []pdsUser{view()}})
		case "PUT /v1/pds/users/alice.pds.test/did":
			f.status = "active"
			reply(w, 200, view())
		case "DELETE /v1/pds/users/alice.pds.test":
			w.WriteHeader(204)
		default:
			t.Error("unexpected", call)
		}
	}))
	t.Cleanup(gw.Close)
	f.env = map[string]string{"AP_GATEWAY_URL": gw.URL, "AP_API_KEY": "ap_test", "AP_PDS_URL": pds.URL, "PDS_ADMIN_PASSWORD": "adminpw"}
	return f
}

func (f *pdsFixture) run(args ...string) result {
	f.t.Helper()
	r := runWith(f.t, f.env, "", append([]string{"pds", "user"}, args...)...)
	if out := r.stdout + r.stderr; (f.password != "" && strings.Contains(out, f.password)) || strings.Contains(out, "adminpw") {
		f.t.Fatal("a password was printed:", out)
	}
	return r
}

func (f *pdsFixture) called(name string) bool {
	for _, c := range f.calls {
		if c == name {
			return true
		}
	}
	return false
}

var createAlice = []string{"create", "alice", "--email", "a@example.com", "--telegram-id", "7"}

func TestPDSUserCreate(t *testing.T) {
	f := newPDSFixture(t)
	r := f.run(createAlice...)
	if r.code != 0 || r.stdout != "alice.pds.test did:plc:x\n" || !strings.Contains(r.stderr, "https://t.me/bot?start=tok") {
		t.Fatalf("%+v", r)
	}
	// The public identity is made only once Telegram is verified.
	want := "server.describeServer identity.resolveHandle POST /v1/pds/users GET /v1/pds/users GET /v1/pds/users " +
		"server.createInviteCode server.createAccount server.deleteSession PUT /v1/pds/users/alice.pds.test/did"
	if got := strings.Join(f.calls, " "); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestPDSUserCreateStopsAndResumes(t *testing.T) {
	f := newPDSFixture(t)
	f.fail = "server.createAccount"
	r := f.run(createAlice...)
	if r.code != ExitError || !strings.Contains(r.stderr, "same command again") || !f.called("admin.disableInviteCodes") {
		t.Fatalf("%+v %v", r, f.calls)
	}
	f.fail, f.calls = "", nil
	if r := f.run(createAlice...); r.code != 0 || f.called("GET /v1/pds/users") {
		t.Fatalf("did not resume: %+v %v", r, f.calls)
	}

	f = newPDSFixture(t)
	f.fail = "PUT /v1/pds/users/alice.pds.test/did"
	if r := f.run(createAlice...); r.code != ExitError || !strings.Contains(r.stderr, "ap pds user link alice.pds.test --telegram-id 7") {
		t.Fatalf("%+v", r)
	}
}

func TestPDSUserCreateRefusesExisting(t *testing.T) {
	f := newPDSFixture(t)
	f.exists = true
	if r := f.run(createAlice...); r.code != ExitError || f.called("POST /v1/pds/users") {
		t.Fatalf("%+v %v", r, f.calls)
	}
}

func TestPDSUserLinkAndUnlink(t *testing.T) {
	f := newPDSFixture(t)
	if r := f.run("link", "alice", "--telegram-id", "7"); r.code != ExitError || f.called("POST /v1/pds/users") {
		t.Fatalf("linked an account that does not exist: %+v", r)
	}
	f.exists = true
	if r := f.run("link", "alice", "--telegram-id", "7"); r.code != 0 || f.called("server.createAccount") {
		t.Fatalf("%+v", r)
	}
	if r := f.run("unlink", "alice.pds.test"); r.code != 0 || !strings.Contains(r.stderr, "stay signed in") {
		t.Fatalf("%+v", r)
	}
	if r := f.run("list"); r.code != 0 || !strings.Contains(r.stdout, "alice.pds.test") {
		t.Fatalf("%+v", r)
	}
}

// Whoever runs a domain can point a handle at someone else's account.
func TestPDSUserLinkNeedsTheAccountsOwnHandle(t *testing.T) {
	f := newPDSFixture(t)
	f.exists, f.claim = true, "mallory.example"
	if r := f.run("link", "mallory.example", "--telegram-id", "7"); r.code != ExitError || f.called("POST /v1/pds/users") {
		t.Fatalf("linked: %+v", r)
	}
	f.unproven = true
	if r := f.run("link", "alice", "--telegram-id", "7"); r.code != ExitError || f.called("POST /v1/pds/users") {
		t.Fatalf("linked: %+v", r)
	}
}

func TestPDSUserUnlinkAfterAHandleChange(t *testing.T) {
	const gone = "DELETE /v1/pds/users/alice.pds.test"
	for _, c := range []struct {
		name, who, fail string
		ok              bool
		says            string
	}{
		{"new handle", "alice.example", "", true, "unlinked alice.pds.test"},
		{"DID", "did:plc:x", "", true, "unlinked alice.pds.test"},
		{"old handle, now someone else's", "alice", "", false, "ap pds user unlink did:plc:x"},
		{"PDS down", "alice.pds.test", "identity.resolveHandle", true, "Could not ask the PDS"},
		{"unknown", "carol.example", "", false, "not linked"},
	} {
		f := newPDSFixture(t)
		f.exists, f.status, f.renamed, f.fail, f.polls = true, "active", "alice.example", c.fail, 5
		r := f.run("unlink", c.who)
		if (r.code == 0) != c.ok || f.called(gone) != c.ok || !strings.Contains(r.stdout+r.stderr, c.says) {
			t.Errorf("%s: %+v %v", c.name, r, f.calls)
		}
	}
}

func TestPDSUserTimeout(t *testing.T) {
	f := newPDSFixture(t)
	f.polls = 2 // never verified
	r := f.run(append(createAlice, "--timeout", "20ms")...)
	if r.code != ExitError || !strings.Contains(r.stderr, "nobody opened the link") || f.called("server.createAccount") {
		t.Fatalf("%+v %v", r, f.calls)
	}
}

func TestPDSUserUsage(t *testing.T) {
	f := newPDSFixture(t)
	for _, args := range [][]string{
		{"create", "alice"}, {"create", "alice", "--email", "a@b.c"}, {"create", "a.b", "--email", "a@b.c", "--telegram-id", "7"},
		{"create", "alice", "--email", "a@b.c", "--telegram-id", "-5"}, {"link", "alice"}, {"nope"}, {},
	} {
		if r := f.run(args...); r.code != ExitUsage {
			t.Errorf("%v: %+v", args, r)
		}
	}
	f.env["AP_PDS_URL"] = "http://pds.example.com"
	if r := f.run(createAlice...); r.code != ExitUsage || !strings.Contains(r.stderr, "https") {
		t.Fatalf("%+v", r)
	}
}

func TestWithStderr(t *testing.T) {
	_, err := exec.Command("sh", "-c", "echo no such context >&2; exit 1").Output()
	if got := withStderr(err).Error(); got != "exit status 1: no such context" {
		t.Errorf("got %q", got)
	}
}
