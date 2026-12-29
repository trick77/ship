package conform

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/trick77/ship/internal/compose"
	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/pins"
	"github.com/trick77/ship/internal/scaffold"
)

// KitModule is ship's library of the code every service had hand-rolled (version, health, graceful shutdown).
const KitModule = "github.com/trick77/ship/kit"

// AgentsLine is the start of AGENTS.md's commit-subject line (README, Adopting ship); the areas are the repo's.
const AgentsLine = "Commit subjects + PR titles: Go style `area: what`"

// HooksLine is AGENTS.md's hook line, verbatim (README, Adopting ship): .git/hooks is in no commit, so the clone's
// hook is the one gate step conform cannot see; every agent is told instead. It names commands that exist in a
// fresh clone: `ship` is the README's shell function, absent in a sandbox or on another machine.
const HooksLine = "Fresh clone: `make hooks` before the first push (no Makefile: `go run " +
	"github.com/trick77/ship@master hooks`; check, conform and init install it too); without the pre-push hook " +
	"a push skips the gate."

// oldHooksLine is the line before it, still accepted while the consumers move over.
const oldHooksLine = "Fresh clone: `ship hooks` before the first push (check, conform and init install it too); " +
	"without the pre-push hook a push skips the gate."

// listed is git's view of the tree (tracked and untracked, not ignored) less what is gone from disk, read once.
func (e *env) listed() map[string]bool {
	if e.git == nil {
		// No listing: the rules reading it find nothing, the others still run, report fails on gitErr.
		if e.git, e.gitErr = gitx.Files(e.root); e.git == nil {
			e.git = map[string]bool{}
		}
		maps.DeleteFunc(e.git, func(f string, _ bool) bool {
			_, err := os.Lstat(filepath.Join(e.root, filepath.FromSlash(f)))
			return errors.Is(err, os.ErrNotExist)
		})
	}
	return e.git
}

func (e *env) scaffold() result {
	if e.renderErr != nil {
		return result{findings: []finding{{what: e.renderErr.Error(), file: "ship.yaml"}}}
	}
	var fs []finding
	for _, f := range e.files {
		switch {
		case f.Manual != "":
			fs = append(fs, finding{what: f.Manual, file: f.Path})
		case !f.Exists:
			fs = append(fs, finding{what: "missing (ship init)", file: f.Path, rerender: true})
		case f.Differs():
			fs = append(fs, finding{what: "differs from ship's template (ship init -diff)", file: f.Path, rerender: true})
		}
	}
	return result{findings: fs}
}

// dockerignore: the host's node_modules (darwin binaries) and a stale dist never reach the image.
func (e *env) dockerignore() result {
	if len(e.c.Images) == 0 {
		return result{skip: "no images"}
	}
	b, err := e.read(scaffold.Ignore)
	switch {
	case err != nil:
		return result{findings: []finding{{what: err.Error(), file: scaffold.Ignore}}}
	case b == nil:
		return result{findings: []finding{{what: "missing (ship init)", file: scaffold.Ignore}}}
	case e.c.UI == nil:
		return result{}
	}
	lines := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		// /dist, dist/ and ./dist (a root UI's ui.dir ".") are one path.
		if l = strings.TrimPrefix(strings.TrimSpace(l), "/"); l != "" {
			lines[path.Clean(l)] = true
		}
	}
	var fs []finding
	for _, d := range []string{"node_modules", "dist"} {
		if !lines[e.uiPath(d)] && !lines["**/"+d] {
			fs = append(fs, finding{what: "does not exclude " + e.uiPath(d), file: scaffold.Ignore})
		}
	}
	return result{findings: fs}
}

// uiScripts are the UI's package.json scripts, exactly: ship.yaml's ui.lint runs lint, the build is the typecheck.
var uiScripts = []struct{ name, want string }{
	{"build", "tsc -b && vite build"},
	{"lint", "oxlint . --disable-nested-config --max-warnings 0 --report-unused-disable-directives && npm run format:check"},
	{"format", "prettier --write 'src/**/*.{ts,tsx,css}' '*.ts'"},
	{"format:check", "prettier --check 'src/**/*.{ts,tsx,css}' '*.ts'"},
	{"test", "vitest run"},
}

