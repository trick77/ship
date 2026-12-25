package check

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/trick77/ship/internal/config"
)

// feed hands the testdata output to a fresh collector as step, in small writes, the way a pipe delivers it.
func feed(t *testing.T, step, file string) []Failure {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "runs", file))
	if err != nil {
		t.Fatal(err)
	}
	f := &failures{}
	f.setStep(step)
	w := &lineWriter{fn: f.line}
	for len(b) > 0 {
		n := min(7, len(b))
		if _, err := w.Write(b[:n]); err != nil {
			t.Fatal(err)
		}
		b = b[n:]
	}
	w.flush()
	return f.all()
}

func TestFailures_goTest(t *testing.T) {
	// Real go test ./... output: a failing test, a failing subtest under its parent, a panic, a package that did not
	// build, a passing one.
	got := feed(t, "go test", "gotest.txt")
	want := []Failure{
		{Step: "go test", Scope: "example.com/gt/a", Name: "TestBad"},
		{Step: "go test", Scope: "example.com/gt/a", Name: "TestSub/two/x"},
		{Step: "go test", Scope: "example.com/gt/b", Name: "TestPanic"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestFailures_goTimeout(t *testing.T) {
	got := feed(t, "go test", "gotimeout.txt")
	want := []Failure{{Step: "go test", Scope: "example.com/gt2/e", Name: "TestHang/inner"}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestFailures_vitest(t *testing.T) {
	got := feed(t, "ui test", "vitest.txt")
	want := []Failure{
		{Step: "ui test", Scope: "b.test.ts"},
		{Step: "ui test", Scope: "a.test.ts", Name: "outer > inner > fails here"},
		{Step: "ui test", Scope: "a.test.ts", Name: "top fails"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestFailures_whenColored_thenSameNames(t *testing.T) {
	f := &failures{}
	f.setStep("sidecar")
	f.line("\x1b[31m\x1b[1m FAIL \x1b[22m\x1b[39m src/a.test.ts\x1b[2m > \x1b[22mturn\x1b[2m > \x1b[22mends\r")
	f.line(" FAIL  src/a.test.ts > turn > ends")
	want := []Failure{{Step: "sidecar", Scope: "src/a.test.ts", Name: "turn > ends"}}
	if got := f.all(); !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// vitest projects name the project before the file; a package go could not build names no test, even after a test
// that printed --- FAIL lines; a package outside the repo's modules is a fixture's output a test printed.
func TestFailures_projectsBuildFailedAndForeign(t *testing.T) {
	f := &failures{modules: []string{"github.com/o/r", "github.com/o/r/kit"}}
	f.setStep("ui test")
	f.line(" FAIL  |unit| src/a.test.ts > turn > ends")
	f.line(" FAIL  |browser (chromium)| src/b.test.ts [ src/b.test.ts ]")
	f.setStep("go test")
	f.line("--- FAIL: TestFixture (0.00s)")
	f.line("FAIL\texample.com/m/lib\t0.01s")
	f.line("--- FAIL: TestStale (0.00s)")
	f.line("FAIL\tgithub.com/o/r/c [build failed]")
	f.line("--- FAIL: TestReal (0.00s)")
	f.line("FAIL\tgithub.com/o/r/kit/x\t0.2s")
	want := []Failure{
		{Step: "ui test", Scope: "src/a.test.ts", Name: "turn > ends"},
		{Step: "ui test", Scope: "src/b.test.ts"},
		{Step: "go test", Scope: "github.com/o/r/kit/x", Name: "TestReal"},
	}
	if got := f.all(); !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// A later test's own output reading like a passed package must not forget the test that failed before it.
func TestFailures_whenTestPrintsOK_thenNameKept(t *testing.T) {
	f := &failures{modules: []string{"github.com/o/r"}}
	f.setStep("go test")
	f.line("--- FAIL: TestA (0.00s)")
	f.line("ok  \texample.com/m/lib\t0.1s")
	f.line("ok done")
	f.line("ok  \tgithub.com/o/r/x is fine")
	f.line("FAIL\tgithub.com/o/r/a\t0.2s")
	// A stray FAIL line without its package's ends with the next package's ok.
	f.line("--- FAIL: TestStray (0.00s)")
	f.line("ok  \tgithub.com/o/r/b\t(cached)")
	f.line("FAIL\tgithub.com/o/r/c\t0.2s")
	want := []Failure{
		{Step: "go test", Scope: "github.com/o/r/a", Name: "TestA"},
		{Step: "go test", Scope: "github.com/o/r/c"},
	}
	if got := f.all(); !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// A stream without newlines past maxLine is dropped, not held; the lines after it still read.
func TestLineWriter_dropsOverlongLine(t *testing.T) {
	var got []string
	w := &lineWriter{fn: func(s string) { got = append(got, s) }}
	chunk := []byte(strings.Repeat("x", 1<<10))
	for range (maxLine >> 10) + 2 {
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.buf) > maxLine {
		t.Fatalf("held %d bytes", len(w.buf))
	}
	if _, err := w.Write([]byte("tail\nFAIL x\nlast")); err != nil {
		t.Fatal(err)
	}
	w.flush()
	if !slices.Equal(got, []string{"FAIL x", "last"}) {
		t.Fatalf("lines %q", got)
	}
}

// A step that leaves a process running in the background (it holds the output pipes) ends with the step, not with
// the leftover.
func TestStream_whenLeftoverHoldsPipes_thenStepEnds(t *testing.T) {
	dir := t.TempDir()
	r := runner{root: dir, fails: &failures{}}
	done := make(chan error, 1)
	go func() { done <- r.sh(dir, "sleep 60 & echo started") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("step: %v", err)
		}
	case <-time.After(30 * time.Second): // hang guard
		t.Fatal("the step waited for its background process")
	}
	if err := r.sh(dir, "sleep 60 & exit 3"); err == nil {
		t.Fatal("a failing step with a leftover passed")
	}
}

func TestFailures_whenPackageFailsWithoutTest_thenPackageAlone(t *testing.T) {
	f := &failures{}
	f.setStep("go test")
	f.line("panic: boom in TestMain")
	f.line("FAIL\texample.com/m/x\t0.01s")
	want := []Failure{{Step: "go test", Scope: "example.com/m/x"}}
	if got := f.all(); !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// A step whose command passes still leaves its record: the run's other steps are what a reader compares against.
func TestExtra_whenStepFailsTests_thenRecordNamesStep(t *testing.T) {
	dir, c := fixture(t, "steps:\n  - name: sidecar\n    run: printf ' FAIL  src/a.test.ts > x\\n'; exit 1\n", "mode: set\n", "")
	r := runner{root: dir, c: c, fails: &failures{}}
	r.fails.setStep(repoSteps)
	if err := r.extra(); err == nil {
		t.Fatal("step failure ignored")
	}
	want := []Failure{{Step: "sidecar", Scope: "src/a.test.ts", Name: "x"}}
	if got := r.fails.all(); !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if got := r.fails.takeSubs(); !slices.Equal(got, []Step{{Name: "sidecar", Status: "fail"}}) {
		t.Fatalf("repo steps: %+v", got)
	}
	c.Steps = []config.Step{{Name: "lint", Run: "true"}, {Name: "sidecar", Run: "true"}}
	if err := r.extra(); err != nil {
		t.Fatal(err)
	}
	if got := r.fails.takeSubs(); !slices.Equal(got, []Step{{Name: "lint", Status: "pass"}, {Name: "sidecar", Status: "pass"}}) {
		t.Fatalf("repo steps: %+v", got)
	}
}

func TestSaveRecord_writesIntoGitDirAndPrunes(t *testing.T) {
	dir, _ := fixture(t, "", "mode: set\n", "")
	runs := filepath.Join(dir, ".git", RunsDir)
	if err := os.MkdirAll(runs, 0o750); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for i := range keepRuns {
		name := strconv.FormatInt(base.Add(time.Duration(i)*time.Second).UnixNano(), 10) + ".json"
		if err := os.WriteFile(filepath.Join(runs, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rec := Record{Head: "abc", Started: base.Add(time.Hour), Ended: base.Add(time.Hour + time.Minute), Result: "fail",
		Steps:  []Step{{Name: "go test", Status: "fail"}},
		Failed: []Failure{{Step: "go test", Scope: "p", Name: "TestX"}}}
	if err := saveRecord(dir, rec); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(runs)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != keepRuns {
		t.Fatalf("%d records, want %d", len(entries), keepRuns)
	}
	oldest := strconv.FormatInt(base.UnixNano(), 10) + ".json"
	if _, err := os.Stat(filepath.Join(runs, oldest)); !os.IsNotExist(err) {
		t.Fatalf("oldest record kept: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(runs, strconv.FormatInt(rec.Started.UnixNano(), 10)+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var got Record
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Head != "abc" || got.Result != "fail" || len(got.Failed) != 1 || got.Failed[0].Name != "TestX" ||
		!got.Started.Equal(rec.Started) {
		t.Fatalf("record read back: %+v", got)
	}
}

func TestRun_whenStepFails_thenRecordWritten(t *testing.T) {
	// conform fails first in a bare fixture: the run's record still says which step failed.
	dir, _ := fixture(t, "", "mode: set\n", "")
	c, err := config.Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(dir, c); err == nil {
		t.Fatal("bare fixture passed the gate")
	}
	entries, err := os.ReadDir(filepath.Join(dir, ".git", RunsDir))
	if err != nil || len(entries) != 1 {
		t.Fatalf("records: %v %v", entries, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, ".git", RunsDir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var rec Record
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Result != "fail" || len(rec.Steps) != 1 || rec.Steps[0] != (Step{Name: "conform", Status: "fail"}) ||
		len(rec.Head) < 40 || rec.Ended.Before(rec.Started) || rec.Dirty {
		t.Fatalf("record: %+v", rec)
	}
	// An edit not committed: the run checked more than HEAD.
	if err := os.WriteFile(filepath.Join(dir, "lib", "a.go"), []byte("package lib\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(dir, c); err == nil {
		t.Fatal("bare fixture passed the gate")
	}
	entries, err = os.ReadDir(filepath.Join(dir, ".git", RunsDir))
	if err != nil || len(entries) != 2 {
		t.Fatalf("records: %v %v", entries, err)
	}
	b, err = os.ReadFile(filepath.Join(dir, ".git", RunsDir, entries[1].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var dirty Record
	if err := json.Unmarshal(b, &dirty); err != nil {
		t.Fatal(err)
	}
	if !dirty.Dirty || dirty.Head != rec.Head {
		t.Fatalf("dirty record: %+v", dirty)
	}
}
