package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/github"
	"agent-platform/gateway/internal/kube"
	"agent-platform/gateway/internal/pgdb"
	"agent-platform/gateway/internal/service"
	"agent-platform/gateway/internal/servicerepo"
	"agent-platform/gateway/internal/store"
)

// Services (docs/deploy-api.md). Git holds which services exist and their
// spec; SQLite holds the owner, protection and repository; the cluster
// holds status, secrets and logs. All writes to one service name hold that
// name's lock, and the gateway runs as one replica.
//
// Ownership outlives a delete without purge: the volume, database and
// secrets are kept, so the name stays with its owner until an admin
// purges it. Otherwise another identity could deploy the same name and
// inherit them.

// ServicesConfig wires the service API. A nil Repo turns every service call
// into 400 storage_unavailable.
type ServicesConfig struct {
	Repo servicerepo.Repo
	// Receiver, if set, is poked after every change (AP_FLUX_RECEIVER_URL).
	Receiver Poker
	// Cluster is the Kubernetes API. Without it status is always pending,
	// and secrets, logs, and database: true are unavailable.
	Cluster kube.Cluster
	// Databases is the shared Postgres (AP_POSTGRES_ADMIN_URL).
	Databases pgdb.Manager
	// Commits checks protected images against GitHub (AP_GITHUB_TOKEN).
	Commits CommitChecker
	// ImageAllow is AP_IMAGE_ALLOW.
	ImageAllow []string
	// PublicDomains is AP_PUBLIC_DOMAINS: public hosts are one name under one
	// of them. Empty: no service can be public.
	PublicDomains []string
	// BaseURL is AP_SERVICES_BASE_URL; url is <BaseURL>/<name>/.
	BaseURL string
}

// Poker triggers a sync of the services repository.
type Poker interface {
	Poke(ctx context.Context) error
}

// CommitChecker reports whether a commit is on a repository's default
// branch (github.Client implements it).
type CommitChecker interface {
	CommitOnDefaultBranch(ctx context.Context, repo, commit string) (bool, string, error)
}

const (
	maxSecretBytes  = 64 << 10
	defaultLogTail  = 200
	maxLogTail      = 5000
	maxLogBytes     = 8 << 20
	maxLogSince     = 30 * 24 * time.Hour
	kubeTimeout     = 15 * time.Second
	fluxPokeTimeout = 10 * time.Second
)

type serviceView struct {
	Name        string       `json:"name"`
	Owner       string       `json:"owner"`
	Protected   bool         `json:"protected"`
	Public      bool         `json:"public"`
	Spec        service.Spec `json:"spec"`
	URL         string       `json:"url"`
	PublicURL   string       `json:"public_url,omitempty"`
	InternalURL string       `json:"internal_url"`
	Status      string       `json:"status"`
	Message     string       `json:"message"`
	UpdatedAt   string       `json:"updated_at"`
}

func (s *Server) serviceJSON(name string, rec *store.Service, spec service.Spec, status, message string) serviceView {
	v := serviceView{
		Name:        name,
		Spec:        spec,
		InternalURL: fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", name, service.Namespace, spec.Port),
		Status:      status,
		Message:     message,
	}
	if s.svc.BaseURL != "" {
		v.URL = strings.TrimRight(s.svc.BaseURL, "/") + "/" + name + "/"
	}
	if spec.PublicHost != "" {
		v.Public = true
		v.PublicURL = "https://" + spec.PublicHost + "/"
	}
	if rec != nil {
		v.Owner = rec.Owner
		v.Protected = rec.Protected
		v.UpdatedAt = rfc3339(rec.UpdatedAt)
	}
	return v
}

func (s *Server) servicesReady(w http.ResponseWriter) bool {
	if s.svc.Repo == nil {
		writeError(w, http.StatusBadRequest, "storage_unavailable",
			"the services repository is not configured on this gateway (AP_SERVICES_REPO), so services are unavailable", "")
		return false
	}
	return true
}

func (s *Server) clusterReady(w http.ResponseWriter, what string) bool {
	if s.svc.Cluster == nil {
		writeError(w, http.StatusBadRequest, "storage_unavailable",
			what+" needs the Kubernetes API, which this gateway cannot reach (it is not running in the cluster)", "")
		return false
	}
	return true
}

// serviceName validates the {name} path value.
func serviceName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("name")
	if !service.ValidName(name) {
		writeError(w, http.StatusBadRequest, "invalid_request", service.NameRule, "")
		return "", false
	}
	return name, true
}

