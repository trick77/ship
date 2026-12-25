package logging

import (
	"strings"
	"testing"
)

func TestRedactManyURLs(t *testing.T) {
	const n = 5000
	for in, want := range map[string]string{
		"postgres://u:hunter2@db/app ":     "postgres://" + Redacted + "@db/app ",
		"postgres://u:hun ter2@db:5432/a ": "postgres://" + Redacted + "@db:5432/a ",
		"https://u:hunter2@h\n":            "https://" + Redacted + "@h\n",
		"redis://db down ":                 "redis://db down ",
	} {
		if Redact(strings.Repeat(in, n)) != strings.Repeat(want, n) {
			t.Errorf("%d times %q: not each one is %q", n, in, want)
		}
	}
}

// Each URL looks ahead, for the end of its password; what that costs must not grow with the text behind it.
func TestRedactUserinfoIsLinear(t *testing.T) {
	const n = 5000
	for _, url := range []string{
		"postgres://u:hunter2@db/app ",
		"postgres://user:pass word ",
		"redis://db down ",
		"redis://db,",
		"http://[",
		`x://"@`,
		"x://a:1.",
		"x://",
	} {
		s := strings.Repeat(url, n)
		text := newURLText(s)
		for _, loc := range text.schemes {
			text.userinfoEnd(strings.ToLower(s[loc[0]:loc[1]]), loc[1])
		}
		if len(text.schemes) != n || text.steps < len(s)/2 {
			t.Fatalf("%q: %d URLs, %d steps: nothing was measured", url, len(text.schemes), text.steps)
		}
		if limit := 50 * len(s); text.steps > limit {
			t.Errorf("%q: %d steps for %d bytes, want at most %d", url, text.steps, len(s), limit)
		}
	}
}

// The two patterns mask as one would: the leftmost match first, then on from its end.
func TestRedactTokensNextToJWTs(t *testing.T) {
	const jwt = "eyJhbGci.eyJzdWIi.c2ln"
	for in, want := range map[string]string{
		strings.Repeat("eyJa-ghp_x-", 3):       strings.Repeat("eyJa-"+Redacted+"-", 3),
		"Bearer " + jwt + " " + jwt + " ghp_x": Redacted + " " + Redacted + " " + Redacted,
		jwt + "-bearer bearer hunter2 end":     Redacted + " " + Redacted + " end",
	} {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}
