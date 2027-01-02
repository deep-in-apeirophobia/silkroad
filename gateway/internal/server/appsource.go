package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"agent-platform/gateway/internal/bluesky"
	"agent-platform/gateway/internal/knot"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/storage"
	"agent-platform/gateway/internal/store"
)

// The source of people's apps in Git (docs/app-source.md). The inbox agent
// saves each app's source as an artifact, inbox/<person>/<app>.tgz. This loop
// turns every new version into a commit in a private repository on the knot.

// SourceRepos is what the loop needs of the knot; *knot.Client implements it.
type SourceRepos interface {
	DID(ctx context.Context) (string, error)
	Create(ctx context.Context, name string) (did string, err error)
	CheckPrivate(ctx context.Context, name, did, person string) (shared bool, err error)
	Refs(ctx context.Context, name string) (map[string]knot.ID, error)
	Push(ctx context.Context, name string, s *knot.Snapshot, ref string, old, new knot.ID) error
	AddCollaborator(ctx context.Context, repo, account string) error
	RemoveCollaborator(ctx context.Context, repo, account string) error
}

type AppSourceConfig struct {
	// Repos is nil while the feature is off.
	Repos SourceRepos
	// ResolveHandle finds the DID of a handle, or bluesky.ErrNotFound.
	ResolveHandle func(ctx context.Context, handle string) (did string, err error)
	// SSHURL is where people reach the knot, such as ssh://git@knot.example.com:2222.
	SSHURL string
}

const (
	appSourceInterval = time.Minute
	appSourceTimeout  = 5 * time.Minute // for one app; making a repository may take most of it
	appSourceMaxRetry = time.Hour
	// Someone keeps access until their removal succeeds.
	appSourceRemovalRetry = 5 * time.Minute
	appSourceMaxNames     = 3

	mainBranch = "refs/heads/main"
	// agentBranch takes the agent's versions once the person has pushed.
	agentBranch = "refs/heads/telegram"
)

// The gateway has 192 MiB for everything and holds one app's files at a time.
var appSourceLimits = siteLimits{
	maxBytes:   16 << 20,
	maxFiles:   2000,
	maxArchive: 64 << 20,
	maxTar:     256 << 20, // installed packages are read past
}

var appSourceKey = regexp.MustCompile(`^inbox/(p_[0-9a-f]{16})/([a-z0-9-]+)\.tgz$`)

// appSourceFailure keeps a failed version from being tried every minute.
type appSourceFailure struct {
	version string
	wait    time.Duration
	until   time.Time
}

// RunAppSource keeps the repositories up to date until ctx ends.
func (s *Server) RunAppSource(ctx context.Context) {
	if s.cfg.AppSource.Repos == nil || s.cfg.Artifacts == nil || !s.inboxConfigured() {
		return
	}
	t := time.NewTicker(appSourceInterval)
	defer t.Stop()
	for {
		s.syncAppSources(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.appSourceWake:
		}
	}
}

// syncAppSources changes access before the first app and after each one: a save
// can take minutes, and someone may be waiting to be removed.
func (s *Server) syncAppSources(ctx context.Context) {
	s.syncSourceAccess(ctx)
	prefix := s.cfg.InboxIdentity + "/"
	objs, _, err := s.cfg.Artifacts.List(ctx, prefix+"inbox/", "")
	if err != nil {
		s.mStorageErrors.Inc("app_source_list")
		s.log.Error("app source: list saved apps", "err", err)
	}
	for _, o := range objs {
		if m := appSourceKey.FindStringSubmatch(strings.TrimPrefix(o.Key, prefix)); m != nil && ctx.Err() == nil {
			version := fmt.Sprintf("%d-%d", o.LastModified.UnixMilli(), o.Size)
			s.trySource(ctx, o.Key, version, appSourceMaxRetry, func(ctx context.Context) (string, error) {
				return s.saveAppSource(ctx, o, m[1], m[2], version)
			})
			s.syncSourceAccess(ctx)
		}
	}
}

func (s *Server) syncSourceAccess(ctx context.Context) {
	changes, err := s.st.AppSourceAccessChanges(ctx)
	if err != nil {
		s.log.Error("app source: list access changes", "err", err)
	}
	for _, c := range changes {
		if ctx.Err() == nil {
			maxRetry := appSourceMaxRetry
			if c.Collaborator != "" && c.Collaborator != c.Want {
				maxRetry = appSourceRemovalRetry
			}
			s.trySource(ctx, "access "+c.Name, c.Want, maxRetry, func(ctx context.Context) (string, error) {
				return "access", s.changeSourceAccess(ctx, c)
			})
		}
	}
}