func (s *Server) repoError(w http.ResponseWriter, op string, err error) {
	s.mRepoErrors.Inc(op)
	s.log.Error("services repository", "op", op, "err", err)
	writeError(w, http.StatusServiceUnavailable, "unavailable", "the services repository is unavailable; retry later", "")
}

func (s *Server) kubeError(w http.ResponseWriter, op string, err error) {
	s.mKubeErrors.Inc(op)
	s.log.Error("kubernetes", "op", op, "err", err)
	writeError(w, http.StatusServiceUnavailable, "unavailable", "the Kubernetes API is unavailable; retry later", "")
}

func kubeCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), kubeTimeout)
}

// loadRecord returns the service's record, or nil if there is none.
func (s *Server) loadRecord(ctx context.Context, name string) (*store.Service, error) {
	rec, err := s.st.GetService(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// mayRead: the owner, admin and viewer.
func mayRead(id auth.Identity, rec *store.Service) bool {
	return id.CanReadAll() || (rec != nil && rec.Owner == id.Name)
}

// mayWrite: the owner and admin.
func mayWrite(id auth.Identity, rec *store.Service) bool {
	return id.IsAdmin() || (rec != nil && rec.Owner == id.Name)
}

// refuse answers a caller who may not act on name: 404 if it has no
// record (nothing to reveal), 403 if another identity owns it.
func refuse(w http.ResponseWriter, name string, rec *store.Service) {
	if rec == nil {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no service %q", name), "")
		return
	}
	writeError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("service %q belongs to another identity", name), "")
}

// readRelease reads and parses services/<name>.yaml. found is false when
// the file is absent.
func (s *Server) readRelease(ctx context.Context, name string) (spec service.Spec, file servicerepo.File, found bool, err error) {
	file, err = s.svc.Repo.Get(ctx, name)
	if errors.Is(err, servicerepo.ErrNotFound) {
		return spec, file, false, nil
	}
	if err != nil {
		return spec, file, false, err
	}
	spec, err = service.ParseRelease(name, file.Content)
	if err != nil {
		return spec, file, true, fmt.Errorf("services/%s.yaml: %w", name, err)
	}
	return spec, file, true, nil
}

// ---- status ----

// observe derives status from the cluster. events, if non-nil, are the
// namespace's events already fetched (for listings).
func (s *Server) observe(ctx context.Context, name string, spec service.Spec, events []kube.Event) (string, string) {
	c := s.svc.Cluster
	if c == nil {
		return service.StatusPending, "cluster status is not available on this gateway"
	}
	ctx, cancel := kubeCtx(ctx)
	defer cancel()
	fail := func(op string, err error) (string, string) {
		s.mKubeErrors.Inc(op)
		s.log.Warn("read service status", "service", name, "op", op, "err", err)
		return service.StatusPending, "cannot read the cluster right now; retry"
	}
	var o service.Observed
	var err error
	if o.Release, err = c.HelmRelease(ctx, name); err != nil {
		return fail("get_helmrelease", err)
	}
	if o.Deployment, err = c.Deployment(ctx, name); err != nil {
		return fail("get_deployment", err)
	}
	if o.Deployment != nil && len(o.Deployment.Selector) > 0 {
		if o.Pods, err = c.Pods(ctx, o.Deployment.Selector); err != nil {
			return fail("list_pods", err)
		}
	}
	if events == nil {
		if events, err = c.Events(ctx); err != nil {
			return fail("list_events", err)
		}
	}
	o.Events = events
	return service.Derive(name, spec, o)
}

// ---- handlers ----

func (s *Server) handleListServices(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	ctx := r.Context()
	id := identityFrom(ctx)
	files, err := s.svc.Repo.List(ctx)
	if err != nil {
		s.repoError(w, "list", err)
		return
	}
	recs, err := s.st.ListServices(ctx)
	if err != nil {
		s.internalError(w, "list services", err)
		return
	}
	byName := map[string]*store.Service{}
	for i := range recs {
		byName[recs[i].Name] = &recs[i]
	}
	var events []kube.Event
	if s.svc.Cluster != nil && len(files) > 0 {
		kctx, cancel := kubeCtx(ctx)
		events, err = s.svc.Cluster.Events(kctx)
		cancel()
		if err != nil {
			s.mKubeErrors.Inc("list_events")
			s.log.Warn("list events", "err", err)
			events = []kube.Event{}
		}
	}
	views := make([]serviceView, 0, len(files))
	for _, f := range files {
		rec := byName[f.Name]
		if !service.ValidName(f.Name) || !mayRead(id, rec) {
			continue
		}
		spec, err := service.ParseRelease(f.Name, f.Content)
		if err != nil {
			s.log.Warn("skipping unreadable release file", "service", f.Name, "err", err)
			continue
		}
		st, msg := s.observe(ctx, f.Name, spec, events)
		views = append(views, s.serviceJSON(f.Name, rec, spec, st, msg))
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": views})
}

func (s *Server) handleGetService(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	rec, err := s.loadRecord(ctx, name)
	if err != nil {
		s.internalError(w, "get service", err)
		return
	}
	if !mayRead(identityFrom(ctx), rec) {
		refuse(w, name, rec)
		return
	}
	spec, _, found, err := s.readRelease(ctx, name)
	if err != nil {
		s.repoError(w, "get", err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no service %q", name), "")
		return
	}
	st, msg := s.observe(ctx, name, spec, nil)
	writeJSON(w, http.StatusOK, s.serviceJSON(name, rec, spec, st, msg))
}

func (s *Server) handlePutService(w http.ResponseWriter, r *http.Request) {
	result := "invalid"
	defer func() { s.mDeploys.Inc(result) }()
	if !s.servicesReady(w) {
		result = "unavailable"
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	id := identityFrom(ctx)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "cannot read the request body", "")
		return
	}
	spec, err := service.DecodeSpec(body)
	if err == nil {
		spec = spec.Normalize()
		err = spec.Validate(s.svc.ImageAllow)
	}
	var ve *service.ValidationError
	if errors.As(err, &ve) {
		if ve.Forbidden {
			result = "forbidden"
			writeError(w, http.StatusForbidden, "forbidden", ve.Msg, "")
		} else {
			writeError(w, http.StatusBadRequest, "invalid_request", ve.Msg, "")
		}
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), "")
		return
	}

	unlock := s.serviceLocks.lock(name)
	defer unlock()
	// The work below continues if the client goes away, so a half-done
	// deploy does not leave a database without its URL.
	ctx = context.WithoutCancel(ctx)

	rec, err := s.loadRecord(ctx, name)
	if err != nil {
		result = "error"
		s.internalError(w, "get service", err)
		return
	}
	if rec != nil && !mayWrite(id, rec) {
		result = "forbidden"
		writeError(w, http.StatusForbidden, "forbidden",
			fmt.Sprintf("service %q belongs to %s; choose another name", name, rec.Owner), "")
		return
	}
	if rec == nil && !id.IsAdmin() {
		// A release file nobody owns (added by hand) is the admin's.
		_, err := s.svc.Repo.Get(ctx, name)
		if err == nil {
			result = "forbidden"
			writeError(w, http.StatusForbidden, "forbidden",
				fmt.Sprintf("service %q exists without an owner on record; only the admin may deploy it", name), "")
			return
		}
		if !errors.Is(err, servicerepo.ErrNotFound) {
			result = "unavailable"
			s.repoError(w, "get", err)
			return
		}
	}
	if rec != nil && rec.Protected {
		if e := s.checkProtected(ctx, name, rec, spec); e != nil {
			result = "protected"
			if e.status != http.StatusForbidden {
				result = "unavailable"
			}
			writeError(w, e.status, e.code, e.msg, "")
			return
		}
	}

	if spec.PublicHost != "" {
		if err := service.CheckPublicHost(spec.PublicHost, s.svc.PublicDomains); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), "")
			return
		}
		approved, err := s.st.GetServiceHost(ctx, name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			result = "error"
			s.internalError(w, "get service host", err)
			return
		}
		if err != nil || approved.Host != spec.PublicHost {
			result = "grant_required"
			s.exposeRequired(w, r, id, name, spec)
			return
		}
		if e := s.checkPublicImage(ctx, name, approved.Repo, spec); e != nil {
			result = "protected"
			if e.status != http.StatusForbidden {
				result = "unavailable"
			}
			writeError(w, e.status, e.code, e.msg, "")
			return
		}
	}

	// Secrets and DATABASE_URL live in the cluster.
	var keys []string
	if len(spec.Secrets) > 0 || spec.Database {
		if !s.clusterReady(w, "secrets and database: true") {
			result = "unavailable"
			return
		}
		kctx, cancel := kubeCtx(ctx)
		keys, err = s.svc.Cluster.SecretKeys(kctx, name)
		cancel()
		if err != nil {
			result = "unavailable"
			s.kubeError(w, "get_secret", err)
			return
		}
	}
	if missing := missingSecrets(spec.Secrets, keys); len(missing) > 0 {
		result = "grant_required"
		s.secretRequired(w, r, id, name, missing)
		return
	}
	if spec.Database {
		if s.svc.Databases == nil {
			result = "unavailable"
			writeError(w, http.StatusBadRequest, "storage_unavailable",
				"database: true needs the shared Postgres, which is not configured on this gateway (AP_POSTGRES_ADMIN_URL)", "")
			return
		}
		if err := s.ensureDatabase(ctx, name, contains(keys, service.DatabaseURLKey)); err != nil {
			result = "unavailable"
			s.log.Error("ensure database", "service", name, "err", err)
			writeError(w, http.StatusServiceUnavailable, "unavailable", "could not create the service's database; retry later", "")
			return
		}
	}

	created := false
	if rec == nil {
		err := s.st.CreateService(ctx, name, id.Name, s.now())
		if err != nil {
			result = "error"
			s.internalError(w, "create service", err)
			return
		}
		created = true
		rec, err = s.loadRecord(ctx, name)
		if err != nil || rec == nil {
			result = "error"
			s.internalError(w, "get service", err)
			return
		}
	}
	content, err := service.RenderRelease(name, spec)
	if err != nil {
		result = "error"
		s.internalError(w, "render release", err)
		return
	}
	verb := "update"
	if created {
		verb = "create"
	}
	if err := s.writeRelease(ctx, name, content, fmt.Sprintf("%s service %s (by %s)", verb, name, id.Name)); err != nil {
		// Release the name only when the file is known to be absent. If the
		// write landed but its response was lost, the owner must be kept.
		if _, gerr := s.svc.Repo.Get(ctx, name); created && errors.Is(gerr, servicerepo.ErrNotFound) {
			if derr := s.st.DeleteService(ctx, name); derr != nil {
				s.log.Error("release name after failed deploy", "service", name, "err", derr)
			}
		}
		result = "unavailable"
		s.repoError(w, "put", err)
		return
	}
	now := s.now()
	if err := s.st.TouchService(ctx, name, now); err != nil {
		s.log.Error("touch service", "service", name, "err", err)
	}
	rec.UpdatedAt = now
	s.pokeFlux()
	result = "ok"
	s.log.Info("service deployed", "service", name, "by", id.Name, "image", spec.Image, "created", created)
	writeJSON(w, http.StatusAccepted, s.serviceJSON(name, rec, spec, service.StatusPending, "waiting for Flux to apply the release"))
}