// uiDevDependencies are the lint, format and typecheck tools every UI declares. Their versions are the repo's
// (Dependabot moves them per repo), only exact: .npmrc's save-exact, one version per clone.
var uiDevDependencies = []string{"typescript", "prettier", "oxlint"}

// eslintConfig is an ESLint config under any name it reads: it looks like the lint config and nothing runs it.
var eslintConfig = regexp.MustCompile(`^(?:eslint\.config\.[cm]?[jt]s|\.eslintrc(?:\..+)?)$`)

// noESLint: a template or a habit brings ESLint back. Its packages are refused by name, plugins and shared configs too
// (@eslint/js, eslint-plugin-…, typescript-eslint): the last one's peer range holds TypeScript below 7.
func (e *env) noESLint(p *packageJSON) []finding {
	var fs []finding
	pj := e.uiPath("package.json")
	for _, deps := range []map[string]string{p.Dependencies, p.DevDependencies} {
		for _, d := range slices.Sorted(maps.Keys(deps)) {
			// oxlint-plugin-eslint is Oxlint's own.
			if strings.Contains(d, "eslint") && !strings.HasPrefix(d, "oxlint-") {
				fs = append(fs, finding{what: "package " + d + ": the lint is Oxlint, remove it", file: pj})
			}
		}
	}
	entries, err := os.ReadDir(filepath.Join(e.root, filepath.FromSlash(e.c.UI.Dir)))
	if err != nil {
		return append(fs, finding{what: err.Error(), file: e.c.UI.Dir})
	}
	for _, en := range entries {
		if eslintConfig.MatchString(en.Name()) {
			fs = append(fs, finding{what: "the lint is Oxlint: delete it", file: e.uiPath(en.Name())})
		}
	}
	return fs
}

// exactVersion is an npm version with no range: x.y.z, a pre-release allowed.
var exactVersion = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)

// SetupImport is the first statement of the UI's src/test/setup.ts: jest-dom's matchers on vitest's expect, before
// anything a repo adds there.
const SetupImport = `import "@testing-library/jest-dom/vitest";`

// A viteWant is a literal vite.config.ts must contain. Plain string checks, not a parser: it is TypeScript, nothing
// in the standard library parses it and ship's dependencies stay stdlib + yaml. The format script covers '*.ts', so
// Prettier fixes quotes and spacing: the literals are stable, and a miss names the line to write.
type viteWant struct{ lit, why string }

var viteBase = []viteWant{
	{`from "vitest/config"`, "defineConfig from vitest/config (types the test key)"},
	{"globals: true", "test.globals: true (Testing Library's cleanup)"},
	{`setupFiles: ["./src/test/setup.ts"]`, `test.setupFiles: ["./src/test/setup.ts"]`},
}

// viteWants is viteBase, the coverage directory from ui.dir (config.UI.ReportsDirectory: "../coverage/ui", a root
// UI's "coverage/ui") and, with ui.embed, the build's output: outDir names the embed dir from ui.dir (a literal
// there, or a const the build block takes; vite's own dist needs no line) and emptyOutDir is off explicitly. vite's
// default is off for an outDir outside the UI dir and on inside it, where it would delete the tracked .gitkeep;
// check empties the dir itself either way.
func (e *env) viteWants() []viteWant {
	rd := e.c.UI.ReportsDirectory()
	ws := append(slices.Clone(viteBase), viteWant{`reportsDirectory: "` + rd + `"`,
		`coverage.reportsDirectory: "` + rd + `" (ship.yaml ui.lcov: coverage/ui/lcov.info)`})
	if rel := e.c.UI.EmbedFromDir(); rel != "" {
		if rel != "dist" {
			ws = append(ws, viteWant{`"` + rel + `"`, "build.outDir \"" + rel + "\" (ship.yaml ui.embed, from ui.dir)"})
		}
		ws = append(ws, viteWant{"emptyOutDir: false", "build.emptyOutDir: false (explicit: vite's default empties an " +
			"outDir inside the UI dir, .gitkeep with it; check empties ui.embed)"})
	}
	return ws
}

