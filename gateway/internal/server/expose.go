package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/service"
	"agent-platform/gateway/internal/store"
)

// Public services (docs/deploy-api.md, "Public services"). The spec asks for
// a host; the owner approves it once per service with `ap expose`. The
// approval also names the repository whose default branch may run there.

// checkPublicImage holds a public service to the protected-service rule,
// against the approved repository and whatever its protected flag says.
func (s *Server) checkPublicImage(ctx context.Context, name, repo string, spec service.Spec) *httpErr {
	return s.checkProtected(ctx, name, &store.Service{Name: name, Repo: repo}, spec)
}

func (s *Server) exposeRequired(w http.ResponseWriter, r *http.Request, id auth.Identity, name string, spec service.Spec) {
	cmd := service.ExposeCommand(name, spec.PublicHost, spec.Image)
	notified := s.notifyOwner(r.Context(), id.Name, cmd,
		fmt.Sprintf("Public host requested by %s", id.Name),
		fmt.Sprintf("%s wants service %q on the internet at https://%s/. Check the host and repository, then run:\n\n%s",
			id.Name, name, spec.PublicHost, cmd))
	s.mGrantRequired.Inc()
	msg := fmt.Sprintf("service %q is not approved for public host %s; only the owner can approve it. Ask the owner to run the owner_command",
		name, spec.PublicHost)
	if notified {
		msg += "; the owner has been notified."
	} else {
		msg += "; the gateway could not notify the owner, so pass the command on yourself."
	}
	writeOwnerCommandError(w, http.StatusForbidden, "grant_required", msg, cmd, notified)
}

// handleExpose approves a host. It publishes nothing by itself: the next
// deploy with that public_host does. It works before the first deploy.
func (s *Server) handleExpose(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	var req struct {
		Host string `json:"host"`
		Repo string `json:"repo"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := service.CheckPublicHost(req.Host, s.svc.PublicDomains); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), "")
		return
	}
	if !service.ValidRepo(req.Repo) {
		writeError(w, http.StatusBadRequest, "invalid_request", "repo must be a GitHub repository as owner/name", "")
		return
	}
	unlock := s.serviceLocks.lock(name)
	defer unlock()
	ctx := r.Context()
	// While the service is live on a host, that host stays its own, and the
	// image it runs must qualify against a changed repository.
	spec, _, found, err := s.readRelease(ctx, name)
	if err != nil {
		s.repoError(w, "get", err)
		return
	}
	if found && spec.PublicHost != "" {
		if spec.PublicHost != req.Host {
			writeError(w, http.StatusConflict, "conflict",
				fmt.Sprintf("service %q is public at %s; run `ap unexpose %s` first", name, spec.PublicHost, name), "")
			return
		}
		if e := s.checkPublicImage(ctx, name, req.Repo, spec); e != nil {
			writeError(w, e.status, e.code, e.msg, "")
			return
		}
	}
	err = s.st.SetServiceHost(ctx, store.ServiceHost{Service: name, Host: req.Host, Repo: req.Repo})
	if errors.Is(err, store.ErrExists) {
		writeError(w, http.StatusConflict, "conflict", fmt.Sprintf("host %s is approved for another service", req.Host), "")
		return
	}
	if err != nil {
		s.internalError(w, "set service host", err)
		return
	}
	s.log.Info("service host approved", "service", name, "host", req.Host, "repo", req.Repo, "by", identityFrom(ctx).Name)
	writeJSON(w, http.StatusOK, map[string]string{"name": name, "host": req.Host, "repo": req.Repo})
}

// handleUnexpose takes a service off the internet and withdraws the approval.
// The service keeps running on the tailnet.
func (s *Server) handleUnexpose(w http.ResponseWriter, r *http.Request) {
	if !s.servicesReady(w) {
		return
	}
	name, ok := serviceName(w, r)
	if !ok {
		return
	}
	unlock := s.serviceLocks.lock(name)
	defer unlock()
	ctx := context.WithoutCancel(r.Context())
	by := identityFrom(ctx).Name
	// The route goes first: once the approval is gone another service could
	// be given the host.
	spec, _, found, err := s.readRelease(ctx, name)
	if err != nil {
		s.repoError(w, "get", err)
		return
	}
	if found && spec.PublicHost != "" {
		spec.PublicHost = ""
		content, err := service.RenderRelease(name, spec)
		if err != nil {
			s.internalError(w, "render release", err)
			return
		}
		if err := s.writeRelease(ctx, name, content, fmt.Sprintf("unexpose service %s (by %s)", name, by)); err != nil {
			s.repoError(w, "put", err)
			return
		}
		s.pokeFlux()
	}
	if err := s.st.DeleteServiceHost(ctx, name); err != nil {
		s.internalError(w, "delete service host", err)
		return
	}
	s.log.Info("service host withdrawn", "service", name, "by", by)
	w.WriteHeader(http.StatusNoContent)
}
