package server

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/store"
)

// API-key identity names. "sa:" names belong to ServiceAccounts and are
// never stored as API-key identities.
var identityName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// sa:<namespace>:<serviceaccount>, both DNS-1123 names.
var saName = regexp.MustCompile(`^sa:[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?:[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)

func reservedName(name string) bool {
	return name == auth.BootstrapAdminName || name == GatewayIdentity || name == "owner"
}

type identityView struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	CreatedAt string `json:"created_at,omitempty"`
	APIKey    string `json:"api_key,omitempty"`
}

func (s *Server) handleCreateIdentity(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Kind == "" {
		req.Kind = auth.KindAgent
	}
	switch {
	case !identityName.MatchString(req.Name):
		writeError(w, http.StatusBadRequest, "invalid_request",
			"name must be 1-63 characters of a-z, 0-9, '.', '_' or '-', starting with a letter or digit", "")
		return
	case reservedName(req.Name):
		writeError(w, http.StatusConflict, "conflict", fmt.Sprintf("name %q is reserved", req.Name), "")
		return
	case !auth.ValidKind(req.Kind):
		writeError(w, http.StatusBadRequest, "invalid_request", "kind must be agent, admin, ci or viewer", "")
		return
	}
	key, err := auth.NewKey()
	if err != nil {
		s.internalError(w, "generate key", err)
		return
	}
	now := s.now()
	err = s.st.CreateIdentity(r.Context(), req.Name, req.Kind, auth.HashKey(key), now)
	if errors.Is(err, store.ErrExists) {
		writeError(w, http.StatusConflict, "conflict", fmt.Sprintf("identity %q already exists", req.Name), "")
		return
	}
	if err != nil {
		s.internalError(w, "create identity", err)
		return
	}
	s.log.Info("identity created", "name", req.Name, "kind", req.Kind, "by", identityFrom(r.Context()).Name)
	writeJSON(w, http.StatusCreated, identityView{Name: req.Name, Kind: req.Kind, CreatedAt: rfc3339(now), APIKey: key})
}

func (s *Server) handleListIdentities(w http.ResponseWriter, r *http.Request) {
	ids, err := s.st.ListIdentities(r.Context())
	if err != nil {
		s.internalError(w, "list identities", err)
		return
	}
	views := make([]identityView, 0, len(ids)+1)
	if s.cfg.Auth.BootstrapEnabled() {
		views = append(views, identityView{Name: auth.BootstrapAdminName, Kind: auth.KindAdmin})
	}
	viewers := map[string]bool{}
	for _, n := range s.cfg.Auth.Viewers() {
		viewers[n] = true
	}
	for _, id := range ids {
		kind := id.Kind
		if viewers[id.Name] {
			kind = auth.KindViewer
			delete(viewers, id.Name)
		}
		views = append(views, identityView{Name: id.Name, Kind: kind, CreatedAt: rfc3339(id.CreatedAt)})
	}
	// AP_VIEWER_IDENTITIES names that were never created (typically sa:).
	for _, n := range s.cfg.Auth.Viewers() {
		if viewers[n] {
			views = append(views, identityView{Name: n, Kind: auth.KindViewer})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"identities": views})
}

func (s *Server) handleDeleteIdentity(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if strings.HasPrefix(name, "sa:") {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"ServiceAccount identities are authenticated by Kubernetes and cannot be revoked here; "+
				"delete the ServiceAccount, or remove its grants with DELETE /v1/grants", "")
		return
	}
	if name == auth.BootstrapAdminName {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"the bootstrap admin is configured by AP_ADMIN_KEY_HASH; change that to revoke it", "")
		return
	}
	err := s.st.DeleteIdentity(r.Context(), name)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no identity %q", name), "")
		return
	}
	if err != nil {
		s.internalError(w, "delete identity", err)
		return
	}
	s.log.Info("identity revoked", "name", name, "by", identityFrom(r.Context()).Name)
	w.WriteHeader(http.StatusNoContent)
}

// parseGrant validates a grant body and normalises "to" to
// "<channel>:<address>". A bare address is accepted and prefixed.
func (s *Server) parseGrant(w http.ResponseWriter, r *http.Request) (store.Grant, bool) {
	var req grantView
	if !decodeJSON(w, r, &req) {
		return store.Grant{}, false
	}
	fail := func(status int, code, msg string) (store.Grant, bool) {
		writeError(w, status, code, msg, "")
		return store.Grant{}, false
	}
	if !identityName.MatchString(req.Identity) && !saName.MatchString(req.Identity) {
		return fail(http.StatusBadRequest, "invalid_request",
			"identity must be an API-key identity name or sa:<namespace>:<serviceaccount>")
	}
	channel, addr := req.Channel, req.To
	if prefix, rest, ok := strings.Cut(req.To, ":"); ok && s.cfg.Providers[prefix] != nil {
		if channel == "" {
			channel = prefix
		}
		if prefix == channel {
			addr = rest
		}
	}
	if channel == "" || addr == "" {
		return fail(http.StatusBadRequest, "invalid_request", "channel and to are required")
	}
	p, ok := s.cfg.Providers[channel]
	if !ok {
		return fail(http.StatusBadRequest, "channel_unavailable", fmt.Sprintf("channel %q is not configured on the gateway", channel))
	}
	addr, err := p.NormalizeAddress(addr)
	if err != nil {
		return fail(http.StatusBadRequest, "invalid_request", err.Error())
	}
	return store.Grant{Identity: req.Identity, Channel: channel, Recipient: channel + ":" + addr}, true
}

func grantJSON(g store.Grant) grantView {
	return grantView{Identity: g.Identity, Channel: g.Channel, To: g.Recipient}
}

func (s *Server) handleAddGrant(w http.ResponseWriter, r *http.Request) {
	g, ok := s.parseGrant(w, r)
	if !ok {
		return
	}
	if !strings.HasPrefix(g.Identity, "sa:") {
		exists, err := s.st.IdentityExists(r.Context(), g.Identity)
		if err != nil {
			s.internalError(w, "identity lookup", err)
			return
		}
		if !exists {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no identity %q", g.Identity), "")
			return
		}
	}
	if err := s.st.AddGrant(r.Context(), g, s.now()); err != nil {
		s.internalError(w, "add grant", err)
		return
	}
	s.log.Info("grant added", "identity", g.Identity, "channel", g.Channel, "to", g.Recipient)
	writeJSON(w, http.StatusCreated, grantJSON(g))
}

func (s *Server) handleDeleteGrant(w http.ResponseWriter, r *http.Request) {
	g, ok := s.parseGrant(w, r)
	if !ok {
		return
	}
	err := s.st.DeleteGrant(r.Context(), g)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such grant", "")
		return
	}
	if err != nil {
		s.internalError(w, "delete grant", err)
		return
	}
	s.log.Info("grant removed", "identity", g.Identity, "channel", g.Channel, "to", g.Recipient)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListGrants(w http.ResponseWriter, r *http.Request) {
	grants, err := s.st.ListGrants(r.Context(), r.URL.Query().Get("identity"))
	if err != nil {
		s.internalError(w, "list grants", err)
		return
	}
	views := make([]grantView, 0, len(grants))
	for _, g := range grants {
		views = append(views, grantJSON(g))
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": views})
}