// trySource runs f unless the same version failed a short while ago. The wait
// grows up to maxRetry.
func (s *Server) trySource(ctx context.Context, key, version string, maxRetry time.Duration, f func(context.Context) (result string, err error)) {
	failed, had := s.appSourceFailed[key]
	if had && failed.version == version && s.now().Before(failed.until) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, appSourceTimeout)
	defer cancel()
	result, err := f(ctx)
	if err == nil {
		delete(s.appSourceFailed, key)
		if result != "" {
			s.mAppSources.Inc(result)
		}
		return
	}
	if ctx.Err() != nil && errors.Is(context.Cause(ctx), context.Canceled) {
		return // the gateway stops
	}
	result = "error"
	wait := appSourceInterval
	if had && failed.version == version {
		wait = min(2*failed.wait, maxRetry)
	}
	var bad *archiveError
	switch {
	case errors.As(err, &bad), errors.Is(err, errTooLarge):
		result, wait = "refused", 24*time.Hour // until it is saved again
	case errors.Is(err, knot.ErrExposed):
		result, wait = "exposed", appSourceMaxRetry
	}
	s.appSourceFailed[key] = appSourceFailure{version, wait, s.now().Add(wait)}
	s.mAppSources.Inc(result)
	s.log.Error("app source: "+result, "what", key, "retry_in", wait, "err", err)
}

// saveAppSource commits one version of an app's source and says what it did,
// or "" if there was nothing to do.
func (s *Server) saveAppSource(ctx context.Context, o storage.Object, personID, app, version string) (string, error) {
	repos := s.cfg.AppSource.Repos
	v, err := s.st.GetAppSource(ctx, personID, app)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if v.Saved == version {
		return "", nil
	}
	p, perr := s.st.InboxPersonByID(ctx, personID)
	if errors.Is(perr, store.ErrNotFound) || (perr == nil && p.Status != store.PersonAllowed) {
		return "", nil
	} else if perr != nil {
		return "", perr
	}
	if v.Repo == "" {
		// The agent can save under any name, and a repository is registered in
		// public for good. So only an app that is published gets one.
		user, err := s.inboxUser(ctx, p)
		if errors.Is(err, store.ErrNotAllowed) {
			return "", nil
		} else if err != nil {
			return "", err
		}
		if _, err := s.st.ShareBySlug(ctx, app+"."+user.Label); errors.Is(err, store.ErrNotFound) {
			return "", nil
		} else if err != nil {
			return "", err
		}
		if v.Name == "" {
			v = store.AppSource{PersonID: personID, App: app, Attempt: 1, Name: app + "-" + user.Label, CreatedAt: s.now()}
		}
	}

	if o.Size > appSourceLimits.maxArchive {
		return "", errTooLarge
	}
	body, _, err := s.cfg.Artifacts.Get(ctx, o.Key)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	snap, err := readSource(body, appSourceLimits)
	body.Close()
	if err != nil {
		return "", err
	}

	if v.Repo == "" {
		did, err := repos.Create(ctx, v.Name)
		if errors.Is(err, knot.ErrExists) {
			// Made by a run that could not note it, and still empty or from
			// before this database was restored. Not ours to guess: take the
			// next name. Each one is public for good, so only a few.
			s.log.Error("app source: LEFTOVER repository on the knot, not in this database", "name", v.Name, "person", personID, "app", app)
			if v.Attempt >= appSourceMaxNames {
				return "", fmt.Errorf("%w; no more names are tried until %s is deleted on the knot", err, v.Name)
			}
			v.Attempt++
			user, _, _ := strings.Cut(strings.TrimPrefix(v.Name, app+"-"), "-")
			v.Name = fmt.Sprintf("%s-%s-%d", app, user, v.Attempt)
			if err := s.st.PutAppSource(ctx, v); err != nil {
				return "", err
			}
			return "", fmt.Errorf("%w; the next try is %s", err, v.Name)
		}
		if err != nil {
			return "", err
		}
		v.Repo = did
		// Not to lose the repository if the gateway is stopping.
		if err := s.st.PutAppSource(context.WithoutCancel(ctx), v); err != nil {
			return "", err
		}
		s.log.Info("app source: made a repository", "person", personID, "app", app, "name", v.Name, "repo", did)
	}
	// Each time: nobody would notice otherwise if this ever changed.
	shared, err := repos.CheckPrivate(ctx, v.Name, v.Repo, v.Collaborator)
	if exposed := errors.Is(err, knot.ErrExposed); err == nil || exposed {
		v.Readers = ""
		if exposed {
			v.Readers = store.SourceExposed
		} else if shared {
			v.Readers = store.SourceShared
		}
		err = errors.Join(err, s.st.PutAppSource(ctx, v)) // for /git
	}
	if err != nil {
		return "", err
	}
	result, err := s.pushSource(ctx, &v, snap, o.LastModified)
	if err != nil {
		return "", err
	}
	v.Saved = version
	return result, s.st.PutAppSource(context.WithoutCancel(ctx), v)
}