// writeRelease creates or replaces services/<name>.yaml, retrying once if
// the file changed between read and write.
func (s *Server) writeRelease(ctx context.Context, name string, content []byte, msg string) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		var cur servicerepo.File
		cur, err = s.svc.Repo.Get(ctx, name)
		if err != nil && !errors.Is(err, servicerepo.ErrNotFound) {
			return err
		}
		err = s.svc.Repo.Put(ctx, name, content, cur.Version, msg)
		if !errors.Is(err, servicerepo.ErrConflict) {
			return err
		}
	}
	return err
}

func missingSecrets(want, have []string) []string {
	var out []string
	for _, k := range want {
		if !contains(have, k) {
			out = append(out, k)
		}
	}
	return out
}

// secretRequired answers 403 grant_required for secrets the owner has not
// set, with the command for the first and a notice to the owner.
func (s *Server) secretRequired(w http.ResponseWriter, r *http.Request, id auth.Identity, name string, missing []string) {
	cmd := service.SecretCommand(name, missing[0])
	notified := s.notifyOwner(r.Context(), id.Name, cmd,
		fmt.Sprintf("Secret requested by %s", id.Name),
		fmt.Sprintf("%s wants to deploy service %q with secret(s) %s, which are not set. Only you can set secrets.\n\n"+
			"To set %s, run:\n\n%s", id.Name, name, strings.Join(missing, ", "), missing[0], cmd))
	s.mGrantRequired.Inc()
	msg := fmt.Sprintf("secret(s) %s are not set for service %q; only the owner can set them. Ask the owner to run the owner_command",
		strings.Join(missing, ", "), name)
	if len(missing) > 1 {
		msg += " (once per secret)"
	}
	if notified {
		msg += "; the owner has been notified."
	} else {
		msg += "; the gateway could not notify the owner, so pass the command on yourself."
	}
	writeOwnerCommandError(w, http.StatusForbidden, "grant_required", msg, cmd, notified)
}

