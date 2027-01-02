package server

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/knot"
	"agent-platform/gateway/internal/store"
)

// fakeRepos keeps branches in memory. The commits themselves are tested with
// real Git in the knot package.
type fakeRepos struct {
	refs    map[string]map[string]knot.ID // by repository name
	pushes  []string
	people  map[string][]string // by repository DID
	exposed bool
	fail    map[string]error // by method, until removed
	lost    bool             // a push lands, but its answer does not arrive
}

func (f *fakeRepos) DID(context.Context) (string, error) { return "did:plc:platform", f.fail["did"] }

func (f *fakeRepos) Create(_ context.Context, name string) (string, error) {
	if err := f.fail["create"]; err != nil {
		return "", err
	}
	if f.refs[name] != nil {
		return "", knot.ErrExists
	}
	f.refs[name] = map[string]knot.ID{}
	return "did:plc:" + name, nil
}

func (f *fakeRepos) CheckPrivate(_ context.Context, name, did string) error {
	if did != "did:plc:"+name {
		return errors.New("wrong repository")
	}
	if f.exposed {
		return knot.ErrExposed
	}
	return nil
}

func (f *fakeRepos) Refs(_ context.Context, name string) (map[string]knot.ID, error) {
	return f.refs[name], f.fail["refs"]
}

func (f *fakeRepos) Push(_ context.Context, name string, s *knot.Snapshot, ref string, old, new knot.ID) error {
	if f.exposed {
		return errors.New("pushed to a repository that is not private")
	}
	if f.refs[name][ref] != old {
		return errors.New("stale")
	}
	f.refs[name][ref] = new
	f.pushes = append(f.pushes, fmt.Sprintf("%s %s %d", name, strings.TrimPrefix(ref, "refs/heads/"), s.Files()))
	if f.lost {
		f.lost = false
		return errors.New("connection reset")
	}
	return nil
}

func (f *fakeRepos) AddCollaborator(_ context.Context, repo, account string) error {
	if err := f.fail["add"]; err != nil {
		return err
	}
	f.people[repo] = append(f.people[repo], account)
	return nil
}

func (f *fakeRepos) RemoveCollaborator(_ context.Context, repo, account string) error {
	f.people[repo] = slices.DeleteFunc(f.people[repo], func(a string) bool { return a == account })
	return nil
}

type sourceEnv struct {
	*inboxEnv
	repos  *fakeRepos
	person string
}

func newSourceEnv(t *testing.T) *sourceEnv {
	e, _ := newPeopleEnv(t)
	f := &fakeRepos{refs: map[string]map[string]knot.ID{}, people: map[string][]string{}, fail: map[string]error{}}
	e.srv.cfg.AppSource = AppSourceConfig{Repos: f, SSHURL: "ssh://git@knot.test:2222"}
	e.fake.Now = func() time.Time { return e.clock }
	e.allow(sara, "Sara")
	p, err := e.st.InboxPersonByTelegram(t.Context(), sara)
	if err != nil {
		t.Fatal(err)
	}
	return &sourceEnv{e, f, p.ID}
}

// publishApp gives Sara the app at <app>.1001.
func (e *sourceEnv) publishApp(app string) {
	e.t.Helper()
	if err := e.st.AddShare(e.t.Context(), store.Share{ID: "share-" + app, Page: "p", Slug: app + ".1001", Subdomain: true}); err != nil {
		e.t.Fatal(err)
	}
}

// save stores a version as the agent does, and syncs.
func (e *sourceEnv) save(app string, entries ...tarEntry) {
	e.t.Helper()
	e.clock = e.clock.Add(time.Minute)
	e.fake.PutObject("artifacts", inboxAgent+"/inbox/"+e.person+"/"+app+".tgz", makeTarGz(e.t, entries...))
	e.sync()
}

func (e *sourceEnv) sync() { e.srv.syncAppSources(e.t.Context()) }

func (e *sourceEnv) pushed(want ...string) {
	e.t.Helper()
	if !slices.Equal(e.repos.pushes, want) {
		e.t.Fatalf("got  %q\nwant %q", e.repos.pushes, want)
	}
}

