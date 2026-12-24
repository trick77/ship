package logging

import (
	"regexp"
	"strings"
)

// Redacted stands where Redact took a secret out.
const Redacted = "[redacted]"

var (
	schemeRE = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://`)
	// portRE is a host and its port, where a web URL's text has an @ further on: no password then.
	portRE = regexp.MustCompile("^(?:\\[[^\\]]*\\]|[^:/?#]*):[0-9]{1,5}(?:[/?#,;|)}\\]\"'`<>]|$)")

	secretRE = regexp.MustCompile(`(?i:\bbearer\s+)[A-Za-z0-9._~+/\-]+=*` + // Authorization header
		`|\b(?:gh[pousr]_|github_pat_)[A-Za-z0-9_]+` + // GitHub
		`|\bsk-[A-Za-z0-9_\-]{20,}` + // LLM providers
		`|\beyJ[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]*`) // JWT
)

// Redact masks what looks like a secret: a password in a URL, a bearer token, GitHub and LLM keys, a JWT. A shape it
// does not know passes, so it is a net under careful call sites, not a licence to log a token.
func Redact(s string) string {
	return secretRE.ReplaceAllLiteralString(redactUserinfo(s), Redacted)
}

// redactUserinfo masks user:password in URLs. A hand-written DSN's user or password may hold an unescaped @, / or
// quote, so it runs to the last @ of the word; rather a masked host than half a password.
func redactUserinfo(s string) string {
	var b strings.Builder
	for {
		loc := schemeRE.FindStringIndex(s)
		if loc == nil {
			break
		}
		b.WriteString(s[:loc[1]])
		scheme := strings.ToLower(s[loc[0]:loc[1]])
		s = s[loc[1]:]
		if n := userinfoLen(scheme, s); n > 0 {
			b.WriteString(Redacted)
			s = s[n:]
		}
	}
	b.WriteString(s)
	return b.String()
}

// userinfoLen is the length of the user:password rest starts with, what follows scheme; 0 is none.
func userinfoLen(scheme, rest string) int {
	word := rest
	if i := strings.IndexAny(word, " \t\r\n"); i >= 0 {
		word = word[:i]
	}
	if (scheme == "http://" || scheme == "https://") && portRE.MatchString(word) || strings.HasPrefix(word, "[") {
		return 0
	}
	// Up to a quote first: it mostly ends the URL. Without an @ before it, it may be part of the password.
	at := -1
	if i := strings.IndexAny(word, "\"'`<>"); i >= 0 {
		at = strings.LastIndexByte(word[:i], '@')
	}
	if at < 0 {
		at = strings.LastIndexByte(word, '@')
	}
	if at < 0 {
		return 0
	}
	// The colon after the user: one behind a slash belongs to the path.
	colon := strings.IndexByte(word[:at], ':')
	if colon < 0 || strings.ContainsAny(word[:colon], "/?#") {
		return 0
	}
	return at
}