// ensureDatabase creates the service's role and database if needed and
// stores DATABASE_URL in its Secret. haveURL says the Secret already holds
// one; otherwise the role gets a new password.
func (s *Server) ensureDatabase(ctx context.Context, name string, haveURL bool) error {
	db := service.DatabaseName(name)
	url, err := s.svc.Databases.Ensure(ctx, db, !haveURL)
	if err != nil {
		s.mDatabaseOps.Inc("ensure", "error")
		return err
	}
	if url != "" {
		kctx, cancel := kubeCtx(ctx)
		err = s.svc.Cluster.SetSecretKey(kctx, name, service.DatabaseURLKey, []byte(url))
		cancel()
		if err != nil {
			s.mDatabaseOps.Inc("ensure", "error")
			s.mKubeErrors.Inc("set_secret")
			return fmt.Errorf("store %s: %w", service.DatabaseURLKey, err)
		}
		s.mDatabaseOps.Inc("ensure", "created")
		s.log.Info("service database ready", "service", name, "database", db)
		return nil
	}
	s.mDatabaseOps.Inc("ensure", "exists")
	return nil
}

// checkProtected applies the protected-service rule: the image tag is a
// full commit SHA reachable from the default branch of the service's repo.
func (s *Server) checkProtected(ctx context.Context, name string, rec *store.Service, spec service.Spec) *httpErr {
	refuse := func(format string, args ...any) *httpErr {
		s.mCommitChecks.Inc("refused")
		return &httpErr{status: http.StatusForbidden, code: "protected",
			msg: fmt.Sprintf("service %q is protected: ", name) + fmt.Sprintf(format, args...)}
	}
	if rec.Repo == "" {
		return refuse("it has no repository on record; the owner sets one with `ap service repo %s <owner/name>`", name)
	}
	sha, ok := service.CommitTag(spec.Image)
	if !ok {
		return refuse("the image tag must be the full 40-character commit SHA of a default-branch commit of %s", rec.Repo)
	}
	if s.svc.Commits == nil {
		return refuse("the gateway cannot check commits on GitHub")
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	onDefault, branch, err := s.svc.Commits.CommitOnDefaultBranch(cctx, rec.Repo, sha)
	if errors.Is(err, github.ErrNotFound) {
		return refuse("GitHub does not know commit %s in %s", sha, rec.Repo)
	}
	if err != nil {
		s.mCommitChecks.Inc("error")
		s.log.Error("commit check", "service", name, "repo", rec.Repo, "err", err)
		return &httpErr{status: http.StatusServiceUnavailable, code: "unavailable", msg: "cannot check the commit on GitHub right now; retry later"}
	}
	if !onDefault {
		return refuse("commit %s is not on the default branch (%s) of %s", sha, branch, rec.Repo)
	}
	s.mCommitChecks.Inc("on_default_branch")
	return nil
}

// pokeFlux tells Flux to sync now. It runs in the background: a slow or
// failing receiver only delays the sync to Flux's interval.
func (s *Server) pokeFlux() {
	if s.svc.Receiver == nil {
		return
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), fluxPokeTimeout)
		defer cancel()
		if err := s.svc.Receiver.Poke(ctx); err != nil {
			s.mFluxPokes.Inc("error")
			s.log.Warn("flux receiver poke failed; Flux will sync on its interval", "err", err)
			return
		}
		s.mFluxPokes.Inc("ok")
	}()
}

