package scaffold

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

// The Dependabot job, the same in every consumer's CI: merges routine bumps, assigns the rest to trick77.
const dependabotCIJob = `
  # The weekly Dependabot round costs nothing by hand: a routine bump lands by itself once the gate passed and GitHub
  # can merge it. A conflict (another bump landed first) assigns nobody: Dependabot rebases or closes the
  # PR itself, its push gates again. Majors, red gates, bumps without update metadata and other failed merges are
  # assigned to trick77 instead, the worklist (github.com/pulls/assigned). Major: the head commit's
  # updated-dependencies block (Dependabot's own) says semver-major, lacks an update-type (docker tags, security
  # updates) for several dependencies or for one whose PR title's from/to differ in the leading number (or do not
  # parse), is missing, or the branch is a *-major group's. No dispatch after the merge:
  # CI has no push trigger and a merge never starts a release (private repos release on the owner's word only).
  # !cancelled(): a red gate still assigns, a run superseded by a newer push does not.
  dependabot:
    needs: [check]
    if: >-
      !cancelled() && !github.event.repository.fork && github.event_name == 'pull_request' &&
      github.actor == 'dependabot[bot]' && github.event.pull_request.user.login == 'dependabot[bot]'
    runs-on: ubuntu-latest
    timeout-minutes: 5
    permissions:
      contents: write
      pull-requests: write
      issues: write
    steps:
      - env:
          GH_TOKEN: ${{ github.token }}
          PR: ${{ github.event.pull_request.number }}
          SHA: ${{ github.event.pull_request.head.sha }}
          REF: ${{ github.event.pull_request.head.ref }}
          TITLE: ${{ github.event.pull_request.title }}
          CHECK: ${{ needs.check.result }}
        run: |
          state="$(gh pr view "$PR" --repo "$GITHUB_REPOSITORY" --json state --jq .state)"
          [ "$state" = OPEN ] || exit 0
          assign() {
            if gh pr edit "$PR" --repo "$GITHUB_REPOSITORY" --add-assignee trick77; then
              echo "::notice::assigned to trick77: $1"
              return
            fi
            gh api -X POST "repos/$GITHUB_REPOSITORY/issues/$PR/assignees" -f 'assignees[]=trick77' > /dev/null
            echo "::notice::assigned to trick77 (issues API): $1"
          }
          why=
          [ "$CHECK" = success ] || why="gate $CHECK"
          case "${REF//-non-major-/}" in *-major-*) why="${why:+$why, }major group" ;; esac
          msg="$(gh api "repos/$GITHUB_REPOSITORY/commits/$SHA" --jq .commit.message)"
          deps="$(printf '%s\n' "$msg" | sed -n '/^updated-dependencies:/,/^\.\.\./p')"
          names="$(printf '%s\n' "$deps" | grep -c -- '- dependency-name:' || true)"
          types="$(printf '%s\n' "$deps" | grep -c 'update-type:' || true)"
          if [ "$names" -eq 0 ]; then
            why="${why:+$why, }no updated-dependencies"
          elif grep -q 'update-type: version-update:semver-major' <<<"$deps"; then
            why="${why:+$why, }semver-major"
          elif [ "$types" -lt "$names" ] && [ "$names" -gt 1 ]; then
            why="${why:+$why, }$((names - types)) of $names without update-type"
          elif [ "$types" -lt "$names" ]; then
            # One dependency without update-type: the PR title's from/to, leading number (v7.0.6, 18-alpine).
            fromto="$(printf '%s\n' "$TITLE" | sed -nE 's/.* from ([^ ]+) to ([^ ]+).*/\1 \2/p')"
            from="${fromto% *}" to="${fromto#* }"
            a="$(printf '%s\n' "$from" | sed -nE 's/^v?([0-9]+)([.-].*)?$/\1/p')"
            b="$(printf '%s\n' "$to" | sed -nE 's/^v?([0-9]+)([.-].*)?$/\1/p')"
            if [ -z "$a" ] || [ "$a" != "$b" ]; then
              why="${why:+$why, }${from:-?} → ${to:-?} major or unknown"
            fi
          fi
          if [ -n "$why" ]; then
            assign "$why"
            exit 0
          fi
          if ! gh pr merge "$PR" --repo "$GITHUB_REPOSITORY" --squash --match-head-commit "$SHA"; then
            # Right after a sibling landed GitHub still recomputes mergeability: UNKNOWN is no answer yet.
            for _ in 1 2 3 4 5 6; do
              now="$(gh pr view "$PR" --repo "$GITHUB_REPOSITORY" --json state,mergeable,headRefOid \
                --jq '[.state, .mergeable, .headRefOid] | join(" ")')"
              [ "$now" = "OPEN UNKNOWN $SHA" ] || break
              sleep 5
            done
            case "$now" in
              "OPEN CONFLICTING $SHA") echo "::notice::conflict: Dependabot rebases, its push gates again" ;;
              "OPEN "*" $SHA") assign "merge failed" ;;
              *) echo "::notice::not merged: PR closed or head moved, a newer run decides" ;;
            esac
          fi
      # Any error above (gh api, a failed assign) still leaves the PR on the worklist.
      - if: failure()
        env:
          GH_TOKEN: ${{ github.token }}
          PR: ${{ github.event.pull_request.number }}
        run: |
          gh pr edit "$PR" --repo "$GITHUB_REPOSITORY" --add-assignee trick77 ||
            gh api -X POST "repos/$GITHUB_REPOSITORY/issues/$PR/assignees" -f 'assignees[]=trick77' > /dev/null
          echo "::notice::assigned to trick77: the job failed"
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
	if i, j := strings.Index(dep, "    groups:\n      # First"), strings.Index(dep, "\n\n  # Base images"); i < 0 || j < i ||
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

func TestFiles_whenGoModules_thenGomodEntryEach(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, "go:\n  modules: [kit, ./kit/auth/]\n"), Facts{Visibility: "public"})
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
	files, err := Files(t.TempDir(), c, Facts{Visibility: "public"})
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
		files, err := Files(t.TempDir(), parse(t, ""), Facts{Visibility: "private", Compose: compose})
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
	files, err := Files(dir, c, Facts{Visibility: "public", NodeVersion: "26"})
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
	if files, err = Files(dir, c, Facts{Visibility: "public"}); err != nil {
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
	if _, err := Files(dir, c, Facts{Visibility: "public"}); err == nil {
		t.Error("gomod ignore without Go accepted")
	}
}

func TestFiles_whenUIElsewhere_thenInputsAndOwnedFilesThere(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module x\n") // a Go repo: without one it is a repo of UI alone
	c := parse(t, "ui:\n  dir: web\n")
	files, err := Files(dir, c, Facts{Visibility: "public", NodeVersion: "27"})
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
	files, err := Files(dir, parse(t, ""), Facts{Visibility: "public"})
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

// kit and toolkit are v0.x: each its own group, before the catch-alls, in go.dir's entry and every nested module's.
const gomodGroups = `    groups:
      # kit is v0.x: a minor may break. Its own PR, never inside the
      # catch-all (first matching group wins).
      kit:
        patterns: ["github.com/trick77/ship/kit", "github.com/trick77/ship/kit/*"]
      # toolkit is v0.x too: its own PR, same reason.
      toolkit:
        patterns: ["github.com/trick77/toolkit", "github.com/trick77/toolkit/*"]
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

