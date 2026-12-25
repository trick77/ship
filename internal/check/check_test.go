package check

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
)

// fixture is a repo with origin/master at the first commit and a branch commit adding lib/b.go on top, a Go
// profile in the git dir (ship/go.out) and an lcov report, so the gates run without go test or npm.
func fixture(t *testing.T, cfg string, profile, lcov string) (string, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if _, err := gitx.Git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, s string) {
		t.Helper()
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "master")
	git("config", "user.email", "t@example.com")
	git("config", "user.name", "t")
	git("config", "commit.gpgsign", "false")
	write("go.mod", "module example.com/m\n\ngo 1.24\n")
	write(".gitignore", "coverage/\n")
	write("lib/a.go", "package lib\n\nfunc A() int {\n\treturn 1\n}\n")
	write("ui/src/a.ts", "export const a = 1\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	git("update-ref", "refs/remotes/origin/master", "HEAD")
	write("lib/b.go", "package lib\n\nfunc B(x int) int {\n\tif x > 0 {\n\t\treturn x\n\t}\n\treturn 0\n}\n")
	git("add", "-A")
	git("commit", "-q", "-m", "add B")
	write(".git/ship/go.out", profile)
	write("coverage/ui/lcov.info", lcov)
	c, err := config.Parse([]byte(cfg))
	if err != nil {
		t.Fatal(err)
	}
	return dir, c
}

const lcovOK = "SF:src/a.ts\nDA:1,1\nend_of_record\n"

func TestGates_whenBranchCodeTested_thenPass(t *testing.T) {
	prof := "mode: atomic\nexample.com/m/lib/a.go:3.14,5.2 1 1\nexample.com/m/lib/b.go:3.20,4.11 1 1\n" +
		"example.com/m/lib/b.go:4.11,6.3 1 1\nexample.com/m/lib/b.go:7.2,7.10 1 1\n"
	dir, c := fixture(t, "ui: {}\n", prof, lcovOK)
	if err := (runner{root: dir, c: c}).gates(); err != nil {
		t.Fatal(err)
	}
}

func TestGates_whenBranchCodeUntested_thenPatchFails(t *testing.T) {
	prof := "mode: atomic\nexample.com/m/lib/a.go:3.14,5.2 1 9\nexample.com/m/lib/b.go:3.20,4.11 1 0\n" +
		"example.com/m/lib/b.go:4.11,6.3 1 0\nexample.com/m/lib/b.go:7.2,7.10 1 0\n"
	dir, c := fixture(t, "go:\n  floor: 10\n", prof, lcovOK)
	err := (runner{root: dir, c: c}).gates()
	if err == nil || !strings.Contains(err.Error(), "lib/b.go: missing lines") {
		t.Fatalf("err = %v", err)
	}
}

func TestGates_whenSkipMarker_thenOnlyFloors(t *testing.T) {
	prof := "mode: atomic\nexample.com/m/lib/a.go:3.14,5.2 1 9\nexample.com/m/lib/b.go:3.20,4.11 1 0\n"
	dir, c := fixture(t, "go:\n  floor: 10\n", prof, lcovOK)
	if _, err := gitx.Git(dir, "commit", "-q", "--allow-empty", "-m", "fmt "+SkipPatch); err != nil {
		t.Fatal(err)
	}
	if err := (runner{root: dir, c: c}).gates(); err != nil {
		t.Fatal(err)
	}
}

func TestGates_whenBelowFloor_thenFail(t *testing.T) {
	prof := "mode: atomic\nexample.com/m/lib/a.go:3.14,5.2 1 0\n"
	dir, c := fixture(t, "patch: 1\n", prof, lcovOK)
	if err := (runner{root: dir, c: c}).gates(); err == nil || !strings.Contains(err.Error(), "floor") {
		t.Fatalf("err = %v", err)
	}
}

