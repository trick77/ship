// Package reqtoken is the short-lived token a public page's own UI sends with its API calls. It is a hurdle against
// scripts that hit the API directly, not authentication: whoever can load the page can fetch a token, it names
// nobody, and it can be replayed until it expires. Put a ratelimit beside it, and a login in front of anything that
// needs one.
//
// The server issues the token to its UI at run time. An app that bakes a shared secret into its UI bundle instead
// publishes that secret, for good; here the signing secret never leaves the server.
//
//	tokens := reqtoken.New(reqtoken.Options{TTL: 10 * time.Minute})
//	mux.HandleFunc("GET /api/token", func(w http.ResponseWriter, _ *http.Request) {
//		token, ttl := tokens.Issue()
//		httpx.WriteJSON(w, http.StatusOK, map[string]any{"token": token, "expires_in": int(ttl.Seconds())})
//	})
//	mux.Handle("POST /api/search", tokens.Middleware("X-Request-Token")(search))
//
// The UI fetches a new token before the old one's ttl is up, and once more on a 403: a restart of a server without a
// configured Secret ends every token it issued.
package reqtoken

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/trick77/ship/kit/httpx"
)

const (
	// minSecret is the shortest Secret New takes. Tokens are public, so a short one can be guessed offline.
	minSecret = 32
	// maxToken bounds what Valid hashes, the header being the caller's: 13 digits of milliseconds, the dot and 43
	// characters of signature are 57.
	maxToken = 64
	// maxSkew is how far another replica's clock may run ahead of this one: without it, a token fresh from that
	// replica expires further ahead than TTL here and is refused.
	maxSkew = 5 * time.Second
	// label keeps the signature apart from any other HMAC made with the same secret.
	label = "kit/reqtoken\x00"
)

// Options configures an Issuer.
type Options struct {
	// Secret signs the tokens, 32 bytes or more. Empty means 32 random bytes: tokens die with the process, and
	// replicas refuse each other's, so more than one replica needs a Secret they share.
	Secret []byte
	// TTL is how long a token is valid, at least a second.
	TTL time.Duration
	// Now is the clock, time.Now when nil.
	Now func() time.Time
}

// Issuer issues tokens and checks them. It keeps no record of them. Safe for concurrent use.
type Issuer struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time
}

// New returns an Issuer. A TTL below a second (zero included; a unitless number is nanoseconds) or a Secret that is
// set but shorter than 32 bytes panics: a misconfigured token fails the boot, never refuses everyone or signs weakly
// at run time.
func New(o Options) *Issuer {
	if o.TTL < time.Second {
		panic(fmt.Sprintf("reqtoken.New: TTL %v, want at least 1s", o.TTL))
	}
	secret := slices.Clone(o.Secret)
	switch {
	case len(secret) == 0:
		secret = make([]byte, minSecret)
		if _, err := rand.Read(secret); err != nil {
			panic(err) // a broken entropy source must not hand out a guessable secret
		}
	case len(secret) < minSecret:
		panic(fmt.Sprintf("reqtoken.New: Secret of %d bytes, want none or at least %d", len(secret), minSecret))
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Issuer{secret: secret, ttl: o.TTL, now: o.Now}
}

// Issue returns a new token and how long it is valid, Options.TTL. The token is its expiry and a signature over it,
// in characters that need no escaping in a URL or a header.
func (i *Issuer) Issue() (token string, ttl time.Duration) {
	exp := strconv.FormatInt(i.now().Add(i.ttl).UnixMilli(), 10)
	return exp + "." + i.sign(exp), i.ttl
}

// Valid reports whether token was signed with this Secret and has not expired; at the expiry itself it has. An expiry
// further ahead than TTL is refused too: a token signed under a longer TTL, before it was cut or by another app with
// the same Secret, is refused until the rest of its life fits this TTL. Only a new Secret ends such tokens for good.
func (i *Issuer) Valid(token string) bool {
	if len(token) > maxToken {
		return false
	}
	exp, sig, ok := strings.Cut(token, ".")
	// Constant time: a timing oracle would leak the signature byte by byte. The encoded forms are compared, since
	// base64's last character has spare bits and several spellings decode to the same signature.
	if !ok || !hmac.Equal([]byte(sig), []byte(i.sign(exp))) {
		return false
	}
	ms, err := strconv.ParseInt(exp, 10, 64)
	if err != nil {
		return false
	}
	now := i.now()
	return now.UnixMilli() < ms && ms <= now.Add(i.ttl).Add(maxSkew).UnixMilli()
}

// Middleware answers a request whose header carries no valid token with a 403. It belongs on the API routes the UI
// calls with a token, not on the one that issues it, and inside httpx.CORS if there is one: a preflight carries no
// token. An empty header name panics, every request would be refused.
func (i *Issuer) Middleware(header string) func(http.Handler) http.Handler {
	if header == "" {
		panic("reqtoken.Middleware: no header name")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !i.Valid(r.Header.Get(header)) {
				// One phrase for missing, forged and expired: a script learns nothing from it, the UI's answer to
				// all three is a new token.
				httpx.WriteError(w, http.StatusForbidden, "invalid request token")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (i *Issuer) sign(exp string) string {
	m := hmac.New(sha256.New, i.secret)
	m.Write([]byte(label + exp))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}
