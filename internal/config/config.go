// Package config reads ship.yaml, the one file a repo keeps to describe its gate and its release.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/pins"
)

// The UI defaults conform holds every repo to: the build is the typecheck, lint is Oxlint then Prettier. uiTest asks
// vitest for lcov itself: its default reporters write none, and a repo relying on the default must not fail on a
// missing report. It bails after 10 failed tests: async waits are 30 s hang guards, so a broken UI would otherwise
// run into CI's timeout before any failure is listed.
const (
	UIBuild = "npm ci && npm run build"
	UILint  = "npm run lint"
	uiTest  = "npm run test -- --coverage --coverage.reporter=lcov --coverage.reporter=text-summary --bail=10"
)

// File is the config file name, at the repo root.
const File = "ship.yaml"

// Config is ship.yaml. Every field has a default, so an empty file is a Go-only repo with the family's gates.
type Config struct {
	// Base is the branch the patch gate diffs against and release requires HEAD to be on.
	Base string `yaml:"base"`
	// Lint is the golangci-lint version, run via go run so every machine and CI build the same linter.
	Lint string `yaml:"lint"`
	// Patch is the minimum coverage of the lines a branch adds or changes, in percent.
	Patch float64 `yaml:"patch"`
	Go    Go      `yaml:"go"`
	UI    *UI     `yaml:"ui"`
	// Steps are repo-specific checks (openapi lint, shell tests, e2e), run after lint, before the tests.
	Steps []Step `yaml:"steps"`
	// Postgres is the container check starts for go test, its DSN in SHIP_TEST_DSN: a version ("17", "17.6") for
	// postgres:<v>-alpine, a whole image ref for a postgres with extensions (timescale/timescaledb:2.29.1-pg17), or
	// compose:<service> for that root compose service's image (Dependabot bumps it there: one pin, no drift);
	// empty = none.
	Postgres string `yaml:"postgres"`
	// Shell lists repo-relative shell scripts for shellcheck beyond the ones found by name (*.sh) or shebang.
	Shell  []string `yaml:"shell"`
	Images []Image  `yaml:"images"`
	// Assets are files release builds and attaches to the GitHub release.
	Assets []Asset `yaml:"assets"`
	// TagPrefix goes before release versions: empty for the family's plain 1.2.3, "v" for a Go module.
	TagPrefix string `yaml:"tag_prefix"`
	// Visibility, public or private, is checked against GitHub's by conform; empty = GitHub's.
	Visibility string `yaml:"visibility"`
	// Allow excuses conform rules, each with its why.
	Allow []Allow `yaml:"allow"`
	// Dependabot adds the repo's ignores to ship's dependabot.yaml and opts into a release on a landed Go bump.
	Dependabot Dependabot `yaml:"dependabot"`
	// goKey: ship.yaml names go: (HasGo).
	goKey bool
}

// HasGo reports whether the repo has a Go side: false only with ui: and no go: in ship.yaml and no go.mod at go.dir
// (the root), a repo of UI alone, where every Go step and rule stands down. Anything less is Go, a Config not from
// Parse too: a Go repo that forgot go: fails where it always did, and one with its go.mod below the root fails
// check's go modules step and conform's gomod. The go.mod is git's (tracked or untracked, not ignored), as those
// see it: an ignored one on a laptop must not gate Go the CI checkout never has. No listing (not a repo): Go.
func (c *Config) HasGo(root string) bool {
	if c.goKey || c.UI == nil {
		return true
	}
	files, err := gitx.Files(root, path.Join(c.Go.Dir, "go.mod"))
	return err != nil || len(files) > 0
}

// Go configures the Go side of the gate.
type Go struct {
	// Dir is the module directory relative to the repo root.
	Dir string `yaml:"dir"`
	// Floor is the minimum line coverage of the whole module, in percent.
	Floor float64 `yaml:"floor"`
	// Race runs the tests with -race (needs cgo; CGO_ENABLED=1 is set for the test run only).
	Race *bool `yaml:"race"`
	// Coverpkg is passed to go test -coverpkg: default ./... (a package's lines count as covered by any package's
	// tests, every package instrumented), ./internal/... to narrow, "" or null = none. A pointer, set to the
	// default before decoding: a null sets it nil (a string keeps its value on null, the default would win).
	Coverpkg *string `yaml:"coverpkg"`
	// Exclude lists Go path prefixes, relative to the repo root, that neither coverage gate counts. A prefix also
	// matches as a path segment anywhere ("cmd/" excludes backend/cmd/x.go). UI coverage scope is the test
	// runner's own (vitest coverage include/exclude).
	Exclude []string `yaml:"exclude"`
	// Modules are repo-relative dirs of nested Go modules (each its own go.mod), gated like Dir: same commands,
	// the same floor each on its own, their lines in the patch gate. Coverpkg is Dir's alone. A nested go.mod not
	// listed fails check: no module is ever silently ungated. Cleaned like Dir (./kit/auth/ is kit/auth).
	Modules []string `yaml:"modules"`
	// TestFlags are appended to ship's go test after ./... (-gcflags=<pattern>=<flag>). Only -gcflags, -ldflags,
	// -asmflags, -timeout, -parallel, -p, -short, -failfast, -shuffle, value attached with = (-timeout=20m).
	// go test alone gets them, every module, nested ones too.
	TestFlags []string `yaml:"testflags"`
}

// UI configures the frontend side of the gate.
type UI struct {
	// Dir is the UI's directory relative to the repo root, cleaned (./ui/ is ui).
	Dir   string  `yaml:"dir"`
	Floor float64 `yaml:"floor"`
	// Build runs first in check, so the Go packages embed a fresh dist, never a stale one. The family's
	// `npm run build` is `tsc -b && vite build`: the typecheck. Default UIBuild, the only value conform passes:
	// check empties Embed itself; a make target may still do so for local builds.
	Build string `yaml:"build"`
	// Lint is the UI's lint/format check (oxlint, prettier --check), run after the Go lint; default UILint, the
	// only value conform passes; "" runs none, needs a ui allow.
	Lint string `yaml:"lint"`
	// Test runs the UI tests with coverage and must write Lcov.
	Test string `yaml:"test"`
	// Lcov is the lcov report path relative to the repo root. Its SF: paths are relative to Dir.
	Lcov string `yaml:"lcov"`
	// Embed is the repo-relative dir the Go side embeds the build into (go:embed): emptied but for .gitkeep before
	// the build, so no file of an older build ships.
	Embed string `yaml:"embed"`
}

// EmbedFromDir is Embed as vite's build.outDir spells it, relative to Dir ("../backend/web/dist", both cleaned by
// Parse); "" without one.
func (u UI) EmbedFromDir() string {
	if u.Embed == "" {
		return ""
	}
	rel, err := filepath.Rel(filepath.FromSlash(u.Dir), filepath.FromSlash(u.Embed))
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// LcovDir is the directory Test writes the coverage report into, repo-relative (.gitignore's line).
func (u UI) LcovDir() string { return path.Dir(filepath.ToSlash(u.Lcov)) }

// ReportsDirectory is vite's coverage.reportsDirectory conform wants, relative to Dir: coverage/ui beside Dir
// ("../coverage/ui"), at the root for a root UI ("coverage/ui"), never outside the repo. Lcov defaults into it.
func (u UI) ReportsDirectory() string {
	if u.Dir == "." {
		return "coverage/ui"
	}
	return "../coverage/ui"
}

// Step is one extra check command, run with sh -c.
type Step struct {
	Name string `yaml:"name"`
	Run  string `yaml:"run"`
	// Dir is relative to the repo root.
	Dir string `yaml:"dir"`
}

// Image is one container image release builds and pushes to ghcr.io.
type Image struct {
	// Suffix is appended to ghcr.io/<owner>/<repo>, e.g. "-dashboard"; empty is the repo's own image.
	Suffix        string   `yaml:"suffix"`
	Target        string   `yaml:"target"`
	Containerfile string   `yaml:"containerfile"`
	Context       string   `yaml:"context"`
	Platforms     []string `yaml:"platforms"`
	// Module is one of go.modules (cleaned): that nested module's release builds the image, at its version, and
	// only its changes rebuild it. Empty: the repo's own release.
	Module string `yaml:"module"`
	// Accept lists scan findings the release lets through for this image; a why is required.
	Accept []Accept `yaml:"accept"`
	// Vendored lists binaries the image copies ready-built from upstream: scan findings in them only warn.
	Vendored []Vendored `yaml:"vendored"`
}

// Vendored is a file in an image that someone else builds. trivy fails a finding once the library has a fix, but
// only upstream's next build brings it into the binary: until then nothing in the repo could turn the scan green.
type Vendored struct {
	Path string `yaml:"path"` // one file, as trivy names its target (Accept.Path)
	Why  string `yaml:"why"`
}

// Accept is one scan finding the release scan of an image ignores.
type Accept struct {
	ID string `yaml:"id"` // the id trivy reports: CVE-… or GHSA-…
	// Path is the file inside the image the finding is accepted for, as trivy names its target (no leading slash,
	// e.g. usr/local/libexec/docker/cli-plugins/docker-compose); empty accepts it anywhere in the image.
	Path string `yaml:"path"`
	Why  string `yaml:"why"`
}

// imagePath reports whether p can name a file inside an image the way trivy does.
func imagePath(p string) bool {
	return !strings.HasPrefix(p, "/") && !strings.ContainsFunc(p, unicode.IsSpace) &&
		!slices.Contains(strings.Split(p, "/"), "..")
}

// plainLine reports whether a why can land in the release log and notes as is: one line, no workflow command
// (::error:: …).
func plainLine(why string) bool {
	why = strings.TrimSpace(why)
	return !strings.ContainsFunc(why, unicode.IsControl) && !strings.HasPrefix(why, "::")
}

// checkVendored validates one image's vendored entries.
func checkVendored(vs []Vendored) error {
	seen := map[string]bool{}
	for i, v := range vs {
		switch {
		case v.Path == "" || strings.TrimSpace(v.Why) == "":
			return fmt.Errorf("vendored[%d] needs path and why", i)
		// One file, never a pattern: trivy's --skip-files reads globs and splits at commas.
		case !imagePath(v.Path) || v.Path == "." || path.Clean(v.Path) != v.Path ||
			strings.ContainsAny(v.Path, `*?[]{}\,"`):
			return fmt.Errorf("vendored[%d]: path %q, want one file inside the image as trivy names it (no leading /, "+
				"no whitespace, no .., no pattern)", i, v.Path)
		case !plainLine(v.Why):
			return fmt.Errorf("vendored[%d]: why must be one plain line", i)
		case seen[v.Path]:
			return fmt.Errorf("vendored[%d]: path %q listed twice", i, v.Path)
		}
		seen[v.Path] = true
	}
	return nil
}

// RaceOn reports whether go test runs with -race.
func (g Go) RaceOn() bool { return g.Race == nil || *g.Race }

// CoverpkgArg is go test's -coverpkg value, "" for none.
func (g Go) CoverpkgArg() string {
	if g.Coverpkg == nil {
		return ""
	}
	return *g.Coverpkg
}

// Self reports whether root is ship's own repo (its root go.mod is ship's module): gated by hand with the branch's
// own ship, never by the pre-push hook consumers run stable's ship in.
func Self(root string) bool {
	b, err := os.ReadFile(filepath.Join(root, "go.mod")) //nolint:gosec // the repo's own go.mod
	return err == nil && strings.HasPrefix(string(b), "module github.com/trick77/ship\n")
}

// Load reads root/ship.yaml and fills the defaults. A missing file is an error: a repo without one has no gate.
func Load(root string) (*Config, error) {
	b, err := os.ReadFile(filepath.Join(root, File)) //nolint:gosec // the repo's own ship.yaml
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no %s at %s", File, root)
	}
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse decodes ship.yaml, rejecting unknown keys so a typo never silently disables a gate. Defaults are set before
// decoding, so an explicit value, 0 included (`floor: 0` while paying down debt), always wins over the default.
func Parse(b []byte) (*Config, error) {
	coverpkg := "./..."
	c := Config{
		Base:  "master",
		Lint:  pins.Golangci,
		Patch: 75,
		Go:    Go{Dir: ".", Floor: 75, Coverpkg: &coverpkg, Exclude: []string{"cmd/"}},
	}
	// yaml fills an already set pointer in place: a ui: block keeps the defaults it does not override. A bare
	// `ui:` (null) decodes to nil and is put back: naming the key means a UI, never a silently skipped gate.
	// Two passes, not a UnmarshalYAML method: node.Decode would drop KnownFields inside the ui: block.
	uiDefaults := func() *UI {
		return &UI{Dir: "ui", Floor: 75, Build: UIBuild, Lint: UILint, Test: uiTest}
	}
	var keys map[string]any
	_ = yaml.Unmarshal(b, &keys) // malformed input fails the strict decode below
	_, hasUI := keys["ui"]
	_, c.goKey = keys["go"]
	if hasUI {
		c.UI = uiDefaults()
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", File, err)
	}
	if hasUI && c.UI == nil {
		c.UI = uiDefaults()
	}
	if err := c.defaults(); err != nil {
		return nil, err
	}
	return &c, c.validate()
}

// defaults fills what depends on other values or lives in lists. go.dir, ui.dir and go.modules are cleaned here,
// once (backend, never ./backend/): dependabot directories, the rendered callers, conform's paths and release's -dir
// are spelled from them, every user takes them as is. An escaping dir fails here, quoted as written.
func (c *Config) defaults() error {
	var err error
	if c.Go.Dir, err = cleanDir("go.dir", c.Go.Dir); err != nil {
		return err
	}
	seen := map[string]bool{c.Go.Dir: true}
	for i, m := range c.Go.Modules {
		d, err := cleanDir("go.modules", m)
		if err != nil {
			return err
		}
		if d == "." {
			return fmt.Errorf("%s: go.modules: %q is the repo root, want a dir inside the repo like kit/auth", File, m)
		}
		if seen[d] {
			return fmt.Errorf("%s: go.modules: %q, want a dir inside the repo, not go.dir, listed once", File, m)
		}
		c.Go.Modules[i], seen[d] = d, true
	}
	if c.UI != nil {
		if c.UI.Dir, err = cleanDir("ui.dir", c.UI.Dir); err != nil {
			return err
		}
		// Cleaned like the dirs: the ignore blocks and the vite want render it as is.
		if c.UI.Embed != "" {
			if c.UI.Embed, err = cleanDir("ui.embed", c.UI.Embed); err != nil {
				return err
			}
		}
		if c.UI.Lcov == "" {
			// conform's vite reportsDirectory (ReportsDirectory), seen from the repo root.
			c.UI.Lcov = filepath.Join(filepath.Dir(c.UI.Dir), "coverage", "ui", "lcov.info")
		}
	}
	for i := range c.Images {
		im := &c.Images[i]
		if im.Containerfile == "" {
			im.Containerfile = "Containerfile"
		}
		// Cleaned like allow.path: conform's findings name it as is.
		im.Containerfile, _ = CleanDir(im.Containerfile)
		if im.Context == "" {
			im.Context = "."
		}
		if len(im.Platforms) == 0 {
			im.Platforms = []string{"linux/amd64"}
		}
		if im.Module == "" {
			continue
		}
		d, err := cleanDir("images.module", im.Module)
		if err != nil {
			return err
		}
		// A module that release -dir never runs would leave the image unbuilt, silently.
		if !slices.Contains(c.Go.Modules, d) {
			return fmt.Errorf("%s: images[%d].module: %q is not one of go.modules", File, i, im.Module)
		}
		im.Module = d
	}
	// Cleaned like the dirs: conform's findings name clean paths, ./Makefile must excuse Makefile.
	for i, a := range c.Allow {
		if a.Path == "" {
			continue
		}
		if !inRepo(a.Path) {
			return fmt.Errorf("%s: allow[%d]: path %q is not a path inside the repo", File, i, a.Path)
		}
		c.Allow[i].Path, _ = CleanDir(a.Path)
	}
	return c.defaultAssets()
}

// ImagesOf is the images the release of dir builds: a nested module's (dir as in go.modules), "" the repo's own.
func (c *Config) ImagesOf(dir string) []Image {
	var ims []Image
	for _, im := range c.Images {
		if im.Module == dir {
			ims = append(ims, im)
		}
	}
	return ims
}

// cleanDir is dir in clean slash form; an error, quoting dir as written, when it leaves the repo.
func cleanDir(key, dir string) (string, error) {
	c, out := CleanDir(dir)
	if out {
		return "", fmt.Errorf("%s: %s: %q is not a directory inside the repo", File, key, dir)
	}
	return c, nil
}

// testFlags are the go test flags go.testflags may name: none changes which tests run, what the run
// writes or what ship's own flags mean. Anything else is refused, the test. aliases included.
// The value: whether the flag needs one, attached with = (go test would take the next flag for it); a boolean flag
// stands alone.
var testFlags = map[string]bool{
	"gcflags": true, "ldflags": true, "asmflags": true,
	"timeout": true, "parallel": true, "p": true, "short": false, "failfast": false, "shuffle": true,
}

// percent: p is 0-100. Asked this way round, NaN (.nan) is none: it fails every comparison, a floor's too.
func percent(p float64) bool { return p >= 0 && p <= 100 }

func (c *Config) validate() error {
	for _, p := range []float64{c.Patch, c.Go.Floor} {
		if !percent(p) {
			return fmt.Errorf("%s: percentage %v out of 0-100", File, p)
		}
	}
	if c.UI != nil && !percent(c.UI.Floor) {
		return fmt.Errorf("%s: ui.floor %v out of 0-100", File, c.UI.Floor)
	}
	if c.UI != nil && c.UI.Embed != "" && !inRepo(c.UI.Embed) {
		return fmt.Errorf("%s: ui.embed: %q is not a directory inside the repo", File, c.UI.Embed)
	}
	// At the root its .gitignore line would be ./, which matches nothing; check removes the file, never outside the repo.
	if c.UI != nil && !inRepo(c.UI.LcovDir()) {
		return fmt.Errorf("%s: ui.lcov: %q, want a file in a directory inside the repo, like coverage/ui/lcov.info",
			File, c.UI.Lcov)
	}
	for i, s := range c.Steps {
		if s.Name == "" || s.Run == "" {
			return fmt.Errorf("%s: steps[%d] needs name and run", File, i)
		}
	}
	suffixes := map[string]bool{}
	for i, im := range c.Images {
		// Pasted into the image ref (ghcr.io/<owner>/<repo><suffix>) and the cleanup caller's single-quoted list.
		if !imageSuffix.MatchString(im.Suffix) {
			return fmt.Errorf("%s: images[%d]: suffix %q, want lower-case letters and digits joined by . _ or -, "+
				"like -agent", File, i, im.Suffix)
		}
		if suffixes[im.Suffix] {
			return fmt.Errorf("%s: images[%d]: suffix %q listed twice: both would push to one image", File, i,
				im.Suffix)
		}
		suffixes[im.Suffix] = true
		if err := checkVendored(im.Vendored); err != nil {
			return fmt.Errorf("%s: images[%d].%w", File, i, err)
		}
		seen := map[[2]string]bool{}
		for j, a := range im.Accept {
			if strings.TrimSpace(a.ID) == "" || strings.TrimSpace(a.Why) == "" {
				return fmt.Errorf("%s: images[%d].accept[%d] needs id and why", File, i, j)
			}
			// Only the forms trivy reports: any other id would never match and accept nothing, silently.
			if !cveID.MatchString(a.ID) && !ghsaID.MatchString(a.ID) {
				return fmt.Errorf("%s: images[%d].accept[%d]: id %q, want CVE-YYYY-NNNN or GHSA-xxxx-xxxx-xxxx",
					File, i, j, a.ID)
			}
			if !imagePath(a.Path) {
				return fmt.Errorf("%s: images[%d].accept[%d]: path %q, want a file inside the image as trivy "+
					"names it (no leading /, no whitespace, no ..)", File, i, j, a.Path)
			}
			if !plainLine(a.Why) {
				return fmt.Errorf("%s: images[%d].accept[%d]: why must be one plain line", File, i, j)
			}
			k := [2]string{a.ID, a.Path}
			if seen[k] {
				return fmt.Errorf("%s: images[%d].accept[%d]: id %q with path %q listed twice", File, i, j, a.ID, a.Path)
			}
			seen[k] = true
		}
	}
	if c.Postgres != "" && !pgVersion.MatchString(c.Postgres) && !pgImage.MatchString(c.Postgres) &&
		!pgCompose.MatchString(c.Postgres) {
		return fmt.Errorf("%s: postgres: %q, want a version like \"17\", an image like "+
			"\"timescale/timescaledb:2.29.1-pg17\" or a compose service like \"compose:db\"", File, c.Postgres)
	}
	for _, s := range c.Shell {
		if !inRepo(s) {
			return fmt.Errorf("%s: shell: %q is not a path inside the repo", File, s)
		}
	}
	for _, f := range c.Go.TestFlags {
		name, value, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(f, "-"), "-"), "=")
		needsValue, ok := testFlags[name]
		if !strings.HasPrefix(f, "-") || !ok || needsValue && value == "" {
			return fmt.Errorf("%s: go.testflags: %q, want one of -%s, value attached with = "+
				"(-timeout=20m, not -timeout, 20m)", File, f,
				strings.Join(slices.Sorted(maps.Keys(testFlags)), ", -"))
		}
	}
	if err := c.validateAssets(); err != nil {
		return err
	}
	if err := c.validateDependabot(); err != nil {
		return err
	}
	return c.validateConform()
}

var (
	cveID     = regexp.MustCompile(`^CVE-\d{4}-\d{4,}$`)
	ghsaID    = regexp.MustCompile(`^GHSA(-[23456789cfghjmpqrvwx]{4}){3}$`)
	pgVersion = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	// imageSuffix continues a ghcr repository name: its path component grammar, a leading - allowed ("" the repo's).
	imageSuffix = regexp.MustCompile(`^(-?[a-z0-9]+([._-][a-z0-9]+)*)?$`)
	// pgImage is a tagged or digest-pinned image ref: an untagged one would be :latest, a moving target.
	pgImage = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*(:[A-Za-z0-9._-]+(@sha256:[0-9a-f]{64})?|@sha256:[0-9a-f]{64})$`)
	// pgCompose names a compose service, spelled as compose allows.
	pgCompose = regexp.MustCompile(`^compose:[a-zA-Z0-9._-]+$`)
)

// PostgresCompose returns the service a postgres: compose:<service> names; ok false for any other form.
func (c *Config) PostgresCompose() (service string, ok bool) {
	if !pgCompose.MatchString(c.Postgres) {
		return "", false
	}
	return strings.TrimPrefix(c.Postgres, "compose:"), true
}

// PostgresImage is the image check starts for go test: postgres:<v>-alpine for a version, else the ref as written.
// compose:<service> is resolved against the repo (internal/compose), not here.
func (c *Config) PostgresImage() string {
	if pgVersion.MatchString(c.Postgres) {
		return "postgres:" + c.Postgres + "-alpine"
	}
	return c.Postgres
}

// CleanDir is p in clean slash form and whether it leaves the repo, lexically: an absolute path or one through "..".
// Slash semantics on every OS (ship.yaml and Git spell paths with /); filepath.IsAbs still catches a Windows drive
// path (C:\x).
func CleanDir(p string) (c string, escapes bool) {
	c = path.Clean(filepath.ToSlash(p))
	return c, filepath.IsAbs(p) || path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../")
}

// inRepo reports whether p is a repo-relative path below the root: it does not escape and is not the root itself.
func inRepo(p string) bool {
	c, out := CleanDir(p)
	return !out && c != "."
}
