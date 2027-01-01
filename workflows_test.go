package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/trick77/ship/internal/config"
)

// readWorkflow decodes .github/workflows/<name>.yaml into w.
func readWorkflow(t *testing.T, name string, w any) {
	t.Helper()
	p := filepath.Join(".github/workflows", name+".yaml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(b, w); err != nil {
		t.Fatalf("%s: %v", p, err)
	}
}

// ship-release's dir choices and CI's release matrix cannot be computed (workflow_dispatch options and a matrix
// without an extra job are literals): both follow ship.yaml's go.modules.
func TestShipRelease_whenDispatched_thenEveryModuleOffered(t *testing.T) {
	c, err := config.Load(".")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		On struct {
			WorkflowDispatch struct {
				Inputs struct {
					Dir struct {
						Options []string `yaml:"options"`
					} `yaml:"dir"`
				} `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
	}
	readWorkflow(t, "ship-release", &w)
	// config cleans go.modules: options equal to the cleaned list reach release -dir clean (kit/auth).
	want := append([]string{"ship"}, c.Go.Modules...)
	if got := w.On.WorkflowDispatch.Inputs.Dir.Options; !slices.Equal(got, want) {
		t.Errorf("ship-release dir options %v, want %v (ship + ship.yaml go.modules)", got, want)
	}
}

// CI releases on master each module ship.yaml lists, ship itself as "": a module missing here is never tagged.
func TestCIRelease_whenMaster_thenEveryModuleReleased(t *testing.T) {
	c, err := config.Load(".")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Jobs struct {
			Release struct {
				Needs    []string `yaml:"needs"`
				Strategy struct {
					Matrix struct {
						Dir []string `yaml:"dir"`
					} `yaml:"matrix"`
				} `yaml:"strategy"`
			} `yaml:"release"`
		} `yaml:"jobs"`
	}
	readWorkflow(t, "ci", &w)
	// The check job is the only gate before ship's own tags.
	if !slices.Contains(w.Jobs.Release.Needs, "check") {
		t.Errorf("ci.yaml release needs %v, want check", w.Jobs.Release.Needs)
	}
	want := append([]string{""}, c.Go.Modules...)
	if got := w.Jobs.Release.Strategy.Matrix.Dir; !slices.Equal(got, want) {
		t.Errorf("ci.yaml release matrix dir %q, want %q (\"\" + ship.yaml go.modules)", got, want)
	}
}

// A consumer's PR runs check.yaml only when Dependabot opened it, never in a fork: the hook gated every other one. A
// lost term runs what was tested already, or leaves a bump untested.
func TestCheck_whenPullRequest_thenDependabotsAlone(t *testing.T) {
	var w struct {
		Jobs struct {
			Check struct {
				If string `yaml:"if"`
			} `yaml:"check"`
		} `yaml:"jobs"`
	}
	readWorkflow(t, "check", &w)
	want := "github.event_name != 'pull_request' || inputs.ship != '' || " +
		"(github.event.pull_request.user.login == 'dependabot[bot]' && !github.event.repository.fork)"
	if w.Jobs.Check.If != want {
		t.Errorf("if %q, want %q", w.Jobs.Check.If, want)
	}
}

// ship's own dependabot job is the consumers' dependabot.yaml at the commit under test (its guards: the test below),
// only after a green gate (no !cancelled(): a red one is seen here), majors merged too; a merge dispatches CI on
// master, whose release job runs on that, with no lookup of a run already there (`release auto` skips what is
// released). A lost needs or a broader if merges an ungated or a human's PR.
func TestCIDependabot_whenAutoMerge_thenGatedAndGuarded(t *testing.T) {
	type job struct {
		Needs []string          `yaml:"needs"`
		If    string            `yaml:"if"`
		Uses  string            `yaml:"uses"`
		With  map[string]any    `yaml:"with"`
		Perms map[string]string `yaml:"permissions"`
		Steps []struct {
			Run string `yaml:"run"`
		} `yaml:"steps"`
	}
	var w struct {
		Jobs map[string]job `yaml:"jobs"`
	}
	readWorkflow(t, "ci", &w)
	j := w.Jobs["dependabot"]
	if !slices.Equal(j.Needs, []string{"check"}) {
		t.Errorf("needs %v, want [check]", j.Needs)
	}
	if j.Uses != "./.github/workflows/dependabot.yaml" {
		t.Errorf("uses %q, want the consumers' dependabot.yaml at the commit under test", j.Uses)
	}
	want := "github.event_name == 'pull_request' && github.event.pull_request.user.login == 'dependabot[bot]'"
	if j.If != want {
		t.Errorf("if %q, want %q", j.If, want)
	}
	if j.With["majors"] != true || j.With["check"] != "${{ needs.check.result }}" {
		t.Errorf("with %v, want majors: true and check's result", j.With)
	}
	for _, p := range []string{"contents", "pull-requests", "issues"} {
		if j.Perms[p] != "write" {
			t.Errorf("permissions %v lack %s: write", j.Perms, p)
		}
	}
	d := w.Jobs["dispatch"]
	if !slices.Equal(d.Needs, []string{"dependabot"}) || d.If != "needs.dependabot.outputs.merged == 'true'" {
		t.Errorf("dispatch needs %v if %q, want after a merge only", d.Needs, d.If)
	}
	var run string
	for _, s := range d.Steps {
		run += s.Run + "\n"
	}
	if !strings.Contains(run, "gh workflow run ci.yaml") || strings.Contains(run, "gh run list") || strings.Contains(run, "commits/master") {
		t.Errorf("dispatch runs %q, want the dispatch alone, no lookup", run)
	}
}

// The consumers' dependabot job (reusable, every consumer @master) merges to master with no human: only Dependabot's
// own pushes outside a fork, only the head the gate checked, only once nothing asked for the worklist. A broader if
// or a lost guard merges a human's PR in every repo at once.
func TestDependabotWorkflow_whenAutoMerge_thenGuarded(t *testing.T) {
	var w struct {
		On struct {
			WorkflowCall struct {
				Inputs struct {
					Majors struct {
						Default *bool `yaml:"default"`
					} `yaml:"majors"`
				} `yaml:"inputs"`
			} `yaml:"workflow_call"`
		} `yaml:"on"`
		Jobs struct {
			Dependabot struct {
				If    string `yaml:"if"`
				Steps []struct {
					Run string `yaml:"run"`
				} `yaml:"steps"`
			} `yaml:"dependabot"`
		} `yaml:"jobs"`
	}
	readWorkflow(t, "dependabot", &w)
	// Consumers call it without majors: a default of true merges every consumer's majors unseen.
	if d := w.On.WorkflowCall.Inputs.Majors.Default; d == nil || *d {
		t.Error("input majors must default to false")
	}
	j := w.Jobs.Dependabot
	for _, want := range []string{"!github.event.repository.fork", "github.event_name == 'pull_request'",
		"github.actor == 'dependabot[bot]'", "github.event.pull_request.user.login == 'dependabot[bot]'"} {
		if !strings.Contains(j.If, want+" ") && !strings.HasSuffix(j.If, want) {
			t.Errorf("if %q lacks %s", j.If, want)
		}
	}
	if strings.Contains(j.If, "||") {
		t.Errorf("if %q: an || widens it", j.If)
	}
	var run string
	for _, s := range j.Steps {
		run += s.Run + "\n"
	}
	for _, want := range []string{`--match-head-commit "$SHA"`, `[ "$CHECK" = success ] || why=`,
		`commits/$GITHUB_SHA" --jq '.parents[0].sha'`, `both="$(shared "$base")"`, `compare/$gated...$1`,
		`pulls/$PR/files`, `[ "$(tip)" != "$base" ]`, "--add-assignee trick77", `[[ "$gated" =~ ^[0-9a-f]{40}$ ]]`,
		"previous_filename", `[ "$MAJORS" = true ] ||`, `if [ "$MAJORS" = true ]; then`} {
		if !strings.Contains(run, want) {
			t.Errorf("steps lack %s", want)
		}
	}
	m := strings.Index(run, "gh pr merge")
	why := strings.Index(run, `if [ -n "$why" ]; then`)
	g := strings.Index(run, `both="$(shared "$base")"`)
	if why < 0 || m < why {
		t.Error("gh pr merge runs before the worklist check")
	}
	if g < 0 || m < g || g < why {
		t.Error("the base guard must sit between the worklist check and gh pr merge")
	}
}

// CI's Go is go.mod's major.minor at its newest patch, never setup-go's exact go.mod version: a pinned 1.x.0 misses the
// stdlib fixes govulncheck demands. check.yaml, release.yaml and vuln.yaml each carry the step; this keeps them one.
// Each workflow's step is run as the runner does (bash -e) on go.mod shapes: the higher of go and toolchain lines.
func TestSetupGo_whenRun_thenNewestPatchOfGoMod(t *testing.T) {
	type step struct {
		ID   string            `yaml:"id"`
		Uses string            `yaml:"uses"`
		Run  string            `yaml:"run"`
		Env  map[string]string `yaml:"env"`
		With map[string]string `yaml:"with"`
	}
	var scripts []string
	files := []string{"check", "release", "vuln"}
	for _, f := range files {
		var w struct {
			Jobs map[string]struct {
				Steps []step `yaml:"steps"`
			} `yaml:"jobs"`
		}
		readWorkflow(t, f, &w)
		var found bool
		for _, j := range w.Jobs {
			for i, s := range j.Steps {
				if s.ID != "go" {
					continue
				}
				found = true
				if s.Env["MOD"] != "${{ inputs.go-dir }}/go.mod" {
					t.Errorf("%s: step go reads MOD %q, want go-dir's go.mod", f, s.Env["MOD"])
				}
				scripts = append(scripts, s.Run)
				next := step{}
				if i+1 < len(j.Steps) {
					next = j.Steps[i+1]
				}
				if next.Uses != "actions/setup-go@v7" || next.With["go-version"] != "${{ steps.go.outputs.version }}" ||
					next.With["check-latest"] != "true" || next.With["go-version-file"] != "" {
					t.Errorf("%s: step go not followed by setup-go with its version and check-latest: %+v", f, next)
				}
				// setup-go's default is true: its key is the one check and release shared (docs/decisions.md, Go cache).
				if c := next.With["cache"]; c != "false" {
					t.Errorf("%s: setup-go cache %q, want false: check and release have ship's own", f, c)
				}
			}
		}
		if !found {
			t.Fatalf("%s: no step id go", f)
		}
	}
	for i := 1; i < len(scripts); i++ {
		if scripts[i] != scripts[0] {
			t.Errorf("step go differs:\n%s:\n%s\n%s:\n%s", files[0], scripts[0], files[i], scripts[i])
		}
	}
	// ship is the repo's ship.yaml, "" for none. A repo of UI alone (ui:, no go:, no go.mod) runs ship on the newest
	// stable Go; anything else without a go.mod fails as it always did. Top-level keys only, quoted or not, a BOM
	// tolerated.
	const bom = "\xef\xbb\xbf"
	for _, tc := range []struct{ ship, mod, want string }{
		{"", "module x\n\ngo 1.27.0\n", "1.27"},
		{"", "module x\n\ngo 1.27.0 // why\r\n\ntoolchain go1.28.1\n", "1.28"},
		{"", "module x\n\ngo 1.28.0\n\ntoolchain go1.27.5\n", "1.28"},
		{"", "module x\n\ngo 1.9.0\n\ntoolchain go1.10.1\n", "1.10"},
		{"", "module x\n\ngo 1.27.3\n\ntoolchain default\n", "1.27"},
		{"", "module x\n\ngo 1.27\n", "1.27"},
		{"", "module x\n", ""},
		{"", "", ""}, // no go.mod at all
		{"ui:\n  dir: .\n", "", "stable"},
		{"ui: { dir: . }\n", "", "stable"},
		{"ui: {}\n", "module x\n\ngo 1.27.0\n", "1.27"},
		{"\"ui\": { dir: . }\n", "", "stable"},
		{bom + "ui: {}\n", "", "stable"},
		{"'ui' : {}\n", "", "stable"},
		{"ui:\n  dir: .\ngo:\n  dir: .\n", "", ""},
		{"ui: {}\n\"go\": {}\n", "", ""},
		{bom + "go:\nui: {}\n", "", ""},
		{"patch: 80\n", "", ""},
		{"steps:\n  - ui: x\n", "", ""},
	} {
		dir := t.TempDir()
		mod, out := filepath.Join(dir, "go.mod"), filepath.Join(dir, "out")
		if tc.mod != "" {
			if err := os.WriteFile(mod, []byte(tc.mod), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if tc.ship != "" {
			if err := os.WriteFile(filepath.Join(dir, "ship.yaml"), []byte(tc.ship), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", "-e", "-c", scripts[0])
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "MOD="+mod, "GITHUB_OUTPUT="+out)
		msg, err := cmd.CombinedOutput()
		got, _ := os.ReadFile(out)
		if tc.want == "" {
			if err == nil || !strings.HasPrefix(string(msg), "::error::") {
				t.Errorf("%q %q: want an ::error:: and a failure, got %v %s", tc.ship, tc.mod, err, msg)
			}
			continue
		}
		if err != nil || string(got) != "version="+tc.want+"\n" {
			t.Errorf("%q %q: got %q (%v %s), want version=%s", tc.ship, tc.mod, got, err, msg, tc.want)
		}
	}
}

// cacheStep is a workflow step as the Go cache tests read it.
type cacheStep struct {
	ID              string            `yaml:"id"`
	If              string            `yaml:"if"`
	Uses            string            `yaml:"uses"`
	Run             string            `yaml:"run"`
	Dir             string            `yaml:"working-directory"`
	ContinueOnError bool              `yaml:"continue-on-error"`
	Timeout         int               `yaml:"timeout-minutes"`
	Env             map[string]string `yaml:"env"`
	With            map[string]string `yaml:"with"`
}

// jobSteps are the steps of a workflow's one job and the job's timeout in minutes.
func jobSteps(t *testing.T, name string) ([]cacheStep, int) {
	t.Helper()
	var w struct {
		Jobs map[string]struct {
			Timeout int         `yaml:"timeout-minutes"`
			Steps   []cacheStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	readWorkflow(t, name, &w)
	return w.Jobs[name].Steps, w.Jobs[name].Timeout
}

// stepAt is the index of the one step is matches.
func stepAt(t *testing.T, steps []cacheStep, what string, is func(cacheStep) bool) int {
	t.Helper()
	at := -1
	for i, s := range steps {
		if !is(s) {
			continue
		}
		if at >= 0 {
			t.Fatalf("two steps: %s", what)
		}
		at = i
	}
	if at < 0 {
		t.Fatalf("no step: %s", what)
	}
	return at
}

// The release saves the cache Dependabot's check runs restore: keys or paths apart, every bump builds golangci-lint
// again, and nothing fails. A lost condition fills the quota with caches no other run sees, or a cache step turns a
// released run red: by its result, or by the job's timeout, which continue-on-error does not cover. A save after a
// failed warm-up keeps a cache without the linter for good; a restored cache Go may trim loses it.
func TestGoCache_whenCheckAndRelease_thenOneCacheSavedOnDefaultBranch(t *testing.T) {
	const (
		notUIOnly = "steps.go.outputs.version != 'stable'"
		onDefault = "github.ref_name == github.event.repository.default_branch"
		notPR     = "github.event_name != 'pull_request'"
		changed   = "steps.cachekey.outputs.key != '' && " +
			"steps.cachekey.outputs.key != steps.gocache.outputs.cache-matched-key"
		prefix = "ship-go-${{ runner.os }}-${{ runner.arch }}-go${{ steps.setup.outputs.go-version }}-"
		sums   = "${{ hashFiles('**/go.mod', '**/go.sum') }}"
		noSave = notUIOnly +
			" && (github.event_name == 'pull_request' || github.ref_name != github.event.repository.default_branch)"
	)
	var restores, keeps, saves, keys []cacheStep
	for _, tc := range []struct{ name, main, when string }{
		{"check", "$SHIP check", notUIOnly + " && " + notPR + " && " + onDefault},
		{"release", `$SHIP release "$BUMP"`, notUIOnly + " && " + onDefault},
	} {
		steps, jobTimeout := jobSteps(t, tc.name)
		at := func(what string, is func(cacheStep) bool) int {
			t.Helper()
			return stepAt(t, steps, tc.name+": "+what, is)
		}
		id := func(id string) int {
			t.Helper()
			return at("id "+id, func(s cacheStep) bool { return s.ID == id })
		}
		setup, paths, restore, key := id("setup"), id("gopaths"), id("gocache"), id("cachekey")
		save := at("save", func(s cacheStep) bool { return strings.HasPrefix(s.Uses, "actions/cache/save@") })
		gate := at(tc.main, func(s cacheStep) bool { return s.ID != "cachekey" && strings.Contains(s.Run, tc.main) })
		order := []int{setup, paths, restore, gate, key, save}
		saveIf, after := tc.when+" && "+changed, []int{key, save}
		if tc.name == "release" {
			warm := id("warm")
			order = []int{setup, paths, restore, id("shape"), gate, key, warm, save}
			after = append(after, warm)
			if s := steps[warm]; s.If != saveIf || !s.ContinueOnError || s.Dir != "${{ inputs.go-dir }}" ||
				s.Run != "$SHIP lint || $SHIP lint -version" {
				t.Errorf("release: warm lint %+v, want lint || lint -version, if %q, continue-on-error and go-dir", s, saveIf)
			}
			saveIf += " && steps.warm.outcome == 'success'"
			sum := steps[gate].Timeout
			for _, i := range after {
				sum += steps[i].Timeout
			}
			if steps[gate].Timeout == 0 || sum >= jobTimeout {
				t.Errorf("release: step timeouts: release %d, with the cache steps %d, want below the job's %d",
					steps[gate].Timeout, sum, jobTimeout)
			}
		}
		for _, i := range after {
			if steps[i].Timeout == 0 {
				t.Errorf("%s: cache step without a timeout: %+v", tc.name, steps[i])
			}
		}
		// Right after the restore: the first go command trims.
		keep := id("keepcache")
		if s := steps[keep]; keep != restore+1 || s.If != noSave {
			t.Errorf("%s: keepcache at %d, restore at %d, if %q, want next to it, if %q", tc.name, keep, restore, s.If, noSave)
		}
		keeps = append(keeps, steps[keep])
		if !slices.IsSorted(order) {
			t.Errorf("%s: steps at %v, want setup, paths, restore, ship's own, cachekey, (lint,) save", tc.name, order)
		}
		for _, i := range []int{paths, restore} {
			if steps[i].If != notUIOnly {
				t.Errorf("%s: step %s if %q, want %q", tc.name, steps[i].ID, steps[i].If, notUIOnly)
			}
		}
		// Equal, not contains: no always() or || slips in.
		if s := steps[key]; s.If != tc.when || !s.ContinueOnError || s.Dir != "${{ inputs.go-dir }}" {
			t.Errorf("%s: cachekey %+v, want if %q, continue-on-error and go-dir", tc.name, s, tc.when)
		}
		if s := steps[save]; s.If != saveIf || !s.ContinueOnError {
			t.Errorf("%s: save %+v, want if %q and continue-on-error", tc.name, s, saveIf)
		}
		restores, saves, keys = append(restores, steps[restore]), append(saves, steps[save]), append(keys, steps[key])
	}
	for what, two := range map[string][]cacheStep{"restore": restores, "save": saves} {
		if two[0].Uses != two[1].Uses || !maps.Equal(two[0].With, two[1].With) {
			t.Errorf("%s differs:\ncheck: %+v\nrelease: %+v", what, two[0], two[1])
		}
	}
	for what, two := range map[string][]cacheStep{"cachekey": keys, "keepcache": keeps} {
		if two[0].Run != two[1].Run || !maps.Equal(two[0].Env, two[1].Env) {
			t.Errorf("%s differs:\ncheck: %+v\nrelease: %+v", what, two[0], two[1])
		}
	}
	if got := keeps[0].Env["GOCACHE_DIR"]; got != "${{ steps.gopaths.outputs.build }}" {
		t.Errorf("keepcache GOCACHE_DIR %q, want gopaths' GOCACHE", got)
	}
	// The cache action's version hash covers path: a save under other paths is never found.
	if restores[0].With["path"] != saves[0].With["path"] {
		t.Errorf("restore path %q, save path %q", restores[0].With["path"], saves[0].With["path"])
	}
	if got := restores[0].With["key"]; got != prefix+sums+"-" {
		t.Errorf("restore key %q, want %q", got, prefix+sums+"-")
	}
	if got, want := strings.Fields(strings.ReplaceAll(restores[0].With["restore-keys"], " ", "")),
		[]string{strings.ReplaceAll(prefix+sums+"-", " ", ""), strings.ReplaceAll(prefix, " ", "")}; !slices.Equal(got, want) {
		t.Errorf("restore-keys %q, want %q", got, want)
	}
	if got := saves[0].With["key"]; got != "${{ steps.cachekey.outputs.key }}" {
		t.Errorf("save key %q, want cachekey's", got)
	}
	// Not hashed again: the gate can bring in a go.mod.
	if got := keys[0].Env["PREFIX"]; got != "${{ steps.gocache.outputs.cache-primary-key }}" {
		t.Errorf("cachekey PREFIX %q, want the restore's key", got)
	}
}

// A restored build cache: entries and trim.txt of the day it was saved. After the step go keeps an entry unused for
// longer than its 5 days; without it the entry goes, or this test would prove nothing.
func TestGoCacheKeep_whenOldEntries_thenGoTrimsNone(t *testing.T) {
	steps, _ := jobSteps(t, "check")
	s := steps[stepAt(t, steps, "keepcache", func(s cacheStep) bool { return s.ID == "keepcache" })]
	mod := t.TempDir()
	for name, text := range map[string]string{"go.mod": "module example.com/x\n", "x.go": "package x\n"} {
		if err := os.WriteFile(filepath.Join(mod, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, keep := range []bool{false, true} {
		cache := filepath.Join(t.TempDir(), "go-build")
		entry := filepath.Join(cache, "00", strings.Repeat("0", 64)+"-d")
		if err := os.MkdirAll(filepath.Dir(entry), 0o750); err != nil {
			t.Fatal(err)
		}
		old := time.Now().AddDate(0, 0, -30)
		for p, text := range map[string]string{
			entry: "x", filepath.Join(cache, "trim.txt"): strconv.FormatInt(old.Unix(), 10),
		} {
			if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		if keep {
			cmd := exec.Command("bash", "-e", "-c", s.Run)
			cmd.Env = append(os.Environ(), "GOCACHE_DIR="+cache)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		}
		cmd := exec.Command("go", "build", "./...")
		cmd.Dir, cmd.Env = mod, append(os.Environ(), "GOCACHE="+cache, "GOWORK=off", "GOFLAGS=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if _, err := os.Stat(entry); (err == nil) != keep {
			t.Errorf("step run %v: old entry after go build: %v", keep, err)
		}
	}
}

// The step runs as the runner does (bash -e) against a stand-in ship: one that knows no -cache-key, or prints anything
// but a token, still gives a key. Without the restore's key there is none: a bare token would be saved as one.
func TestGoCacheKey_whenRun_thenTokenOrNone(t *testing.T) {
	for _, name := range []string{"check", "release"} {
		steps, _ := jobSteps(t, name)
		s := steps[stepAt(t, steps, name+": cachekey", func(s cacheStep) bool { return s.ID == "cachekey" })]
		for _, tc := range []struct{ ship, want string }{
			{"[ \"$*\" = 'check -cache-key' ] && echo 0123456789abcdef", "0123456789abcdef"},
			{"echo 'unexpected arguments' >&2; exit 1", "none"},
			{"echo 0123456789abcdef; exit 1", "none"},
			{"echo garbage", "none"},
			{"echo 0123456789abcdef; echo more", "none"},
		} {
			dir := t.TempDir()
			ship, out := filepath.Join(dir, "ship"), filepath.Join(dir, "out")
			if err := os.WriteFile(ship, []byte("#!/bin/sh\n"+tc.ship+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-e", "-c", s.Run)
			cmd.Dir = dir
			// Two words, as `go run …`: split by the shell.
			cmd.Env = append(os.Environ(), "SHIP=sh "+ship, "PREFIX=p-s-", "GITHUB_OUTPUT="+out)
			msg, err := cmd.CombinedOutput()
			got, _ := os.ReadFile(out)
			if err != nil || string(got) != "key=p-s-"+tc.want+"\n" {
				t.Errorf("%s: %q: got %q (%v %s), want key=p-s-%s", name, tc.ship, got, err, msg, tc.want)
			}
			if notice := strings.HasPrefix(string(msg), "::notice::"); notice != (tc.want == "none") {
				t.Errorf("%s: %q: output %q, want a notice only without a token", name, tc.ship, msg)
			}
		}
		out := filepath.Join(t.TempDir(), "out")
		cmd := exec.Command("bash", "-e", "-c", s.Run)
		cmd.Env = append(os.Environ(), "SHIP=echo", "PREFIX=", "GITHUB_OUTPUT="+out)
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: no restore key: %v %s", name, err, msg)
		}
		if got, err := os.ReadFile(out); err == nil {
			t.Errorf("%s: no restore key, yet output %q", name, got)
		}
	}
}

// Consumers run refs/heads/stable: only master's own gated runs move it, forward alone. A lost needs or a wider if puts
// an unchecked commit in every repo at once; a force moves them back. The script runs as the runner does (bash -e)
// against a stand-in gh.
func TestCIStable_whenMasterPassed_thenMovedForwardOnly(t *testing.T) {
	var w struct {
		Jobs map[string]struct {
			Needs []string `yaml:"needs"`
			If    string   `yaml:"if"`
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	readWorkflow(t, "ci", &w)
	j := w.Jobs["stable"]
	if !slices.Equal(j.Needs, []string{"check"}) {
		t.Errorf("needs %v, want [check]", j.Needs)
	}
	want := "(github.event_name == 'push' || github.event_name == 'workflow_dispatch') && github.ref == 'refs/heads/master'"
	if j.If != want {
		t.Errorf("if %q, want %q", j.If, want)
	}
	if len(j.Steps) != 1 {
		t.Fatalf("steps %v, want one", j.Steps)
	}
	const compare = "api repos/o/r/compare/stable...abc --jq .status\n"
	for _, tc := range []struct {
		name, gh, calls string
		ok              bool
	}{
		{"ahead", "echo ahead", compare + "api -X PATCH repos/o/r/git/refs/heads/stable -f sha=abc -F force=false --silent\n", true},
		{"identical", "echo identical", compare, true},
		{"behind", "echo behind", compare, true},
		{"diverged", "echo diverged", compare, false},
		{"lookup failed", "exit 1", compare, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			log := filepath.Join(bin, "log")
			gh := "#!/bin/sh\necho \"$@\" >> '" + log + "'\ncase \"$2\" in */compare/*) " + tc.gh + " ;; esac\n"
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-e", "-c", j.Steps[0].Run)
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GITHUB_REPOSITORY=o/r", "GITHUB_SHA=abc")
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.ok {
				t.Errorf("err %v, want ok %v: %s", err, tc.ok, out)
			}
			if calls, _ := os.ReadFile(log); string(calls) != tc.calls {
				t.Errorf("calls %q, want %q", calls, tc.calls)
			}
		})
	}
}

// The release builds the UI an asset embeds: Node is there before ship runs, only for a caller that passes a version,
// and by the action the check uses.
func TestReleaseSetupNode_whenNodeVersion_thenBeforeRelease(t *testing.T) {
	var w struct {
		On struct {
			WorkflowCall struct {
				Inputs map[string]struct {
					Type    string  `yaml:"type"`
					Default *string `yaml:"default"`
				} `yaml:"inputs"`
			} `yaml:"workflow_call"`
		} `yaml:"on"`
	}
	readWorkflow(t, "release", &w)
	in, ok := w.On.WorkflowCall.Inputs["node-version"]
	if !ok || in.Type != "string" || in.Default == nil || *in.Default != "" {
		t.Errorf("release.yaml input node-version %+v (there: %v), want a string, default \"\"", in, ok)
	}
	setupNode := func(s cacheStep) bool { return strings.HasPrefix(s.Uses, "actions/setup-node@") }
	check, _ := jobSteps(t, "check")
	steps, _ := jobSteps(t, "release")
	at := stepAt(t, steps, "release: setup-node", setupNode)
	node := steps[at]
	if node.If != "inputs.node-version != ''" || node.With["node-version"] != "${{ inputs.node-version }}" {
		t.Errorf("release: setup-node if %q with %v, want it guarded by and given inputs.node-version", node.If, node.With)
	}
	if want := check[stepAt(t, check, "check: setup-node", setupNode)].Uses; node.Uses != want {
		t.Errorf("release: %s, check has %s", node.Uses, want)
	}
	release := stepAt(t, steps, "release: ship release", func(s cacheStep) bool {
		return strings.Contains(s.Run, `$SHIP release "$BUMP"`)
	})
	if at > release {
		t.Errorf("setup-node is step %d, after the release step %d", at, release)
	}
}

// A tag can be moved to other code, and these run in every consumer's release beside packages: write and the OIDC
// token. The version comment is what Dependabot reads and moves with the sha.
func TestWorkflows_whenThirdPartyAction_thenPinnedBySha(t *testing.T) {
	files, err := filepath.Glob(".github/workflows/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	uses := regexp.MustCompile(`^\s*(?:- )?uses:\s*(.+)$`)
	pinned := regexp.MustCompile(`^[\w.-]+/[\w./-]+@[0-9a-f]{40} # v\d+\.\d+\.\d+$`)
	third := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for l := range strings.Lines(string(b)) {
			m := uses.FindStringSubmatch(strings.TrimRight(l, "\n"))
			if m == nil || strings.HasPrefix(m[1], "actions/") || strings.HasPrefix(m[1], "./") {
				continue
			}
			third++
			if !pinned.MatchString(m[1]) {
				t.Errorf("%s: uses: %s, want <action>@<40-hex sha> # vX.Y.Z", f, m[1])
			}
		}
	}
	if third == 0 {
		t.Error("no third-party action found: the test reads nothing")
	}
}

// resolve is how everything that runs stable's ship finds its sha, before any ship runs: exactly refs/heads/stable
// (ls-remote matches by suffix), a 40-hex sha or a stop with the error. Each copy is shell of its own (a workflow
// step, the hook, a Makefile, README's function), none can call another; this keeps them one.
const (
	resolve = `git ls-remote https://github.com/trick77/ship refs/heads/stable | awk '$2 == "refs/heads/stable" { print $1 }'`
	// The guard: bash in the workflows, POSIX sh elsewhere.
	hexBash = `[[ "$sha" =~ ^[0-9a-f]{40}$ ]] ||`
	hexSh   = `| grep -Eqx '[0-9a-f]{40}' ||`
	fail    = `cannot resolve ship's stable on GitHub: '$sha'`
)

func TestStableResolver_whenCopied_thenSame(t *testing.T) {
	workflow := `sha="$(` + resolve + `)" ` + hexBash + ` { echo "::error::` + fail + `"; exit 1; } ` +
		`SHIP="go run github.com/trick77/ship@$sha"`
	for f, want := range map[string]string{
		".github/workflows/check.yaml":   workflow,
		".github/workflows/release.yaml": workflow,
		".github/workflows/vuln.yaml":    workflow,
		"internal/hook/hook.go": `sha="$(` + resolve + `)" printf '%s\n' "$sha" ` + hexSh + ` { echo "pre-push: ` + fail +
			` (git ls-remote, error above)"; exit 1; } printf '%s\n' "$refs" | go run "github.com/trick77/ship@$sha" pre-push "$@"`,
		"internal/scaffold/templates/Makefile": `sha=$(` + resolve + `); echo "$sha" ` + hexSh + ` { echo "` + fail +
			` (git ls-remote, error above)"; exit 1; }; go run github.com/trick77/ship@$sha`,
		"README.md": `sha="$(` + resolve + `)" printf '%s\n' "$sha" ` + hexSh + ` { echo "ship: ` + fail +
			` (git ls-remote, error above)" >&2; return 1; } go run "github.com/trick77/ship@$sha" "$@"`,
	} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if strings.HasSuffix(f, "Makefile") {
			s = strings.ReplaceAll(s, "$$", "$") // make's $
		}
		// A continued line, indentation and line breaks are layout, not the block.
		s = strings.Join(strings.Fields(strings.ReplaceAll(s, "\\\n", " ")), " ")
		if !strings.Contains(s, want) {
			t.Errorf("%s: no resolver block\n%s", f, want)
		}
	}
}