// WaitBackground waits for background work such as Flux pokes; for tests
// and shutdown.
func (s *Server) WaitBackground() { s.bg.Wait() }

func (s *Server) handleDeleteService(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	id := identityFrom(ctx)
	var purge bool
	switch v := r.URL.Query().Get("purge"); v {
	case "", "false":
	case "true":
		purge = true
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "purge must be true or false", "")
		return
	}
	if purge && !id.IsAdmin() {
		writeError(w, http.StatusForbidden, "forbidden",
			"only the owner's admin key may purge a service's volume, database and secrets", "")
		return
	}

	unlock := s.serviceLocks.lock(name)
	defer unlock()
	ctx = context.WithoutCancel(ctx)

	rec, err := s.loadRecord(ctx, name)
	if err != nil {
		s.internalError(w, "get service", err)
		return
	}
	if !mayWrite(id, rec) {
		refuse(w, name, rec)
		return
	}
	file, err := s.svc.Repo.Get(ctx, name)
	found := err == nil
	if err != nil && !errors.Is(err, servicerepo.ErrNotFound) {
		s.repoError(w, "get", err)
		return
	}
	if !found && !purge {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no service %q", name), "")
		return
	}
	if found {
		err := s.svc.Repo.Delete(ctx, name, file.Version, fmt.Sprintf("delete service %s (by %s)", name, id.Name))
		if errors.Is(err, servicerepo.ErrConflict) {
			if file, err = s.svc.Repo.Get(ctx, name); err == nil {
				err = s.svc.Repo.Delete(ctx, name, file.Version, fmt.Sprintf("delete service %s (by %s)", name, id.Name))
			}
		}
		if err != nil && !errors.Is(err, servicerepo.ErrNotFound) {
			s.repoError(w, "delete", err)
			return
		}
		s.pokeFlux()
	}
	if purge {
		if err := s.purge(ctx, name); err != nil {
			s.log.Error("purge service", "service", name, "err", err)
			writeError(w, http.StatusServiceUnavailable, "unavailable",
				"the release is removed but purging its data failed; retry the purge later", "")
			return
		}
	}
	s.mServiceDeletes.Inc(strconv.FormatBool(purge))
	s.log.Info("service deleted", "service", name, "by", id.Name, "purge", purge, "had_release", found)
	w.WriteHeader(http.StatusNoContent)
}

