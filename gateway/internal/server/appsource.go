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
	CheckPrivate(ctx context.Context, name, did string) error
	Refs(ctx context.Context, name string) (map[string]knot.ID, error)
	Push(ctx context.Context, name string, s *knot.Snapshot, ref string, old, new knot.ID) error
	AddCollaborator(ctx context.Context, repo, account string) error
	RemoveCollaborator(ctx context.Context, repo, account string) error
}

type AppSourceConfig struct {
	// Repos is nil while the feature is off.
	Repos SourceRepos
	// SSHURL is where people reach the knot, such as ssh://git@knot.example.com:2222.
	SSHURL string
}

const (
	appSourceInterval = time.Minute
	appSourceTimeout  = 2 * time.Minute // for one app
	appSourceMaxRetry = time.Hour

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

func (s *Server) syncAppSources(ctx context.Context) {
	prefix := s.cfg.InboxIdentity + "/"
	objs, _, err := s.cfg.Artifacts.List(ctx, prefix+"inbox/", "")
	if err != nil {
		s.mStorageErrors.Inc("app_source_list")
		s.log.Error("app source: list saved apps", "err", err)
	}
	for _, o := range objs {
		if m := appSourceKey.FindStringSubmatch(strings.TrimPrefix(o.Key, prefix)); m != nil && ctx.Err() == nil {
			version := fmt.Sprintf("%d-%d", o.LastModified.UnixMilli(), o.Size)
			s.trySource(ctx, o.Key, version, func(ctx context.Context) (string, error) {
				return s.saveAppSource(ctx, o, m[1], m[2], version)
			})
		}
	}
	changes, err := s.st.AppSourceAccessChanges(ctx)
	if err != nil {
		s.log.Error("app source: list access changes", "err", err)
	}
	for _, c := range changes {
		if ctx.Err() == nil {
			s.trySource(ctx, "access "+c.Name, c.Want, func(ctx context.Context) (string, error) {
				return "access", s.changeSourceAccess(ctx, c)
			})
		}
	}
}

// trySource runs f unless the same version failed a short while ago.
func (s *Server) trySource(ctx context.Context, key, version string, f func(context.Context) (result string, err error)) {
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
		wait = min(2*failed.wait, appSourceMaxRetry)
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
			// next name.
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
	if err := repos.CheckPrivate(ctx, v.Name, v.Repo); err != nil {
		return "", err
	}

	result := "unchanged"
	if tree := snap.Tree(); string(tree) != v.Tree {
		head, branch, err := s.pushSource(ctx, v, snap, tree, o.LastModified)
		if err != nil {
			return "", err
		}
		v.Tree, v.Head = string(tree), string(head)
		result = "pushed"
		if branch != mainBranch {
			result = "pushed_branch"
		}
	}
	v.Saved = version
	return result, s.st.PutAppSource(context.WithoutCancel(ctx), v)
}

// pushSource commits tree on main, or on a branch of the agent's own if main
// has moved: the person's commits are never overwritten.
func (s *Server) pushSource(ctx context.Context, v store.AppSource, snap *knot.Snapshot, tree knot.ID, at time.Time) (head knot.ID, branch string, err error) {
	repos := s.cfg.AppSource.Repos
	refs, err := repos.Refs(ctx, v.Name)
	if err != nil {
		return "", "", err
	}
	verb := "Update "
	if v.Head == "" {
		verb = "Add "
	}
	commit := func(parent knot.ID) knot.ID {
		return snap.Commit(tree, parent, "Telegram agent <telegram@"+s.cfg.ShareWildcardDomain+">", verb+v.App, at)
	}
	last := knot.ID(v.Head)
	head = commit(last)
	switch refs[mainBranch] {
	case head:
		return head, mainBranch, nil // pushed by a run that could not note it
	case last:
		return head, mainBranch, repos.Push(ctx, v.Name, snap, mainBranch, last, head)
	}
	old := refs[agentBranch]
	if old == head {
		return head, agentBranch, nil
	}
	if old != "" && old != last {
		head = commit(old) // the person pushed here as well
	}
	return head, agentBranch, repos.Push(ctx, v.Name, snap, agentBranch, old, head)
}

func (s *Server) changeSourceAccess(ctx context.Context, c store.AppSourceAccessChange) error {
	repos := s.cfg.AppSource.Repos
	v := c.AppSource
	if v.Collaborator != "" {
		if err := repos.RemoveCollaborator(ctx, v.Repo, v.Collaborator); err != nil {
			return err
		}
		v.Collaborator = ""
		if err := s.st.PutAppSource(context.WithoutCancel(ctx), v); err != nil {
			return err
		}
	}
	if c.Want == "" {
		return nil
	}
	// Noted first: if the answer gets lost, the account is still removed later.
	v.Collaborator = c.Want
	if err := s.st.PutAppSource(ctx, v); err != nil {
		return err
	}
	if err := repos.AddCollaborator(ctx, v.Repo, c.Want); err != nil {
		v.Collaborator = ""
		return errors.Join(err, s.st.PutAppSource(context.WithoutCancel(ctx), v))
	}
	return nil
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
	did, err := s.accountOfHandle(ctx, arg)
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

// accountOfHandle asks this platform's own accounts first: Bluesky may not know
// a new one yet.
func (s *Server) accountOfHandle(ctx context.Context, handle string) (string, error) {
	u, err := s.st.PDSUser(ctx, handle)
	if err == nil && u.DID != "" {
		return u.DID, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if s.cfg.Bluesky == nil {
		return "", errors.New("no directory of handles")
	}
	ctx, cancel := context.WithTimeout(ctx, handleTimeout)
	defer cancel()
	return s.cfg.Bluesky.ResolveHandle(ctx, handle)
}

func (s *Server) gitStatus(ctx context.Context, p store.InboxPerson) (string, error) {
	did, handle, err := s.st.AppSourceAccess(ctx, p.ID)
	if errors.Is(err, store.ErrNotFound) {
		return "The source of your apps is saved in private Git repositories. " +
			"To open them, send /git and your Bluesky handle, such as /git alice.bsky.social.\n\n" +
			"No Bluesky account? Ask the bot's owner for an account.", nil
	}
	if err != nil {
		return "", err
	}
	list, err := s.st.AppSources(ctx, p.ID)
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
		if v.Collaborator != did {
			b.WriteString(" (access follows in a few minutes)")
		}
		fmt.Fprintf(&b, "\n%s/%s/%s\n\n", strings.TrimRight(s.cfg.AppSource.SSHURL, "/"), owner, v.Name)
	}
	return fmt.Sprintf("%s can open these with git clone:\n\n%s"+
		"The agent does not see what you push. After you push to main, its own changes go to the branch telegram, for you to merge.\n\n"+
		"To stop access: /git off", handle, b.String()), nil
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