// pushSource commits the files on main, or on a branch of the agent's own if
// main has moved: the person's commits are never overwritten.
func (s *Server) pushSource(ctx context.Context, v *store.AppSource, snap *knot.Snapshot, at time.Time) (result string, err error) {
	repos := s.cfg.AppSource.Repos
	tree := string(snap.Tree())
	if tree == v.Tree && v.Pushing == "" {
		return "unchanged", nil
	}
	refs, err := repos.Refs(ctx, v.Name)
	if err != nil {
		return "", err
	}
	if p := knot.ID(v.Pushing); p != "" && (refs[mainBranch] == p || refs[agentBranch] == p) {
		// The last push landed, but its answer got lost.
		v.Head, v.Tree, v.Pushing, v.PushingTree = v.Pushing, v.PushingTree, "", ""
		if tree == v.Tree {
			return "unchanged", nil
		}
	}

	last := knot.ID(v.Head)
	branch, old, parent, result := mainBranch, last, last, "pushed"
	if refs[mainBranch] != last {
		branch, old, result = agentBranch, refs[agentBranch], "pushed_branch"
		if old != "" {
			parent = old // the person may have pushed here as well
		}
	}
	verb := "Update "
	if v.Head == "" {
		verb = "Add "
	}
	push := func(parent knot.ID) error {
		head := snap.Commit(knot.ID(tree), parent, "Telegram agent <telegram@"+s.cfg.ShareWildcardDomain+">", verb+v.App, at)
		v.Pushing, v.PushingTree = string(head), tree
		if err := s.st.PutAppSource(ctx, *v); err != nil {
			return err
		}
		if err := repos.Push(ctx, v.Name, snap, branch, old, head); err != nil {
			return err
		}
		v.Head, v.Tree, v.Pushing, v.PushingTree = string(head), tree, "", ""
		return nil
	}
	err = push(parent)
	if errors.Is(err, knot.ErrMissing) && old == "" {
		// No branch has the last commit, and the knot has dropped it, or was
		// restored from before it. main, if there is one, is at hand.
		err = push(refs[mainBranch])
	}
	return result, err
}

// changeSourceAccess notes each step before it asks the knot. If the answer
// gets lost, the account is still on record: added again while it is wanted,
// and removed when it is not. Both can be repeated.
func (s *Server) changeSourceAccess(ctx context.Context, c store.AppSourceAccessChange) error {
	repos := s.cfg.AppSource.Repos
	v := c.AppSource
	if v.Collaborator != "" && v.Collaborator != c.Want {
		v.Confirmed = false
		if err := s.st.PutAppSource(ctx, v); err != nil {
			return err
		}
		if err := repos.RemoveCollaborator(ctx, v.Repo, v.Collaborator); err != nil {
			return err
		}
		v.Collaborator = ""
		if v.Readers == store.SourceShared {
			v.Readers = "" // the knot drops what the account allowed
		}
		if err := s.st.PutAppSource(context.WithoutCancel(ctx), v); err != nil {
			return err
		}
	}
	if c.Want == "" {
		return nil
	}
	v.Collaborator, v.Confirmed = c.Want, false
	if err := s.st.PutAppSource(ctx, v); err != nil {
		return err
	}
	if err := repos.AddCollaborator(ctx, v.Repo, c.Want); err != nil {
		return err
	}
	v.Confirmed = true
	return s.st.PutAppSource(context.WithoutCancel(ctx), v)
}

// readSource reads a gzipped tar into a snapshot. Unlike a page (readSite), an
// app's folder may hold installed packages, links and a .git of its own; those
// are left out.
func readSource(body io.Reader, lim siteLimits) (*knot.Snapshot, error) {
	zr, err := gzip.NewReader(&capReader{r: body, n: lim.maxArchive})
	if err != nil {
		return nil, classifyBodyErr(err)
	}
	tr := tar.NewReader(&capReader{r: zr, n: lim.maxTar})
	snap := knot.NewSnapshot()
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil && !(errors.Is(err, tar.ErrInsecurePath) && hdr != nil) {
			return nil, classifyBodyErr(err)
		}
		path, err := cleanSitePath(hdr.Name)
		if err != nil {
			return nil, err
		}
		if (hdr.Typeflag != tar.TypeReg && hdr.Typeflag != '\x00') || path == "" || leftOut(path) {
			continue
		}
		total += hdr.Size
		if hdr.Size < 0 || total > lim.maxBytes {
			return nil, errTooLarge
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, classifyBodyErr(err)
		}
		if err := snap.Add(path, data, hdr.FileInfo().Mode()&0o100 != 0); err != nil {
			return nil, badArchive("%v", err)
		}
		if snap.Files() > lim.maxFiles {
			return nil, errTooLarge
		}
	}
	if snap.Files() == 0 {
		return nil, badArchive("archive contains no files")
	}
	return snap, nil
}