// purge drops the service's database, Secret and volume, then forgets its
// owner. Each step is idempotent, so a failed purge can be retried.
func (s *Server) purge(ctx context.Context, name string) error {
	if s.svc.Databases != nil {
		if err := s.svc.Databases.Drop(ctx, service.DatabaseName(name)); err != nil {
			s.mDatabaseOps.Inc("drop", "error")
			return err
		}
		s.mDatabaseOps.Inc("drop", "ok")
	} else {
		s.log.Warn("purge: no Postgres configured; any database of the service is left in place", "service", name)
	}
	if c := s.svc.Cluster; c != nil {
		kctx, cancel := kubeCtx(ctx)
		defer cancel()
		if err := c.DeleteSecret(kctx, name); err != nil {
			s.mKubeErrors.Inc("delete_secret")
			return err
		}
		if err := c.DeleteVolumeClaim(kctx, name); err != nil {
			s.mKubeErrors.Inc("delete_pvc")
			return err
		}
	} else {
		s.log.Warn("purge: no Kubernetes API; the service's Secret and volume are left in place", "service", name)
	}
	if err := s.st.DeleteServiceHost(ctx, name); err != nil {
		return err
	}
	return s.st.DeleteService(ctx, name)
}

func (s *Server) handleServiceLogs(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	opts := kube.LogOptions{TailLines: defaultLogTail, LimitBytes: maxLogBytes}
	if v := q.Get("tail"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxLogTail {
			writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("tail must be from 1 to %d", maxLogTail), "")
			return
		}
		opts.TailLines = n
	}
	if v := q.Get("since"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > maxLogSince {
			writeError(w, http.StatusBadRequest, "invalid_request", "since must be a positive duration such as 10m or 2h, at most 720h", "")
			return
		}
		opts.SinceSeconds = int64((d + time.Second - 1) / time.Second)
	}
	switch q.Get("previous") {
	case "", "false":
	case "true":
		opts.Previous = true
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "previous must be true or false", "")
		return
	}
	ctx := r.Context()
	rec, err := s.loadRecord(ctx, name)
	if err != nil {
		s.internalError(w, "get service", err)
		return
	}
	if !mayRead(identityFrom(ctx), rec) {
		refuse(w, name, rec)
		return
	}
	if !s.clusterReady(w, "logs") {
		return
	}
	spec, _, found, err := s.readRelease(ctx, name)
	if err != nil {
		s.repoError(w, "get", err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no service %q", name), "")
		return
	}
	kctx, cancel := kubeCtx(ctx)
	defer cancel()
	c := s.svc.Cluster
	dep, err := c.Deployment(kctx, name)
	if err != nil {
		s.kubeError(w, "get_deployment", err)
		return
	}
	if dep == nil || len(dep.Selector) == 0 {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("service %q has no pods yet", name), "")
		return
	}
	pods, err := c.Pods(kctx, dep.Selector)
	if err != nil {
		s.kubeError(w, "list_pods", err)
		return
	}
	pod, container, ok := currentPod(pods, spec.Image)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("service %q has no pods", name), "")
		return
	}
	opts.Container = container
	rc, err := c.PodLogs(kctx, pod, opts)
	var ae *kube.APIError
	switch {
	case errors.Is(err, kube.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "no log for the current pod", "")
		return
	case errors.As(err, &ae) && ae.Code == http.StatusBadRequest:
		// e.g. "previous terminated container not found"
		writeError(w, http.StatusBadRequest, "invalid_request", ae.Message, "")
		return
	case err != nil:
		s.kubeError(w, "pod_logs", err)
		return
	}
	defer rc.Close()
	// Logs are the service's own output: untrusted text.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	io.Copy(w, io.LimitReader(rc, maxLogBytes))
}

