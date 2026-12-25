// Package check runs the gate: everything CI checks, in one order, on this machine first.
package check

import (
	"bufio"
	"bytes"
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/conform"
	"github.com/trick77/ship/internal/cover"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/pins"
	"github.com/trick77/ship/internal/release"
	"github.com/trick77/ship/internal/subject"
)

// PRTitle names the env var the Check workflow puts a pull request's title in: a squash merge makes the title
// master's commit subject, so it is checked with the branch's own.
const PRTitle = "SHIP_PR_TITLE"

// PRFork is "true" in the Check workflow for a pull request from a fork: the squash merge keeps only the title, so
// an outside contributor's branch subjects are not checked, the title alone is.
const PRFork = "SHIP_PR_FORK"

// SkipPatch in a commit message on the branch skips the patch gate (a mass reformat or rename adds no logic, but
// every touched line would count). The floor still applies.
const SkipPatch = "[skip patch-coverage]"

// repoSteps is the step of ship.yaml's steps:, the one that runs after docs only, too.
const repoSteps = "repo steps"

// Run runs the whole gate in root and stops at the first failure. pushing: the remote refs the push writes (the
// pre-push hook's, refs/heads/<name>), none by hand.
func Run(root string, c *config.Config, pushing ...string) error {
	start := time.Now()
	r := runner{root: root, c: c, pushing: pushing, fails: &failures{}}
	// The postgres container lives from its step to the end of go test, and never past check, failed or not.
	var pgEnv []string
	stopPG := func() {}
	defer func() { stopPG() }()
	steps := []struct {
		name string
		fn   func() error
	}{
		// First: a drifted copy or a forgotten adoption step fails before anything slow runs.
		{"conform", func() error { return conform.Run(root, c, conform.Options{}) }},
		// ship's own git calls keep git's repo variables (a --git-dir/--work-tree repo needs them); only the
		// tests and steps check runs lose them.
		{"fetch origin/" + c.Base, func() (err error) {
			r.noBase, err = r.fetch()
			return err
		}},
		// Closures, not method values: r.subjects would copy r here, before the fetch sets noBase.
		{"commit subjects", func() error { return r.subjects() }},
		{"secret scan", func() error { return r.secrets() }},
		// A push of docs alone (docsOnly) skips every step below but the repo's own: nothing else reads docs, and a
		// repo step may (loom's model-name check greps README and AGENTS.md).
		{"docs only", func() (err error) {
			r.docs, err = r.docsOnly()
			return err
		}},
		{"ui embed", r.cleanEmbed},
		{"ui build", r.uiBuild},
		{"npm audit", r.npmAudit},
		{"go modules", r.goModules},
		{"gofmt", r.goOnly(r.gofmt)},
		{"go mod verify", r.goOnly(r.modVerify)},
		{"go mod tidy", r.goOnly(r.modTidy)},
		{"go build", r.goOnly(func() error {
			return r.eachModule(func(dir string) error { return r.goIn(dir, "build", "./...") })
		})},
		// After the build, so a compile error reads as go's, not govulncheck's; before lint and tests, so a
		// known-vulnerable dependency fails in seconds, not after the test minutes.
		{"govulncheck " + pins.Govulncheck, r.goOnly(r.vuln)},
		{"golangci-lint " + c.Lint, r.goOnly(r.lint)},
		{"ui lint", r.uiLint},
		{"shellcheck", r.shellcheck},
		{repoSteps, r.extra},
		// Postgres is go test's database: none without Go.
		{"postgres", r.goOnly(func() (err error) {
			pgEnv, stopPG, err = r.postgres()
			return err
		})},
		{"go test", r.goOnly(func() error {
			defer stopPG()
			return r.goTest(pgEnv...)
		})},
		{"ui test", r.uiTest},
		{"coverage", func() error { return r.gates() }},
	}
	rec := Record{Started: start, Result: "fail"}
	rec.Head, _ = gitx.Head(root)
	// Before any step: the UI build and the tests write files of their own.
	status, err := gitx.Dirty(root)
	rec.Dirty = err != nil || status != ""
	if c.HasGo(root) {
		for _, m := range r.modules() {
			if p, err := modulePath(filepath.Join(root, m, "go.mod")); err == nil {
				r.fails.modules = append(r.fails.modules, p)
			}
		}
	}
	defer func() {
		rec.Ended, rec.Failed = time.Now(), r.fails.all()
		writeRecord(root, rec)
	}()
	for _, s := range steps {
		if r.docs && s.name != repoSteps {
			rec.Steps = append(rec.Steps, Step{Name: s.name, Status: "skipped"})
			continue
		}
		fmt.Printf("== %s ==\n", s.name)
		r.fails.setStep(s.name)
		err := s.fn()
		rec.Steps = append(rec.Steps, r.fails.takeSubs()...)
		if err != nil {
			rec.Steps = append(rec.Steps, Step{Name: s.name, Status: "fail"})
			return fmt.Errorf("%s: %w", s.name, err)
		}
		rec.Steps = append(rec.Steps, Step{Name: s.name, Status: "pass"})
	}
	rec.Result = "pass"
	fmt.Printf("ship: check passed in %s\n", time.Since(start).Round(time.Second))
	return nil
}

