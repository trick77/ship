package reqtoken

import (
	"bytes"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const ttl = 10 * time.Minute

// clock is a settable Now.
type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock                   { return &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func secretOf(b byte) []byte { return bytes.Repeat([]byte{b}, minSecret) }

func issuer(c *clock, secret []byte, ttl time.Duration) *Issuer {
	return New(Options{Secret: secret, TTL: ttl, Now: c.now})
}

func TestValid_whenFresh_thenUntilExactlyTheExpiry(t *testing.T) {
	c := newClock()
	i := issuer(c, secretOf('a'), ttl)
	token, got := i.Issue()
	if got != ttl {
		t.Errorf("ttl = %s, want %s", got, ttl)
	}
	if url.QueryEscape(token) != token {
		t.Errorf("token %q needs escaping in a URL", token)
	}
	if !i.Valid(token) {
		t.Fatal("a fresh token was refused")
	}
	c.advance(ttl - time.Millisecond)
	if !i.Valid(token) {
		t.Error("refused a millisecond before the expiry")
	}
	c.advance(time.Millisecond)
	if i.Valid(token) {
		t.Error("accepted at the expiry")
	}
}

func TestValid_whenAnyCharacterChanged_thenRefused(t *testing.T) {
	i := issuer(newClock(), secretOf('a'), ttl)
	token, _ := i.Issue()
	// Every other character at every position: the expiry, the dot, and the signature with its last character, whose
	// spare bits a base64 decoder ignores.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_."
	for at := range len(token) {
		for _, r := range alphabet {
			if forged := token[:at] + string(r) + token[at+1:]; forged != token && i.Valid(forged) {
				t.Fatalf("accepted %q for %q", forged, token)
			}
		}
	}
}

func TestValid_whenExpiryMovedBack_thenRefused(t *testing.T) {
	c := newClock()
	i := issuer(c, secretOf('a'), ttl)
	old, _ := i.Issue()
	c.advance(ttl)
	fresh, _ := i.Issue()
	_, oldSig, _ := strings.Cut(old, ".")
	freshExp, _, _ := strings.Cut(fresh, ".")
	if i.Valid(freshExp + "." + oldSig) {
		t.Error("an expired token's signature was accepted for a new expiry")
	}
}

func TestValid_whenMalformed_thenRefused(t *testing.T) {
	i := issuer(newClock(), secretOf('a'), ttl)
	token, _ := i.Issue()
	exp, sig, _ := strings.Cut(token, ".")
	for name, bad := range map[string]string{
		"empty":             "",
		"dot":               ".",
		"garbage":           "not a token",
		"binary":            "\x00\xff.\xfe",
		"no signature":      exp,
		"empty signature":   exp + ".",
		"no expiry":         "." + sig,
		"padded":            token + "=",
		"third part":        token + ".x",
		"newline":           token + "\n",
		"very long":         strings.Repeat("9", 1<<20) + "." + sig,
		"signed non-number": "soon." + i.sign("soon"),
		"signed overflow":   "99999999999999999999." + i.sign("99999999999999999999"),
		// Signed, so only the length refuses it.
		"over the length": strings.Repeat("0", 10) + exp + "." + i.sign(strings.Repeat("0", 10)+exp),
	} {
		if i.Valid(bad) {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestValid_whenOtherSecret_thenRefused(t *testing.T) {
	c := newClock()
	a := issuer(c, secretOf('a'), ttl)
	token, _ := a.Issue()
	if !issuer(c, secretOf('a'), ttl).Valid(token) {
		t.Error("refused by another Issuer with the same secret")
	}
	if issuer(c, secretOf('b'), ttl).Valid(token) {
		t.Error("accepted under another secret")
	}
	// No secret is a random one per Issuer, never an empty key both share.
	r1, r2 := issuer(c, nil, ttl), issuer(c, nil, ttl)
	token, _ = r1.Issue()
	if !r1.Valid(token) || r2.Valid(token) {
		t.Errorf("random secrets: own token %v, the other's %v; want true, false", r1.Valid(token), r2.Valid(token))
	}
}

func TestValid_whenExpiryFurtherThanTTL_thenRefused(t *testing.T) {
	c := newClock()
	i := issuer(c, secretOf('a'), ttl)
	skewed, _ := issuer(c, secretOf('a'), ttl+maxSkew).Issue()
	if !i.Valid(skewed) {
		t.Error("refused a token from a clock within maxSkew")
	}
	long, _ := issuer(c, secretOf('a'), ttl+maxSkew+time.Millisecond).Issue()
	if i.Valid(long) {
		t.Error("accepted an expiry further ahead than TTL and maxSkew")
	}
	c.advance(time.Millisecond)
	if !i.Valid(long) {
		t.Error("refused a longer-lived token whose remaining life fits")
	}
}

func TestValid_whenTTLIsTheLongestDuration_thenAccepted(t *testing.T) {
	i := issuer(newClock(), secretOf('a'), math.MaxInt64)
	if token, _ := i.Issue(); !i.Valid(token) {
		t.Error("refused a fresh token: TTL and maxSkew overflowed")
	}
}

func TestNew_whenSecretChangedAfterwards_thenKeepsItsOwn(t *testing.T) {
	secret := secretOf('a')
	i := issuer(newClock(), secret, ttl)
	token, _ := i.Issue()
	clear(secret)
	if !i.Valid(token) {
		t.Error("the caller's slice is still the signing secret")
	}
}

func TestMiddleware(t *testing.T) {
	c := newClock()
	i := issuer(c, secretOf('a'), ttl)
	expired, _ := i.Issue()
	c.advance(ttl)
	valid, _ := i.Issue()
	for _, tt := range []struct {
		name, header, token string
		want                int
	}{
		{"valid", "X-Request-Token", valid, http.StatusOK},
		{"missing", "", "", http.StatusForbidden},
		{"other header", "Authorization", valid, http.StatusForbidden},
		{"expired", "X-Request-Token", expired, http.StatusForbidden},
		{"garbage", "X-Request-Token", "garbage", http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			h := i.Middleware("X-Request-Token")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			if tt.header != "" {
				r.Header.Set(tt.header, tt.token)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != tt.want || called != (tt.want == http.StatusOK) {
				t.Errorf("status %d, handler called %v; want %d", rec.Code, called, tt.want)
			}
			if want := `{"error":"invalid request token"}` + "\n"; !called && rec.Body.String() != want {
				t.Errorf("body = %q, want %q", rec.Body, want)
			}
		})
	}
}

func TestMisconfigurationPanics(t *testing.T) {
	for name, f := range map[string]func(){
		"no TTL":         func() { New(Options{}) },
		"negative TTL":   func() { New(Options{TTL: -time.Minute}) },
		"unitless TTL":   func() { New(Options{TTL: 300}) },
		"short secret":   func() { New(Options{TTL: ttl, Secret: []byte("hunter2")}) },
		"no header name": func() { New(Options{TTL: ttl}).Middleware("") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			f()
		}()
	}
}
