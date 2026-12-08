// Package auth is the public listener's login: AT Protocol OAuth for one
// allowed DID (login.go) and the signed cookies that follow it (this file).
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

// SessionTTL is the contract's 12 hours.
const SessionTTL = 12 * time.Hour

// LoginStateTTL bounds how long an OAuth round trip may take.
const LoginStateTTL = 10 * time.Minute

// MinKeyBytes is the minimum length of PANEL_SESSION_KEY.
const MinKeyBytes = 32

// Session is a verified session cookie.
type Session struct {
	DID     string `json:"did"`
	ID      string `json:"sid"`
	Issued  int64  `json:"iat"`
	Expires int64  `json:"exp"`
}

// Cookies issues and checks the panel's cookies. Every MAC is keyed by a
// key derived from PANEL_SESSION_KEY *and* PANEL_ALLOWED_DID, so changing
// either invalidates every session, CSRF token and login in flight; the DID
// inside a session is also compared with the allowed DID on every request.
type Cookies struct {
	key    []byte
	did    string
	secure bool
	now    func() time.Time

	mu      sync.Mutex
	revoked map[string]int64 // session ID -> expiry, for logout
}

// NewCookies derives the MAC key. secure selects Secure cookies with the
// __Host- prefix; it is false only for the loopback development mode.
func NewCookies(secret []byte, allowedDID string, secure bool, now func() time.Time) (*Cookies, error) {
	if len(secret) < MinKeyBytes {
		return nil, errors.New("PANEL_SESSION_KEY must be at least 32 bytes")
	}
	if allowedDID == "" {
		return nil, errors.New("allowed DID is empty")
	}
	if now == nil {
		now = time.Now
	}
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("agent-platform panel v1\x00" + allowedDID))
	return &Cookies{key: m.Sum(nil), did: allowedDID, secure: secure, now: now, revoked: map[string]int64{}}, nil
}

func (c *Cookies) mac(purpose, data string) []byte {
	m := hmac.New(sha256.New, c.key)
	m.Write([]byte(purpose))
	m.Write([]byte{0})
	m.Write([]byte(data))
	return m.Sum(nil)
}

func (c *Cookies) name(base string) string {
	if c.secure {
		return "__Host-panel_" + base
	}
	return "panel_" + base
}

func (c *Cookies) set(w http.ResponseWriter, base, value string, maxAge time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     c.name(base),
		Value:    value,
		Path:     "/",
		MaxAge:   int(maxAge / time.Second),
		Secure:   c.secure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func (c *Cookies) clear(w http.ResponseWriter, base string) {
	http.SetCookie(w, &http.Cookie{
		Name: c.name(base), Value: "", Path: "/", MaxAge: -1,
		Secure: c.secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func (c *Cookies) get(r *http.Request, base string) string {
	ck, err := r.Cookie(c.name(base))
	if err != nil || len(ck.Value) > 4096 {
		return ""
	}
	return ck.Value
}

// Strict: a cookie has exactly one accepted encoding (no slack in the
// trailing bits).
var b64 = base64.RawURLEncoding.Strict()

func randomID() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return b64.EncodeToString(b)
}

// Issue sets a new session cookie for did, which must be the allowed DID.
func (c *Cookies) Issue(w http.ResponseWriter, did string) error {
	if did != c.did {
		return errors.New("refusing to issue a session for a DID that is not allowed")
	}
	now := c.now()
	s := Session{DID: did, ID: randomID(), Issued: now.Unix(), Expires: now.Add(SessionTTL).Unix()}
	payload, _ := json.Marshal(s)
	p := b64.EncodeToString(payload)
	c.set(w, "session", p+"."+b64.EncodeToString(c.mac("session", p)), SessionTTL)
	return nil
}

// Current returns the request's session if its cookie is authentic,
// unexpired, not logged out and for the currently allowed DID.
func (c *Cookies) Current(r *http.Request) (Session, bool) {
	v := c.get(r, "session")
	p, sig, ok := strings.Cut(v, ".")
	if !ok {
		return Session{}, false
	}
	want := c.mac("session", p)
	got, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(got, want) {
		return Session{}, false
	}
	raw, err := b64.DecodeString(p)
	if err != nil {
		return Session{}, false
	}
	var s Session
	if err := json.Unmarshal(raw, &s); err != nil {
		return Session{}, false
	}
	now := c.now().Unix()
	if s.DID != c.did || s.ID == "" || s.Expires <= now || s.Issued > now+60 || s.Expires-s.Issued > int64(SessionTTL/time.Second) {
		return Session{}, false
	}
	c.mu.Lock()
	_, gone := c.revoked[s.ID]
	c.mu.Unlock()
	if gone {
		return Session{}, false
	}
	return s, true
}

// Logout revokes s in this process and clears the cookie. Revocations live
// in memory: after a restart a stolen, logged-out cookie would be accepted
// again until it expires (at most 12 hours). Rotating PANEL_SESSION_KEY
// ends every session.
func (c *Cookies) Logout(w http.ResponseWriter, s Session) {
	now := c.now().Unix()
	c.mu.Lock()
	for id, exp := range c.revoked {
		if exp <= now {
			delete(c.revoked, id)
		}
	}
	c.revoked[s.ID] = s.Expires
	c.mu.Unlock()
	c.clear(w, "session")
}

// LogoutToken is the CSRF token for the logout form of session s.
func (c *Cookies) LogoutToken(s Session) string {
	return b64.EncodeToString(c.mac("logout", s.ID))
}

// CheckLogoutToken reports whether tok is s's logout token.
func (c *Cookies) CheckLogoutToken(s Session, tok string) bool {
	got, err := b64.DecodeString(tok)
	return err == nil && hmac.Equal(got, c.mac("logout", s.ID))
}

// LoginCSRF returns the token for the login form, setting the random
// cookie it is bound to if the request has none (double submit, with the
// form value a MAC of the cookie so it cannot be forged from outside).
func (c *Cookies) LoginCSRF(w http.ResponseWriter, r *http.Request) string {
	v := c.get(r, "csrf")
	if len(v) != 43 {
		v = randomID()
		c.set(w, "csrf", v, LoginStateTTL*3)
	}
	return b64.EncodeToString(c.mac("login-csrf", v))
}

// CheckLoginCSRF reports whether the form token in tok matches the cookie.
func (c *Cookies) CheckLoginCSRF(r *http.Request, tok string) bool {
	v := c.get(r, "csrf")
	if v == "" {
		return false
	}
	got, err := b64.DecodeString(tok)
	return err == nil && hmac.Equal(got, c.mac("login-csrf", v))
}

// BindLogin ties an OAuth state to this browser, so a callback carrying a
// state started elsewhere (login CSRF, a leaked callback URL) is refused.
func (c *Cookies) BindLogin(w http.ResponseWriter, state string) {
	c.set(w, "login", b64.EncodeToString(c.mac("login-state", state)), LoginStateTTL)
}

// CheckLogin reports whether the browser started the login with state.
func (c *Cookies) CheckLogin(r *http.Request, state string) bool {
	got, err := b64.DecodeString(c.get(r, "login"))
	return err == nil && state != "" && hmac.Equal(got, c.mac("login-state", state))
}

// ClearLogin removes the login binding after a callback, successful or not.
func (c *Cookies) ClearLogin(w http.ResponseWriter) { c.clear(w, "login") }