func TestGates_whenReportsMissingOrEmpty_thenFail(t *testing.T) {
	dir, c := fixture(t, "ui: {}\n", "mode: atomic\nother.com/x/x.go:1.1,2.2 1 1\n", lcovOK)
	if err := (runner{root: dir, c: c}).gates(); err == nil || !strings.Contains(err.Error(), "no lines of module") {
		t.Fatalf("foreign-only profile: %v", err)
	}
	prof := "mode: atomic\nexample.com/m/lib/a.go:3.14,5.2 1 1\n"
	dir, c = fixture(t, "ui: {}\n", prof, "")
	if err := (runner{root: dir, c: c}).gates(); err == nil || !strings.Contains(err.Error(), "holds no lines") {
		t.Fatalf("empty lcov: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, c.UI.Lcov)); err != nil {
		t.Fatal(err)
	}
	if err := (runner{root: dir, c: c}).gates(); err == nil || !strings.Contains(err.Error(), "ui coverage report") {
		t.Fatalf("missing lcov: %v", err)
	}
}

func TestGates_whenUIReportPathsOff_thenFailWithGoResultsToo(t *testing.T) {
	prof := "mode: atomic\nexample.com/m/lib/a.go:3.14,5.2 1 0\nexample.com/m/lib/b.go:3.20,4.11 1 1\n" +
		"example.com/m/lib/b.go:4.11,6.3 1 1\nexample.com/m/lib/b.go:7.2,7.10 1 1\n"
	// vitest rooted one level off: SF:a.ts lands on ui/a.ts, but the file is ui/src/a.ts. The Go floor (100) fails
	// too and must be reported in the same run.
	dir, c := fixture(t, "ui: {}\ngo:\n  floor: 100\n", prof, "SF:a.ts\nDA:1,1\nend_of_record\n")
	err := (runner{root: dir, c: c}).gates()
	if err == nil || !strings.Contains(err.Error(), "ui coverage report names files") || !strings.Contains(err.Error(), "ui/a.ts") {
		t.Fatalf("broken ui mapping passed: %v", err)
	}
	if !strings.Contains(err.Error(), "go coverage") {
		t.Fatalf("go floor result hidden by the ui error: %v", err)
	}
}

// A broken report skips the patch gate instead of computing it over the other side only: the branch's untested
// lib/b.go would otherwise fail it, and a pass over partial data would read as green.
func TestGates_whenUIReportMissing_thenPatchNotRun(t *testing.T) {
	prof := "mode: atomic\nexample.com/m/lib/a.go:3.14,5.2 1 9\nexample.com/m/lib/b.go:3.20,4.11 1 0\n" +
		"example.com/m/lib/b.go:4.11,6.3 1 0\nexample.com/m/lib/b.go:7.2,7.10 1 0\n"
	dir, c := fixture(t, "ui: {}\ngo:\n  floor: 10\n", prof, lcovOK)
	if err := os.Remove(filepath.Join(dir, c.UI.Lcov)); err != nil {
		t.Fatal(err)
	}
	err := (runner{root: dir, c: c}).gates()
	if err == nil || !strings.Contains(err.Error(), "ui coverage report") {
		t.Fatalf("missing ui report passed: %v", err)
	}
	if strings.Contains(err.Error(), "patch coverage") {
		t.Fatalf("patch gate ran over the Go side only: %v", err)
	}
}

func TestGofmtAndSteps(t *testing.T) {
	dir, c := fixture(t, "steps:\n  - name: ok\n    run: test -f go.mod\n", "mode: set\n", "")
	r := runner{root: dir, c: c}
	if err := r.gofmt(); err != nil {
		t.Fatal(err)
	}
	if err := r.extra(); err != nil {
		t.Fatal(err)
	}
	if err := r.uiBuild(); err != nil {
		t.Fatal(err)
	}
	if err := r.uiTest(); err != nil {
		t.Fatal(err)
	}
	if err := r.uiLint(); err != nil {
		t.Fatal(err)
	}
	c.UI = &config.UI{Dir: "ui", Build: "test -d src", Lint: "exit 4", Test: "true"}
	if err := r.uiBuild(); err != nil {
		t.Fatal(err)
	}
	if err := r.uiLint(); err == nil {
		t.Fatal("ui lint failure ignored")
	}
	if err := os.WriteFile(filepath.Join(dir, "lib", "c.go"), []byte("package lib\nfunc  C() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.gofmt(); err == nil || !strings.Contains(err.Error(), "lib/c.go") {
		t.Fatalf("gofmt: %v", err)
	}
	c.Steps = []config.Step{{Name: "bad", Run: "exit 3"}}
	if err := r.extra(); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("step: %v", err)
	}
}

func TestLint_whenVersionDoesNotExist_thenFails(t *testing.T) {
	dir, c := fixture(t, "lint: v0.0.0-ship-test\n", "mode: set\n", "")
	if err := Lint(dir, c); err == nil {
		t.Fatal("lint at a version that does not exist passed")
	}
}

// The same linter lint runs, else a green -version says nothing about lint's; one that does not build is an error.
func TestLintVersion_whenRun_thenLintsLinterAndItsResult(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	log := fakeBin(t, "go", "exit 0")
	if err := LintVersion(dir, c); err != nil {
		t.Fatal(err)
	}
	if err := Lint(dir, c); err != nil {
		t.Fatal(err)
	}
	version, lint, _ := strings.Cut(readLog(t, log), "\n")
	linter, ok := strings.CutSuffix(version, " version")
	if !ok || !strings.HasSuffix(linter, "golangci-lint@"+c.Lint) || !strings.HasPrefix(lint, linter+" run ") {
		t.Fatalf("lint -version ran %q, lint %q", version, lint)
	}
	fakeBin(t, "go", "exit 1")
	if err := LintVersion(dir, c); err == nil {
		t.Fatal("a linter that does not build passed")
	}
}

func TestModVerify(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	r := runner{root: dir, c: c}
	if err := r.modVerify(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/m\n\nrequire\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.modVerify(); err == nil {
		t.Fatal("broken go.mod verified")
	}
}

func TestModTidy(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	r := runner{root: dir, c: c}
	if err := r.modTidy(); err != nil {
		t.Fatal(err)
	}
	// A requirement nothing imports: tidy would drop it.
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/m\n\ngo 1.24\n\nrequire golang.org/x/mod v0.20.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.modTidy(); err == nil || !strings.Contains(err.Error(), "run go mod tidy") {
		t.Fatalf("untidy go.mod passed: %v", err)
	}
}

func TestIgnoredByGo(t *testing.T) {
	for p, want := range map[string]bool{
		"a.go":                     false,
		"internal/x/a.go":          false,
		"internal/testdata/bad.go": true,
		"vendor/m/a.go":            true,
		"_old/a.go":                true,
		".hidden/a.go":             true,
		"internal/_a.go":           true, // go build ignores _ and . files too
		"internal/.b.go":           true,
		"internal/testdata.go":     false,
	} {
		if got := ignoredByGo(p); got != want {
			t.Errorf("%s: %v", p, got)
		}
	}
}

func TestGofmt_whenBrokenFixtureInTestdata_thenIgnored(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	if err := os.MkdirAll(filepath.Join(dir, "lib", "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lib", "testdata", "broken.go"), []byte("package (\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := (runner{root: dir, c: c}).gofmt(); err != nil {
		t.Fatal(err)
	}
}

func TestModulePath(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "go.mod")
	for _, line := range []string{`module "example.com/q"`, "module example.com/q // Deprecated: use r", "module example.com/q//x"} {
		if err := os.WriteFile(p, []byte("// c\n"+line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if m, err := modulePath(p); err != nil || m != "example.com/q" {
			t.Fatalf("%s: %q %v", line, m, err)
		}
	}
	if err := os.WriteFile(p, []byte("go 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := modulePath(p); err == nil {
		t.Fatal("no module line accepted")
	}
}

func TestExtra_whenHookSetsGitDir_thenStepsDoNotSeeIt(t *testing.T) {
	dir, c := fixture(t, "steps:\n  - name: no git dir\n    run: test -z \"$GIT_DIR\"\n", "mode: set\n", "")
	t.Setenv("GIT_DIR", "/real/repo/.git/worktrees/x")
	t.Setenv("GIT_WORK_TREE", "/real/repo")
	if err := (runner{root: dir, c: c}).extra(); err != nil {
		t.Fatalf("GIT_DIR reached a step: %v", err)
	}
	if err := (runner{root: dir, c: c}).run(dir, nil, "sh", "-c", `test -z "$GIT_WORK_TREE"`); err != nil {
		t.Fatalf("GIT_WORK_TREE reached a command: %v", err)
	}
}

// A multi-line command stops at its first failing line, as in a workflow's run:.
func TestExtra_whenEarlierLineFails_thenStepFails(t *testing.T) {
	dir, c := fixture(t, "steps:\n  - name: two lines\n    run: |\n      false\n      true\n", "mode: set\n", "")
	if err := (runner{root: dir, c: c}).extra(); err == nil || !strings.Contains(err.Error(), "two lines") {
		t.Fatalf("a failing line before the last passed: %v", err)
	}
}

func TestSubjects(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	r := runner{root: dir, c: c}
	git := func(args ...string) {
		t.Helper()
		if _, err := gitx.Git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(PRTitle, "")
	// The fixture's branch commit "add B" has no area.
	err := r.subjects()
	if err == nil || !strings.Contains(err.Error(), "1 of 1") || !strings.Contains(err.Error(), "add B: want") {
		t.Fatalf("got %v", err)
	}
	git("commit", "-q", "--amend", "-m", "lib: add B")
	git("commit", "-q", "--allow-empty", "--author", "dependabot[bot] <bot@example.com>", "-m", "build(deps): bump x")
	git("commit", "-q", "--allow-empty", "-m", "fixup! lib: add B")
	if err := r.subjects(); err != nil {
		t.Fatalf("Go-style, bot and fixup subjects failed: %v", err)
	}
	t.Setenv(PRTitle, "Add B to lib")
	if err := r.subjects(); err == nil || !strings.Contains(err.Error(), "PR title Add B to lib") {
		t.Fatalf("PR title not checked: %v", err)
	}
	t.Setenv(PRTitle, "lib: add B")
	if err := r.subjects(); err != nil {
		t.Fatal(err)
	}
	git("commit", "-q", "--allow-empty", "-m", "Fix typo")
	if err := r.subjects(); err == nil || !strings.Contains(err.Error(), "Fix typo") {
		t.Fatalf("branch subject not checked off a fork: %v", err)
	}
	t.Setenv(PRFork, "true")
	if err := r.subjects(); err != nil {
		t.Fatalf("fork PR: branch subject checked, not only the title: %v", err)
	}
	t.Setenv(PRTitle, "Fix typo")
	if err := r.subjects(); err == nil || !strings.Contains(err.Error(), "PR title Fix typo") {
		t.Fatalf("fork PR: title not checked: %v", err)
	}
	t.Setenv(PRTitle, "")
	if err := r.subjects(); err == nil || !strings.Contains(err.Error(), "Fix typo") {
		t.Fatalf("fork without a title: branch subjects not checked: %v", err)
	}
	t.Setenv(PRFork, "")
	t.Setenv(PRTitle, "lib: add B")
	git("commit", "-q", "--amend", "--allow-empty", "-m", "lib: fix typo")
	git("commit", "-q", "--allow-empty", "-m", "lib: drop A\n\nRelease: minr")
	if err := r.subjects(); err == nil || !strings.Contains(err.Error(), "release lines") {
		t.Fatalf("Release typo passed the gate: %v", err)
	}
	git("commit", "-q", "--amend", "--allow-empty", "-m", "release: drop A\n\nrelease: minor")
	if err := r.subjects(); err == nil || !strings.Contains(err.Error(), "`release: minor`: want `Release: minor`") {
		t.Fatalf("misspelled Release line passed the gate: %v", err)
	}
	git("commit", "-q", "--amend", "--allow-empty", "-m", "lib: drop A\n\nRelease: minor\nRelease-note: A is gone.")
	if err := r.subjects(); err != nil {
		t.Fatal(err)
	}
}

// Each module is released from its own commits: a note in another one's does not reach its release.
func TestSubjects_whenNoteInOtherReleaseScope_thenFail(t *testing.T) {
	dir, c := fixture(t, "tag_prefix: v\ngo:\n  modules: [kit]\n", "mode: set\n", "")
	t.Setenv(PRTitle, "")
	r := runner{root: dir, c: c}
	commit := func(p, msg string) {
		t.Helper()
		writeFile(t, dir, p, msg)
		docGit(t, dir, "add", "-A")
		docGit(t, dir, "commit", "-q", "-m", msg)
	}
	docGit(t, dir, "commit", "-q", "--amend", "-m", "lib: add B")
	commit("lib/n.txt", "lib: drop A\n\nRelease: minor\nRelease-note: A is gone.")
	if err := r.subjects(); err != nil {
		t.Fatal(err)
	}
	commit("kit/n.txt", "kit: drop K\n\nRelease: minor")
	if err := r.subjects(); err == nil || !strings.Contains(err.Error(), "release lines of kit") {
		t.Fatalf("kit's missing note passed on the root's: %v", err)
	}
	commit("kit/m.txt", "kit: say so\n\nRelease-note: K is gone.")
	if err := r.subjects(); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, dir, p, s string) {
	t.Helper()
	full := filepath.Join(dir, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGoModules_whenNestedUnlisted_thenFail(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	r := runner{root: dir, c: c}
	if err := r.goModules(); err != nil {
		t.Fatal(err)
	}
	// A fixture module under testdata is no module of the repo's.
	writeFile(t, dir, "lib/testdata/m/go.mod", "module example.com/fixture\n")
	writeFile(t, dir, "sub/go.mod", "module example.com/m/sub\n\ngo 1.24\n")
	if err := r.goModules(); err == nil || err.Error() != "nested Go module sub not gated: list it in go.modules" {
		t.Fatalf("unlisted module passed: %v", err)
	}
	c.Go.Modules = []string{"sub"}
	if err := r.goModules(); err != nil {
		t.Fatal(err)
	}
	c.Go.Modules = []string{"sub", "gone"}
	if err := r.goModules(); err == nil || !strings.Contains(err.Error(), "no go.mod in gone") {
		t.Fatalf("listed module without go.mod passed: %v", err)
	}
}

// go.modules refuses the root, so the error must not send anyone there.
func TestGoModules_whenRootModuleBesideGoDir_thenFail(t *testing.T) {
	dir, c := fixture(t, "go:\n  dir: sub\n", "mode: set\n", "")
	writeFile(t, dir, "sub/go.mod", "module example.com/m/sub\n\ngo 1.24\n")
	r := runner{root: dir, c: c}
	if err := r.goModules(); err == nil || !strings.HasPrefix(err.Error(), "go.mod at the repo root not gated: go.dir is sub") {
		t.Fatalf("ungated root module passed: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	if err := r.goModules(); err != nil {
		t.Fatal(err)
	}
}

// go names a toolchain it cannot fetch on stderr alone: the step must not swallow it.
func TestGofmt_whenGoEnvFails_thenItsReasonShown(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	fakeBin(t, "go", "echo 'go: download go1.99: no network' >&2; exit 1")
	p := filepath.Join(t.TempDir(), "stderr")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = f
	err = (runner{root: dir, c: c}).gofmt()
	os.Stderr = old
	_ = f.Close()
	if err == nil || !strings.Contains(err.Error(), "go env GOROOT") {
		t.Fatalf("err = %v", err)
	}
	if b, err := os.ReadFile(p); err != nil || !strings.Contains(string(b), "no network") {
		t.Fatalf("go's reason lost: %q %v", b, err)
	}
}

// A report ui.test did not write must never be read as its own; a non-empty dir in its place cannot be removed.
func TestUITest_whenOldReportStays_thenFail(t *testing.T) {
	dir, c := fixture(t, "ui:\n  test: \"true\"\n", "mode: set\n", lcovOK)
	r := runner{root: dir, c: c}
	for range 2 { // the second run finds no report to remove
		if err := r.uiTest(); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, dir, c.UI.Lcov+"/x", "x")
	if err := r.uiTest(); err == nil {
		t.Fatal("a report that could not be removed passed")
	}
}

// nestedFixture adds module example.com/m/sub at sub/ (untracked: changed lines of the branch) with sub's profile.
func nestedFixture(t *testing.T, cfg, subProfile string) (string, *config.Config) {
	t.Helper()
	prof := "mode: atomic\nexample.com/m/lib/a.go:3.14,5.2 1 1\nexample.com/m/lib/b.go:3.20,4.11 1 1\n" +
		"example.com/m/lib/b.go:4.11,6.3 1 1\nexample.com/m/lib/b.go:7.2,7.10 1 1\n"
	dir, c := fixture(t, cfg, prof, "")
	writeFile(t, dir, "sub/go.mod", "module example.com/m/sub\n\ngo 1.24\n")
	writeFile(t, dir, "sub/s.go", "package sub\n\nfunc S() int {\n\treturn 1\n}\n")
	writeFile(t, dir, ".git/ship/modules/sub/go.out", subProfile)
	return dir, c
}

func TestGates_whenNestedModuleTested_thenItsFloorPasses(t *testing.T) {
	dir, c := nestedFixture(t, "go:\n  modules: [sub]\n", "mode: atomic\nexample.com/m/sub/s.go:3.14,5.2 1 1\n")
	if err := (runner{root: dir, c: c}).gates(); err != nil {
		t.Fatal(err)
	}
}

// The root's fully covered lines must not carry the nested module: its own floor fails, and its changed lines
// fail the patch gate.
func TestGates_whenNestedModuleUntested_thenItsFloorAndPatchFail(t *testing.T) {
	dir, c := nestedFixture(t, "patch: 90\ngo:\n  modules: [sub]\n", "mode: atomic\nexample.com/m/sub/s.go:3.14,5.2 1 0\n")
	err := (runner{root: dir, c: c}).gates()
	if err == nil || !strings.Contains(err.Error(), "go sub coverage 0.0%") ||
		!strings.Contains(err.Error(), "sub/s.go: missing lines") {
		t.Fatalf("untested nested module passed: %v", err)
	}
}

func TestGates_whenNestedProfileForeign_thenFail(t *testing.T) {
	dir, c := nestedFixture(t, "go:\n  modules: [sub]\n", "mode: atomic\nexample.com/m/lib/a.go:3.14,5.2 1 1\n")
	err := (runner{root: dir, c: c}).gates()
	if err == nil || !strings.Contains(err.Error(), "no lines of module example.com/m/sub") {
		t.Fatalf("foreign nested profile passed: %v", err)
	}
}

func TestModTidy_whenNestedModuleUntidy_thenFailNamesIt(t *testing.T) {
	dir, c := nestedFixture(t, "go:\n  modules: [sub]\n", "mode: set\n")
	r := runner{root: dir, c: c}
	if err := r.modTidy(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "sub/go.mod", "module example.com/m/sub\n\ngo 1.24\n\nrequire golang.org/x/mod v0.20.0\n")
	if err := r.modTidy(); err == nil || !strings.HasPrefix(err.Error(), "sub: ") ||
		!strings.Contains(err.Error(), "run go mod tidy in sub") {
		t.Fatalf("untidy nested go.mod passed: %v", err)
	}
}

func TestGofmt_whenNestedModuleFileUnformatted_thenFail(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	writeFile(t, dir, "sub/go.mod", "module example.com/m/sub\n")
	writeFile(t, dir, "sub/s.go", "package sub\nfunc  S() {}\n")
	if err := (runner{root: dir, c: c}).gofmt(); err == nil || !strings.Contains(err.Error(), "sub/s.go") {
		t.Fatalf("nested module's file not gofmt'd: %v", err)
	}
}

// uiOnlyFixture is a repo of UI alone at the root (ui.dir ., no go: and no go.mod): origin/master at the first
// commit, a branch commit adding src/b.ts, and the lcov report where ui.test writes it.
func uiOnlyFixture(t *testing.T, lcov string) (string, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if _, err := gitx.Git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "master")
	git("config", "user.email", "t@example.com")
	git("config", "user.name", "t")
	git("config", "commit.gpgsign", "false")
	writeFile(t, dir, ".gitignore", "/coverage/\n")
	writeFile(t, dir, "src/a.ts", "export const a = 1\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	git("update-ref", "refs/remotes/origin/master", "HEAD")
	writeFile(t, dir, "src/b.ts", "export const b = 2\n")
	git("add", "-A")
	git("commit", "-q", "-m", "add b")
	writeFile(t, dir, "coverage/ui/lcov.info", lcov)
	c, err := config.Parse([]byte("ui:\n  dir: .\n"))
	if err != nil {
		t.Fatal(err)
	}
	return dir, c
}

// A repo of UI alone: the UI floor and the patch gate over its lines, no Go side looked for.
func TestGates_whenUIOnly_thenUIFloorAndPatchAlone(t *testing.T) {
	dir, c := uiOnlyFixture(t, "SF:src/a.ts\nDA:1,1\nend_of_record\nSF:src/b.ts\nDA:1,1\nend_of_record\n")
	if err := (runner{root: dir, c: c}).gates(); err != nil {
		t.Fatal(err)
	}
	dir, c = uiOnlyFixture(t, "SF:src/a.ts\nDA:1,1\nend_of_record\nSF:src/b.ts\nDA:1,0\nend_of_record\n")
	err := (runner{root: dir, c: c}).gates()
	if err == nil || !strings.Contains(err.Error(), "ui coverage 50.0%") ||
		!strings.Contains(err.Error(), "src/b.ts: missing lines") {
		t.Fatalf("untested UI line passed: %v", err)
	}
	if strings.Contains(err.Error(), "go coverage") || strings.Contains(err.Error(), "module") {
		t.Fatalf("a Go side was looked for: %v", err)
	}
}

// A repo of UI alone runs no Go step, lint and vuln included; a go.mod anywhere still fails the go modules step: a
// Go repo that forgot go: never passes as one of UI alone.
func TestGoSteps_whenUIOnly_thenStandDown(t *testing.T) {
	dir, c := uiOnlyFixture(t, "")
	r := runner{root: dir, c: c}
	called := false
	step := r.goOnly(func() error { called = true; return errors.New("ran") })
	if err := step(); err != nil || called {
		t.Fatalf("go step in a repo of UI alone: %v, ran %v", err, called)
	}
	c.Lint = "v0.0.0-ship-test"
	if err := Lint(dir, c); err != nil {
		t.Fatalf("lint: %v", err)
	}
	if err := Vuln(dir, c); err != nil {
		t.Fatalf("vuln: %v", err)
	}
	if err := r.goModules(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "backend/go.mod", "module example.com/m\n\ngo 1.24\n")
	if err := r.goModules(); err == nil || err.Error() != "go.mod in backend not gated: ship.yaml has no go: (go.dir, go.modules)" {
		t.Fatalf("go.mod below a repo of UI alone passed: %v", err)
	}
	writeFile(t, dir, "go.mod", "module example.com/m\n\ngo 1.24\n")
	if err := step(); err == nil || !called {
		t.Fatalf("go step with a root go.mod: %v, ran %v", err, called)
	}
}