func TestFiles_whenGomod_thenKitAndToolkitGroupsFirst(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, "go:\n  modules: [kit]\n"), Facts{Visibility: "public"})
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
      day: sunday
      time: "07:00"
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
      day: sunday
      time: "07:00"
      timezone: Europe/Zurich
    cooldown:
      default-days: 7
    open-pull-requests-limit: 5
`

func TestFiles_whenGomod_thenOwnModulesSkipCooldown(t *testing.T) {
	files, err := Files(t.TempDir(), parse(t, "go:\n  modules: [kit]\nui: {}\n"), Facts{Visibility: "public"})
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

// The canon the UI repos were harmonized to, copied here: a template edit changes these too.
const npmGroups = `    groups:
      # First matching group wins, so the specific groups come first and the
      # catch-alls stay last. vite, its react plugin, vitest and its coverage
      # provider are one dependency family: vitest pins a vite major range and
      # @vitest/coverage-v8 pins vitest's exact version, so bumping any one
      # alone fails npm ci on ERESOLVE (or nests a second vite). They always
      # travel together. @tailwindcss/vite peer-depends on vite's major too,
      # and pins tailwindcss exactly: split, the plugin nests its own core.
      vite-and-vitest:
        patterns: ["vite", "@vitejs/*", "vitest", "@vitest/*", "@tailwindcss/vite", "tailwindcss"]
      # Pinned exact; a release may format differently and fail the gate's
      # format:check, so it never blocks the other bumps: its own PR,
      # reformatted there.
      prettier:
        patterns: ["prettier"]
      # A new rule or recommended-set change can fail the gate's lint: its own
      # PR, findings fixed there. typescript-eslint, @eslint/js and the
      # eslint-config-*/eslint-plugin-* packages track eslint's major.
      eslint:
        patterns: ["eslint", "eslint-*", "typescript-eslint", "@eslint/*"]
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
	if gi := byPath(t, files, GitIgnore); !strings.Contains(gi.Manual, `ignores the embed dir itself ("/backend/web/dist/")`) || gi.Want != nil {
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
