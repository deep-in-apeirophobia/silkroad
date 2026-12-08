// Package oauthtest is an in-process fake of the AT Protocol identity and
// OAuth world for tests: a PLC directory, PDSes (protected resource
// metadata) and authorization servers (metadata, PAR, token, revocation).
// One TLS server answers for every host name; the client it returns dials
// that server whatever the host, so the production code's "https, no port"
// rules hold.
//
// The authorization servers check what a real one would of the client:
// DPoP proofs (ES256 signature over the embedded JWK, typ, htm, htu,
// nonce, and the same key at PAR and token), PKCE S256, redirect_uri,
// client_id and one-time codes. They demand a fresh DPoP nonce first, so
// the client's nonce retry is exercised too.
package oauthtest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
)

// World is the fake. Configure the maps before use; they are read under mu.
type World struct {
	Server *httptest.Server

	mu sync.Mutex
	// DIDs maps a DID to the PDS URL its document names.
	DIDs map[string]string
	// PDSAuth maps a PDS host to the authorization server URL its
	// protected resource metadata names.
	PDSAuth map[string]string
	// Sub, when set, makes every token response name this DID instead of
	// the login hint the flow started with.
	Sub string

	pars     map[string]par // request_uri -> PAR
	codes    map[string]par // code -> PAR
	nonce    string
	Revoked  []string
	PARCount int
}

type par struct {
	form   url.Values
	issuer string
	jkt    string
}

// New starts the fake.
func New() *World {
	w := &World{
		DIDs:    map[string]string{},
		PDSAuth: map[string]string{},
		pars:    map[string]par{},
		codes:   map[string]par{},
		nonce:   "nonce-1",
	}
	w.Server = httptest.NewTLSServer(http.HandlerFunc(w.serve))
	return w
}

func (w *World) Close() { w.Server.Close() }

// Client returns an HTTP client that reaches the fake for any host.
func (w *World) Client() *http.Client {
	addr := w.Server.Listener.Addr().String()
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}}
}

// PLCURL is the fake PLC directory.
const PLCURL = "https://plc.test"

// Approve plays the user approving the request at the authorization
// endpoint the panel redirected to, and returns the callback query the
// authorization server would send the browser back with.
func (w *World) Approve(location string) (url.Values, error) {
	u, err := url.Parse(location)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	p, ok := w.pars[u.Query().Get("request_uri")]
	if !ok {
		return nil, fmt.Errorf("unknown request_uri")
	}
	if u.Query().Get("client_id") != p.form.Get("client_id") {
		return nil, fmt.Errorf("client_id differs from the PAR")
	}
	if u.Scheme+"://"+u.Host != p.issuer || u.Path != "/oauth/authorize" {
		return nil, fmt.Errorf("authorization endpoint %s is not the issuer's", location)
	}
	code := fmt.Sprintf("code-%d", len(w.codes)+1)
	w.codes[code] = p
	return url.Values{"code": {code}, "state": {p.form.Get("state")}, "iss": {p.issuer}}, nil
}

func (w *World) serve(rw http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(r.Host)
	switch {
	case host == "plc.test":
		w.servePLC(rw, r)
	case r.URL.Path == "/.well-known/oauth-protected-resource":
		w.mu.Lock()
		as, ok := w.PDSAuth[host]
		w.mu.Unlock()
		if !ok {
			http.NotFound(rw, r)
			return
		}
		writeJSON(rw, 200, map[string]any{"resource": "https://" + host, "authorization_servers": []string{as}})
	case r.URL.Path == "/.well-known/oauth-authorization-server":
		iss := "https://" + host
		writeJSON(rw, 200, map[string]any{
			"issuer":                                           iss,
			"authorization_endpoint":                           iss + "/oauth/authorize",
			"token_endpoint":                                   iss + "/oauth/token",
			"pushed_authorization_request_endpoint":            iss + "/oauth/par",
			"revocation_endpoint":                              iss + "/oauth/revoke",
			"response_types_supported":                         []string{"code"},
			"grant_types_supported":                            []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":                 []string{"S256"},
			"token_endpoint_auth_methods_supported":            []string{"none", "private_key_jwt"},
			"token_endpoint_auth_signing_alg_values_supported": []string{"ES256"},
			"scopes_supported":                                 []string{"atproto", "transition:generic"},
			"authorization_response_iss_parameter_supported":   true,
			"require_pushed_authorization_requests":            true,
			"dpop_signing_alg_values_supported":                []string{"ES256"},
			"client_id_metadata_document_supported":            true,
		})
	case r.URL.Path == "/oauth/par" && r.Method == http.MethodPost:
		w.servePAR(rw, r, "https://"+host)
	case r.URL.Path == "/oauth/token" && r.Method == http.MethodPost:
		w.serveToken(rw, r, "https://"+host)
	case r.URL.Path == "/oauth/revoke" && r.Method == http.MethodPost:
		r.ParseForm()
		w.mu.Lock()
		w.Revoked = append(w.Revoked, r.PostForm.Get("token"))
		w.mu.Unlock()
		rw.Header().Set("DPoP-Nonce", w.nonce)
		rw.WriteHeader(200)
	default:
		http.NotFound(rw, r)
	}
}

func (w *World) servePLC(rw http.ResponseWriter, r *http.Request) {
	did := strings.TrimPrefix(r.URL.Path, "/")
	w.mu.Lock()
	pds, ok := w.DIDs[did]
	w.mu.Unlock()
	if !ok {
		http.NotFound(rw, r)
		return
	}
	writeJSON(rw, 200, map[string]any{
		"@context":    []string{"https://www.w3.org/ns/did/v1"},
		"id":          did,
		"alsoKnownAs": []string{"at://owner.example"},
		"service": []map[string]string{{
			"id": "#atproto_pds", "type": "AtprotoPersonalDataServer", "serviceEndpoint": pds,
		}},
	})
}