// currentPod picks the newest live pod, preferring one running image, and
// the container to read: the one running image, else the first.
func currentPod(pods []kube.Pod, image string) (string, string, bool) {
	var live []kube.Pod
	for _, p := range pods {
		if !p.Deleting {
			live = append(live, p)
		}
	}
	if len(live) == 0 {
		return "", "", false
	}
	sort.SliceStable(live, func(i, j int) bool {
		ri, rj := contains(live[i].Images, image), contains(live[j].Images, image)
		if ri != rj {
			return ri
		}
		return live[i].Created.After(live[j].Created)
	})
	p := live[0]
	container := ""
	for _, c := range p.Containers {
		if c.Image == image {
			container = c.Name
			break
		}
	}
	if container == "" && len(p.Containers) > 0 {
		container = p.Containers[0].Name
	}
	return p.Name, container, true
}

// ---- protection and repository (admin only) ----

func (s *Server) handleProtect(w http.ResponseWriter, r *http.Request)   { s.setProtected(w, r, true) }
func (s *Server) handleUnprotect(w http.ResponseWriter, r *http.Request) { s.setProtected(w, r, false) }

func (s *Server) setProtected(w http.ResponseWriter, r *http.Request, protected bool) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	unlock := s.serviceLocks.lock(name)
	defer unlock()
	if protected {
		// The image already deployed must qualify, or the service would be
		// marked protected while running something the rule refuses. With
		// no release there is nothing running; the next deploy is checked.
		cur, err := s.loadRecord(ctx, name)
		if err != nil {
			s.internalError(w, "get service", err)
			return
		}
		if cur != nil {
			spec, _, found, err := s.readRelease(ctx, name)
			if err != nil {
				s.repoError(w, "get", err)
				return
			}
			if found {
				if e := s.checkProtected(ctx, name, cur, spec); e != nil {
					writeError(w, e.status, e.code, e.msg, "")
					return
				}
			}
		}
	}
	err := s.st.SetServiceProtected(ctx, name, protected)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no service %q; deploy it first", name), "")
		return
	}
	if err != nil {
		s.internalError(w, "set protected", err)
		return
	}
	s.log.Info("service protection changed", "service", name, "protected", protected, "by", identityFrom(ctx).Name)
	rec, err := s.loadRecord(ctx, name)
	if err != nil || rec == nil {
		s.internalError(w, "get service", err)
		return
	}
	spec, _, found, err := s.readRelease(ctx, name)
	if err != nil || !found {
		// Recorded but not deployed (deleted without purge): answer with
		// what is known.
		writeJSON(w, http.StatusOK, s.serviceJSON(name, rec, service.Spec{}.Normalize(), service.StatusPending, "the service has no release"))
		return
	}
	st, msg := s.observe(ctx, name, spec, nil)
	writeJSON(w, http.StatusOK, s.serviceJSON(name, rec, spec, st, msg))
}

