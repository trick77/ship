package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	// maxCookie is what browsers allow a cookie's name and value together: past it they silently drop the cookie and
	// the user loops through login with nothing logged.
	maxCookie = 4096
	// maxCookieGroups keeps a useful group list without nearing maxCookie, unless the names are long.
	maxCookieGroups = 16
)

// SessionConfig configures Sessions.
type SessionConfig struct {
	// Name is the cookie name, app-prefixed so another app on the same parent domain cannot overwrite it.
	Name string
	// Key signs the cookie, 32 bytes or more. Rotating it signs everyone out: nothing else can revoke a session.
	Key []byte
	// TTL is how long a session lasts; nothing renews it. Default 24h.
	TTL time.Duration
	// Path scopes the cookie, "/" by default; an app under a prefix passes "/prefix/" so siblings are not sent it.
	Path string
	// Secure marks the cookie Secure; see OIDCConfig.Secure.
	Secure bool
	// KeepGroup is the group the app authorizes on; it survives the group-list cap.
	KeepGroup string
}

// Sessions signs and checks session cookies. The claims travel in the cookie, base64url JSON plus an HMAC-SHA256
// over it, so there is no session table.
type Sessions struct {
	cfg SessionConfig
	now func() time.Time
}

type sessionPayload struct {
	Claims  Claims `json:"claims"`
	Expires int64  `json:"exp"`
}

// NewSessions checks the config: a short key or no name is a startup error, not a weak cookie.
func NewSessions(cfg SessionConfig) (*Sessions, error) {
	if cfg.Name == "" {
		return nil, errors.New("session cookie name is empty")
	}
	if len(cfg.Key) < 32 {
		return nil, errors.New("session key shorter than 32 bytes")
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 24 * time.Hour
	}
	if cfg.Path == "" {
		cfg.Path = "/"
	}
	return &Sessions{cfg: cfg, now: time.Now}, nil
}

// RandomKey is 32 fresh random bytes, for a process started without a configured key: its sessions end with it.
func RandomKey() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // a broken entropy source must not hand out a guessable key
	}
	return b
}

// DeriveKey derives a signing key from an existing secret (netra's admin token) so there is no second secret to
// manage, and rotating the first signs everyone out. label separates this use from any other use of the secret.
func DeriveKey(secret, label string) []byte {
	sum := sha256.Sum256([]byte(label + "\x00" + secret))
	return sum[:]
}

// Issue writes the session cookie for c. Groups that would push it over the browsers' size limit are left out, never
// KeepGroup; claims too large without them are an error.
func (s *Sessions) Issue(w http.ResponseWriter, c Claims) error {
	exp := s.now().Add(s.cfg.TTL)
	c = trimGroups(c, s.cfg.KeepGroup)
	for {
		body, err := json.Marshal(sessionPayload{Claims: c, Expires: exp.Unix()})
		if err != nil {
			return err
		}
		v := base64.RawURLEncoding.EncodeToString(body)
		v += "." + s.sign(v)
		size := len(s.cfg.Name) + len(v)
		if size <= maxCookie {
			http.SetCookie(w, s.cookie(v, exp))
			return nil
		}
		var ok bool
		if c.Groups, ok = dropGroup(c.Groups, s.cfg.KeepGroup); !ok {
			return fmt.Errorf("session cookie of %d bytes, browsers drop one over %d", size, maxCookie)
		}
	}
}

// Clear expires the cookie. Every attribute but the value matches Issue: a browser keys a cookie by name, domain and
// path, and a clear that differs (netra once cleared Strict what it set Lax) is not a reliable deletion.
func (s *Sessions) Clear(w http.ResponseWriter) {
	c := s.cookie("", time.Unix(0, 0)) //nolint:gosec // see cookie: same attributes as Issue
	c.MaxAge = -1
	http.SetCookie(w, c)
}

func (s *Sessions) cookie(value string, exp time.Time) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // HttpOnly and SameSite are set; Secure is config-driven so local http works
		Name: s.cfg.Name, Value: value, Path: s.cfg.Path, Expires: exp,
		HttpOnly: true, Secure: s.cfg.Secure,
		// Lax, not Strict: Strict is not sent on the redirect out of the OIDC callback that just set it, so a
		// successful sign-in would land on the login page. Lax still withholds it from cross-site POSTs.
		SameSite: http.SameSiteLaxMode,
	}
}

