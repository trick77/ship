package scaffold

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
)

func parse(t *testing.T, s string) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func write(t *testing.T, dir, p, s string) {
	t.Helper()
	full := filepath.Join(dir, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func byPath(t *testing.T, files []File, p string) File {
	t.Helper()
	for _, f := range files {
		if f.Path == p {
			return f
		}
	}
	t.Fatalf("no %s in %v", p, paths(files))
	return File{}
}

func paths(files []File) []string {
	var ps []string
	for _, f := range files {
		ps = append(ps, f.Path)
	}
	return ps
}

const app = "go:\n  dir: backend\nui: {}\nimages:\n  - {}\n  - { suffix: -ui, target: core-ui }\n"

// ipverse-core's CI caller, the private shape, as the consumers had it before ship owned it, plus the Dependabot job.
const privateCI = `name: CI

# Dependabot PRs only (Actions minutes): own pushes are gated by the pre-push hook, a bot PR has none.
# By hand: gh workflow run CI --ref <branch>
on:
  pull_request:
    branches: [master]
  workflow_dispatch:

permissions:
  contents: read

concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: true

jobs:
  check:
    if: github.event_name != 'pull_request' || github.event.pull_request.user.login == 'dependabot[bot]'
    uses: trick77/ship/.github/workflows/check.yaml@master
    with:
      go-dir: backend
      node-version: "26"
` + dependabotCIJob

// The Dependabot caller, the same in every consumer's CI: ship's dependabot.yaml merges routine bumps, assigns the
// rest to trick77.
const dependabotCIJob = `
  # Lands a routine Dependabot bump once check passed, assigns the rest to trick77 (ship's dependabot.yaml says how).
  # !cancelled(): a red gate still assigns, a run superseded by a newer push does not. Dependabot's PRs alone call it:
  # no skipped check on others, no write grant asked on a fork's PR.
  dependabot:
    needs: [check]
    if: >-
      !cancelled() && github.event_name == 'pull_request' &&
      github.event.pull_request.user.login == 'dependabot[bot]'
    uses: trick77/ship/.github/workflows/dependabot.yaml@master
    with:
      check: ${{ needs.check.result }}
    permissions:
      contents: write
      pull-requests: write
      issues: write
`

const publicLibCI = `name: CI

# Every pull request, fork PRs included (read-only token, no secrets): Dependabot and outside contributors have no
# pre-push hook. Own pushes are gated by the hook already. By hand: gh workflow run CI --ref <branch>
on:
  pull_request:
    branches: [master]
  workflow_dispatch:

permissions:
  contents: read

concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: true

jobs:
  check:
    uses: trick77/ship/.github/workflows/check.yaml@master
` + dependabotCIJob

// Weekly on public repos (free minutes); private ones by hand only: every push runs govulncheck already.
const publicLibVuln = `name: Vuln

# Weekly govulncheck: a vulnerability published since the last push fails here, not on the next one.
# By hand: gh workflow run Vuln
on:
  schedule:
    - cron: "17 5 * * 1"
  workflow_dispatch:

permissions:
  contents: read

# One scan per ref: a newer run cancels the one in progress (read-only, nothing to finish).
concurrency:
  group: vuln-${{ github.ref }}
  cancel-in-progress: true

jobs:
  vuln:
    uses: trick77/ship/.github/workflows/vuln.yaml@master
`

func TestFiles_whenApp_thenEveryOwnedFile(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "Containerfile", "FROM scratch\n")
	files, err := Files(dir, parse(t, app), Facts{Repo: "core", Visibility: "private", DockerDirs: []string{"/"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{CI, Release, Vuln, Cleanup, Dependabot, Ignore, "ui/" + ESLint, "ui/" + TSConfigNode, "ui/" + NPMRC,
		GitIgnore, Makefile}
	if got := paths(files); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("files %v", got)
	}
	if ci := byPath(t, files, CI); string(ci.Want) != privateCI || ci.Exists || !ci.Differs() {
		t.Errorf("ci.yaml:\n%s", ci.Want)
	}
	rel := string(byPath(t, files, Release).Want)
	for _, s := range []string{"options: [patch, minor, major, auto]", "go-dir: backend", "packages: write", "id-token: write"} {
		if !strings.Contains(rel, s) {
			t.Errorf("release.yaml lacks %q:\n%s", s, rel)
		}
	}
	if v := string(byPath(t, files, Vuln).Want); !strings.Contains(v, "    with:\n      go-dir: backend\n") ||
		strings.Contains(v, "pull_request") || strings.Contains(v, "schedule:") ||
		!strings.Contains(v, "on:\n  workflow_dispatch:\n") || !strings.Contains(v, "group: vuln-${{ github.ref }}") {
		t.Errorf("vuln.yaml:\n%s", v)
	}
	if cl := string(byPath(t, files, Cleanup).Want); !strings.Contains(cl, `packages: '["core", "core-ui"]'`) {
		t.Errorf("cleanup:\n%s", cl)
	}
	dep := string(byPath(t, files, Dependabot).Want)
	for _, s := range []string{"directory: /backend", "directory: /ui", "package-ecosystem: docker",
		"actions-non-major:", "timezone: Europe/Zurich"} {
		if !strings.Contains(dep, s) {
			t.Errorf("dependabot lacks %q:\n%s", s, dep)
		}
	}
	// gomod only: npm's "all" would open a PR for every transitive lockfile entry.
	if n := strings.Count(dep, "dependency-type: all"); n != 1 {
		t.Errorf("dependabot: %d allow-all, want 1 (gomod):\n%s", n, dep)
	}
	if ig := string(byPath(t, files, Ignore).Want); !strings.Contains(ig, "*\n!backend\n!ui\n") ||
		!strings.Contains(ig, "ui/node_modules\nui/dist\n") {
		t.Errorf(".dockerignore:\n%s", ig)
	}
	if gi := string(byPath(t, files, GitIgnore).Want); !strings.Contains(gi, "coverage/ui/\nui/node_modules/\nui/*.tsbuildinfo\nui/dist/\n") {
		t.Errorf(".gitignore:\n%s", gi)
	}
	if i, j := strings.Index(dep, "    groups:\n      # No group per tool"), strings.Index(dep, "\n\n  # Base images"); i < 0 || j < i ||
		dep[i:j+1] != npmGroups {
		t.Errorf("dependabot npm groups:\n%s", dep)
	}
	for p, want := range map[string]string{ESLint: eslintConfig, TSConfigNode: tsconfigNode, NPMRC: "save-exact=true\n"} {
		if got := string(byPath(t, files, "ui/"+p).Want); got != want {
			t.Errorf("ui/%s:\n%s", p, got)
		}
	}
}

func TestFiles_whenPublicLibrary_thenCallersOnly(t *testing.T) {
	dir := t.TempDir()
	files, err := Files(dir, parse(t, ""), Facts{Repo: "webfetch", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(files); strings.Join(got, " ") != strings.Join([]string{CI, Release, Vuln, Dependabot}, " ") {
		t.Fatalf("files %v", got)
	}
	if ci := byPath(t, files, CI); string(ci.Want) != publicLibCI {
		t.Errorf("ci.yaml:\n%s", ci.Want)
	}
	rel := string(byPath(t, files, Release).Want)
	if strings.Contains(rel, "packages:") || strings.Contains(rel, "go-dir") {
		t.Errorf("library release.yaml:\n%s", rel)
	}
	if v := byPath(t, files, Vuln); string(v.Want) != publicLibVuln {
		t.Errorf("vuln.yaml:\n%s", v.Want)
	}
	if dep := string(byPath(t, files, Dependabot).Want); strings.Contains(dep, "npm") || strings.Contains(dep, "docker") ||
		!strings.Contains(dep, "directory: /\n") {
		t.Errorf("dependabot:\n%s", dep)
	}
}

// Off (the tests above hold its bytes) or on, the rest of ci.yaml is the same: the job is appended, nothing else moves.
func TestFiles_whenDependabotRelease_thenJobAppended(t *testing.T) {
	ci := func(s string) string {
		t.Helper()
		files, err := Files(t.TempDir(), parse(t, s), Facts{Visibility: "public"})
		if err != nil {
			t.Fatal(err)
		}
		return string(byPath(t, files, CI).Want)
	}
	if got := ci("dependabot:\n  release: false\n"); got != publicLibCI {
		t.Errorf("off, ci.yaml:\n%s", got)
	}
	on := ci("dependabot:\n  release: true\n")
	job, ok := strings.CutPrefix(on, publicLibCI+"\n  # ship.yaml dependabot.release: ")
	if !ok || !strings.HasSuffix(on, "failed\"\n") {
		t.Fatalf("on, ci.yaml:\n%s", on)
	}
	for _, s := range []string{"    needs: [dependabot]\n    if: >-\n      !cancelled() && needs.dependabot.outputs.merged == 'true'\n",
		"    permissions:\n      actions: write\n      contents: read\n      pull-requests: write\n    steps:\n",
		"          TAG_PREFIX: \"\"\n          GO_MOD: \"go.mod\"\n          GO_SUM: \"go.sum\"\n"} {
		if !strings.Contains(job, s) {
			t.Errorf("job lacks %q:\n%s", s, job)
		}
	}
	for _, run := range strings.Split(job, "run: |\n")[1:] {
		if script, _, _ := strings.Cut(run, "\n      - "); strings.Contains(script, "${{") {
			t.Errorf("an expression inside a script:\n%s", script)
		}
	}
	// go.dir's own two files, never a nested module's.
	if got := ci("tag_prefix: v\ngo:\n  dir: backend\n  modules: [kit]\ndependabot:\n  release: true\n"); !strings.Contains(got,
		"          TAG_PREFIX: \"v\"\n          GO_MOD: \"backend/go.mod\"\n          GO_SUM: \"backend/go.sum\"\n") {
		t.Errorf("go.dir, ci.yaml:\n%s", got)
	}
	if _, err := Files(t.TempDir(), parse(t, "dependabot:\n  release: true\n"), Facts{Visibility: "private"}); err == nil {
		t.Error("private accepted")
	}
}

// The job's scripts as the runner runs them (bash -e), gh stubbed but for its --jq: what is unreleased decides, against
// the repo's own last release; a failed lookup or dispatch is a red job, which assigns the PR.
func TestReleaseBump_whenRun_thenDispatchedOnUnreleasedGoBump(t *testing.T) {
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("no jq to run the job's --jq filters")
	}
	files, err := Files(t.TempDir(), parse(t, "dependabot:\n  release: true\n"), Facts{Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Jobs map[string]struct {
			Steps []struct {
				If  string `yaml:"if"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(byPath(t, files, CI).Want, &w); err != nil {
		t.Fatal(err)
	}
	steps := w.Jobs["release-bump"].Steps
	if len(steps) != 2 || steps[0].If != "" || steps[1].If != "failure()" {
		t.Fatalf("steps %+v, want the dispatch and its failure()", steps)
	}
	// The stub logs its arguments without the filter, answers releases, compare and commits from the case through --jq,
	// and fails the call whose arguments contain FAIL (an API error's body lands on stdout, as gh's does).
	const stub = `#!/bin/sh
filter= prev= args=
for a in "$@"; do
  [ "$prev" != --jq ] || filter="$a"
  { [ "$a" = --jq ] || [ "$prev" = --jq ]; } || args="$args $a"
  prev="$a"
done
echo "${args# }" >> "$LOG"
[ -z "$FAIL" ] || case "$args" in *"$FAIL"*) echo '{"message":"Server Error"}'; exit 1 ;; esac
case "$args" in
  *"/releases") printf '%s' "$RELEASES" | "$JQ" -r "$filter" ;;
  *"/compare/"*) printf '%s' "$COMPARE" | "$JQ" -r "$filter" ;;
  *"/commits/"*) printf '%s' "$COMPARE" | "$JQ" ".commits[] | select(.sha == \"${args##*/}\")" | "$JQ" -r "$filter" ;;
esac
`
	run := func(t *testing.T, script string, env ...string) (log, out string, err error) {
		t.Helper()
		dir := t.TempDir()
		write(t, dir, "gh", stub)
		if err := os.Chmod(filepath.Join(dir, "gh"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Env = append(append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "JQ="+jq,
			"LOG="+filepath.Join(dir, "log"), "GITHUB_REPOSITORY=o/r", "BASE_REF=main", "FAIL="), env...)
		b, err := cmd.CombinedOutput()
		l, _ := os.ReadFile(filepath.Join(dir, "log"))
		return string(l), string(b), err
	}
	releases := func(tags ...string) string {
		var s []string
		for _, tag := range tags {
			s = append(s, `{"tag_name":"`+tag+`","draft":false}`)
		}
		return "[" + strings.Join(s, ",") + "]"
	}
	// Each commit is "author file...", its sha c0, c1...; author "-" is one GitHub knows no account for.
	compare := func(commits ...string) string {
		var s []string
		for i, c := range commits {
			f := strings.Fields(c)
			author := `{"login":"` + f[0] + `"}`
			if f[0] == "-" {
				author = "null"
			}
			s = append(s, fmt.Sprintf(`{"sha":"c%d","author":%s,"files":[{"filename":"%s"}]}`, i, author,
				strings.Join(f[1:], `"},{"filename":"`)))
		}
		return `{"commits":[` + strings.Join(s, ",") + `]}`
	}
	const bot = "dependabot[bot] "
	// Newest first, as GitHub lists them: a nested module's, a draft, a foreign tag; 1.10.0 beats 1.9.0.
	mixed := `[{"tag_name":"kit/v9.0.0","draft":false},{"tag_name":"v2.0.0","draft":true},{"tag_name":"nightly","draft":false},` +
		`{"tag_name":"v1.9.0","draft":false},{"tag_name":"v1.10.0","draft":false},{"tag_name":"3.0.0","draft":false}]`
	const list, dispatch = "api --paginate repos/o/r/releases\n", "workflow run release.yaml --repo o/r --ref main -f bump=auto\n"
	for _, tc := range []struct {
		name, prefix, mod, releases, compare, fail string
		// last is the release compared with, "" when it never gets there; looked are the commits whose files it read.
		last, looked   string
		dispatched, ok bool
	}{
		{"go.mod bumped", "v", "go.mod", releases("v1.0.0"), compare(bot + "README.md go.mod"), "", "v1.0.0", "c0", true, true},
		{"go.sum bumped, no prefix", "", "go.mod", releases("1.0.0"), compare(bot + "go.sum"), "", "1.0.0", "c0", true, true},
		{"go.dir's", "v", "backend/go.mod", releases("v1.0.0"), compare(bot + "backend/go.mod"), "", "v1.0.0", "c0", true, true},
		// This PR bumped an action; the Go bump merged before it was skipped by release auto, still unreleased.
		{"earlier skipped Go bump", "v", "go.mod", releases("v1.0.0"),
			compare("trick77 a.go", bot+"go.mod go.sum", bot+".github/workflows/x.yaml"), "", "v1.0.0", "c1", true, true},
		{"Go bump is the last commit", "v", "go.mod", releases("v1.0.0"), compare(bot+"x.yaml", bot+"go.mod"), "", "v1.0.0", "c0 c1", true, true},
		// A dependency added by hand waits for its release by hand, whatever Dependabot merges meanwhile.
		{"go.mod changed by hand", "v", "go.mod", releases("v1.0.0"),
			compare("trick77 go.mod go.sum", "- go.mod", bot+".github/workflows/x.yaml"), "", "v1.0.0", "c2", false, true},
		{"not bumped", "v", "go.mod", releases("v1.0.0"), compare(bot + "go.mod.bak cargo.mod"), "", "v1.0.0", "c0", false, true},
		{"nested module's only", "v", "go.mod", releases("v1.0.0"), compare(bot + "kit/go.mod kit/go.sum"), "", "v1.0.0", "c0", false, true},
		{"released tip", "v", "go.mod", releases("v1.0.0"), compare(), "", "v1.0.0", "", false, true},
		{"the repo's highest release", "v", "go.mod", mixed, compare(), "", "v1.10.0", "", false, true},
		{"no release yet", "v", "go.mod", releases(), "", "", "", "", false, true},
		{"nested releases only", "v", "go.mod", releases("kit/v0.1.0"), "", "", "", "", false, true},
		{"releases lookup fails", "v", "go.mod", releases("v1.0.0"), "", "/releases", "", "", false, false},
		{"compare fails", "v", "go.mod", releases("v1.0.0"), compare(bot + "go.mod"), "/compare/", "v1.0.0", "", false, false},
		{"commit lookup fails", "v", "go.mod", releases("v1.0.0"), compare(bot + "go.mod"), "/commits/", "v1.0.0", "c0", false, false},
		{"dispatch fails", "v", "go.mod", releases("v1.0.0"), compare(bot + "go.mod"), "workflow run", "v1.0.0", "c0", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, out, err := run(t, steps[0].Run, "TAG_PREFIX="+tc.prefix, "GO_MOD="+tc.mod,
				"GO_SUM="+strings.TrimSuffix(tc.mod, "mod")+"sum", "RELEASES="+tc.releases, "COMPARE="+tc.compare, "FAIL="+tc.fail)
			if (err == nil) != tc.ok {
				t.Errorf("%v, want ok %v\n%s", err, tc.ok, out)
			}
			want := list
			if tc.last != "" {
				want += "api --paginate repos/o/r/compare/" + tc.last + "...main?per_page=100\n"
			}
			for _, sha := range strings.Fields(tc.looked) {
				want += "api --paginate repos/o/r/commits/" + sha + "\n"
			}
			if tc.dispatched {
				want += dispatch
			}
			if log != want {
				t.Errorf("gh got:\n%swant:\n%s\n%s", log, want, out)
			}
		})
	}
	const assign = "api -X POST repos/o/r/issues/7/assignees -f assignees[]=trick77\n"
	if log, out, err := run(t, steps[1].Run, "PR=7"); err != nil || log != assign {
		t.Errorf("assign: %v, gh got %q\n%s", err, log, out)
	}
}

func TestFiles_whenGoModules_thenGomodEntryEach(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, "go:\n  modules: [kit, ./kit/auth/]\n"),
		Facts{Repo: "example", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	dep := string(byPath(t, files, Dependabot).Want)
	for _, s := range []string{"gomod\n    directory: /\n", "gomod\n    directory: /kit\n", "gomod\n    directory: /kit/auth\n"} {
		if !strings.Contains(dep, s) {
			t.Errorf("dependabot lacks %q:\n%s", s, dep)
		}
	}
	// Every gomod entry bumps `// indirect` requirements too, github-actions keeps Dependabot's default.
	if n := strings.Count(dep, "    allow:\n      - dependency-type: all\n    groups:\n"); n != 3 {
		t.Errorf("dependabot: %d allow-all entries, want 3 (one per gomod):\n%s", n, dep)
	}
}

func TestFiles_whenDependabotIgnore_thenUnderItsEcosystem(t *testing.T) {
	c := parse(t, "go:\n  dir: backend\n  modules: [kit]\nui: {}\ndependabot:\n  ignore:\n"+
		"    - { ecosystem: gomod, dependency: github.com/ncruces/go-sqlite3, why: bindings welded to v0.23.3 }\n"+
		"    - { ecosystem: npm, dependency: mermaid, versions: [\">=12.1.0\", \"<13\"], why: drops a diagram type }\n")
	files, err := Files(t.TempDir(), c, Facts{Repo: "example", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	dep := string(byPath(t, files, Dependabot).Want)
	gomod := "          - major\n    ignore:\n      # bindings welded to v0.23.3\n" +
		"      - dependency-name: \"github.com/ncruces/go-sqlite3\"\n\n"
	// go.dir's block and the nested module's: ship.yaml names a dependency, not a directory.
	if strings.Count(dep, gomod) != 2 {
		t.Errorf("gomod ignore, want it under both gomod entries:\n%s", dep)
	}
	npm := "        versions: [\">=6.1.0\"]\n      # drops a diagram type\n" +
		"      - dependency-name: \"mermaid\"\n        versions: [\">=12.1.0\", \"<13\"]\n"
	if !strings.Contains(dep, npm) {
		t.Errorf("npm ignore, want it after the typescript cap:\n%s", dep)
	}
	if strings.Count(dep, "ignore:") != 3 {
		t.Errorf("ignore blocks, want gomod twice and npm once:\n%s", dep)
	}
}

func TestFiles_whenIgnoreForAbsentEcosystem_thenError(t *testing.T) {
	// No ui:, no Containerfile, no compose pin: an ignore there would be written nowhere while init stays green.
	for _, eco := range []string{"npm", "docker", "docker-compose"} {
		c := parse(t, "dependabot:\n  ignore:\n    - { ecosystem: "+eco+", dependency: x, why: y }\n")
		if _, err := Files(t.TempDir(), c, Facts{Visibility: "public"}); err == nil {
			t.Errorf("%s ignore without an entry accepted", eco)
		}
	}
}

func TestFiles_whenComposePins_thenComposeEntry(t *testing.T) {
	for _, compose := range []bool{false, true} {
		files, err := Files(t.TempDir(), parse(t, ""), Facts{Repo: "example", Visibility: "private", Compose: compose})
		if err != nil {
			t.Fatal(err)
		}
		dep := string(byPath(t, files, Dependabot).Want)
		entry := "  - package-ecosystem: docker-compose\n    directory: /\n"
		if strings.Contains(dep, entry) != compose || compose && !strings.Contains(dep, "      compose-major:") {
			t.Errorf("compose %v, dependabot:\n%s", compose, dep)
		}
	}
}

// A repo of UI alone at the root (no go:, no go.mod): no Go caller or gomod entry, and the .gitignore block anchored
// at the root (git ignores a ./ pattern: it matches nothing).
func TestFiles_whenUIOnlyAtRoot_thenNoGoAndRootAnchored(t *testing.T) {
	dir := t.TempDir()
	if _, err := gitx.Git(dir, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	c := parse(t, "ui:\n  dir: .\n")
	files, err := Files(dir, c, Facts{Repo: "example", Visibility: "public", NodeVersion: "26"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{CI, Release, Dependabot, ESLint, TSConfigNode, NPMRC, GitIgnore, Makefile}
	if got := paths(files); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("files %v, want %v", got, want)
	}
	if dep := string(byPath(t, files, Dependabot).Want); strings.Contains(dep, "gomod") ||
		!strings.HasPrefix(dep, "version: 2\nupdates:\n  - package-ecosystem: npm\n    directory: /\n") {
		t.Errorf("dependabot:\n%s", dep)
	}
	gi := "# ship:begin (owned by ship init; the repo's own lines go above the begin marker)\n" +
		"# What the gate and the UI build write into the tree.\n" +
		"coverage/ui/\n/node_modules/\n/*.tsbuildinfo\n/dist/\n# ship:end\n"
	if got := string(byPath(t, files, GitIgnore).Want); got != gi {
		t.Errorf(".gitignore:\n%s", got)
	}
	if ci := string(byPath(t, files, CI).Want); !strings.Contains(ci, "node-version: \"26\"\n      ui-dir: .\n") {
		t.Errorf("ci.yaml:\n%s", ci)
	}
	// A go.mod at the root is Go again, go: or not.
	write(t, dir, "go.mod", "module x\n")
	if files, err = Files(dir, c, Facts{Repo: "example", Visibility: "public"}); err != nil {
		t.Fatal(err)
	}
	byPath(t, files, Vuln)
	if dep := string(byPath(t, files, Dependabot).Want); !strings.Contains(dep, "gomod") {
		t.Errorf("dependabot with go.mod:\n%s", dep)
	}
	// A gomod ignore without Go would be written nowhere.
	if err := os.Remove(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	c = parse(t, "ui:\n  dir: .\ndependabot:\n  ignore:\n    - { ecosystem: gomod, dependency: x, why: y }\n")
	if _, err := Files(dir, c, Facts{Repo: "example", Visibility: "public"}); err == nil {
		t.Error("gomod ignore without Go accepted")
	}
}

func TestFiles_whenUIElsewhere_thenInputsAndOwnedFilesThere(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module x\n") // a Go repo: without one it is a repo of UI alone
	c := parse(t, "ui:\n  dir: web\n")
	files, err := Files(dir, c, Facts{Repo: "example", Visibility: "public", NodeVersion: "27"})
	if err != nil {
		t.Fatal(err)
	}
	ci := string(byPath(t, files, CI).Want)
	if !strings.Contains(ci, "node-version: \"27\"\n      ui-dir: web\n") || strings.Contains(ci, "go-dir") {
		t.Errorf("ci.yaml:\n%s", ci)
	}
	for _, p := range []string{ESLint, TSConfigNode, NPMRC} {
		byPath(t, files, "web/"+p)
	}
	if mk := byPath(t, files, Makefile); !strings.HasPrefix(string(mk.Want), Begin) {
		t.Errorf("Makefile:\n%s", mk.Want)
	}
}

func TestFiles_whenFactsMissing_thenManual(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, "images:\n  - {}\n"), Facts{})
	if err != nil {
		t.Fatal(err)
	}
	if f := byPath(t, files, CI); !strings.Contains(f.Manual, "visibility unknown") || !f.Differs() {
		t.Errorf("ci: %+v", f)
	}
	if f := byPath(t, files, Vuln); !strings.Contains(f.Manual, "visibility unknown") || !f.Differs() {
		t.Errorf("vuln: %+v", f)
	}
	if f := byPath(t, files, Cleanup); !strings.Contains(f.Manual, "origin") {
		t.Errorf("cleanup: %+v", f)
	}
	if f := byPath(t, files, Dependabot); !strings.Contains(f.Manual, "dependabot.day") || !f.Differs() {
		t.Errorf("dependabot: %+v", f)
	}
}

func TestFiles_whenBlocks_thenRepoLinesKept(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, Makefile, "build:\n\tgo build ./...")
	write(t, dir, Ignore, "backend/web/dist\n")
	c := parse(t, "images:\n  - {}\n")
	files, err := Files(dir, c, Facts{Repo: "r", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	mk := byPath(t, files, Makefile)
	if !strings.HasPrefix(string(mk.Want), "build:\n\tgo build ./...\n\n"+Begin) || !strings.HasSuffix(string(mk.Want), End+"\n") {
		t.Errorf("Makefile:\n%s", mk.Want)
	}
	ig := byPath(t, files, Ignore)
	if !strings.HasPrefix(string(ig.Want), Begin) || !strings.HasSuffix(string(ig.Want), End+"\n\nbackend/web/dist\n") {
		t.Errorf(".dockerignore:\n%s", ig.Want)
	}
	// Written, a second render is clean, and a stale block is replaced in place.
	if _, err := Write(dir, files); err != nil {
		t.Fatal(err)
	}
	stale := strings.Replace(string(mk.Want), "lint:\n", "lint: tidy\n", 1) + "tidy:\n\tgo mod tidy\n"
	write(t, dir, Makefile, stale)
	files, err = Files(dir, c, Facts{Repo: "r", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Path != Makefile && f.Differs() {
			t.Errorf("%s differs after Write", f.Path)
		}
	}
	if mk := byPath(t, files, Makefile); string(mk.Want) != string(mk.Have[:bytes.Index(mk.Have, []byte("lint: tidy"))])+
		"lint:\n\t$(SHIP_CMD) lint\n"+End+"\ntidy:\n\tgo mod tidy\n" {
		t.Errorf("replaced block:\n%s", mk.Want)
	}
}

func TestFiles_whenOwnTargetsOutsideBlock_thenManual(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, Makefile, "check:\n\tmake test\n")
	files, err := Files(dir, parse(t, ""), Facts{Repo: "example", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	if mk := byPath(t, files, Makefile); !strings.Contains(mk.Manual, "own check") {
		t.Errorf("Makefile: %+v", mk)
	}
	wrote, err := Write(dir, files)
	if err != nil || strings.Join(wrote, " ") != strings.Join([]string{CI, Release, Vuln, Dependabot}, " ") {
		t.Fatalf("wrote %v %v", wrote, err)
	}
}

// make runs the last recipe of a target: one below the block takes check: from ship, one above is dead.
func TestFiles_whenOwnTargetsBesideBlock_thenManual(t *testing.T) {
	const block = Begin + "\ncheck:\n\told\n" + End + "\n"
	for body, own := range map[string]string{
		block + "lint:\n\teslint .\n":        "own lint",
		"check:\n\tmake test\n" + block:      "own check",
		block + "check: gen\n\n# why\n\tx\n": "own check",
		block + "check: ; make test\n":       "own check",
		block + "check:: gen\n":              "own check",
		"SHIP_CMD := ship\n":                 "own SHIP_CMD",
		"check: gen\n":                       "own check",
		// make merges prerequisites into the block's target, and the block's ?= yields to a value set.
		"check: gen\n" + block:                            "",
		block + "check: gen \\\n\tmore # a; b\nx:\n\ty\n": "",
		"SHIP_CMD := ship\n" + block:                      "",
		"build:\n\tx\n" + block + "checks:\n\t":           "",
		block + "# check: is ship's\n":                    "",
	} {
		dir := t.TempDir()
		write(t, dir, Makefile, body)
		files, err := Files(dir, parse(t, ""), Facts{Repo: "example", Visibility: "public"})
		if err != nil {
			t.Fatal(err)
		}
		mk := byPath(t, files, Makefile)
		if own == "" && (mk.Manual != "" || !strings.Contains(string(mk.Want), "$(SHIP_CMD) check")) ||
			own != "" && (!strings.Contains(mk.Manual, own) || mk.Want != nil) {
			t.Errorf("%q: manual %q, want:\n%s", body, mk.Manual, mk.Want)
		}
	}
}

// A block with a marker missing is fixed by hand: a second one added beside it would, on the next run, end the first
// and take the repo's lines in between with it.
func TestFiles_whenBlockMarkersUnpaired_thenManual(t *testing.T) {
	c := parse(t, "images:\n  - {}\nui: {}\n")
	for name, tc := range map[string]struct {
		body   string
		manual bool
	}{
		"no end":           {Begin + "\nx\nown\n", true},
		"no begin":         {"x\n" + End + "\nown\n", true},
		"end before begin": {End + "\nown\n" + Begin + "\n", true},
		"begin twice":      {Begin + "\nx\nown\n" + Begin + "\ny\n" + End + "\n", true},
		"paired":           {"own\n" + Begin + "\nx\n" + End + "\nown\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, p := range []string{Makefile, Ignore, GitIgnore} {
				write(t, dir, p, tc.body)
			}
			files, err := Files(dir, c, Facts{Repo: "r", Visibility: "public"})
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{Makefile, Ignore, GitIgnore} {
				f := byPath(t, files, p)
				if got := strings.Contains(f.Manual, "marker"); got != tc.manual || got != (f.Want == nil) {
					t.Errorf("%s: manual %q, want:\n%s", p, f.Manual, f.Want)
				}
			}
		})
	}
}

// kit and toolkit are v0.x: one group, before the catch-alls, in go.dir's entry and every nested module's.
const gomodGroups = `    groups:
      # kit and toolkit are ours and v0.x: a minor may break. One PR for both,
      # never inside the catch-all (first matching group wins).
      own:
        patterns:
          - "github.com/trick77/ship/kit"
          - "github.com/trick77/ship/kit/*"
          - "github.com/trick77/toolkit"
          - "github.com/trick77/toolkit/*"
      gomod-non-major:
        patterns:
          - "*"
        update-types:
          - patch
          - minor
      gomod-major:
        patterns:
          - "*"
        update-types:
          - major

`

func TestFiles_whenGomod_thenOwnGroupFirst(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, "go:\n  modules: [kit]\n"), Facts{Repo: "example", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	if dep := string(byPath(t, files, Dependabot).Want); strings.Count(dep, gomodGroups) != 2 {
		t.Errorf("gomod groups, want them under both gomod entries:\n%s", dep)
	}
}

// Our own modules tag often: gomod lets them skip the cooldown.
const gomodHead = `    commit-message: { prefix: deps }   # Go style: "deps: bump …"
    schedule:
      interval: weekly
      day: wednesday
      time: "16:00"
      timezone: Europe/Zurich
    cooldown:
      default-days: 7
      # kit and toolkit are ours and tag several times a week: with the
      # cooldown a consumer trailed them by up to two weeks. No wait for them.
      exclude:
        - "github.com/trick77/ship/kit*"
        - "github.com/trick77/toolkit*"
    open-pull-requests-limit: 5
`

// The other ecosystems keep the weekly schedule and the plain cooldown.
const weeklyHead = `    commit-message: { prefix: deps }   # Go style: "deps: bump …"
    schedule:
      interval: weekly
      day: wednesday
      time: "16:00"
      timezone: Europe/Zurich
    cooldown:
      default-days: 7
    open-pull-requests-limit: 5
`

func TestFiles_whenGomod_thenOwnModulesSkipCooldown(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, "go:\n  modules: [kit]\nui: {}\n"),
		Facts{Repo: "example", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	dep := string(byPath(t, files, Dependabot).Want)
	if n := strings.Count(dep, gomodHead); n != 2 {
		t.Errorf("gomod head: %d, want 2 (go.dir + nested module):\n%s", n, dep)
	}
	for _, eco := range []string{"npm", "github-actions"} {
		i := strings.Index(dep, "  - package-ecosystem: "+eco+"\n")
		if i < 0 {
			t.Fatalf("no %s entry:\n%s", eco, dep)
		}
		entry := dep[i:]
		if j := strings.Index(entry[1:], "\n  - package-ecosystem: "); j >= 0 {
			entry = entry[:j+1]
		}
		if !strings.Contains(entry, weeklyHead) || strings.Contains(entry, "exclude:") {
			t.Errorf("%s entry:\n%s", eco, entry)
		}
	}
}

func TestDependabotDay_whenRepos_thenHashedWeekday(t *testing.T) {
	for repo, want := range map[string]string{
		"core": "thursday", "webfetch": "monday", "r": "saturday",
		"example": "wednesday", "Example": "wednesday",
	} {
		if got := dependabotDay(repo); got != want {
			t.Errorf("dependabotDay(%q) = %q, want %q", repo, got, want)
		}
	}
	files, err := Files(t.TempDir(), parse(t, "go:\n  modules: [kit]\nui: {}\n"),
		Facts{Repo: "example", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	dep := string(byPath(t, files, Dependabot).Want)
	if n := strings.Count(dep, "day: wednesday"); n < 2 || n != strings.Count(dep, "day:") {
		t.Errorf("day lines: %d wednesday, %d total:\n%s", n, strings.Count(dep, "day:"), dep)
	}
}

func TestDependabotDay_whenHundredRepos_thenAllWeekdays(t *testing.T) {
	seen := map[string]int{}
	for i := range 100 {
		seen[dependabotDay(fmt.Sprintf("repo%d", i))]++
	}
	for _, d := range config.Weekdays {
		if seen[d] == 0 {
			t.Errorf("no repo of repo0..repo99 runs on %s: %v", d, seen)
		}
	}
}

// A day's repos run at different hours, the day itself stays where the weekday hash put it.
func TestDependabotTime_whenSameDayRepos_thenOwnHours(t *testing.T) {
	for repo, want := range map[string]string{
		"noergler": "11:00", "muesli": "12:00", "scener": "13:00", "fyrabig": "15:00", "Scener": "13:00",
	} {
		if got := dependabotTime(repo); got != want {
			t.Errorf("dependabotTime(%q) = %q, want %q", repo, got, want)
		}
		if got := dependabotDay(repo); got != "tuesday" {
			t.Errorf("dependabotDay(%q) = %q, want tuesday", repo, got)
		}
	}
}

func TestDependabotTime_whenHundredRepos_thenEveryHour(t *testing.T) {
	seen := map[string]int{}
	for i := range 100 {
		seen[dependabotTime(fmt.Sprintf("repo%d", i))]++
	}
	for h := 7; h <= 18; h++ {
		if seen[fmt.Sprintf("%02d:00", h)] == 0 {
			t.Errorf("no repo of repo0..repo99 runs at %02d:00: %v", h, seen)
		}
	}
	if len(seen) != 12 {
		t.Errorf("hours outside 07:00-18:00: %v", seen)
	}
}

// An overridden day must render the same file in every clone, GitHub origin or not.
func TestFiles_whenDayOverride_thenSevenOClockWithOrWithoutOrigin(t *testing.T) {
	for _, repo := range []string{"", "scener"} {
		files, err := Files(t.TempDir(), parse(t, "dependabot:\n  day: tuesday\n"), Facts{Repo: repo, Visibility: "public"})
		if err != nil {
			t.Fatal(err)
		}
		dep := string(byPath(t, files, Dependabot).Want)
		if n := strings.Count(dep, `time: "07:00"`); n == 0 || n != strings.Count(dep, "time:") {
			t.Errorf("repo %q: time lines: %d 07:00, %d total:\n%s", repo, n, strings.Count(dep, "time:"), dep)
		}
	}
}

func TestFiles_whenDependabotDayOverride_thenWins(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, "dependabot:\n  day: tuesday\n"),
		Facts{Repo: "core", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	dep := string(byPath(t, files, Dependabot).Want)
	if n := strings.Count(dep, "day: tuesday"); n != strings.Count(dep, "day:") {
		t.Errorf("day lines: %d tuesday, %d total:\n%s", n, strings.Count(dep, "day:"), dep)
	}
}

func TestFiles_whenNoOriginAndNoDay_thenManual(t *testing.T) {
	dir := t.TempDir()
	files, err := Files(dir, parse(t, ""), Facts{Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	f := byPath(t, files, Dependabot)
	if !strings.Contains(f.Manual, "no GitHub origin remote") || !strings.Contains(f.Manual, "dependabot.day") ||
		f.Want != nil {
		t.Errorf("dependabot: %+v", f)
	}
	wrote, err := Write(dir, files)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(wrote, Dependabot) {
		t.Errorf("wrote dependabot: %v", wrote)
	}
}

func TestFiles_whenNoOriginWithDayOverride_thenRendered(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, "dependabot:\n  day: friday\n"), Facts{Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	f := byPath(t, files, Dependabot)
	dep := string(f.Want)
	if f.Manual != "" || !strings.Contains(dep, "day: friday") || strings.Contains(dep, "day: sunday") {
		t.Errorf("dependabot: manual %q:\n%s", f.Manual, dep)
	}
}

func TestFiles_whenDependabotRendered_thenScheduleUnchanged(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, app),
		Facts{Repo: "example", Visibility: "private", DockerDirs: []string{"/"}})
	if err != nil {
		t.Fatal(err)
	}
	dep := string(byPath(t, files, Dependabot).Want)
	entries := strings.Count(dep, "  - package-ecosystem: ")
	if entries < 2 {
		t.Fatalf("entries %d:\n%s", entries, dep)
	}
	for _, s := range []string{"      interval: weekly\n", `      time: "16:00"` + "\n", "      timezone: Europe/Zurich\n",
		"      default-days: 7\n", "    open-pull-requests-limit: 5\n", "      day: "} {
		if n := strings.Count(dep, s); n != entries {
			t.Errorf("%q: %d, want %d (one per entry):\n%s", s, n, entries, dep)
		}
	}
}

func TestPrintDiff(t *testing.T) {
	files := []File{
		{Path: "same", Have: []byte("a\n"), Exists: true, Want: []byte("a\n")},
		{Path: "new", Want: []byte("x\ny\n")},
		{Path: "hand", Manual: "move it"},
		{Path: "edit", Exists: true, Have: []byte("1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n"),
			Want: []byte("1\n2\nTWO\n4\n5\n6\n7\n8\n9\n10\n11\neleven\n")},
	}
	var b strings.Builder
	if !PrintDiff(&b, files) {
		t.Fatal("no difference reported")
	}
	want := "--- /dev/null\n+++ b/new (ship init)\n@@ -0,0 +1,2 @@\n+x\n+y\n" +
		"hand: move it\n" +
		"--- a/edit\n+++ b/edit (ship init)\n@@ -1,6 +1,6 @@\n 1\n 2\n-3\n+TWO\n 4\n 5\n 6\n" +
		"@@ -9,4 +9,4 @@\n 9\n 10\n 11\n-12\n+eleven\n"
	if b.String() != want {
		t.Errorf("diff:\n%s\nwant:\n%s", b.String(), want)
	}
	if PrintDiff(&b, files[:1]) {
		t.Error("same file reported")
	}
}

// A file differing only in its final newline is a change Differs reports: the diff shows it, never empty.
func TestDiff_whenOnlyFinalNewlineDiffers_thenMarked(t *testing.T) {
	for _, tc := range []struct {
		name       string
		have, want string
		diff       string
	}{
		{"have lacks it", "a\nb", "a\nb\n", "@@ -1,2 +1,2 @@\n a\n-b\n\\ No newline at end of file\n+b\n"},
		{"want lacks it", "a\nb\n", "a\nb", "@@ -1,2 +1,2 @@\n a\n-b\n+b\n\\ No newline at end of file\n"},
		{"empty against a blank line", "", "\n", "@@ -0,0 +1,1 @@\n+\n"},
		{"both lack it", "a\nb", "x\nb", "@@ -1,2 +1,2 @@\n-a\n+x\n b\n\\ No newline at end of file\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !(File{Exists: true, Have: []byte(tc.have), Want: []byte(tc.want)}).Differs() {
				t.Fatal("not differing")
			}
			want := "--- a/f\n+++ b/f (ship init)\n" + tc.diff
			if got := Diff("f", []byte(tc.have), []byte(tc.want), true); got != want {
				t.Errorf("diff:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// The canon the UI repos were harmonized to, copied here: a template edit changes these too.
const npmGroups = `    groups:
      # No group per tool: every npm PR rewrites package-lock.json, so the
      # first to land leaves the others waiting for a rebase. Packages that
      # pin each other (vite, vitest, @vitest/coverage-v8, @tailwindcss/vite
      # and tailwindcss) fail npm ci when bumped alone: no group for one.
      # A major needing a plugin's minor is red until npm-non-major landed;
      # one nothing supports yet blocks the other majors: ship.yaml
      # dependabot.ignore until then.
      npm-non-major:
        patterns:
          - "*"
        update-types:
          - patch
          - minor
      npm-major:
        patterns:
          - "*"
        update-types:
          - major
    ignore:
      # typescript-eslint's peer dependency takes typescript <6.1.0: any newer
      # one, minor included, fails npm ci on ERESOLVE. Lift this (and
      # conform's typescriptCap) once typescript-eslint supports newer TS.
      - dependency-name: "typescript"
        versions: [">=6.1.0"]
`

const eslintConfig = `import js from "@eslint/js";
import { defineConfig } from "eslint/config";
import tseslint from "typescript-eslint";
import reactHooks from "eslint-plugin-react-hooks";
import eslintConfigPrettier from "eslint-config-prettier";

export default defineConfig(
  js.configs.recommended,
  tseslint.configs.recommended,
  reactHooks.configs.flat.recommended,
  eslintConfigPrettier,
  {
    rules: {
      "@typescript-eslint/no-unused-vars": [
        "error",
        { argsIgnorePattern: "^_", varsIgnorePattern: "^_" },
      ],
      "@typescript-eslint/no-explicit-any": "warn",
    },
  },
  { ignores: ["dist/"] },
);
`

const tsconfigNode = `{
  "compilerOptions": {
    "composite": true,
    "strict": true,
    "skipLibCheck": true,
    "module": "ESNext",
    "moduleResolution": "bundler",
    "allowSyntheticDefaultImports": true,
    "tsBuildInfoFile": "./node_modules/.tmp/tsconfig.node.tsbuildinfo",
    "emitDeclarationOnly": true,
    "outDir": "./node_modules/.tmp/node"
  },
  "include": ["vite.config.ts"]
}
`

// With ui.embed the ignore blocks carry the embed dir: out of the image's context (it builds its own dist), and in git
// everything but .gitkeep. The repo's own .gitignore lines stay above the block. Without a UI, no .gitignore is owned.
func TestFiles_whenEmbed_thenIgnoreBlocksCarryIt(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, GitIgnore, "bin/\n")
	c := parse(t, "go:\n  dir: backend\nui:\n  embed: backend/web/dist\nimages:\n  - {}\n")
	files, err := Files(dir, c, Facts{Repo: "r", Visibility: "public", DockerDirs: []string{"/"}})
	if err != nil {
		t.Fatal(err)
	}
	if ig := string(byPath(t, files, Ignore).Want); !strings.Contains(ig, "ui/coverage\n# The host's UI build") ||
		!strings.Contains(ig, "\nbackend/web/dist\n"+End+"\n") {
		t.Errorf(".dockerignore:\n%s", ig)
	}
	gi := string(byPath(t, files, GitIgnore).Want)
	if !strings.HasPrefix(gi, "bin/\n\n"+Begin) || !strings.Contains(gi, "coverage/ui/\nui/node_modules/\nui/*.tsbuildinfo\n# The UI build") ||
		!strings.HasSuffix(gi, "backend/web/dist/*\n!backend/web/dist/.gitkeep\n"+End+"\n") || strings.Contains(gi, "ui/dist") {
		t.Errorf(".gitignore:\n%s", gi)
	}
	// A repo line ignoring the embed dir itself would keep .gitkeep out whatever the block says: by hand.
	write(t, dir, GitIgnore, "bin/\n/backend/web/dist/\n")
	files, err = Files(dir, c, Facts{Repo: "r", Visibility: "public", DockerDirs: []string{"/"}})
	if err != nil {
		t.Fatal(err)
	}
	if gi := byPath(t, files, GitIgnore); !strings.Contains(gi.Manual, `ignores the embed dir or a dir above it ("/backend/web/dist/")`) || gi.Want != nil {
		t.Errorf("manual = %q, want = %q", gi.Manual, gi.Want)
	}
	files, err = Files(dir, parse(t, "images:\n  - {}\n"), Facts{Repo: "r", Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(paths(files), " "); strings.Contains(got, GitIgnore) {
		t.Errorf(".gitignore owned without a UI: %s", got)
	}
}

// A root UI beside go.dir: an allowlist would need the root itself, and docker matches nothing with !. .
func TestFiles_whenRootUIAndGoDir_thenNoDockerignoreAllowlist(t *testing.T) {
	c := parse(t, "go:\n  dir: backend\nui:\n  dir: .\nimages:\n  - {}\n")
	files, err := Files(t.TempDir(), c, Facts{Repo: "r", Visibility: "public", DockerDirs: []string{"/"}})
	if err != nil {
		t.Fatal(err)
	}
	ig := string(byPath(t, files, Ignore).Want)
	if strings.Contains(ig, "\n*\n") || strings.Contains(ig, "\n!") ||
		!strings.Contains(ig, "\n# The UI is the repo root: ") || !strings.Contains(ig, "\n.git\n.github\n.claude\ncoverage\n") ||
		!strings.Contains(ig, "\n./node_modules\n./dist\n") {
		t.Errorf(".dockerignore:\n%s", ig)
	}
}

// The cleanup caller names the packages ship release pushes: lower case, one per suffix.
func TestPackages_whenRepoMixedCase_thenLowered(t *testing.T) {
	got := packages("Core", []config.Image{{}, {Suffix: "-ui"}, {}})
	if want := `["core", "core-ui"]`; got != want {
		t.Errorf("packages = %s, want %s", got, want)
	}
}

// A line excluding the embed dir by its name at any depth, or a dir above it, makes .gitkeep dead as well; patterns
// below the dir, other dirs, negations and the owned block's own lines do not.
func TestIgnoresDir(t *testing.T) {
	const dir = "backend/web/dist"
	block := Begin + "\nbackend/web/dist/*\n!backend/web/dist/.gitkeep\n" + End + "\n"
	for _, l := range []string{"backend/web/dist", "/backend/web/dist/", "dist", "dist/", "**/dist", "**/dist/",
		"web", "backend/web/", "/backend/", "backend", "**/web/dist", "**/backend/web/"} {
		if got := ignoresDir([]byte("bin/\n"+l+"\n"+block), dir); got != l {
			t.Errorf("%q: got %q", l, got)
		}
	}
	for _, l := range []string{"backend/web/dist/*", "/dist", "ui/dist", "!dist", "# dist", "distx", "backend/w",
		"/web", "**/ui/dist", "**/eb", ""} {
		if got := ignoresDir([]byte("bin/\n"+l+"\n"+block), dir); got != "" {
			t.Errorf("%q: flagged %q", l, got)
		}
	}
	// The last matching line wins, per directory: a re-included dir below an ignored one stays ignored.
	for have, want := range map[string]string{
		"dist/\n!/backend/web/dist/\n":          "",
		"dist/\n!dist\n":                        "",
		"!dist\ndist/\n":                        "dist/",
		"dist/\n!dist\n/backend/web/dist\n":     "/backend/web/dist",
		"backend/\n!/backend/web/dist/\n":       "backend/",
		"dist/\n!ui/dist\n":                     "dist/",
		"web\n!web\ndist\n!backend/web/dist/\n": "",
	} {
		if got := ignoresDir([]byte(have+block), dir); got != want {
			t.Errorf("%q: got %q, want %q", have, got, want)
		}
	}
	if got := ignoresDir([]byte("dist\n"), ""); got != "" {
		t.Errorf("no embed: flagged %q", got)
	}
}