// ui: the default build (the typecheck; check empties ui.embed itself), one lint (Oxlint,
// then Prettier, every tool at one pinned version), vitest runs the tests with one setup.
func (e *env) ui() result {
	if e.c.UI == nil {
		return result{skip: "no ui"}
	}
	var fs []finding
	if e.c.UI.Build != config.UIBuild {
		fs = append(fs, finding{what: fmt.Sprintf("ui.build %q, want %s (check empties ui.embed itself; "+
			"a make target stays for local builds)", e.c.UI.Build, config.UIBuild), file: "ship.yaml"})
	}
	if e.c.UI.Lint != config.UILint {
		fs = append(fs, finding{what: fmt.Sprintf("ui.lint %q, want %s", e.c.UI.Lint, config.UILint), file: "ship.yaml"})
	}
	pj := e.uiPath("package.json")
	p, err := e.packageJSON()
	switch {
	case err != nil:
		return result{findings: append(fs, finding{what: err.Error(), file: pj})}
	case p == nil:
		return result{findings: append(fs, finding{what: "missing", file: pj})}
	}
	for _, s := range uiScripts {
		if got := p.Scripts[s.name]; got != s.want {
			fs = append(fs, finding{what: fmt.Sprintf("script %s %q, want %q", s.name, got, s.want), file: pj})
		}
	}
	for _, d := range uiDevDependencies {
		v, ok := p.DevDependencies[d]
		switch {
		case !ok:
			fs = append(fs, finding{what: "devDependency " + d + " missing", file: pj})
		case !exactVersion.MatchString(v):
			fs = append(fs, finding{what: fmt.Sprintf("devDependency %s %q: want an exact version (.npmrc save-exact)",
				d, v), file: pj})
		}
	}
	if ox := e.uiPath(scaffold.Oxlint); !e.exists(ox) {
		fs = append(fs, finding{what: "missing (ship init)", file: ox})
	}
	fs = append(fs, e.noESLint(p)...)
	fs = append(fs, e.tsconfigRef()...)
	fs = append(fs, e.viteConfig()...)
	fs = append(fs, e.testSetup()...)
	return result{findings: fs}
}

// tsconfigNodeRef is tsconfig.json's project reference to the owned tsconfig.node.json. A pattern, not encoding/json:
// tsconfig is JSONC (transmission-ui's carries comments), and Prettier does not format it, so spacing varies.
var tsconfigNodeRef = regexp.MustCompile(`"path"\s*:\s*"\./` + regexp.QuoteMeta(scaffold.TSConfigNode) + `"`)

// tsconfigRef: tsc -b builds vite.config.ts through the project reference to the owned tsconfig.node.json.
func (e *env) tsconfigRef() []finding {
	f := e.uiPath("tsconfig.json")
	b, err := e.read(f)
	switch {
	case err != nil:
		return []finding{{what: err.Error(), file: f}}
	case b == nil:
		return []finding{{what: "missing", file: f}}
	case !tsconfigNodeRef.Match(b):
		return []finding{{what: fmt.Sprintf(`no reference to ./%s ("references": [{ "path": "./%[1]s" }])`,
			scaffold.TSConfigNode), file: f}}
	}
	return nil
}

// viteConfig: vitest typed, globals, the one setup file, one coverage directory, the embed dir as outDir (viteWants).
func (e *env) viteConfig() []finding {
	f := e.uiPath("vite.config.ts")
	b, err := e.read(f)
	switch {
	case err != nil:
		return []finding{{what: err.Error(), file: f}}
	case b == nil:
		return []finding{{what: "missing", file: f}}
	}
	var fs []finding
	for _, w := range e.viteWants() {
		if !bytes.Contains(b, []byte(w.lit)) {
			fs = append(fs, finding{what: fmt.Sprintf("no %s: want %s", w.lit, w.why), file: f})
		}
	}
	return fs
}

// testSetup: setup.ts is the repo's (stubs jsdom lacks go there), its first statement is ship's. A leading comment
// (line or block) is no statement.
func (e *env) testSetup() []finding {
	f := e.uiPath("src/test/setup.ts")
	b, err := e.read(f)
	switch {
	case err != nil:
		return []finding{{what: err.Error(), file: f}}
	case b == nil:
		return []finding{{what: "missing (first statement " + SetupImport + ")", file: f}}
	}
	s := string(b)
	for {
		s = strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(s, "//"):
			_, s, _ = strings.Cut(s, "\n")
			continue
		case strings.HasPrefix(s, "/*"):
			_, s, _ = strings.Cut(s[2:], "*/")
			continue
		}
		break
	}
	if first, _, _ := strings.Cut(s, "\n"); strings.TrimSpace(first) == SetupImport {
		return nil
	}
	return []finding{{what: "first statement is not " + SetupImport, file: f}}
}

