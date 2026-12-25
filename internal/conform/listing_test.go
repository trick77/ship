package conform

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/scaffold"
)

// A file gone from disk but still in git's index is no file: no rule finds anything in it.
func TestRun_whenTrackedThenDeleted_thenNoFinding(t *testing.T) {
	r := app(t)
	gone := []string{"backend/.golangci.yml", "backend/internal/version/version.go", "backend/internal/nested/go.mod"}
	for _, p := range gone {
		r.write(p, "package version\n")
		if _, err := gitx.Git(r.dir, "add", p); err != nil {
			t.Fatal(err)
		}
	}
	if out, _ := r.run(appShip); !strings.Contains(out, "FAIL golangci: ") || !strings.Contains(out, "FAIL handrolled: ") {
		t.Fatalf("present, yet not found:\n%s", out)
	}
	for _, p := range gone {
		r.remove(p)
	}
	if out, err := r.run(appShip); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

// git ls-files failing leaves the rules nothing to find: said and failed, never a silent ok.
func TestRun_whenListingFails_thenFails(t *testing.T) {
	r := app(t)
	r.write(".git/index", "broken")
	out, err := r.run(appShip)
	if err == nil || strings.Count(out, "FAIL git: ") != 1 || !strings.Contains(out, "ok golangci\n") {
		t.Errorf("%v\n%s", err, out)
	}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.HasPrefix(l, "FAIL ") && !strings.HasPrefix(l, "FAIL git: ") {
			t.Errorf("unexpected %q", l)
		}
	}
}

// The go tool skips files named _x.go and .x.go: no rule judges them.
func TestInModuleAt_whenFileNameIgnoredByGo_thenFalse(t *testing.T) {
	for f, want := range map[string]bool{
		"internal/app/x.go": true, "x.go": true, "go.mod": true, "internal/app/x_test.go": true,
		"internal/app/_old.go": false, "internal/app/.old.go": false, "_x.go": false, "store/_x_test.go": false,
	} {
		if got := inModuleAt(".", f, nil); got != want {
			t.Errorf("%s: %v, want %v", f, got, want)
		}
	}
}

// Only a path through .. leaves the repo, not a name starting with two dots.
func TestRel_whenNameStartsWithDots_thenRelative(t *testing.T) {
	root := t.TempDir()
	e := &env{root: root}
	if got := e.rel(filepath.Join(root, "..gen", "model.go")); got != "..gen/model.go" {
		t.Errorf("rel = %q", got)
	}
	out := filepath.Join(filepath.Dir(root), "other", "x.go")
	if got := e.rel(out); got != filepath.ToSlash(out) {
		t.Errorf("outside: rel = %q", got)
	}
}

// The cached answer is the asked repo's: origin moved to another one asks again.
func TestVisibility_whenOriginChanges_thenAskedAgain(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		if req.URL.Path == "/repos/o/app" {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	r := newRepo(t, nil)
	o := Options{Out: &r.out, API: srv.URL, Getenv: fakeEnv(nil)}.withDefaults()
	ask := func(repo, want string, wantCalls int) {
		t.Helper()
		if v, err := (&env{root: r.dir, o: o, owner: "o", repo: repo}).visibility(); v != want || err != nil || calls != wantCalls {
			t.Errorf("%s: %q %v, %d calls, want %q, %d", repo, v, err, calls, want, wantCalls)
		}
	}
	ask("app", "private", 1)
	ask("app", "private", 1)
	ask("lib", "public", 2)
	ask("lib", "public", 2)
	// The format before it named no repo: a miss, never another repo's answer.
	r.write(".git/ship/visibility", "private\n")
	ask("lib", "public", 3)
}

// One defect several rules trip over is one FAIL and counts once.
func TestReport_whenRulesRepeatAFinding_thenOnce(t *testing.T) {
	r := app(t)
	r.write(scaffold.CI, "jobs: [\n")
	out, err := r.run(appShip + allowScaffold(scaffold.CI))
	if err == nil || !strings.HasPrefix(err.Error(), "1 failed") || strings.Count(out, "FAIL ") != 1 ||
		!strings.Contains(out, "FAIL workflows: .github/workflows/ci.yaml: yaml") {
		t.Errorf("%v\n%s", err, out)
	}
	// A rule left with repeats alone still says so: neither ok nor silent.
	if !strings.Contains(out, "also visibility: 1 finding(s) reported above\n") {
		t.Errorf("visibility unsaid:\n%s", out)
	}
	// An allowed finding was never printed as a FAIL: the other rule's stands.
	out, err = r.run(appShip + allowScaffold(scaffold.CI) + "  - { rule: workflows, why: x }\n")
	if err == nil || strings.Count(out, "FAIL ") != 1 || !strings.Contains(out, "FAIL visibility: ") {
		t.Errorf("workflows allowed: %v\n%s", err, out)
	}
}
