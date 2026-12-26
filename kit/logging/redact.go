package logging

import (
	"regexp"
	"sort"
	"strings"
)

// Redacted stands where Redact took a secret out.
const Redacted = "[redacted]"

// shape is one kind of secret redactTokens masks.
type shape struct {
	triggers []string // every match of pattern contains one of them
	fold     bool     // triggers match in any case; they are lower case, without k and s (those fold beyond ASCII)
	in       shapeRE
	pattern  string
}

// shapeRE names the regexp a shape is part of.
type shapeRE int

const (
	inSecretRE shapeRE = iota
	inJWTRE
)

// schemeEnd is the trigger of URL passwords: without it schemeRE finds nothing and redactUserinfo changes nothing.
const schemeEnd = "://"

// shapes is what secretRE and jwtRE are built from and MayRedact looks for: a new shape goes here, so it is in both.
var shapes = []shape{
	// Authorization header
	{triggers: []string{"bearer"}, fold: true, in: inSecretRE, pattern: `(?i:\bbearer\s+)[A-Za-z0-9._~+/\-]+=*`},
	// GitHub
	{triggers: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"}, in: inSecretRE,
		pattern: `\b(?:gh[pousr]_|github_pat_)[A-Za-z0-9_]+`},
	// LLM providers
	{triggers: []string{"sk-"}, in: inSecretRE, pattern: `\bsk-[A-Za-z0-9_\-]{20,}`},
	// JWT
	{triggers: []string{"eyJ"}, in: inJWTRE, pattern: `\beyJ[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]*`},
}

var (
	schemeRE = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*` + schemeEnd)

	secretRE = compileShapes(inSecretRE)
	// jwtRE is apart from secretRE: looking for its dots, each match of another pattern would scan the whole word again.
	jwtRE = compileShapes(inJWTRE)
)

// compileShapes is the regexp of the shapes in re, as alternatives in the table's order.
func compileShapes(re shapeRE) *regexp.Regexp {
	var patterns []string
	for _, sh := range shapes {
		if sh.in == re {
			patterns = append(patterns, sh.pattern)
		}
	}
	return regexp.MustCompile(strings.Join(patterns, "|"))
}

// MayRedact reports whether Redact could change s or any substring of s. False: Redact(t) == t for s and every
// substring t of s. True promises nothing: it only looks for the literals a secret must contain. Cheap, linear in s and
// without allocation, to spare most texts Redact.
//
// It holds for the bytes of s only, not for a text s encodes: in a JSON line an escape (\/, \u002f) can hide a literal
// that the decoded string has. Who masks decoded strings asks about those, or sends a line with such an escape to Redact.
func MayRedact(s string) bool {
	if strings.Contains(s, schemeEnd) {
		return true
	}
	for i := range shapes {
		for _, trigger := range shapes[i].triggers {
			if strings.Contains(s, trigger) || shapes[i].fold && containsFold(s, trigger) {
				return true
			}
		}
	}
	return false
}

// containsFold reports whether s contains lower, a lower-case ASCII word, in any case.
func containsFold(s, lower string) bool {
	for _, first := range [2]byte{lower[0], lower[0] - 'a' + 'A'} {
		for from := 0; ; from++ {
			i := strings.IndexByte(s[from:], first)
			if i < 0 {
				break
			}
			from += i
			if len(s)-from < len(lower) {
				break
			}
			if strings.EqualFold(s[from:from+len(lower)], lower) {
				return true
			}
		}
	}
	return false
}

// Redact masks what looks like a secret: a password in a URL, a bearer token, GitHub and LLM keys, a JWT. A shape it
// does not know passes, so it is a net under careful call sites, not a licence to log a token. Its cost is linear in s:
// Splunk values come at any length.
func Redact(s string) string {
	return redactTokens(redactUserinfo(s))
}

// redactTokens masks what secretRE and jwtRE match, the leftmost first, as one pattern of both would. Each searches on
// only once its last match is behind.
func redactTokens(s string) string {
	// Cutting s behind a match moves no \b: every match takes the word characters that follow, or ends in =.
	find := func(re *regexp.Regexp, from int) (start, end int) {
		if loc := re.FindStringIndex(s[from:]); loc != nil {
			return from + loc[0], from + loc[1]
		}
		return len(s), len(s)
	}
	secret, secretEnd := find(secretRE, 0)
	jwt, jwtEnd := find(jwtRE, 0)
	if secret == len(s) && jwt == len(s) {
		return s
	}
	var b strings.Builder
	done := 0
	for secret < len(s) || jwt < len(s) {
		start, end := secret, secretEnd
		if jwt < secret {
			start, end = jwt, jwtEnd
		}
		b.WriteString(s[done:start])
		b.WriteString(Redacted)
		done = end
		if secret < done {
			secret, secretEnd = find(secretRE, done)
		}
		if jwt < done {
			jwt, jwtEnd = find(jwtRE, done)
		}
	}
	b.WriteString(s[done:])
	return b.String()
}

// redactUserinfo masks user:password in URLs. A hand-written DSN's user or password may hold an unescaped @, / or
// quote, so it runs to the last @ of the word, and outside http(s) past a space if a host with a port or path follows;
// rather a masked host than half a password.
func redactUserinfo(s string) string {
	t := newURLText(s)
	if len(t.schemes) == 0 {
		return s
	}
	var b strings.Builder
	done := 0
	for _, loc := range t.schemes {
		if loc[0] < done {
			continue // Part of the password before.
		}
		b.WriteString(s[done:loc[1]])
		done = loc[1]
		if end := t.userinfoEnd(strings.ToLower(s[loc[0]:loc[1]]), done); end > done {
			b.WriteString(Redacted)
			done = end
		}
	}
	b.WriteString(s[done:])
	return b.String()
}

// urlText is a text and the positions of what bounds its URLs, collected in one pass: a URL may reach to the end of the
// text, so scanning ahead from each one is quadratic in a text full of them.
type urlText struct {
	s       string
	schemes [][]int
	ats     []int // @
	delims  []int // : / ? #
	quotes  []int // " ' ` < >
	closes  []int // ]
	spaces  []int // line ends included
	lines   []int // line ends
	steps   int   // bytes and positions looked at, for the test of the linear cost
}