// golangci: one lint config, ship's, everywhere.
func (e *env) golangci() result {
	if !e.c.HasGo(e.root) {
		return result{skip: noGo}
	}
	var fs []finding
	for f := range e.listed() {
		if slices.Contains(config.GolangciNames, path.Base(f)) {
			fs = append(fs, finding{what: "own golangci-lint config: ship's is the family's", file: f})
		}
	}
	slices.SortFunc(fs, func(a, b finding) int { return strings.Compare(a.file, b.file) })
	return result{findings: fs}
}

var goLine = regexp.MustCompile(`^go\s+(\S+)`)

// goMod is the parts of go.mod conform reads.
type goMod struct {
	goVersion string
	kit       string // required version of KitModule, "" when not required
}

func (e *env) goMod() (*goMod, error) { return e.goModAt(e.goPath("go.mod")) }

// goModAt reads the go.mod at file, nil when it does not exist.
func (e *env) goModAt(file string) (*goMod, error) {
	b, err := e.read(file)
	if err != nil || b == nil {
		return nil, err
	}
	m := &goMod{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	block := false
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if c := strings.Index(l, "//"); c >= 0 {
			l = strings.TrimSpace(l[:c])
		}
		if g := goLine.FindStringSubmatch(l); g != nil {
			m.goVersion = g[1]
			continue
		}
		f := strings.Fields(l)
		switch {
		case len(f) == 2 && f[0] == "require" && f[1] == "(":
			block = true
			continue
		case block && l == ")":
			block = false
			continue
		case !block && len(f) >= 3 && f[0] == "require":
			f = f[1:]
		case !block:
			continue
		}
		if len(f) >= 2 && f[0] == KitModule {
			m.kit = f[1]
		}
	}
	return m, nil
}

// imageGoMod is the go.mod an image builds: its module's (images module), else go.dir's.
func (e *env) imageGoMod(im config.Image) string {
	if im.Module != "" {
		return path.Join(im.Module, "go.mod")
	}
	return e.goPath("go.mod")
}

// goMajorMinorAt is the go line's major.minor of the go.mod at file, "" without one.
func (e *env) goMajorMinorAt(file string) (string, error) {
	m, err := e.goModAt(file)
	if err != nil || m == nil {
		return "", err
	}
	parts := strings.SplitN(m.goVersion, ".", 3)
	if len(parts) < 2 {
		return "", nil
	}
	return parts[0] + "." + parts[1], nil
}

var fullGo = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// goLineFindings: go x.y.z, x.y at least pins.GoMin.
func goLineFindings(file, v string) []finding {
	if !fullGo.MatchString(v) {
		return []finding{{what: fmt.Sprintf("go %s: want x.y.z", v), file: file}}
	}
	if !atLeast(v, pins.GoMin) {
		return []finding{{what: fmt.Sprintf("go %s: want at least go %s.0 (pins.GoMin)", v, pins.GoMin), file: file}}
	}
	return nil
}

// atLeast compares dotted versions over floor's parts: "1.27.3" is at least "1.27", "1.26.9" is not.
func atLeast(v, floor string) bool {
	vs, ms := strings.Split(v, "."), strings.Split(floor, ".")
	for i, mp := range ms {
		m, _ := strconv.Atoi(mp)
		x := 0
		if i < len(vs) {
			x, _ = strconv.Atoi(vs[i])
		}
		if x != m {
			return x > m
		}
	}
	return true
}

// gomod: every module's go line is a full toolchain version (go mod tidy's own form) at least pins.GoMin. kit's
// version is Dependabot's to move like any dependency's: a kit release never fails a consumer's push.
func (e *env) gomod() result {
	if !e.c.HasGo(e.root) {
		return e.strayGoMods()
	}
	file := e.goPath("go.mod")
	m, err := e.goMod()
	switch {
	case err != nil:
		return result{findings: []finding{{what: err.Error(), file: file}}}
	case m == nil:
		return result{findings: []finding{{what: "missing", file: file}}}
	}
	fs := goLineFindings(file, m.goVersion)
	for _, dir := range e.c.Go.Modules {
		f := path.Join(filepath.ToSlash(dir), "go.mod")
		switch nm, err := e.goModAt(f); {
		case err != nil:
			fs = append(fs, finding{what: err.Error(), file: f})
		case nm == nil:
			fs = append(fs, finding{what: "missing (ship.yaml go.modules)", file: f})
		default:
			fs = append(fs, goLineFindings(f, nm.goVersion)...)
		}
	}
	return result{findings: fs}
}

