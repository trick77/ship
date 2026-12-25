package migrate

import (
	"regexp"
	"strings"
)

// goose's annotations, each on a line of its own, indented or not: StatementBegin and StatementEnd stand around a
// statement with semicolons of its own.
const gooseBegin = "-- +goose StatementBegin"

var (
	gooseEndRE = regexp.MustCompile(`\n[ \t]*-- \+goose StatementEnd`)
	// A BOM before Up is let through: unmatched, the whole file would run, its Down included.
	gooseUpRE   = regexp.MustCompile(`(?m)^\x{FEFF}?[ \t]*-- \+goose Up\b`)
	gooseDownRE = regexp.MustCompile(`(?m)^[ \t]*-- \+goose Down\b`)
)

// splitStatements splits body on top-level semicolons, never on one inside a single-quoted literal (an E'…' one with
// its backslash escapes), a double-quoted identifier, a dollar-quoted block (tagged or not), a line comment or a block
// comment (nested when the dialect has them so). Empty and comment-only statements are dropped, so a trailing semicolon or a
// closing comment does not become a blank Exec. A block between goose's StatementBegin and StatementEnd lines is one
// statement whatever it holds: a trigger's body has semicolons of its own.
func splitStatements(body string, nested bool) []string {
	var stmts []string
	var cur strings.Builder
	code := false // cur holds more than whitespace and comments

	end := func() {
		if code {
			stmts = append(stmts, strings.TrimSpace(cur.String()))
		}
		cur.Reset()
		code = false
	}

	n := len(body)
	for i := 0; i < n; i++ {
		c := body[i]
		switch {
		case c == '-' && strings.HasPrefix(body[i:], gooseBegin) && startsLine(body, i):
			end()
			block, next := body[i+len(gooseBegin):], n
			if loc := gooseEndRE.FindStringIndex(block); loc != nil {
				block, next = block[:loc[0]], i+len(gooseBegin)+loc[1]
			}
			if len(splitStatements(block, nested)) > 0 { // comments alone are none
				stmts = append(stmts, strings.TrimSpace(block))
			}
			i = next - 1
		case c == '-' && i+1 < n && body[i+1] == '-':
			j := strings.IndexByte(body[i:], '\n')
			if j < 0 {
				j = n - i - 1
			}
			cur.WriteString(body[i : i+j+1])
			i += j
		case c == '/' && i+1 < n && body[i+1] == '*':
			j := blockCommentEnd(body, i, nested)
			cur.WriteString(body[i:j])
			i = j - 1
		case c == '\'':
			j := quotedEnd(body, i, c, escapeString(body, i))
			cur.WriteString(body[i:j])
			i, code = j-1, true
		case c == '"':
			j := quotedEnd(body, i, c, false)
			cur.WriteString(body[i:j])
			i, code = j-1, true
		case c == '$' && (i == 0 || !identByte(body[i-1])):
			tag, ok := dollarQuoteTag(body[i:])
			if !ok {
				cur.WriteByte(c)
				code = true
				continue
			}
			j := n
			if k := strings.Index(body[i+len(tag):], tag); k >= 0 {
				j = i + len(tag) + k + len(tag)
			}
			cur.WriteString(body[i:j])
			i, code = j-1, true
		case c == ';':
			end()
		default:
			cur.WriteByte(c)
			if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
				code = true
			}
		}
	}
	end()
	return stmts
}

// startsLine reports whether only blanks stand before body[i] on its line.
func startsLine(body string, i int) bool {
	before := strings.TrimRight(body[:i], " \t")
	return before == "" || before[len(before)-1] == '\n'
}

// blockCommentEnd is the index just past the block comment opening at body[i], inner ones included when nested;
// len(body) when it never closes.
func blockCommentEnd(body string, i int, nested bool) int {
	if !nested {
		if j := strings.Index(body[i+2:], "*/"); j >= 0 {
			return i + 2 + j + 2
		}
		return len(body)
	}
	depth := 0
	for n := len(body); i < n; i++ {
		switch {
		case body[i] == '/' && i+1 < n && body[i+1] == '*':
			depth++
			i++
		case body[i] == '*' && i+1 < n && body[i+1] == '/':
			depth--
			i++
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(body)
}

// quotedEnd is the index just past the quoted run opening at body[i] with q: a doubled q is an escaped one, and with
// backslash set a backslash escapes the byte after it. len(body) when it never closes.
func quotedEnd(body string, i int, q byte, backslash bool) int {
	n := len(body)
	for i++; i < n; i++ {
		switch body[i] {
		case '\\':
			if backslash {
				i++
			}
		case q:
			if i+1 < n && body[i+1] == q {
				i++
				continue
			}
			return i + 1
		}
	}
	return n
}

// escapeString reports whether the quote at body[i] opens an E'…' string: an E (either case) right before it that
// is a token of its own, not the end of an identifier (name'…' is no escape string).
func escapeString(body string, i int) bool {
	return i > 0 && (body[i-1] == 'E' || body[i-1] == 'e') && (i == 1 || !identByte(body[i-2]))
}

// identByte reports whether b can continue an identifier: a letter, digit, _, $ or a byte of a multi-byte rune. A $
// after one is part of the name (a$b$c), never a dollar quote.
func identByte(b byte) bool {
	return b == '_' || b == '$' || b >= 0x80 || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// dollarQuoteTag reports whether s begins with a dollar-quote opener ($$ or $tag$) and returns it. A tag starts with
// a letter or _, never a digit: $1 is a parameter.
func dollarQuoteTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '$' {
			return s[:i+1], true
		}
		letter := c == '_' || c >= 0x80 || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !letter && (i == 1 || c < '0' || c > '9') {
			return "", false
		}
	}
	return "", false
}