func oauthError(rw http.ResponseWriter, nonce, code string) {
	rw.Header().Set("DPoP-Nonce", nonce)
	writeJSON(rw, 400, map[string]string{"error": code})
}

func (w *World) servePAR(rw http.ResponseWriter, r *http.Request, iss string) {
	if err := r.ParseForm(); err != nil {
		oauthError(rw, w.nonce, "invalid_request")
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.PARCount++
	jkt, err := checkDPoP(r, iss+"/oauth/par", w.nonce)
	if err == errNonce {
		oauthError(rw, w.nonce, "use_dpop_nonce")
		return
	}
	if err != nil {
		oauthError(rw, w.nonce, "invalid_dpop_proof: "+err.Error())
		return
	}
	f := r.PostForm
	if f.Get("response_type") != "code" || f.Get("code_challenge_method") != "S256" || f.Get("code_challenge") == "" ||
		f.Get("state") == "" || f.Get("redirect_uri") == "" || f.Get("client_id") == "" ||
		!strings.Contains(" "+f.Get("scope")+" ", " atproto ") {
		oauthError(rw, w.nonce, "invalid_request")
		return
	}
	reqURI := fmt.Sprintf("urn:ietf:params:oauth:request_uri:req-%d", len(w.pars)+1)
	w.pars[reqURI] = par{form: f, issuer: iss, jkt: jkt}
	rw.Header().Set("DPoP-Nonce", w.nonce)
	writeJSON(rw, 201, map[string]any{"request_uri": reqURI, "expires_in": 300})
}

func (w *World) serveToken(rw http.ResponseWriter, r *http.Request, iss string) {
	if err := r.ParseForm(); err != nil {
		oauthError(rw, w.nonce, "invalid_request")
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	jkt, err := checkDPoP(r, iss+"/oauth/token", w.nonce)
	if err == errNonce {
		oauthError(rw, w.nonce, "use_dpop_nonce")
		return
	}
	if err != nil {
		oauthError(rw, w.nonce, "invalid_dpop_proof")
		return
	}
	f := r.PostForm
	p, ok := w.codes[f.Get("code")]
	delete(w.codes, f.Get("code"))
	if !ok || p.issuer != iss || f.Get("grant_type") != "authorization_code" {
		oauthError(rw, w.nonce, "invalid_grant")
		return
	}
	sum := sha256.Sum256([]byte(f.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != p.form.Get("code_challenge") ||
		f.Get("redirect_uri") != p.form.Get("redirect_uri") || f.Get("client_id") != p.form.Get("client_id") || jkt != p.jkt {
		oauthError(rw, w.nonce, "invalid_grant")
		return
	}
	sub := p.form.Get("login_hint")
	if w.Sub != "" {
		sub = w.Sub
	}
	rw.Header().Set("DPoP-Nonce", w.nonce)
	writeJSON(rw, 200, map[string]any{
		"access_token": "access-secret", "token_type": "DPoP", "refresh_token": "refresh-secret",
		"scope": "atproto", "sub": sub, "expires_in": 300,
	})
}

var errNonce = fmt.Errorf("nonce required")

// checkDPoP verifies the DPoP proof and returns its key thumbprint.
func checkDPoP(r *http.Request, htu, nonce string) (string, error) {
	proof := r.Header.Get("DPoP")
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("no proof")
	}
	dec := base64.RawURLEncoding
	hb, err1 := dec.DecodeString(parts[0])
	cb, err2 := dec.DecodeString(parts[1])
	sig, err3 := dec.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || len(sig) != 64 {
		return "", fmt.Errorf("malformed proof")
	}
	var hdr struct {
		Typ string `json:"typ"`
		Alg string `json:"alg"`
		JWK struct {
			Kty, Crv, X, Y string
		} `json:"jwk"`
	}
	var claims struct {
		JTI   string `json:"jti"`
		HTM   string `json:"htm"`
		HTU   string `json:"htu"`
		IAT   int64  `json:"iat"`
		Nonce string `json:"nonce"`
	}
	if json.Unmarshal(hb, &hdr) != nil || json.Unmarshal(cb, &claims) != nil {
		return "", fmt.Errorf("malformed proof")
	}
	if hdr.Typ != "dpop+jwt" || hdr.Alg != "ES256" || hdr.JWK.Kty != "EC" || hdr.JWK.Crv != "P-256" {
		return "", fmt.Errorf("bad header")
	}
	x, err1 := dec.DecodeString(hdr.JWK.X)
	y, err2 := dec.DecodeString(hdr.JWK.Y)
	if err1 != nil || err2 != nil {
		return "", fmt.Errorf("bad jwk")
	}
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return "", fmt.Errorf("bad signature")
	}
	if claims.JTI == "" || claims.HTM != r.Method || claims.HTU != htu || claims.IAT == 0 {
		return "", fmt.Errorf("bad claims")
	}
	if claims.Nonce != nonce {
		return "", errNonce
	}
	th := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + hdr.JWK.X + `","y":"` + hdr.JWK.Y + `"}`))
	return dec.EncodeToString(th[:]), nil
}

func writeJSON(rw http.ResponseWriter, code int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	json.NewEncoder(rw).Encode(v)
}

// Lock and Unlock guard the exported maps and counters while a test
// changes or reads them.
func (w *World) Lock()   { w.mu.Lock() }
func (w *World) Unlock() { w.mu.Unlock() }
