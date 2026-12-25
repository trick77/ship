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
	// hostRE is a host with a port or path, as after a DSN's userinfo.
	hostRE = regexp.MustCompile("^(?:\\[[^\\]\\s]*\\]|[^\\s:/?#\"'`<>]+)(?::[0-9]|/)")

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
// quote, so it runs to the last @ of the word, and outside http(s) past a space if a host with a port or path follows;
// rather a masked host than half a password.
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
	web, first := scheme == "http://" || scheme == "https://", len(word)
	if web && portRE.MatchString(word) || strings.HasPrefix(word, "[") {
		return 0
	}
	at := userinfoEnd(word)
	if !web && !complete(word) {
		// An address in the text has an @ too: only a host with a port or path is the DSN's.
		line := candidate(rest, first)
		if i := userinfoEnd(line); i >= 0 && hostRE.MatchString(line[i+1:]) {
			at = i
		}
	}
	if at < 0 {
		return 0
	}
	// The colon after the user: one behind a slash belongs to the path, one behind a space to the text.
	colon := strings.IndexByte(rest[:at], ':')
	if colon < 0 || colon >= first || strings.ContainsAny(rest[:colon], "/?#") {
		return 0
	}
	return at
}

// userinfoEnd is the index of the @ before the host, -1 without one. Up to a quote first: it mostly ends the URL.
// Without an @ before it, it may be part of the password.
func userinfoEnd(s string) int {
	if i := strings.IndexAny(s, "\"'`<>"); i >= 0 {
		if at := strings.LastIndexByte(s[:i], '@'); at >= 0 {
			return at
		}
	}
	return strings.LastIndexByte(s, '@')
}

// complete reports whether a DSN ends with its first word, so an @ further on is the text's: it goes on after the host,
// or, without an @, is a host and port or a host and the colon before an error's text.
func complete(word string) bool {
	if i := strings.LastIndexByte(word, '@'); i >= 0 {
		return strings.ContainsAny(word[i+1:], "/?#:")
	}
	return portRE.MatchString(strings.TrimRight(word, ":.")) || strings.HasSuffix(word, ":")
}

// candidate is how far a DSN whose password holds a space may reach: to the end of the line or the next URL. first is
// the length of its first word.
func candidate(rest string, first int) string {
	end := len(rest)
	if i := strings.IndexAny(rest, "\r\n"); i >= 0 {
		end = i
	}
	if loc := schemeRE.FindStringIndex(rest[first:end]); loc != nil {
		end = first + loc[0]
	}
	return rest[:end]
}