func TestAppSourceCommits(t *testing.T) {
	e := newSourceEnv(t)
	e.save("garden", file("garden/index.html", "1"))
	if len(e.repos.refs) != 0 {
		t.Fatal("a repository for something that is no app", e.repos.refs)
	}
	e.publishApp("garden")
	e.sync()
	e.pushed("garden-1001 main 1")

	// The same again, and the same files saved again.
	e.sync()
	e.save("garden", file("garden/index.html", "1"))
	e.pushed("garden-1001 main 1")
	e.save("garden", file("garden/index.html", "2"), file("garden/app.js", "x"))
	e.pushed("garden-1001 main 1", "garden-1001 main 2")

	// The answer to a push gets lost: the next run finds its own commit.
	e.repos.lost = true
	e.save("garden", file("garden/index.html", "3"))
	head := e.repos.refs["garden-1001"]["refs/heads/main"]
	e.clock = e.clock.Add(time.Hour)
	e.sync()
	v, err := e.st.GetAppSource(t.Context(), e.person, "garden")
	if err != nil || v.Head != string(head) || e.repos.refs["garden-1001"]["refs/heads/main"] != head || len(e.repos.pushes) != 3 {
		t.Fatal(v, err, e.repos.pushes)
	}

	// The app is taken down: its source is still kept.
	if err := e.st.DeleteShare(t.Context(), "share-garden"); err != nil {
		t.Fatal(err)
	}
	e.save("garden", file("garden/index.html", "4"))
	if len(e.repos.pushes) != 4 {
		t.Fatal(e.repos.pushes)
	}
}

func TestAppSourceKeepsThePersonsCommits(t *testing.T) {
	e := newSourceEnv(t)
	e.publishApp("garden")
	e.save("garden", file("index.html", "1"))
	refs := e.repos.refs["garden-1001"]
	hers := knot.ID(strings.Repeat("a", 40))
	refs["refs/heads/main"] = hers
	e.save("garden", file("index.html", "2"))
	e.save("garden", file("index.html", "3"))
	e.pushed("garden-1001 main 1", "garden-1001 telegram 1", "garden-1001 telegram 1")
	if refs["refs/heads/main"] != hers {
		t.Fatal("main was overwritten")
	}
	// She merges by moving main to the agent's commit.
	refs["refs/heads/main"] = refs["refs/heads/telegram"]
	e.save("garden", file("index.html", "4"))
	if last := e.repos.pushes[3]; last != "garden-1001 main 1" {
		t.Fatal(last)
	}
	// She commits on the agent's branch too.
	refs["refs/heads/main"], refs["refs/heads/telegram"] = hers, hers
	e.save("garden", file("index.html", "5"))
	if last := e.repos.pushes[4]; last != "garden-1001 telegram 1" {
		t.Fatal(last)
	}
}

func TestAppSourceRefusesAndRetries(t *testing.T) {
	e := newSourceEnv(t)
	e.publishApp("garden")
	e.repos.exposed = true
	e.save("garden", file("index.html", "1"))
	e.pushed()
	e.repos.exposed = false
	e.sync()
	e.pushed() // waits
	e.clock = e.clock.Add(time.Hour)
	e.sync()
	e.pushed("garden-1001 main 1")

	// Not an archive: refused once, until the next version.
	e.clock = e.clock.Add(time.Minute)
	e.fake.PutObject("artifacts", inboxAgent+"/inbox/"+e.person+"/garden.tgz", []byte("nope"))
	e.sync()
	if f := e.srv.appSourceFailed; len(f) != 1 {
		t.Fatal(f)
	}
	e.save("garden", file("index.html", "2"))
	e.pushed("garden-1001 main 1", "garden-1001 main 1")
	if f := e.srv.appSourceFailed; len(f) != 0 {
		t.Fatal(f)
	}

	// A taken name: the next one.
	e.publishApp("shop")
	e.repos.refs["shop-1001"] = map[string]knot.ID{"refs/heads/main": "x"}
	e.save("shop", file("index.html", "1"))
	e.clock = e.clock.Add(time.Hour)
	e.sync()
	if last := e.repos.pushes[len(e.repos.pushes)-1]; last != "shop-1001-2 main 1" {
		t.Fatal(last)
	}

	// Other keys and people are left alone.
	n := len(e.repos.pushes)
	tgz := makeTarGz(t, file("index.html", "1"))
	for _, key := range []string{"inbox/p_0123456789abcdef/garden.tgz", "inbox/" + e.person + "/a/garden.tgz", "inbox/" + e.person + "/Garden.tgz", "garden.tgz"} {
		e.fake.PutObject("artifacts", inboxAgent+"/"+key, tgz)
	}
	e.sync()
	if len(e.repos.pushes) != n {
		t.Fatal(e.repos.pushes)
	}
}