// noGo is the skip of a Go rule in a repo of UI alone (config.HasGo).
const noGo = "no go"

// strayGoMods: a repo of UI alone has no go.mod the go tool would build (testdata, vendor, _ and . dirs aside): one
// is a Go repo that forgot go:, never gated.
func (e *env) strayGoMods() result {
	var fs []finding
	for f := range e.listed() {
		if path.Base(f) == "go.mod" && inModuleAt(".", f, map[string]bool{}) {
			fs = append(fs, finding{what: "a Go module, but ship.yaml has no go: (go.dir, go.modules)", file: f})
		}
	}
	if len(fs) == 0 {
		return result{skip: noGo}
	}
	slices.SortFunc(fs, func(a, b finding) int { return strings.Compare(a.file, b.file) })
	return result{findings: fs}
}

// kit: a repo with images is a service, and a service runs on kit.
func (e *env) kit() result {
	if len(e.c.Images) == 0 {
		return result{skip: "no images"}
	}
	// A service is Go: the Containerfile canon (go build, golang builder at go.mod's version) has nothing to hold.
	if !e.c.HasGo(e.root) {
		return result{findings: []finding{{what: "no Go: images are built from a Go side (go.mod, ship.yaml go:)",
			file: config.File}}}
	}
	// Each image's own go.mod: a nested module's image (images module) runs on that module's requirements.
	var files []string
	for _, im := range e.c.Images {
		if f := e.imageGoMod(im); !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	var fs []finding
	for _, f := range files {
		m, err := e.goModAt(f)
		if err != nil || m == nil || m.kit != "" {
			continue // a missing or unreadable go.mod is gomod's (go.dir) or the gate's (go.modules)
		}
		fs = append(fs, finding{what: "a service (images) requires " + KitModule, file: f})
	}
	return result{findings: fs}
}

// The hand-rolled code kit replaces. Built from parts: ship's own source must not match its own rule.
var (
	// A probe path as a route: a ServeMux method pattern (blanks or a \t escape after the method, an optional host)
	// or a Handle/HandleFunc argument, quoted or raw. A path named as a URL is no route: kit's own probe,
	// httpx.Healthcheck(httpx.LocalURL(addr, "/healthz")), names one.
	healthRoute = regexp.MustCompile(`(?:["` + "`" + `][A-Z]+(?:[ \t]|\\t)+[^"` + "`" + `/ \t\\]*|Handle(?:Func)?\(\s*["` +
		"`" + `])/(?:api/(?:v1/)?)?` + `(?:healthz?|readyz)["` + "`]")
	// kit's probes registered in the file: a probe route there mounts them (a sub-mux under a prefix). One written
	// by hand beside them on the same mux would panic at startup as a duplicate pattern.
	healthMount = regexp.MustCompile(`\bhttpx\.` + `Health\(`)
	signalWait  = regexp.MustCompile(`signal\.` + `Notify(?:Context)?\(`)
	oidcImport  = regexp.MustCompile(`"github\.com/coreos/` + `go-oidc[/"]`)
)

// handrolled: version stamping, health routes, shutdown signals and OIDC sign-in come from kit, never a copy.
func (e *env) handrolled() result {
	if !e.c.HasGo(e.root) {
		return result{skip: noGo}
	}
	var fs []finding
	var versionDirs []string
	listed := e.listed()
	var files []string
	for f := range listed {
		if strings.HasSuffix(f, ".go") && !strings.HasSuffix(f, "_test.go") && inModuleAt(e.c.Go.Dir, f, listed) {
			files = append(files, f)
		}
	}
	slices.Sort(files)
	for _, f := range files {
		if d := path.Dir(f); (d == "internal/version" || strings.HasSuffix(d, "/internal/version")) &&
			!slices.Contains(versionDirs, d) {
			versionDirs = append(versionDirs, d)
			fs = append(fs, finding{what: "own version package: use " + KitModule + "/version", file: d})
		}
		b, err := e.read(f)
		if err != nil {
			fs = append(fs, finding{what: err.Error(), file: f})
			continue
		}
		if healthRoute.Match(b) && !healthMount.Match(b) {
			fs = append(fs, finding{what: "own health route: use kit's", file: f})
		}
		if signalWait.Match(b) {
			fs = append(fs, finding{what: "own shutdown signal handling: use kit's (run.Context, httpx.Serve)", file: f})
		}
		if oidcImport.Match(b) {
			fs = append(fs, finding{what: "own OIDC: use " + KitModule + "/auth", file: f})
		}
	}
	return result{findings: fs}
}

// inModuleAt: f belongs to the module at dir (repo-relative, slash form), not to one nested below it (kit in ship's
// repo), nor is it a file (_x.go) or in a dir the go tool skips.
func inModuleAt(dir, f string, listed map[string]bool) bool {
	rel := f
	if dir != "." {
		var ok bool
		if rel, ok = strings.CutPrefix(f, dir+"/"); !ok {
			return false
		}
	}
	parts := strings.Split(rel, "/")
	if base := parts[len(parts)-1]; strings.HasPrefix(base, "_") || strings.HasPrefix(base, ".") {
		return false
	}
	for i, d := range parts[:len(parts)-1] {
		if d == "testdata" || d == "vendor" || strings.HasPrefix(d, "_") || strings.HasPrefix(d, ".") {
			return false
		}
		if listed[path.Join(dir, strings.Join(parts[:i+1], "/"), "go.mod")] {
			return false
		}
	}
	return true
}

// agents: AGENTS.md tells every agent the subject style the gate enforces and the hook a fresh clone needs.
func (e *env) agents() result {
	b, err := e.read("AGENTS.md")
	switch {
	case err != nil:
		return result{findings: []finding{{what: err.Error(), file: "AGENTS.md"}}}
	case b == nil:
		return result{findings: []finding{{what: "missing", file: "AGENTS.md"}}}
	}
	var fs []finding
	if !bytes.Contains(b, []byte(AgentsLine)) {
		fs = append(fs, finding{what: "no commit-subject line (README, Adopting ship: `- " + AgentsLine +
			" (…), gated by ship; …`)", file: "AGENTS.md"})
	}
	// ship itself has no hook: its gate is the branch's own ship, run by hand (its AGENTS.md says so).
	if !config.Self(e.root) && !bytes.Contains(b, []byte(HooksLine)) && !bytes.Contains(b, []byte(oldHooksLine)) {
		fs = append(fs, finding{what: "no hooks line (README, Adopting ship: `- " + HooksLine + "`)", file: "AGENTS.md"})
	}
	return result{findings: fs}
}

// Security options written with ':', which dockerd deprecates and warns about on every container create. Lines, not a
// parse: a template (compose.yaml.tmpl) is no YAML.
var (
	yamlComment = regexp.MustCompile(`(^|\s)#.*$`)
	// no-new-privileges is nothing but a security option: found wherever it stands.
	privilegesColon = regexp.MustCompile(`no-new-privileges:[^\s"'\],]+`)
	// apparmor, seccomp and label are common words: only a security_opt entry counts. No blank after the colon, so a
	// mapping key is none; label=type:foo_t starts with label=.
	optColon     = regexp.MustCompile(`^["']?((?:apparmor|seccomp|label):[^\s"'\],]+)`)
	optFlow      = regexp.MustCompile(`security_opt["']?:\s*(?:&\S+\s+)?\[(.*)$`)
	optBlock     = regexp.MustCompile(`^(\s*(?:-\s+)?)["']?security_opt["']?:\s*(?:&\S+)?\s*$`)
	optBlockItem = regexp.MustCompile(`^-\s+(.*)$`)
	// templateAction is any {{…}}; templateControl one that writes no value, so YAML may share its line.
	templateAction  = regexp.MustCompile(`\{\{.*?\}\}`)
	templateControl = regexp.MustCompile(`\{\{-?\s*(?:(?:if|else|end|range|with|define|block)\b|/\*|\$\w*\s*:?=).*?\}\}`)
)

// colonOpts returns the colon-separated security options of compose file b, by line number (from 1).
func colonOpts(b []byte) map[int][]string {
	found := map[int][]string{}
	// column is the open security_opt: block's key column, -1 outside one.
	column := -1
	// flow: a security_opt: [ sequence is open, its ] on a later line.
	flow := false
	for i, l := range strings.Split(string(b), "\n") {
		l = yamlComment.ReplaceAllString(l, "")
		// Blank, comment and template action lines end no block.
		if strings.TrimSpace(templateAction.ReplaceAllString(l, "")) == "" {
			continue
		}
		l = templateControl.ReplaceAllString(l, "")
		t := strings.TrimSpace(l)
		add := func(opts ...string) { found[i+1] = append(found[i+1], opts...) }
		add(privilegesColon.FindAllString(l, -1)...)
		entry := func(s string) {
			if m := optColon.FindStringSubmatch(strings.TrimSpace(s)); m != nil {
				add(m[1])
			}
		}
		elements := func(s string) {
			s, _, closed := strings.Cut(s, "]")
			for _, el := range strings.Split(s, ",") {
				entry(el)
			}
			flow = !closed
		}
		if flow {
			elements(t)
			continue
		}
		if column >= 0 {
			if m := optBlockItem.FindStringSubmatch(t); m != nil && len(l)-len(strings.TrimLeft(l, " ")) >= column {
				entry(m[1])
				continue
			}
			column = -1
			// The sequence may open on the line below its key, as Prettier writes a long one.
			if rest, ok := strings.CutPrefix(t, "["); ok {
				elements(rest)
				continue
			}
		}
		if m := optBlock.FindStringSubmatch(l); m != nil {
			column = len(m[1])
		} else if m := optFlow.FindStringSubmatch(l); m != nil {
			elements(m[1])
		}
	}
	return found
}

// securityOpts: every compose file at any depth, templates and examples too, writes security options with '='.
func (e *env) securityOpts() result {
	var fs []finding
	for _, f := range slices.Sorted(maps.Keys(e.listed())) {
		name, tmpl := strings.CutSuffix(path.Base(f), ".tmpl")
		if !tmpl {
			name = strings.TrimSuffix(name, ".example")
		}
		if !compose.IsFile(name) {
			continue
		}
		b, err := e.read(f)
		if err != nil {
			fs = append(fs, finding{what: err.Error(), file: f})
			continue
		}
		found := colonOpts(b)
		for _, n := range slices.Sorted(maps.Keys(found)) {
			for _, o := range found[n] {
				fs = append(fs, finding{what: fmt.Sprintf("line %d: %s: use = as separator: %s",
					n, o, strings.Replace(o, ":", "=", 1)), file: f})
			}
		}
	}
	return result{findings: fs}
}

// postgres: the test DB image is pinned once. compose:<service> must resolve; a literal image (or version) of a
// repository a root compose service names too is a second pin Dependabot never bumps, drifting from the first.
func (e *env) postgres() result {
	if e.c.Postgres == "" {
		return result{skip: "no postgres"}
	}
	// check starts it for go test alone: in a repo of UI alone it would never start, unsaid.
	if !e.c.HasGo(e.root) {
		return result{findings: []finding{{what: "no Go: postgres is go test's database, drop postgres:",
			file: config.File}}}
	}
	svcs, files, err := compose.Services(e.root, compose.Files(e.listed()))
	if err != nil {
		return result{findings: []finding{{what: err.Error(), file: config.File}}}
	}
	if svc, ok := e.c.PostgresCompose(); ok {
		img, err := compose.Resolve(svc, files, svcs)
		if err != nil {
			return result{findings: []finding{{what: err.Error(), file: config.File}}}
		}
		return result{note: img}
	}
	want := compose.Repository(e.c.PostgresImage())
	var fs []finding
	seen := map[string]bool{}
	for _, s := range svcs {
		if lit := s.Literal(); !seen[s.Name] && lit != "" && compose.Repository(lit) == want {
			seen[s.Name] = true
			fs = append(fs, finding{what: fmt.Sprintf("duplicates compose service %s's image, use compose:%s",
				s.Name, s.Name), file: config.File})
		}
	}
	return result{findings: fs}
}