// Lint runs golangci-lint alone, at the version check runs: a repo's quick lint while editing, with no version of
// its own to keep in step.
func Lint(root string, c *config.Config) error {
	r := runner{root: root, c: c}
	return r.goOnly(r.lint)()
}

// LintVersion runs golangci-lint's version command as Lint runs its run, so it fails only when the linter does not
// build: the Release workflow tells a red lint, whose cache is worth saving, from a linter it could not fetch.
func LintVersion(root string, c *config.Config) error {
	r := runner{root: root, c: c}
	return r.goOnly(func() error {
		return r.eachModule(func(dir string) error { return r.goIn(dir, "run", r.golangci(), "version") })
	})()
}

// Vuln runs govulncheck alone, at the version check runs, on every module: the Vuln workflow's weekly scan, a
// vulnerability published after the last push failing without a push.
func Vuln(root string, c *config.Config) error {
	r := runner{root: root, c: c}
	return r.goOnly(r.vuln)()
}

type runner struct {
	root string
	c    *config.Config
	// pushing: the remote refs the pre-push hook's push writes, none by hand.
	pushing []string
	// noBase: origin has no <base> yet, set by the fetch step. Every commit of HEAD is then the branch's and every
	// line of the tree a changed one: all of it is new to origin's base.
	noBase bool
	// docs: the branch changes docs alone, set by the docs only step; only the repo steps run after it.
	docs bool
	// fails reads the failed tests from the commands' output for the run's Record; nil outside Run.
	fails *failures
}

// fetch fetches origin/<base> and reports whether there is no base yet: the fetch failed, origin answers ls-remote,
// and it has no branch at all (a new repo's first push) or no <base> while this push creates it. Any other failure
// stays the fetch's: no origin, network, auth, or a <base> origin lacks while the push is another branch's (a
// typo in base:, or a branch pushed before the base). git's stderr waits for the verdict, so a first push does not
// print git's fatal line. The refspec is explicit: a single-branch clone's fetch config names another branch, and a
// bare `git fetch origin <base>` would then update FETCH_HEAD alone, never origin/<base>.
func (r runner) fetch() (noBase bool, err error) {
	spec := "+refs/heads/" + r.c.Base + ":refs/remotes/origin/" + r.c.Base
	cmd := exec.Command("git", "fetch", "-q", "origin", spec) //nolint:gosec // git with ship's own arguments
	cmd.Dir = r.root
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = os.Stdout, &stderr
	if err = cmd.Run(); err != nil {
		branches, lerr := gitx.RemoteBranches(r.root, "origin")
		why := ""
		switch {
		case lerr != nil || slices.Contains(branches, r.c.Base):
		case len(branches) == 0:
			why = "origin has no branch (a new repo's first push)"
		case r.createsBase():
			why = "origin has no " + r.c.Base + ", this push creates it"
		default:
			err = fmt.Errorf("%w: origin has branches but no %s: push %s first (the gate passes the push that "+
				"creates it), or fix base: in ship.yaml", err, r.c.Base, r.c.Base)
		}
		if why != "" {
			fmt.Printf("ship: no base yet: %s; every commit of HEAD counts as the branch's, every line of the tree "+
				"as changed, until origin/%s exists\n", why, r.c.Base)
			return true, nil
		}
	}
	_, _ = os.Stderr.Write(stderr.Bytes())
	return false, err
}