func TestAppSourceArchives(t *testing.T) {
	link := tarEntry{name: "app/current", typ: tar.TypeSymlink, linkname: "/etc/passwd"}
	for name, c := range map[string]struct {
		entries []tarEntry
		files   int // 0: refused
	}{
		"plain":        {[]tarEntry{dir("app"), file("app/a", "1"), file("./app/b", "2")}, 2},
		"left out":     {[]tarEntry{file("app/a", "1"), file("app/node_modules/x/y", "1"), file("app/.git/config", "1"), file("app/.GIT/hooks/x", "1"), link}, 1},
		"only ignored": {[]tarEntry{file("app/.git/config", "1")}, 0},
		"outside":      {[]tarEntry{file("../a", "1")}, 0},
		"absolute":     {[]tarEntry{file("/a", "1")}, 0},
		"clash":        {[]tarEntry{file("a", "1"), file("a/b", "1")}, 0},
		"too big":      {[]tarEntry{file("a", strings.Repeat("x", 101))}, 0},
		"too many":     {[]tarEntry{file("a", ""), file("b", ""), file("c", ""), file("d", "")}, 0},
	} {
		lim := siteLimits{maxBytes: 100, maxFiles: 3, maxArchive: 1 << 20, maxTar: 1 << 20}
		s, err := readSource(strings.NewReader(string(makeTarGz(t, c.entries...))), lim)
		if (err != nil) != (c.files == 0) || (err == nil && s.Files() != c.files) {
			t.Errorf("%s: %v %v", name, s, err)
		}
	}
}

func TestGitCommand(t *testing.T) {
	e := newSourceEnv(t)
	git := func(text string) string { _, r := e.write(sara, text, 0); return r }
	bob := "did:plc:" + bobDID
	repo := "did:plc:garden-1001"

	if r := git("/git"); !strings.Contains(r, "Bluesky handle") {
		t.Fatal(r)
	}
	for text, want := range map[string]string{"/git nope": "not a Bluesky handle", "/git nobody.example.com": "no account", "/git rm -rf": "not a Bluesky handle"} {
		if r := git(text); !strings.Contains(r, want) {
			t.Fatal(text, r)
		}
	}
	if r := git("/git @" + bobHandle); !strings.Contains(r, "/git off") || !strings.Contains(r, bobHandle) {
		t.Fatal(r)
	}
	if r := git("/git"); !strings.Contains(r, "None is saved yet") {
		t.Fatal(r)
	}
	e.publishApp("garden")
	e.save("garden", file("index.html", "1"))
	if got := e.repos.people[repo]; !slices.Equal(got, []string{bob}) {
		t.Fatal(got)
	}
	if r := git("/git"); !strings.Contains(r, "ssh://git@knot.test:2222/did:plc:platform/garden-1001\n") || strings.Contains(r, "follows") {
		t.Fatal(r)
	}
	// Another account takes the place of the first.
	git("/git web.example.com")
	e.sync()
	if got := e.repos.people[repo]; !slices.Equal(got, []string{"did:web:web.example.com"}) {
		t.Fatal(got)
	}
	git("/git off")
	e.sync()
	if got := e.repos.people[repo]; len(got) != 0 {
		t.Fatal(got)
	}

	// The knot refuses for a while.
	e.repos.fail["add"] = errors.New("busy")
	git("/git " + bobHandle)
	e.sync()
	if r := git("/git"); !strings.Contains(r, "access follows") {
		t.Fatal(r)
	}
	delete(e.repos.fail, "add")
	e.clock = e.clock.Add(time.Hour)
	e.sync()
	if got := e.repos.people[repo]; !slices.Equal(got, []string{bob}) {
		t.Fatal(got)
	}

	// The owner removes her.
	e.must(204, e.do("DELETE", fmt.Sprintf("/v1/share-users/telegram:%d", sara), e.adminKey, nil))
	e.sync()
	if got := e.repos.people[repo]; len(got) != 0 {
		t.Fatal(got)
	}
	n := len(e.repos.pushes)
	e.save("garden", file("index.html", "2"))
	if len(e.repos.pushes) != n {
		t.Fatal("pushed for someone who was removed")
	}
}

func TestGitCommandOff(t *testing.T) {
	e := newSourceEnv(t)
	if _, r := e.write(sara, "/help", 0); !strings.Contains(r, "/git") || !slices.Contains(commandNames(e.bot), "git") {
		t.Fatal(r, e.bot.commands)
	}
	off := newInboxEnv(t)
	off.allow(sara, "Sara")
	if _, r := off.write(sara, "/help", 0); strings.Contains(r, "/git") || slices.Contains(commandNames(off.bot), "git") {
		t.Fatal(r, off.bot.commands)
	}
	if _, r := off.write(sara, "/git status does not work, why?", 0); r != "" {
		t.Fatal("not left to the agent:", r)
	}
	off.srv.RunAppSource(t.Context()) // returns
}

func commandNames(b *fakeBot) []string {
	var out []string
	for _, c := range b.commands {
		out = append(out, c.Command)
	}
	return out
}
