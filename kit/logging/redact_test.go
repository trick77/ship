package logging

import (
	"strings"
	"testing"
)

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
		if !MayRedact(in) {
			t.Errorf("MayRedact(%q) = false, but Redact changes it", in)
		}
	}
}

// shapeExamples has a secret for each trigger of shapes.
var shapeExamples = map[string]string{
	"bearer":      "Authorization: bearer xyz",
	"ghp_":        "token ghp_x",
	"gho_":        "token gho_x",
	"ghu_":        "token ghu_x",
	"ghs_":        "token ghs_x",
	"ghr_":        "token ghr_x",
	"github_pat_": "token github_pat_x",
	"sk-":         "key sk-abcdefghijklmnopqrst", // ship:allow-secret
	"eyJ":         "t=eyJhbGci.eyJzdWIi.c2ln",
}

// moreSecrets are secrets besides shapeExamples: URL passwords and other spellings.
var moreSecrets = []string{
	"dial postgres://u:hunter2@db/app",
	"HTTPS://u:pw@h",
	"postgres://u:p@s w@db/app",
	"BeArEr xyz",
	"BEARER\txyz==",
	"bear Bear bearer Bearer xyz",
	"b B bearer\nxyz",
}

const plainECS = `{"@timestamp":"2026-01-02T03:04:05.678Z","log.level":"info","message":"request done",` +
	`"ecs.version":"8.11.0","service.name":"backend","service.version":"1.2.3","log.logger":"http",` +
	`"labels":{"method":"GET","path":"/api/v1/jobs","status":200,"took_ms":12,"bytes":48213,"job":"rebuild",` +
	`"worker":"big-3","remote":"192.0.2.17"}}`

func TestMayRedactKnowsEveryShape(t *testing.T) {
	for _, sh := range shapes {
		if len(sh.triggers) == 0 {
			t.Errorf("%s: no trigger", sh.pattern)
		}
		for _, trigger := range sh.triggers {
			if sh.fold && strings.Trim(trigger, "abcdefghijlmnopqrtuvwxyz") != "" {
				t.Errorf("%q: a folded trigger is lower case, without k and s", trigger)
			}
			in, ok := shapeExamples[trigger]
			if !ok {
				t.Errorf("%q: no example", trigger)
				continue
			}
			if !strings.Contains(in, trigger) {
				t.Errorf("%q: not in its example %q", trigger, in)
			}
			if Redact(in) == in {
				t.Errorf("Redact(%q) changes nothing", in)
			}
			if !MayRedact(in) {
				t.Errorf("MayRedact(%q) = false", in)
			}
		}
	}
	for _, in := range moreSecrets {
		if Redact(in) == in {
			t.Errorf("Redact(%q) changes nothing", in)
		}
		if !MayRedact(in) {
			t.Errorf("MayRedact(%q) = false", in)
		}
	}
}

func TestShapePatterns(t *testing.T) {
	const secret = `(?i:\bbearer\s+)[A-Za-z0-9._~+/\-]+=*` +
		`|\b(?:gh[pousr]_|github_pat_)[A-Za-z0-9_]+` +
		`|\bsk-[A-Za-z0-9_\-]{20,}`
	if got := secretRE.String(); got != secret {
		t.Errorf("secretRE = %s, want %s", got, secret)
	}
	const jwt = `\beyJ[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]*`
	if got := jwtRE.String(); got != jwt {
		t.Errorf("jwtRE = %s, want %s", got, jwt)
	}
	const scheme = `[A-Za-z][A-Za-z0-9+.\-]*://`
	if got := schemeRE.String(); got != scheme {
		t.Errorf("schemeRE = %s, want %s", got, scheme)
	}
}

func TestMayRedactPassesPlainText(t *testing.T) {
	for _, in := range []string{
		"", "b", "B", "bear", "gh_", "sk", "ey", "beare", "a bEARe", ":/",
		"listening on :8080",
		"mail from jan@example.com: 3 jobs, big Backlog",
		plainECS,
	} {
		if MayRedact(in) {
			t.Errorf("MayRedact(%q) = true", in)
		}
		if got := Redact(in); got != in {
			t.Errorf("Redact(%q) = %q", in, got)
		}
	}
}

func TestMayRedactDoesNotAllocate(t *testing.T) {
	if n := testing.AllocsPerRun(100, func() { MayRedact(plainECS) }); n != 0 {
		t.Errorf("%v allocations, want 0", n)
	}
}

func FuzzMayRedact(f *testing.F) {
	for _, in := range shapeExamples {
		f.Add(in)
	}
	for _, in := range moreSecrets {
		f.Add(in)
	}
	f.Add(plainECS)
	f.Fuzz(func(t *testing.T, s string) {
		if MayRedact(s) {
			return
		}
		if got := Redact(s); got != s {
			t.Errorf("MayRedact(%q) = false, but Redact makes it %q", s, got)
		}
	})
}