func newURLText(s string) *urlText {
	t := &urlText{s: s, schemes: schemeRE.FindAllStringIndex(s, -1)}
	if len(t.schemes) == 0 {
		return t
	}
	for i := t.schemes[0][1]; i < len(s); i++ {
		t.steps++
		switch s[i] {
		case '@':
			t.ats = append(t.ats, i)
		case ':', '/', '?', '#':
			t.delims = append(t.delims, i)
		case '"', '\'', '`', '<', '>':
			t.quotes = append(t.quotes, i)
		case ']':
			t.closes = append(t.closes, i)
		case '\r', '\n':
			t.lines = append(t.lines, i)
			t.spaces = append(t.spaces, i)
		case ' ', '\t':
			t.spaces = append(t.spaces, i)
		}
	}
	return t
}

// next is the first of the positions in [from, end), end without one.
func (t *urlText) next(positions []int, from, end int) int {
	i := sort.Search(len(positions), func(i int) bool { t.steps++; return positions[i] >= from })
	if i < len(positions) && positions[i] < end {
		return positions[i]
	}
	return end
}

// last is the last of the positions in [from, end), -1 without one.
func (t *urlText) last(positions []int, from, end int) int {
	i := sort.Search(len(positions), func(i int) bool { t.steps++; return positions[i] >= end })
	if i > 0 && positions[i-1] >= from {
		return positions[i-1]
	}
	return -1
}

// userinfoEnd is the end of the user:password starting at from, behind scheme; 0 is none.
func (t *urlText) userinfoEnd(scheme string, from int) int {
	word := t.next(t.spaces, from, len(t.s))
	web := scheme == "http://" || scheme == "https://"
	// A web URL with a host and port, where its text has an @ further on: no password then.
	if web && t.hostPort(from, word, false) || from < word && t.s[from] == '[' {
		return 0
	}
	at := t.lastAt(from, word)
	if !web && !t.complete(from, word) {
		// An address in the text has an @ too: only a host with a port or path is the DSN's.
		end := t.candidate(from, word)
		if i := t.lastAt(from, end); i >= 0 && t.host(i+1, end) {
			at = i
		}
	}
	if at < 0 {
		return 0
	}
	// The colon after the user: one behind a slash belongs to the path, one behind a space to the text.
	end := min(at, word)
	if colon := t.next(t.delims, from, end); colon == end || t.s[colon] != ':' {
		return 0
	}
	return at
}

// lastAt is the index of the @ before the host in [from, end), -1 without one. Up to a quote first: it mostly ends the
// URL. Without an @ before it, it may be part of the password.
func (t *urlText) lastAt(from, end int) int {
	if at := t.last(t.ats, from, t.next(t.quotes, from, end)); at >= 0 {
		return at
	}
	return t.last(t.ats, from, end)
}

// complete reports whether a DSN ends with its first word [from, word), so an @ further on is the text's: it goes on
// after the host, or, without an @, is a host and port or a host and the colon before an error's text.
func (t *urlText) complete(from, word int) bool {
	if i := t.last(t.ats, from, word); i >= 0 {
		return t.next(t.delims, i, word) < word
	}
	return t.hostPort(from, word, true) || from < word && t.s[word-1] == ':'
}

// candidate is how far a DSN whose password holds a space may reach: to the end of the line or the next URL. word is
// the end of its first word.
func (t *urlText) candidate(from, word int) int {
	end := t.next(t.lines, from, len(t.s))
	i := sort.Search(len(t.schemes), func(i int) bool { t.steps++; return t.schemes[i][0] >= word })
	if i < len(t.schemes) {
		end = min(end, t.schemes[i][0])
	}
	return end
}

// hostPort reports whether [from, end) starts with a host and its port. With text, colons and dots at the end are not
// the URL's.
func (t *urlText) hostPort(from, end int, text bool) bool {
	colon := t.next(t.delims, from, end)
	if colon == end || t.s[colon] != ':' {
		return false
	}
	i := colon + 1
	for i < end && i <= colon+6 && isDigit(t.s[i]) {
		i++
	}
	if n := i - colon - 1; n < 1 || n > 5 {
		return false
	}
	if i < end && strings.IndexByte("/?#,;|)}]\"'`<>", t.s[i]) >= 0 {
		return true
	}
	for text && i < end && (t.s[i] == ':' || t.s[i] == '.') {
		t.steps++
		i++
	}
	return i == end
}

// host reports whether [from, end) starts with a host with a port or path, as after a DSN's userinfo.
func (t *urlText) host(from, end int) bool {
	portOrPath := func(i int) bool {
		return i < end && t.s[i] == '/' || i+1 < end && t.s[i] == ':' && isDigit(t.s[i+1])
	}
	space := t.next(t.spaces, from, end)
	if from < end && t.s[from] == '[' {
		if i := t.next(t.closes, from, space); i < space && portOrPath(i+1) {
			return true
		}
	}
	i := min(space, t.next(t.delims, from, end), t.next(t.quotes, from, end))
	return i > from && portOrPath(i)
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }
