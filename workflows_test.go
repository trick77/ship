package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/trick77/ship/internal/config"
)

// ship-release's dir choices and CI's release matrix cannot be computed (workflow_dispatch options and a matrix
// without an extra job are literals): both follow ship.yaml's go.modules.
func TestShipRelease_whenDispatched_thenEveryModuleOffered(t *testing.T) {
	c, err := config.Load(".")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(".github/workflows/ship-release.yaml")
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
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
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
	b, err := os.ReadFile(".github/workflows/ci.yaml")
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
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	// The check job is the only gate before ship's own tags.
	if !slices.Contains(w.Jobs.Release.Needs, "check") {
		t.Errorf("ci.yaml release needs %v, want check", w.Jobs.Release.Needs)
	}
	want := append([]string{""}, c.Go.Modules...)
	if got := w.Jobs.Release.Strategy.Matrix.Dir; !slices.Equal(got, want) {
		t.Errorf("ci.yaml release matrix dir %q, want %q (\"\" + ship.yaml go.modules)", got, want)
	}
}

// release.yaml writes the Go cache check.yaml reads: a key off the prefix, or other paths (part of the cache's identity),
// and every PR silently compiles the linter again.
func TestGoCache_whenSeededByRelease_thenFoundByCheck(t *testing.T) {
	type step struct {
		ID   string            `yaml:"id"`
		Uses string            `yaml:"uses"`
		Run  string            `yaml:"run"`
		With map[string]string `yaml:"with"`
	}
	steps := func(f, job string) []step {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var w struct {
			Jobs map[string]struct {
				Steps []step `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(b, &w); err != nil {
			t.Fatal(err)
		}
		return w.Jobs[job].Steps
	}
	paths := map[string]bool{}
	var prefix, seed string
	for _, s := range slices.Concat(steps(".github/workflows/check.yaml", "check"), steps(".github/workflows/release.yaml", "release")) {
		if strings.HasPrefix(s.Uses, "actions/cache/") {
			paths[s.With["path"]] = true
		}
		if s.ID == "cache" {
			prefix = s.With["restore-keys"]
		}
		if s.ID == "week" {
			seed = strings.NewReplacer("$RUNNER_OS", "${{ runner.os }}", "$RUNNER_ARCH", "${{ runner.arch }}").Replace(s.Run)
		}
	}
	if len(paths) != 1 {
		t.Errorf("cache paths differ: %v", paths)
	}
	if prefix == "" || !strings.Contains(seed, `"key=`+prefix) {
		t.Errorf("release.yaml's key does not start with check.yaml's prefix %q:\n%s", prefix, seed)
	}
}

// A consumer's PR runs check.yaml only when Dependabot opened it, never in a fork: the hook gated every other one. A
// lost term runs what was tested already, or leaves a bump untested.
func TestCheck_whenPullRequest_thenDependabotsAlone(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/check.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Jobs struct {
			Check struct {
				If string `yaml:"if"`
			} `yaml:"check"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	want := "github.event_name != 'pull_request' || inputs.ship != '' || " +
		"(github.event.pull_request.user.login == 'dependabot[bot]' && !github.event.repository.fork)"
	if w.Jobs.Check.If != want {
		t.Errorf("if %q, want %q", w.Jobs.Check.If, want)
	}
}

// ship's own dependabot job is the consumers' dependabot.yaml at the commit under test (its guards: the test below),
// only after a green gate (no !cancelled(): a red one is seen here), majors merged too; a merge dispatches CI on
// master, whose release job runs on that. A lost needs or a broader if merges an ungated or a human's PR.
func TestCIDependabot_whenAutoMerge_thenGatedAndGuarded(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	type job struct {
		Needs []string          `yaml:"needs"`
		If    string            `yaml:"if"`
		Uses  string            `yaml:"uses"`
		With  map[string]any    `yaml:"with"`
		Perms map[string]string `yaml:"permissions"`
	}
	var w struct {
		Jobs map[string]job `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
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
}

// The consumers' dependabot job (reusable, every consumer @master) merges to master with no human: only Dependabot's
// own pushes outside a fork, only the head the gate checked, only once nothing asked for the worklist. A broader if
// or a lost guard merges a human's PR in every repo at once.
func TestDependabotWorkflow_whenAutoMerge_thenGuarded(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/dependabot.yaml")
	if err != nil {
		t.Fatal(err)
	}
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
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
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
	files := []string{".github/workflows/check.yaml", ".github/workflows/release.yaml", ".github/workflows/vuln.yaml"}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var w struct {
			Jobs map[string]struct {
				Steps []step `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(b, &w); err != nil {
			t.Fatal(err)
		}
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
				// No go.sum to key a cache on without Go: setup-go would warn on every run.
				if c := next.With["cache"]; c != "false" && c != "${{ steps.go.outputs.version != 'stable' }}" {
					t.Errorf("%s: setup-go caches a repo of UI alone (no go.sum): cache %q", f, c)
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

// Consumers run refs/heads/stable: only master's own gated runs move it, forward alone. A lost needs or a wider if puts
// an unchecked commit in every repo at once; a force moves them back. The script runs as the runner does (bash -e)
// against a stand-in gh.
func TestCIStable_whenMasterPassed_thenMovedForwardOnly(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Jobs map[string]struct {
			Needs []string `yaml:"needs"`
			If    string   `yaml:"if"`
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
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