// createsBase reports whether the gated push writes origin's <base>: one of the hook's refs is refs/heads/<base>,
// or by hand, HEAD is on <base>. A typo in base: names a branch neither is, so it still fails.
func (r runner) createsBase() bool {
	if len(r.pushing) > 0 {
		return slices.Contains(r.pushing, "refs/heads/"+r.c.Base)
	}
	b, err := gitx.Git(r.root, "symbolic-ref", "-q", "--short", "HEAD")
	return err == nil && b == r.c.Base
}

// commits is the range of the commits the branch adds to origin: origin/<base>..HEAD, every commit of HEAD with no
// base yet. Every step reading the branch's commits (subjects, secrets, the patch skip marker) takes this one: a
// merge-base..HEAD range would also hold commits origin/<base> has (a criss-cross merge's other base).
func (r runner) commits() string {
	if r.noBase {
		return "HEAD"
	}
	return "origin/" + r.c.Base + "..HEAD"
}

// reword is the command that rewrites the branch's commits.
func (r runner) reword() string {
	if r.noBase {
		return "git rebase -i --root"
	}
	return "git rebase -i origin/" + r.c.Base
}

// fork is what the branch's changed lines and files are measured from: its merge-base with origin/<base>, the
// empty tree with no base yet.
func (r runner) fork() (string, error) {
	if r.noBase {
		return gitx.EmptyTree(r.root)
	}
	return gitx.MergeBase(r.root, "origin/"+r.c.Base)
}

// goOnly is fn in a repo with a Go side; in one of UI alone (config.HasGo) it prints (no go) and passes.
func (r runner) goOnly(fn func() error) func() error {
	return func() error {
		if !r.c.HasGo(r.root) {
			fmt.Println("(no go)")
			return nil
		}
		return fn()
	}
}

// subjects checks that every commit the branch adds to origin/<base> has a Go-style subject (`area: what`). Merges
// and bots (Dependabot) are skipped: neither is written by hand. The branch's `Release:` lines are checked here
// too: once merged, a typo there would fail every auto release until one is cut by hand.
func (r runner) subjects() error {
	rng := r.commits()
	cs, err := gitx.Commits(r.root, rng)
	if err != nil {
		return err
	}
	all, err := gitx.Messages(r.root, rng)
	if err != nil {
		return err
	}
	// First: a misspelled note would otherwise show as a missing one.
	if err := subject.Misspelled(all); err != nil {
		return fmt.Errorf("release lines (reword: %s; a line meant as prose must not start so): %w", r.reword(), err)
	}
	// Per release, as release auto reads them: a note in the root's commits is not in a nested module's release.
	for _, dir := range append([]string{""}, r.c.Go.Modules...) {
		messages, err := gitx.Messages(r.root, rng, release.Scope(r.c, dir)...)
		if err != nil {
			return err
		}
		if _, _, err := subject.Release(messages); err != nil {
			of := ""
			if dir != "" {
				of = " of " + dir
			}
			return fmt.Errorf("release lines%s (reword: %s): %w", of, r.reword(), err)
		}
	}
	what := "commits"
	if r.noBase {
		what = "commits, all of HEAD (no base yet)"
	}
	if t := os.Getenv(PRTitle); t != "" {
		if os.Getenv(PRFork) == "true" {
			cs, what = nil, "fork PR, title only"
		}
		cs = append(cs, gitx.Commit{Hash: "PR title", Subject: t})
	}
	var bad []string
	n := 0
	for _, c := range cs {
		if strings.HasSuffix(c.Author, "[bot]") {
			continue
		}
		n++
		if err := subject.Check(c.Subject); err != nil {
			bad = append(bad, fmt.Sprintf("  %s %s: %v", c.Hash, c.Subject, err))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%d of %d not Go style `area: what` (reword: %s):\n%s",
			len(bad), n, r.reword(), strings.Join(bad, "\n"))
	}
	fmt.Printf("ship: subjects ok: %d %s\n", n, what)
	return nil
}

func (r runner) goDir() string { return filepath.Join(r.root, r.c.Go.Dir) }

// sh runs a shell command in dir, output streamed. -e: a multi-line one fails at its first failing line, not only
// at the last.
func (r runner) sh(dir, command string) error {
	cmd := exec.Command("sh", "-e", "-c", command) //nolint:gosec // runs the repo's own ship.yaml commands, by design
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Env = gitx.CleanEnv()
	return r.stream(cmd)
}