func (s *Server) handleSetServiceRepo(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	var req struct {
		Repo string `json:"repo"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !service.ValidRepo(req.Repo) {
		writeError(w, http.StatusBadRequest, "invalid_request", "repo must be a GitHub repository as owner/name", "")
		return
	}
	unlock := s.serviceLocks.lock(name)
	defer unlock()
	ctx := r.Context()
	cur, err := s.loadRecord(ctx, name)
	if err != nil {
		s.internalError(w, "get service", err)
		return
	}
	// A protected service must keep running an image the rule accepts; check
	// the current release against the proposed repository before recording it.
	// With no release nothing runs, and the next deploy is checked.
	if cur != nil && cur.Protected {
		spec, _, found, err := s.readRelease(ctx, name)
		if err != nil {
			s.repoError(w, "get", err)
			return
		}
		if found {
			probe := *cur
			probe.Repo = req.Repo
			if e := s.checkProtected(ctx, name, &probe, spec); e != nil {
				writeError(w, e.status, e.code, e.msg, "")
				return
			}
		}
	}
	err = s.st.SetServiceRepo(ctx, name, req.Repo)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no service %q; deploy it first", name), "")
		return
	}
	if err != nil {
		s.internalError(w, "set repo", err)
		return
	}
	s.log.Info("service repository set", "service", name, "repo", req.Repo, "by", identityFrom(ctx).Name)
	writeJSON(w, http.StatusOK, map[string]string{"name": name, "repo": req.Repo})
}

// ---- secrets ----

// secretKey validates the {key} path value. DATABASE_URL belongs to the
// gateway.
func secretKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.PathValue("key")
	if !service.ValidKey(key) {
		writeError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("secret name must match ^[A-Z][A-Z0-9_]*$ and be at most %d bytes", service.MaxKeyBytes), "")
		return "", false
	}
	if key == service.DatabaseURLKey {
		writeError(w, http.StatusBadRequest, "invalid_request",
			service.DatabaseURLKey+" is managed by the gateway for database: true; it cannot be set or removed as a secret", "")
		return "", false
	}
	return key, true
}

func (s *Server) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	rec, err := s.loadRecord(ctx, name)
	if err != nil {
		s.internalError(w, "get service", err)
		return
	}
	if !mayRead(identityFrom(ctx), rec) {
		refuse(w, name, rec)
		return
	}
	if !s.clusterReady(w, "secrets") {
		return
	}
	kctx, cancel := kubeCtx(ctx)
	defer cancel()
	keys, err := s.svc.Cluster.SecretKeys(kctx, name)
	if err != nil {
		s.kubeError(w, "get_secret", err)
		return
	}
	if keys == nil {
		keys = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"secrets": keys})
}

func (s *Server) handleSetSecret(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	key, ok := secretKey(w, r)
	if !ok {
		return
	}
	if !s.clusterReady(w, "secrets") {
		return
	}
	if r.ContentLength > maxSecretBytes {
		writeTooLarge(w, fmt.Sprintf("a secret is at most %d bytes", maxSecretBytes))
		return
	}
	value, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSecretBytes))
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		writeTooLarge(w, fmt.Sprintf("a secret is at most %d bytes", maxSecretBytes))
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "cannot read the request body", "")
		return
	}
	unlock := s.serviceLocks.lock(name)
	defer unlock()
	kctx, cancel := kubeCtx(r.Context())
	defer cancel()
	if err := s.svc.Cluster.SetSecretKey(kctx, name, key, value); err != nil {
		s.kubeError(w, "set_secret", scrubErr(err, value))
		return
	}
	s.mSecretChanges.Inc("set")
	s.log.Info("service secret set", "service", name, "key", key, "by", identityFrom(r.Context()).Name)
	s.restartAfterSecretChange(kctx, name)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteSecret(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	key, ok := secretKey(w, r)
	if !ok {
		return
	}
	if !s.clusterReady(w, "secrets") {
		return
	}
	unlock := s.serviceLocks.lock(name)
	defer unlock()
	kctx, cancel := kubeCtx(r.Context())
	defer cancel()
	err := s.svc.Cluster.DeleteSecretKey(kctx, name, key)
	if errors.Is(err, kube.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("secret %s is not set for service %q", key, name), "")
		return
	}
	if err != nil {
		s.kubeError(w, "delete_secret_key", err)
		return
	}
	s.mSecretChanges.Inc("delete")
	s.log.Info("service secret removed", "service", name, "key", key, "by", identityFrom(r.Context()).Name)
	s.restartAfterSecretChange(kctx, name)
	w.WriteHeader(http.StatusNoContent)
}

// restartAfterSecretChange rolls the service's pods so they read the new
// value. No Deployment yet is fine: it will start with the value.
func (s *Server) restartAfterSecretChange(ctx context.Context, name string) {
	err := s.svc.Cluster.RestartDeployment(ctx, name, s.now())
	if err != nil && !errors.Is(err, kube.ErrNotFound) {
		s.mKubeErrors.Inc("restart_deployment")
		s.log.Warn("restart after secret change failed; the service keeps the old value until it restarts", "service", name, "err", err)
	}
}

// scrubErr removes a secret value from an error's text before it is
// logged, in case a lower layer echoed it.
func scrubErr(err error, value []byte) error {
	if err == nil || len(value) < 4 || !strings.Contains(err.Error(), string(value)) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), string(value), "[redacted]"))
}