// Read returns the request's identity: a cookie with a valid signature that has not expired.
func (s *Sessions) Read(r *http.Request) (Claims, bool) {
	ck, err := r.Cookie(s.cfg.Name)
	if err != nil {
		return Claims{}, false
	}
	v, sig, ok := strings.Cut(ck.Value, ".")
	// Constant time: a timing oracle would leak the signature byte by byte.
	if !ok || !hmac.Equal([]byte(sig), []byte(s.sign(v))) {
		return Claims{}, false
	}
	body, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return Claims{}, false
	}
	var p sessionPayload
	if err := json.Unmarshal(body, &p); err != nil || s.now().Unix() >= p.Expires {
		return Claims{}, false
	}
	return p.Claims, true
}

// Authorize judges the request's session, the one place a gate asks so no two gates disagree: 200 with a valid
// session in group ("" = any), 401 without a valid session, 403 with one that lacks the group (revoked since, or
// issued under a laxer setting). The claims are set whenever the session is valid.
func (s *Sessions) Authorize(r *http.Request, group string) (Claims, int) {
	c, ok := s.Read(r)
	switch {
	case !ok:
		return Claims{}, http.StatusUnauthorized
	case !c.HasGroup(group):
		return c, http.StatusForbidden
	}
	return c, http.StatusOK
}

// Require guards next: a request without a valid session, or whose session lacks group ("" = any), is answered by
// deny (nil: a bare 401). Guard tells the two apart. The identity is on the request context for next (FromContext).
// Re-checking the group per request, not only at login, means changing the configured group takes effect on live
// sessions.
func (s *Sessions) Require(group string, deny http.Handler) func(http.Handler) http.Handler {
	if deny == nil {
		deny = bare(http.StatusUnauthorized)
	}
	return s.Guard(group, deny, deny)
}

// Guard is Require with the two refusals apart (Authorize): no valid session is answered by unauthenticated (nil: a
// bare 401, which a UI turns into a sign-in), a signed-in user outside group by forbidden (nil: a bare 403, which
// signing in again would not fix).
func (s *Sessions) Guard(group string, unauthenticated, forbidden http.Handler) func(http.Handler) http.Handler {
	if unauthenticated == nil {
		unauthenticated = bare(http.StatusUnauthorized)
	}
	if forbidden == nil {
		forbidden = bare(http.StatusForbidden)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, status := s.Authorize(r, group)
			if status != http.StatusOK {
				// Never cached: the next request may carry a valid session.
				w.Header().Set("Cache-Control", "no-store")
				if status == http.StatusForbidden {
					forbidden.ServeHTTP(w, r)
				} else {
					unauthenticated.ServeHTTP(w, r)
				}
				return
			}
			next.ServeHTTP(w, r.WithContext(NewContext(r.Context(), c)))
		})
	}
}

func bare(status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, strings.ToLower(http.StatusText(status)), status)
	})
}

func (s *Sessions) sign(v string) string {
	m := hmac.New(sha256.New, s.cfg.Key)
	m.Write([]byte(v))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// dropGroup returns groups without the last one that is not keep; false when there is none.
func dropGroup(groups []string, keep string) ([]string, bool) {
	for i, g := range slices.Backward(groups) {
		if keep == "" || !strings.EqualFold(g, keep) {
			// A copy: the slice is the caller's.
			return slices.Concat(groups[:i], groups[i+1:]), true
		}
	}
	return groups, false
}

// trimGroups caps the group list. The group the app checks must survive the cut, or a member would be rejected:
// keep it first (in the IdP's spelling), then fill up to the cap.
func trimGroups(c Claims, keep string) Claims {
	if len(c.Groups) <= maxCookieGroups {
		return c
	}
	trimmed := make([]string, 0, maxCookieGroups)
	for _, g := range c.Groups {
		if keep != "" && strings.EqualFold(g, keep) {
			trimmed = append(trimmed, g)
			break
		}
	}
	for _, g := range c.Groups {
		if len(trimmed) == maxCookieGroups {
			break
		}
		if keep == "" || !strings.EqualFold(g, keep) {
			trimmed = append(trimmed, g)
		}
	}
	c.Groups = trimmed
	return c
}
