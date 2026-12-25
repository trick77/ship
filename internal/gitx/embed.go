package gitx

import (
	"errors"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// EmbeddedBy lists the Go files with a //go:embed pattern taking one of files (repo-relative): by name, by glob or
// with its dir. Tracked and untracked, non-ignored Go files.
func EmbeddedBy(root string, files []string) ([]string, error) {
	// -z: "file NUL line", one match per line. --no-color: color.ui=always would put escape codes into both.
	out, err := Git(root, "grep", "--no-color", "-z", "-I", "--untracked", "-E", `^[[:space:]]*//go:embed[[:space:]]`,
		"--", "*.go")
	if err != nil {
		return nil, NilIfNoMatch(err)
	}
	var by []string
	for _, m := range strings.Split(out, "\n") {
		file, line, _ := strings.Cut(m, "\x00")
		if !slices.Contains(by, file) &&
			slices.ContainsFunc(files, func(f string) bool { return embeds(path.Dir(file), line, f) }) {
			by = append(by, file)
		}
	}
	return by, nil
}

// NilIfNoMatch is err, nil for git grep's exit 1: nothing matched, not a failure.
func NilIfNoMatch(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return nil
	}
	return err
}

// embeds reports whether the //go:embed line of a Go file in dir takes file: a pattern (quoted or not, all: or not)
// matching it or a dir above it, which go:embed takes whole.
func embeds(dir, line, file string) bool {
	_, pats, _ := strings.Cut(strings.TrimSpace(line), "//go:embed")
	for p := ""; ; {
		if p, pats = nextPattern(pats); p == "" {
			return false
		}
		pat := path.Join(dir, strings.TrimPrefix(p, "all:"))
		for f := file; f != "." && f != "/"; f = path.Dir(f) {
			if ok, _ := path.Match(pat, f); ok {
				return true
			}
		}
	}
}

// nextPattern cuts the first pattern off a //go:embed line, unquoted: a quoted one may hold spaces. "" at the end.
func nextPattern(s string) (pattern, rest string) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, `"`) || strings.HasPrefix(s, "`") {
		if q, err := strconv.QuotedPrefix(s); err == nil {
			if p, err := strconv.Unquote(q); err == nil && p != "" {
				return p, s[len(q):]
			}
		}
	}
	end := strings.IndexFunc(s, unicode.IsSpace)
	if end < 0 {
		end = len(s)
	}
	return s[:end], s[end:]
}
