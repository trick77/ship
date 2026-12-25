package check

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/trick77/ship/internal/gitx"
)

// RunsDir is where check leaves one record per run, in the git dir (per worktree, like ship/go.out): a reader that
// watches the gate (Flow lists a project's flaky tests from them) takes them from there. Never in the tree: the
// pre-push hook refuses untracked files.
const RunsDir = "ship/runs"

// keepRuns caps RunsDir: where nobody takes the records (a Mac's hook), the oldest go.
const keepRuns = 50

// Record is one gate run as a reader sees it. Steps lists the steps reached, in order: a step after the failing one
// is not there. Each of ship.yaml's steps: is listed under its own name, before the "repo steps" step they make up.
// Failed names the tests the run saw fail; a Failure with no Name is a package (Go) or file (vitest) that failed
// without one: a panic or timeout outside a test, a test file that did not load. Dirty: the work tree differed from
// HEAD when the run began (git status), so the run checked more than Head: two runs on one Head saw the same code
// only when neither is dirty.
type Record struct {
	Head    string    `json:"head"`
	Dirty   bool      `json:"dirty,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	Result  string    `json:"result"` // pass | fail
	Steps   []Step    `json:"steps"`
	Failed  []Failure `json:"failed,omitempty"`
}

// Step is a step's outcome: pass, fail, or skipped (a docs-only push runs only the repo steps).
type Step struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// Failure is one failed test. Step is the gate step that ran it (a repo step by its own name), Scope its Go package
// or test file, Name the test (a Go subtest with its parent's path, a vitest test with its suites, " > " between).
type Failure struct {
	Step  string `json:"step"`
	Scope string `json:"scope"`
	Name  string `json:"name,omitempty"`
}

// failures collects the tests a run's commands report failed, read from their output as it streams by. Safe for
// concurrent writes: a command's stdout and stderr each get their own lineWriter.
type failures struct {
	mu   sync.Mutex
	step string
	// pending: Go tests seen failing whose package line (FAIL\tpkg) has not come yet; go test prints it last.
	pending []string
	// timedOut: a test timeout's "running tests:" list follows.
	timedOut bool
	list     []Failure
	// subs: the repo steps' own outcomes, each under its name: a failed test names its repo step, a reader needs that
	// step's green runs to compare.
	subs []Step
	// modules: the repo's Go module paths. A FAIL line of a package outside them is output a test printed (a test that
	// runs go test on a fixture), not one of the repo's own. Empty: every package counts.
	modules []string
}

// ours reports whether pkg is in one of the repo's Go modules.
func (f *failures) ours(pkg string) bool {
	return len(f.modules) == 0 || slices.ContainsFunc(f.modules, func(m string) bool {
		return pkg == m || strings.HasPrefix(pkg, m+"/")
	})
}

func (f *failures) sub(name string, err error) {
	status := "pass"
	if err != nil {
		status = "fail"
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs = append(f.subs, Step{Name: name, Status: status})
}

// takeSubs returns the repo steps' outcomes recorded so far and forgets them.
func (f *failures) takeSubs() []Step {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.subs
	f.subs = nil
	return s
}

var (
	ansi      = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	goFail    = regexp.MustCompile(`^\s*--- FAIL: (\S+)`)
	goPkgFail = regexp.MustCompile(`^FAIL\t(\S+)(?:\t| \[|$)`)
	goPkgOK   = regexp.MustCompile(`^ok\s*\t(\S+)\t`)
	goRunning = regexp.MustCompile(`^\t\t(\S+) \(`)
	// vitest projects (workspaces, browser mode) put the project before the file: ` FAIL  |unit| <file> > ...`.
	viFail     = regexp.MustCompile(`^\s*FAIL\s+(?:\|[^|]+\|\s+)?(\S+) > (.+)$`)
	viFileFail = regexp.MustCompile(`^\s*FAIL\s+(?:\|[^|]+\|\s+)?(\S+) \[ .* \]$`)
)

func (f *failures) setStep(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.step, f.pending, f.timedOut = name, nil, false
}

// line reads one output line. go test without -v prints a failing package's `--- FAIL:` lines (subtests indented)
// and then `FAIL\t<pkg>\t<time>`; one it could not build ends `[build failed]` or `[setup failed]`, no test ran, so
// no test failed. A test timeout panics with the tests still running listed under "running tests:". vitest's
// default reporter names each failed test once as ` FAIL  <file> > <suite> > <test>` and a file that did not load
// as ` FAIL  <file> [ <file> ]`.
func (f *failures) line(s string) {
	s = strings.TrimRight(ansi.ReplaceAllString(s, ""), "\r")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasPrefix(s, "panic: test timed out after"):
		f.timedOut = true
	case f.timedOut && goRunning.MatchString(s):
		f.pending = append(f.pending, goRunning.FindStringSubmatch(s)[1])
	case goFail.MatchString(s):
		f.pending = append(f.pending, goFail.FindStringSubmatch(s)[1])
	case goPkgFail.MatchString(s):
		pkg := goPkgFail.FindStringSubmatch(s)[1]
		if strings.HasSuffix(s, "[build failed]") || strings.HasSuffix(s, "[setup failed]") || !f.ours(pkg) {
			f.pending, f.timedOut = nil, false
			return
		}
		names := leaves(f.pending)
		if len(names) == 0 {
			names = []string{""}
		}
		for _, n := range names {
			f.add(Failure{Step: f.step, Scope: pkg, Name: n})
		}
		f.pending, f.timedOut = nil, false
	case goPkgOK.MatchString(s):
		// Another's is output a test printed: the tests that failed before it are still this package's.
		if f.ours(goPkgOK.FindStringSubmatch(s)[1]) {
			f.pending, f.timedOut = nil, false
		}
	case viFileFail.MatchString(s):
		f.add(Failure{Step: f.step, Scope: viFileFail.FindStringSubmatch(s)[1]})
	case viFail.MatchString(s):
		m := viFail.FindStringSubmatch(s)
		f.add(Failure{Step: f.step, Scope: m[1], Name: m[2]})
	}
}

func (f *failures) add(x Failure) {
	if !slices.Contains(f.list, x) {
		f.list = append(f.list, x)
	}
}

func (f *failures) all() []Failure {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.list)
}

// leaves drops a Go test whose subtest is listed too: a parent fails because its subtest did, the subtest is the
// one that is flaky.
func leaves(names []string) []string {
	var out []string
	for _, n := range names {
		parent := slices.ContainsFunc(names, func(o string) bool { return strings.HasPrefix(o, n+"/") })
		if !parent && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// maxLine caps a line lineWriter holds: a test's FAIL line is never that long, and a stream without newlines (a \r
// progress meter, a dump) must not grow ship's memory with it.
const maxLine = 64 << 10

// lineWriter hands each complete line written to it to fn; a last line without a newline waits for flush. A line
// past maxLine is dropped whole.
type lineWriter struct {
	mu   sync.Mutex
	buf  []byte
	fn   func(string)
	skip bool // the current line passed maxLine: drop it up to its newline
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		if !w.skip {
			w.fn(string(w.buf[:i]))
		}
		w.buf, w.skip = w.buf[i+1:], false
	}
	if len(w.buf) > maxLine {
		w.buf, w.skip = nil, true
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 && !w.skip {
		w.fn(string(w.buf))
	}
	w.buf, w.skip = nil, false
}

// writeRecord leaves rec in root's RunsDir, named by its start (nanoseconds) so names sort by time, and drops the
// oldest past keepRuns. A record is a side product: a failure to write one is printed and never fails the gate.
func writeRecord(root string, rec Record) {
	if err := saveRecord(root, rec); err != nil {
		fmt.Fprintf(os.Stderr, "ship: run record not written: %v\n", err)
	}
}

func saveRecord(root string, rec Record) error {
	p, err := gitx.GitPath(root, RunsDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(p, 0o750); err != nil {
		return err
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	name := strconv.FormatInt(rec.Started.UnixNano(), 10) + ".json"
	// Written aside and renamed: a reader never sees half a record.
	tmp := filepath.Join(p, "."+name)
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(p, name)); err != nil {
		return err
	}
	return prune(p, keepRuns)
}

func prune(dir string, keep int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	// Same digit count for centuries: a lexical sort is a time sort.
	sort.Strings(names)
	for len(names) > keep {
		if err := os.Remove(filepath.Join(dir, names[0])); err != nil && !os.IsNotExist(err) {
			return err
		}
		names = names[1:]
	}
	return nil
}