// leftOut reports whether a path is no source, or one that Git refuses to
// check out.
func leftOut(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		switch strings.ToLower(strings.TrimRight(seg, ". ")) {
		case ".git", "git~1", "node_modules", ".venv", "__pycache__":
			return true
		}
	}
	return false
}

// ---- /git ----

const appSourceUsage = "\n- /git - open the source of your apps with Git."

var appSourceCommand = provider.BotCommand{Command: "git", Description: "Open the source of your apps with Git"}

// telegramGit answers a person's /git.
func (s *Server) telegramGit(ctx context.Context, p store.InboxPerson, text string) (string, error) {
	_, arg := commandText(text)
	arg = strings.ToLower(strings.TrimPrefix(arg, "@"))
	switch {
	case arg == "":
		return s.gitStatus(ctx, p)
	case arg == "off":
		if err := s.st.SetAppSourceAccess(ctx, p.ID, "", "", s.now()); err != nil {
			return "", err
		}
		s.wakeAppSource()
		return "Within a few minutes, nobody can open your apps' source with Git any more. It is still saved.", nil
	case len(arg) > 253 || !blueskyHandle.MatchString(arg):
		return "That is not a Bluesky handle. Send /git and your handle, such as /git alice.bsky.social.", nil
	}
	rctx, cancel := context.WithTimeout(ctx, handleTimeout)
	defer cancel()
	did, err := s.cfg.AppSource.ResolveHandle(rctx, arg)
	if errors.Is(err, bluesky.ErrNotFound) {
		return "There is no account with the handle " + arg + ".", nil
	}
	if err != nil {
		s.log.Error("app source: look up a handle", "err", err)
		return "Could not look up that handle. Nothing was changed; try again later.", nil
	}
	if !pdsDID.MatchString(did) {
		return "That account cannot be used here.", nil
	}
	if err := s.st.SetAppSourceAccess(ctx, p.ID, did, arg, s.now()); err != nil {
		return "", err
	}
	s.wakeAppSource()
	return fmt.Sprintf("Within a few minutes, %s can read and change the source of all your apps, also later ones. "+
		"Is that not your account? Send /git off.\n\n"+
		"Git knows you by an SSH key. Sign in at https://tangled.org with that account and add your key in the settings. "+
		"Then send /git for the addresses.", arg), nil
}

func (s *Server) gitStatus(ctx context.Context, p store.InboxPerson) (string, error) {
	list, err := s.st.AppSources(ctx, p.ID)
	if err != nil {
		return "", err
	}
	warning := ""
	for _, v := range list {
		if v.Readers == store.SourceExposed {
			warning += "\n\nNew versions of " + v.App + " are not saved, because someone else could read its repository. Tell the bot's owner."
		}
	}
	did, handle, err := s.st.AppSourceAccess(ctx, p.ID)
	if errors.Is(err, store.ErrNotFound) {
		return "The source of your apps is saved in private Git repositories. " +
			"To open them, send /git and your Bluesky handle, such as /git alice.bsky.social.\n\n" +
			"No Bluesky account? Ask the bot's owner for an account." + warning, nil
	}
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return handle + " will have access to your apps' source. None is saved yet.", nil
	}
	actx, cancel := context.WithTimeout(ctx, handleTimeout)
	defer cancel()
	owner, err := s.cfg.AppSource.Repos.DID(actx)
	if err != nil {
		s.log.Error("app source: the account", "err", err)
		return "The Git server does not answer right now. Try again later.", nil
	}
	var b strings.Builder
	for _, v := range list {
		fmt.Fprintf(&b, "%s", v.App)
		if v.Collaborator != did || !v.Confirmed {
			b.WriteString(" (access follows in a few minutes)")
		}
		if v.Readers == store.SourceShared {
			b.WriteString(" (also open to a service that " + handle + " allowed in Tangled; /git off ends that too)")
		}
		fmt.Fprintf(&b, "\n%s/%s/%s\n\n", strings.TrimRight(s.cfg.AppSource.SSHURL, "/"), owner, v.Name)
	}
	return fmt.Sprintf("%s can open these with git clone:\n\n%s"+
		"The agent does not see what you push. After you push to main, its own changes go to the branch telegram, for you to merge.\n\n"+
		"To stop access: /git off%s", handle, b.String(), warning), nil
}

func (s *Server) wakeAppSource() {
	select {
	case s.appSourceWake <- struct{}{}:
	default:
	}
}

// inboxHelp is inboxUsage with what this gateway has on top.
func (s *Server) inboxHelp() string {
	if s.cfg.AppSource.Repos == nil {
		return inboxUsage
	}
	const last = "\n- /apps - your apps and links, with buttons to remove them."
	return strings.Replace(inboxUsage, last, last+appSourceUsage, 1)
}