func (r runner) run(dir string, env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...) //nolint:gosec // go and git with ship's own arguments
	cmd.Dir = dir
	cmd.Env = gitx.CleanEnv(env...)
	return r.stream(cmd)
}

// pipeGrace is how long a command's output pipes stay open after it exited: a process it left running in the
// background (a mock server a step started) holds them, and the gate must not wait for it.
const pipeGrace = 2 * time.Second

// stream runs cmd with its output on ship's, read for failed tests on the way (Run's record). Through a pipe the
// command no longer sees a terminal: on one, FORCE_COLOR keeps vitest's and npm's colors (the reader drops them).
// stdout and stderr are copied apart, so lines of the two may come in another order than the command wrote them.
func (r runner) stream(cmd *exec.Cmd) error {
	if r.fails == nil {
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	}
	if terminal(os.Stdout) && !slices.ContainsFunc(cmd.Env, func(v string) bool {
		return strings.HasPrefix(v, "FORCE_COLOR=") || strings.HasPrefix(v, "NO_COLOR=")
	}) {
		cmd.Env = append(cmd.Env, "FORCE_COLOR=1")
	}
	out, errw := &lineWriter{fn: r.fails.line}, &lineWriter{fn: r.fails.line}
	cmd.Stdout, cmd.Stderr = io.MultiWriter(os.Stdout, out), io.MultiWriter(os.Stderr, errw)
	cmd.WaitDelay = pipeGrace
	err := cmd.Run()
	out.flush()
	errw.flush()
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil // the command itself exited 0; a leftover still held the pipes
	}
	return err
}

func terminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// goIn runs go in the module at dir (repo-relative).
func (r runner) goIn(dir string, args ...string) error {
	return r.run(filepath.Join(r.root, dir), nil, "go", args...)
}

// modules is go.dir, then go.modules: every Go module the gate runs on.
func (r runner) modules() []string { return append([]string{r.c.Go.Dir}, r.c.Go.Modules...) }

// nested reports whether dir, one of modules(), is one of go.modules, not go.dir. Parse leaves both clean.
func (r runner) nested(dir string) bool { return dir != r.c.Go.Dir }

// eachModule runs fn for every module, a nested one under its own heading and named in its error.
func (r runner) eachModule(fn func(dir string) error) error {
	for _, m := range r.modules() {
		if !r.nested(m) {
			if err := fn(m); err != nil {
				return err
			}
			continue
		}
		fmt.Printf("-- %s --\n", m)
		if err := fn(m); err != nil {
			return fmt.Errorf("%s: %w", m, err)
		}
	}
	return nil
}

// goModules fails on a listed module without a go.mod and on any other go.mod but go.dir's: a module the gate does not
// know is never built, linted or tested, and nothing would say so. Untracked ones count: they are about to be added.
func (r runner) goModules() error {
	listed := map[string]bool{}
	for _, m := range r.c.Go.Modules {
		if !fileExists(filepath.Join(r.root, m, "go.mod")) {
			return fmt.Errorf("go.modules: no go.mod in %s", m)
		}
		listed[m] = true
	}
	// A pathspec's * crosses /: */go.mod finds every go.mod below the root, not the root's.
	files, err := gitx.Files(r.root, "go.mod", "*/go.mod")
	if err != nil {
		return err
	}
	var unlisted []string
	for f := range files {
		d := path.Dir(f)
		if ignoredByGo(f) || d == r.c.Go.Dir || listed[d] || !fileExists(filepath.Join(r.root, f)) {
			continue
		}
		unlisted = append(unlisted, d)
	}
	goless := !r.c.HasGo(r.root)
	if slices.Contains(unlisted, ".") { // config refuses the root in go.modules
		return fmt.Errorf("go.mod at the repo root not gated: go.dir is %s; move that module below the root and list it "+
			"in go.modules, or point go.dir at the root", r.c.Go.Dir)
	}
	if len(unlisted) > 0 {
		slices.Sort(unlisted)
		// Without go: every go.mod is one: a Go repo that forgot go: never passes as one of UI alone.
		if goless {
			return fmt.Errorf("go.mod in %s not gated: ship.yaml has no go: (go.dir, go.modules)",
				strings.Join(unlisted, ", "))
		}
		return fmt.Errorf("nested Go module %s not gated: list it in go.modules", strings.Join(unlisted, ", "))
	}
	if goless {
		fmt.Println("(no go)")
		return nil
	}
	if len(r.c.Go.Modules) == 0 {
		fmt.Println("(none nested)")
		return nil
	}
	fmt.Println("ship: go modules:", strings.Join(r.modules(), ", "))
	return nil
}

