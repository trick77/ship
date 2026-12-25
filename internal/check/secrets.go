package check

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/trick77/ship/internal/gitx"
)

// secretRe matches the key shapes the family's code talks to: sk-… (OpenAI, Z.ai, MiMo, LiteLLM, Anthropic), tp-…
// (MiMo Token Plan), xai-… (xAI), GitHub tokens, AWS access key ids, Slack tokens, Google API keys, Telegram bot
// tokens, a PEM private key file. Only shapes a vendor fixes: a length bound keeps prose like "sk-" from tripping it,
// the word boundary keeps http-… and disk-… out. No guess at "a long random string after api_key =": that flags
// every fixture and teaches people to mark lines without reading them.
//
// The PEM header counts only alone on its line, indented or not, as a key file or a YAML block has it: inside a
// string it is a redaction test's fixture (18 lines in four of the family's repos, none of them a key). An xAI key
// has no hyphen after its prefix, which keeps model names (xai-grok-4-fast-reasoning) out; a Slack token's first
// segment is digits, which keeps xoxb-your-bot-token out.
var secretRe = regexp.MustCompile(`\b(?:sk|tp)-[A-Za-z0-9_-]{16,}|\bxai-[A-Za-z0-9]{40,}|\bgh[pousr]_[A-Za-z0-9]{36,}|` +
	`\bgithub_pat_[A-Za-z0-9_]{22,}|\bAKIA[0-9A-Z]{16}\b|` +
	`^\s*-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----\s*$|\bxox[abeprs]-[0-9]{6,}-[A-Za-z0-9-]{10,}|` +
	`\bAIza[0-9A-Za-z_-]{35}|` +
	`[0-9]{8,10}:AA[A-Za-z0-9_-]{33}`) // no \b: a Telegram URL reads /bot<id>:<secret>

// AllowSecret on a line exempts it from the secret scan: a fixture or a documented example, never a real key.
const AllowSecret = "ship:allow-secret" //nolint:gosec // a marker, not a credential

// secrets refuses API keys and .env files on their way to origin: the whole tree (tracked and untracked, as check
// tests it), and every line and message the commits not yet on origin/<base> add, since a key added in one commit
// and removed in the next is clean at the tip but still reaches origin in history. Hits print redacted: a CI log
// must not spread the key further.
func (r runner) secrets() error {
	files, err := gitx.Files(r.root)
	if err != nil {
		return err
	}
	var hits []string
	for f := range files {
		if isEnv(f) {
			hits = append(hits, f+": .env in the tree (keys belong in the environment; gitignore it)")
			continue
		}
		b, err := readText(filepath.Join(r.root, f))
		if err != nil {
			return err
		}
		hits = append(hits, scanSecrets(f, b)...)
	}
	if r.noBase {
		fmt.Printf("ship: secret scan: the tree and every commit of HEAD, no origin/%s yet\n", r.c.Base)
	}
	h, err := r.historySecrets(r.commits())
	if err != nil {
		return err
	}
	hits = append(hits, h...)
	if len(hits) > 0 {
		return fmt.Errorf("%d secret-shaped hit(s); rewrite them out (history: %s), or mark a "+
			"fixture line %s:\n  %s", len(hits), r.reword(), AllowSecret, strings.Join(sortedUnique(hits), "\n  "))
	}
	return nil
}

// historySecrets scans what the commits of rng add: files named .env, added lines, commit messages. Merges count
// with their own changes (first parent); renames show as adds, so a .env renamed into place is caught. With no base
// the root commit is in rng: --root shows what it adds whatever log.showRoot says.
func (r runner) historySecrets(rng string) ([]string, error) {
	var hits []string
	log := func(args ...string) []string {
		args = append([]string{"-c", "core.quotePath=false", "log"}, args...)
		if r.noBase {
			args = append(args, "--root")
		}
		return append(args, rng)
	}
	// -z: git C-quotes a name holding a quote or backslash otherwise, its closing quote hides the .env.
	added, err := gitx.GitZ(r.root, log("-z", "--format=", "--name-only", "--diff-filter=A", "--no-renames",
		"--diff-merges=first-parent")...)
	if err != nil {
		return nil, err
	}
	for _, f := range added {
		if isEnv(f) {
			hits = append(hits, f+": a commit not yet on origin adds .env")
		}
	}
	msgs, err := gitx.Messages(r.root, rng)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		hits = append(hits, scanSecrets("commit message", []byte(strings.TrimLeft(m, "\n")))...)
	}
	// --text, --no-textconv: a .gitattributes (-diff, binary, a textconv) would hide a file's lines. Real binaries are
	// scanned with it, unlike in the tree, on purpose: a key pushed inside one stays in origin's history.
	patch, err := gitx.Git(r.root, log("-p", "-U0", "--inter-hunk-context=0", "--no-color", "--no-ext-diff", "--text", "--no-textconv", "--no-renames",
		"--diff-merges=first-parent", "--src-prefix=a/", "--dst-prefix=b/", "--format=commit %h")...)
	if err != nil {
		return nil, err
	}
	h, err := scanPatch(patch)
	return append(hits, h...), err
}

// scanPatch scans the + lines of git log -p output, naming each hit by commit and file. Hunk bodies go by their line
// counts (gitx.WalkDiff): an added "++ x" reads "+++ x" and must not pass for a file header.
func scanPatch(patch string) ([]string, error) {
	var hits []string
	commit, file := "", ""
	err := gitx.WalkDiff(patch, func(line string) {
		if c, ok := strings.CutPrefix(line, "commit "); ok {
			commit = c
		} else if h, ok := strings.CutPrefix(line, "+++ "); ok {
			file = gitx.DiffPath(h)
		}
	}, func(line string, _ int) {
		// Without the diff marker: the PEM header is anchored to the start of the file's own line.
		if m := secretIn(strings.TrimPrefix(line, "+")); m != "" {
			hits = append(hits, fmt.Sprintf("commit %s %s: %s", commit, file, m))
		}
	})
	return hits, err
}

// scanSecrets returns name:line: <redacted match> for every unmarked line of b holding a key shape.
func scanSecrets(name string, b []byte) []string {
	var hits []string
	for i, line := range strings.Split(string(b), "\n") {
		if m := secretIn(line); m != "" {
			hits = append(hits, fmt.Sprintf("%s:%d: %s", name, i+1, m))
		}
	}
	return hits
}

// secretIn is the line's first key shape, redacted, "" for none or a marked line.
func secretIn(line string) string {
	m := secretRe.FindString(line)
	if m == "" || strings.Contains(line, AllowSecret) {
		return ""
	}
	return m[:min(len(m), 6)] + "…"
}

// isEnv matches .env at any depth, as a .gitignore `.env` does; .env.example and the like are fine.
func isEnv(f string) bool { return path.Base(f) == ".env" }

// readText reads a regular file's text; binaries (a NUL in the first 8000 bytes, git's test), symlinks and files
// gone since git listed them read as nothing.
func readText(p string) ([]byte, error) {
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, nil //nolint:nilerr // vanished or not a file: nothing to scan
	}
	b, err := os.ReadFile(p) //nolint:gosec // a file git lists in the repo
	if err != nil {
		return nil, err
	}
	if bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
		return nil, nil
	}
	return b, nil
}

func sortedUnique(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	slices.Sort(out)
	return out
}