func (r runner) uiBuild() error {
	if r.c.UI == nil {
		fmt.Println("(no ui)")
		return nil
	}
	return r.sh(filepath.Join(r.root, r.c.UI.Dir), r.c.UI.Build)
}

// npmAudit fails on a known high or critical vulnerability in what the UI ships (dev dependencies omitted: they
// build, they never reach the browser), as govulncheck does for Go. An audit npm cannot run (no lockfile, the
// registry down) fails too, worded as npm's failure, never as a vulnerability.
func (r runner) npmAudit() error {
	if r.c.UI == nil {
		fmt.Println("(no ui)")
		return nil
	}
	cmd := exec.Command("npm", "audit", "--json", "--audit-level=high", "--omit=dev")
	cmd.Dir = filepath.Join(r.root, r.c.UI.Dir)
	cmd.Env = gitx.CleanEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return auditResult(out, stderr.String(), err)
}

// auditReport is npm audit --json's report (v2, npm 7+), the parts read; or its error object.
type auditReport struct {
	Error *struct {
		Code, Summary string
	} `json:"error"`
	// Message holds the cause when the audit endpoint fails: npm then leaves Error's fields empty.
	Message         string `json:"message"`
	Vulnerabilities map[string]struct {
		Severity string            `json:"severity"`
		Via      []json.RawMessage `json:"via"`
	} `json:"vulnerabilities"`
}

// auditResult reads npm audit --json's output: the advisories at high or above, or npm's own failure.
func auditResult(out []byte, stderr string, runErr error) error {
	var rep auditReport
	npmFailed := func(why string) error {
		return fmt.Errorf("npm audit could not run (npm or the registry, not a vulnerability): %s", why)
	}
	if err := json.Unmarshal(out, &rep); err != nil {
		why := cmp.Or(strings.TrimSpace(stderr), fmt.Sprintf("unreadable --json output: %v", err))
		if runErr != nil { // a killed npm leaves its cause here alone
			why = fmt.Sprintf("%v: %s", runErr, why)
		}
		return npmFailed(why)
	}
	if e := rep.Error; e != nil {
		why := cmp.Or(e.Summary, rep.Message, strings.TrimSpace(stderr), fmt.Sprint(runErr))
		if e.Code != "" {
			why = e.Code + ": " + why
		}
		return npmFailed(why)
	}
	high := func(sev string) bool { return sev == "high" || sev == "critical" }
	var found []string
	for name, v := range rep.Vulnerabilities {
		if !high(v.Severity) {
			continue
		}
		var through []string
		for _, raw := range v.Via {
			var adv struct{ Title, URL, Severity string }
			var dep string
			switch {
			case json.Unmarshal(raw, &dep) == nil:
				through = append(through, dep) // a dependency of name's carries the advisory
			case json.Unmarshal(raw, &adv) == nil && high(adv.Severity):
				found = append(found, fmt.Sprintf("%s: %s %s (%s)", name, adv.Severity, adv.Title, adv.URL))
			}
		}
		if len(through) > 0 {
			found = append(found, fmt.Sprintf("%s: %s, via %s", name, v.Severity, strings.Join(through, ", ")))
		}
	}
	if len(found) > 0 {
		slices.Sort(found)
		return fmt.Errorf("npm audit: high or critical advisories in what the UI ships, update them:\n%s",
			strings.Join(found, "\n"))
	}
	if runErr != nil {
		return npmFailed(fmt.Sprintf("%v, no high or critical advisory reported: %s", runErr, strings.TrimSpace(stderr)))
	}
	fmt.Println("ship: npm audit: no high or critical advisory")
	return nil
}

func (r runner) uiLint() error {
	if r.c.UI == nil || r.c.UI.Lint == "" {
		fmt.Println("(none)")
		return nil
	}
	return r.sh(filepath.Join(r.root, r.c.UI.Dir), r.c.UI.Lint)
}

// gofmt checks the Go files the go tool builds: testdata/, vendor/ and _ or . directories hold fixtures (often
// broken on purpose) the build never compiles. Batched, so a big repo never exceeds the argument limit.
func (r runner) gofmt() error {
	all, err := gitx.GoFiles(r.root)
	if err != nil {
		return err
	}
	var files []string
	for _, f := range all {
		if !ignoredByGo(f) {
			files = append(files, f)
		}
	}
	// The gofmt of the toolchain go.mod selects (GOTOOLCHAIN), as build and lint use, not whichever is on PATH.
	goroot, err := goOutput(r.goDir(), "env", "GOROOT")
	if err != nil {
		return err
	}
	gofmt := filepath.Join(goroot, "bin", "gofmt")
	var bad []string
	for len(files) > 0 {
		n := min(len(files), 500)
		cmd := exec.Command(gofmt, append([]string{"-l"}, files[:n]...)...) //nolint:gosec // files git lists in the repo
		cmd.Dir = r.root
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		if s := strings.TrimSpace(string(out)); s != "" {
			bad = append(bad, s)
		}
		files = files[n:]
	}
	if len(bad) > 0 {
		return fmt.Errorf("not gofmt'd, run gofmt -w:\n%s", strings.Join(bad, "\n"))
	}
	return nil
}

// goOutput runs go in dir and returns trimmed stdout, stderr streamed (a toolchain download, or why it failed).
func goOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("go", args...) //nolint:gosec // go with ship's own arguments
	cmd.Dir, cmd.Stderr = dir, os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// ignoredByGo reports whether the go tool skips the file: under testdata or vendor, or any path element (the file
// name included) starting with _ or .
func ignoredByGo(path string) bool {
	parts := strings.Split(path, "/")
	for i, d := range parts {
		if strings.HasPrefix(d, "_") || strings.HasPrefix(d, ".") {
			return true
		}
		if i < len(parts)-1 && (d == "testdata" || d == "vendor") {
			return true
		}
	}
	return false
}

// modVerify checks the module cache against go.sum: a dependency changed on disk after its download (a restored CI
// cache, a hand edit) never reaches the build.
func (r runner) modVerify() error {
	return r.eachModule(func(dir string) error { return r.goIn(dir, "mod", "verify") })
}

// modTidy fails on a go.mod or go.sum that go mod tidy would change: a missing or stale requirement builds here
// from the module cache and breaks the next clean build. -diff (go 1.23+) prints the change, writes nothing.
func (r runner) modTidy() error {
	return r.eachModule(func(dir string) error {
		if err := r.goIn(dir, "mod", "tidy", "-diff"); err != nil {
			return fmt.Errorf("%w: go.mod/go.sum not tidy, run go mod tidy in %s", err, dir)
		}
		return nil
	})
}

// vuln fails on a known vulnerability the module's code reaches (govulncheck's call-graph mode: an unreached one in
// a dependency is reported, never fatal). -show verbose names the unreached ones (module, found in, fixed in): the
// release's image scan refuses a HIGH one with a fix, reached or not, so the push is where it shows first.
func (r runner) vuln() error {
	return r.eachModule(func(dir string) error {
		return r.goIn(dir, "run", "golang.org/x/vuln/cmd/govulncheck@"+pins.Govulncheck, "-show", "verbose", "./...")
	})
}

// golangciConfig is the family's golangci-lint config, byte for byte the copy the repos kept before ship owned it:
// one set of linters everywhere, no copy to drift.
//
//go:embed golangci.yaml
var golangciConfig string

// golangci is the linter as go run takes it.
func (r runner) golangci() string {
	return "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@" + r.c.Lint
}

// lint runs golangci-lint in every module with the repo's own config when one sits between the module and the repo
// root (golangci's own lookup; conform decides whether a repo may keep one), else with the embedded family config.
// --allow-serial-runners: concurrent checks on one machine wait for golangci's lock rather than fail.
func (r runner) lint() error {
	return r.eachModule(func(dir string) error {
		args := []string{"run", r.golangci(), "run", "--allow-serial-runners"}
		if own := r.ownGolangci(dir); own != "" {
			fmt.Println("ship: golangci-lint config of the repo:", own)
		} else {
			p, err := r.writeGolangci()
			if err != nil {
				return err
			}
			args = append(args, "--config", p)
		}
		return r.goIn(dir, args...)
	})
}

// ownGolangci is the repo's golangci-lint config golangci would find from the module at dir, "" for none. Above the
// repo root is not looked at: a stray ~/.golangci.yaml must not replace the family's.
func (r runner) ownGolangci(dir string) string {
	root := filepath.Clean(r.root)
	for d := filepath.Join(root, dir); ; d = filepath.Dir(d) {
		for _, n := range config.GolangciNames {
			if p := filepath.Join(d, n); fileExists(p) {
				return p
			}
		}
		if d == root || filepath.Dir(d) == d {
			return ""
		}
	}
}

// writeGolangci writes the embedded config into the git dir (never an untracked file in the tree), with paths
// relative to go.mod: golangci's default, relative to the config file, would print every issue as ../../x.go.
func (r runner) writeGolangci() (string, error) {
	cfg, err := withPathMode(golangciConfig)
	if err != nil {
		return "", err
	}
	p, err := gitx.GitPath(r.root, "ship/golangci.yaml")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return "", err
	}
	// Written aside and renamed: a check running in this worktree meanwhile never reads half a config.
	tmp, err := os.CreateTemp(filepath.Dir(p), ".golangci-*.yaml")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(cfg); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return p, os.Rename(tmp.Name(), p)
}

// withPathMode adds relative-path-mode: gomod to the config's run: section, leaving the embed itself byte-identical
// to the family's copy.
func withPathMode(cfg string) (string, error) {
	out := strings.Replace(cfg, "\nrun:\n", "\nrun:\n  relative-path-mode: gomod\n", 1)
	if out == cfg {
		return "", errors.New("golangci config has no run: section to set relative-path-mode in")
	}
	return out, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func (r runner) extra() error {
	if len(r.c.Steps) == 0 {
		fmt.Println("(none)")
	}
	for _, s := range r.c.Steps {
		fmt.Printf("-- %s --\n", s.Name)
		if r.fails != nil {
			r.fails.setStep(s.Name)
		}
		err := r.sh(filepath.Join(r.root, s.Dir), s.Run)
		if r.fails != nil {
			r.fails.sub(s.Name, err)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	return nil
}

// goTest always runs uncached (-count=1): a cached result carries the coverage counters of the file set it was
// recorded against. env goes to the tests on top of ship's own (the postgres DSN).
// go.coverpkg is go.dir's alone: its patterns (./internal/...) are that module's paths; go.testflags go to every
// module, after the packages.
func (r runner) goTest(env ...string) error {
	if r.c.Go.RaceOn() {
		env = append(env, "CGO_ENABLED=1")
	}
	return r.eachModule(func(dir string) error {
		profile, err := r.profile(dir)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(profile), 0o750); err != nil {
			return err
		}
		// A run that writes no profile must not let the gates read the previous one.
		if err := os.Remove(profile); err != nil && !os.IsNotExist(err) {
			return err
		}
		args := []string{"test", "-count=1", "-covermode=atomic", "-coverprofile=" + profile}
		if r.c.Go.RaceOn() {
			args = append(args, "-race")
		}
		if p := r.c.Go.CoverpkgArg(); p != "" && !r.nested(dir) {
			args = append(args, "-coverpkg="+p)
		}
		// go ends its package list at the first flag it does not know: a test binary's flag first, only . is tested.
		args = append(append(args, "./..."), r.c.Go.TestFlags...)
		return r.run(filepath.Join(r.root, dir), env, "go", args...)
	})
}

// profile is the module's Go coverage report path, inside the git dir (per worktree): never an untracked file in the
// tree, which the pre-push hook would refuse as uncommitted. A nested module's sits under ship/modules/<dir>/.
func (r runner) profile(dir string) (string, error) {
	if r.nested(dir) {
		return gitx.GitPath(r.root, "ship/modules/"+dir+"/go.out")
	}
	return gitx.GitPath(r.root, "ship/go.out")
}

func (r runner) uiTest() error {
	if r.c.UI == nil {
		fmt.Println("(no ui)")
		return nil
	}
	// A stale report must never pass for this run's.
	if err := os.Remove(filepath.Join(r.root, r.c.UI.Lcov)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return r.sh(filepath.Join(r.root, r.c.UI.Dir), r.c.UI.Test)
}

// gates runs both floors, then the patch gate over Go and UI lines together. Every result in one run: a broken
// report does not hide the other side's floor. The patch gate needs every report sound, so with one broken it is
// skipped and says so, never prints a pass computed over missing or mis-mapped lines.
func (r runner) gates() error {
	var errs []error
	sound := true
	// Without git's listing no path can be judged, but the floors still are.
	files, err := gitx.Files(r.root)
	if err != nil {
		errs, sound = append(errs, err), false
	}
	all := cover.Lines{}
	side := func(name, hint string, l cover.Lines, err error, floor float64) {
		if err == nil && files != nil {
			err = cover.Mapped(name, hint, l, files, r.root)
		}
		if err != nil {
			errs, sound = append(errs, err), false
			return
		}
		errs = append(errs, cover.Floor(name, l, floor))
		all.Merge(l)
	}
	// A floor per module, not one over all: each is released and imported on its own, and the root's lines must not
	// carry a thin nested library. A repo of UI alone has none.
	var mods []string
	if r.c.HasGo(r.root) {
		mods = r.modules()
	}
	for _, m := range mods {
		name, hint := "go", "check go.dir and the module path in go.mod; a replace'd module in go.coverpkg lives "+
			"outside go.dir: narrow go.coverpkg"
		if r.nested(m) {
			name, hint = "go "+m, "check go.modules and the module path in "+m+"/go.mod"
		}
		l, err := r.goLines(m)
		side(name, hint, l, err, r.c.Go.Floor)
	}
	if r.c.UI != nil {
		uiLines, err := r.uiLines()
		side("ui", "check ui.dir, ui.lcov and the test runner's root (vitest root, coverage.reportsDirectory)",
			uiLines, err, r.c.UI.Floor)
	}
	if !sound {
		fmt.Println("ship: patch coverage not run: a coverage report is broken, see the error below")
		return errors.Join(errs...)
	}
	errs = append(errs, r.patch(all))
	return errors.Join(errs...)
}

func (r runner) uiLines() (cover.Lines, error) {
	f, err := os.Open(filepath.Join(r.root, r.c.UI.Lcov))
	if err != nil {
		return nil, fmt.Errorf("ui coverage report: %w (ui.test must write ui.lcov)", err)
	}
	defer func() { _ = f.Close() }()
	l, err := cover.Lcov(f, r.c.UI.Dir, r.root)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, fmt.Errorf("ui coverage report %s holds no lines", r.c.UI.Lcov)
	}
	return l, nil
}

func (r runner) goLines(dir string) (cover.Lines, error) {
	modPath, err := modulePath(filepath.Join(r.root, dir, "go.mod"))
	if err != nil {
		return nil, err
	}
	profile, err := r.profile(dir)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(profile) //nolint:gosec // ship's own report in the git dir
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	l, err := cover.GoProfile(f, modPath, dir, r.root)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, fmt.Errorf("coverprofile holds no lines of module %s", modPath)
	}
	return l.Without(r.c.Go.Exclude), nil
}

func (r runner) patch(all cover.Lines) error {
	base, err := r.fork()
	if err != nil {
		return err
	}
	if r.noBase {
		fmt.Printf("ship: patch coverage over every line of the tree: no origin/%s yet, all of it is new\n", r.c.Base)
	}
	if skip, err := gitx.SkipMarker(r.root, r.commits(), SkipPatch); err != nil {
		return err
	} else if skip {
		fmt.Printf("ship: patch coverage SKIPPED: a commit on this branch carries %s (floors still apply)\n", SkipPatch)
		return nil
	}
	changed, err := gitx.Changed(r.root, base)
	if err != nil {
		return err
	}
	return cover.PatchOf(all, changed).Gate(r.c.Patch)
}

// modulePath reads the module line of go.mod.
func modulePath(gomod string) (string, error) {
	f, err := os.Open(gomod) //nolint:gosec // the repo's go.mod
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if p, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "module "); ok {
			p, _, _ = strings.Cut(p, "//") // module x // Deprecated: …
			return strings.Trim(strings.TrimSpace(p), `"`), nil
		}
	}
	return "", fmt.Errorf("%s: no module line", gomod)
}
