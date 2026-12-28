// Package scaffold renders the files ship owns in a consumer repo (workflow callers, dependabot, the UI's ESLint
// config, tsconfig.node.json and .npmrc, the ship blocks of .dockerignore, .gitignore and the Makefile) from ship.yaml
// and the repo's facts. Owned means byte-equal to the rendered template: a copied file that drifts is caught on the
// next push, never in an audit.
package scaffold

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/pins"
)

// DependabotOnly is the private repo's CI condition: Dependabot PRs only (Actions minutes are billed, own pushes are
// gated by the hook).
const DependabotOnly = "github.event_name != 'pull_request' || github.event.pull_request.user.login == 'dependabot[bot]'"

// dependabotSalt prefixes the repo name before hashing it to its weekly run's weekday and hour. The spread is an early
// warning: a shared failure (bad bump, new pin's lint finding, ship regression) turns one repo red, not all at once.
// Hash function, salt and hour window are frozen: any change moves every repo's run. The salt is measured: the
// smallest value that spread the repos that had a ship.yaml 3-4 per day; unsalted they fell 5/7/1/4/3/5/1. Lower case
// because GitHub names are case-insensitive and the origin URL may be spelled differently per clone.
const dependabotSalt = "1350/"

func dependabotHash(repo string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(dependabotSalt + strings.ToLower(repo)))
	return h.Sum32()
}

func dependabotDay(repo string) string {
	return config.Weekdays[dependabotHash(repo)%7]
}

// dependabotTime is the hour of the weekly run, 07:00-18:00 Europe/Zurich: one shared time had a day's 3-4 repos open
// the same bumps in the same minute. /7 drops the bits the weekday took, so the hour does not follow the day.
func dependabotTime(repo string) string {
	return fmt.Sprintf("%02d:00", 7+dependabotHash(repo)/7%12)
}

// Begin and End mark the block ship owns inside a file the repo otherwise keeps (Makefile, .dockerignore, .gitignore).
const (
	Begin = "# ship:begin"
	End   = "# ship:end"
)

// Owned file paths, repo-relative.
const (
	CI         = ".github/workflows/ci.yaml"
	Release    = ".github/workflows/release.yaml"
	Vuln       = ".github/workflows/vuln.yaml"
	Cleanup    = ".github/workflows/cleanup-images.yaml"
	Dependabot = ".github/dependabot.yaml"
	Ignore     = ".dockerignore"
	GitIgnore  = ".gitignore"
	Makefile   = "Makefile"
	// In the UI's directory.
	ESLint       = "eslint.config.js"
	TSConfigNode = "tsconfig.node.json"
	NPMRC        = ".npmrc"
)

//go:embed templates
var templates embed.FS

// Facts is what the templates need beyond ship.yaml, found in the repo or asked of GitHub.
type Facts struct {
	// Repo is the GitHub repository name (origin), the image packages' base name.
	Repo string
	// Visibility is public or private.
	Visibility string
	// DockerDirs are the repo-absolute directories of the images' Containerfiles that exist.
	DockerDirs []string
	// Compose: a compose file at the root names an image by a version tag (a pinned third-party image), which only
	// Dependabot's docker-compose ecosystem bumps.
	Compose bool
	// NodeVersion is the Node major the CI caller sets up for a UI: the Containerfile's node builder's, so CI and
	// the image build alike; pins.NodeMin when there is none.
	NodeVersion string
}

// File is one owned file: what is on disk, what ship wants there, or why it cannot be rendered.
type File struct {
	Path string
	Have []byte
	// Exists is false for a missing file (Have is nil).
	Exists bool
	Want   []byte
	// Manual is set when ship cannot write the file itself (Want is then unset).
	Manual string
}

// Differs reports whether the file needs ship init (or a hand fix).
func (f File) Differs() bool { return f.Manual != "" || !bytes.Equal(f.Have, f.Want) }

type data struct {
	Private, UI, Images, GoDirSet, UIDirSet    bool
	Compose                                    bool
	Branches, GoDir, GoDirAbs, UIDir, UIDirAbs string
	DependabotOnly, NodeVersion, Packages      string
	TypescriptCap                              string
	// AssetsUI: the release needs Node, it builds the UI itself only for an asset (an image's Containerfile does its own).
	AssetsUI bool
	// Go: the repo has a Go side (config.HasGo). UIIgnore starts a .gitignore line below ui.dir: "ui/", "/" at the
	// root (git ignores a ./ pattern).
	Go       bool
	UIIgnore string
	// Embed is ui.embed; Coverage the directory ui.test writes lcov into. Both repo-relative, "" without a UI.
	Embed, Coverage       string
	DockerDirs, GoModules []string
	// Ignore is ship.yaml's dependabot.ignore by ecosystem.
	Ignore map[string][]config.Ignore
	// ReleaseOnBump is ship.yaml's dependabot.release; GoMod and GoSum are go.dir's, repo-relative, the files it
	// looks for in Dependabot's commits since the last release (TagPrefix).
	ReleaseOnBump           bool
	GoMod, GoSum, TagPrefix string
	// DependabotDay is the weekday of the weekly Dependabot run: ship.yaml's dependabot.day, else hashed from the repo.
	DependabotDay string
	// DependabotTime is its hour, hashed with the day; 07:00 when dependabot.day is set, so the file does not
	// depend on the clone's origin.
	DependabotTime string
}

// Files renders every file ship owns in root. A file whose facts are missing (no origin, no visibility) carries
// Manual instead of Want.
func Files(root string, c *config.Config, f Facts) ([]File, error) {
	d := data{
		Private: f.Visibility == "private", Images: len(c.Images) > 0, UI: c.UI != nil,
		Branches: "[" + c.Base + "]", GoDir: c.Go.Dir, GoDirSet: c.Go.Dir != ".",
		GoDirAbs: abs(c.Go.Dir), DependabotOnly: DependabotOnly, NodeVersion: f.NodeVersion, DockerDirs: f.DockerDirs,
		Compose: f.Compose, Ignore: map[string][]config.Ignore{}, TypescriptCap: pins.TypescriptCap,
		Go: c.HasGo(root), GoMod: path.Join(c.Go.Dir, "go.mod"), GoSum: path.Join(c.Go.Dir, "go.sum"),
		TagPrefix: c.TagPrefix, AssetsUI: len(c.Assets) > 0 && c.UI != nil,
	}
	var err error
	if d.ReleaseOnBump, err = c.ReleaseOnBump(root, f.Visibility); err != nil {
		return nil, err
	}
	// An ignore under an ecosystem dependabot.yaml has no entry for would be written nowhere, init and conform green.
	rendered := map[string]bool{"gomod": d.Go, "github-actions": true, "npm": d.UI, "docker": len(f.DockerDirs) > 0,
		"docker-compose": f.Compose}
	for _, ig := range c.Dependabot.Ignore {
		if !rendered[ig.Ecosystem] {
			return nil, fmt.Errorf("%s: dependabot.ignore: %s %s, but dependabot.yaml has no %s entry", config.File,
				ig.Ecosystem, ig.Dependency, ig.Ecosystem)
		}
		d.Ignore[ig.Ecosystem] = append(d.Ignore[ig.Ecosystem], ig)
	}
	for _, m := range c.Go.Modules {
		d.GoModules = append(d.GoModules, abs(m))
	}
	if d.NodeVersion == "" {
		d.NodeVersion = pins.NodeMin
	}
	if c.UI != nil {
		d.UIDir, d.UIDirAbs, d.UIDirSet = c.UI.Dir, abs(c.UI.Dir), c.UI.Dir != "ui"
		d.Embed, d.Coverage = c.UI.Embed, c.UI.LcovDir()
		d.UIIgnore = c.UI.Dir + "/"
		if c.UI.Dir == "." {
			d.UIIgnore = "/"
		}
	}
	var files []File
	add := func(p, tmpl, manual string, block func(have []byte, block string) ([]byte, string)) error {
		fl := File{Path: p}
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p))) //nolint:gosec // the repo's own files
		switch {
		case err == nil:
			fl.Have, fl.Exists = b, true
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		if manual != "" {
			fl.Manual = manual
			files = append(files, fl)
			return nil
		}
		want, err := render(tmpl, d)
		if err != nil {
			return err
		}
		if block != nil {
			fl.Want, fl.Manual = block(fl.Have, want)
		} else {
			fl.Want = []byte(want)
		}
		files = append(files, fl)
		return nil
	}
	visibility := ""
	if f.Visibility == "" {
		visibility = "repo visibility unknown (set ship.yaml visibility: or fix the lookup), ci.yaml and vuln.yaml " +
			"cannot be rendered"
	}
	if err := add(CI, "ci.yaml", visibility, nil); err != nil {
		return nil, err
	}
	if err := add(Release, "release.yaml", "", nil); err != nil {
		return nil, err
	}
	// govulncheck's scan: nothing to scan without Go.
	if d.Go {
		if err := add(Vuln, "vuln.yaml", visibility, nil); err != nil {
			return nil, err
		}
	}
	if d.Images {
		pkgs := ""
		if f.Repo == "" {
			pkgs = "no GitHub origin remote: the image package names are unknown"
		}
		d.Packages = packages(f.Repo, c.Images)
		if err := add(Cleanup, "cleanup-images.yaml", pkgs, nil); err != nil {
			return nil, err
		}
	}
	d.DependabotDay, d.DependabotTime = c.Dependabot.Day, "07:00"
	dependabotManual := ""
	if d.DependabotDay == "" {
		if f.Repo != "" {
			d.DependabotDay, d.DependabotTime = dependabotDay(f.Repo), dependabotTime(f.Repo)
		} else {
			dependabotManual = "no GitHub origin remote: the Dependabot day is unknown (set ship.yaml dependabot.day)"
		}
	}
	if err := add(Dependabot, "dependabot.yaml", dependabotManual, nil); err != nil {
		return nil, err
	}
	if d.Images {
		if err := add(Ignore, "dockerignore", "", prepend); err != nil {
			return nil, err
		}
	}
	if d.UI {
		for _, t := range []struct{ name, tmpl string }{{ESLint, "eslint.config.js"},
			{TSConfigNode, "tsconfig.node.json"}, {NPMRC, "npmrc"}} {
			if err := add(path.Join(d.UIDir, t.name), t.tmpl, "", nil); err != nil {
				return nil, err
			}
		}
		// What the gate and the UI build write into the tree, the block last: the repo's own lines stay above. One
		// of them ignoring the embed dir or a dir above it would make the block's !<embed>/.gitkeep dead (git re-includes
		// nothing below an excluded directory): by hand, as a Makefile target outside the block is.
		if err := add(GitIgnore, "gitignore", "", func(have []byte, block string) ([]byte, string) {
			if l := ignoresDir(have, d.Embed); l != "" {
				return nil, fmt.Sprintf(".gitignore ignores the embed dir or a dir above it (%q): git re-includes no "+
					".gitkeep below it; drop or narrow the line, the %s/* of the %s/%s block ignores the build", l,
					d.Embed, Begin, End)
			}
			return appendPlain(have, block)
		}); err != nil {
			return nil, err
		}
	}
	// A library without a Makefile needs none; an app (images or a UI) gets the gate's targets.
	if _, err := os.Stat(filepath.Join(root, Makefile)); err == nil || d.Images || d.UI {
		if err := add(Makefile, "Makefile", "", appendBlock); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func abs(dir string) string { return path.Join("/", filepath.ToSlash(dir)) }

// packages is the cleanup caller's JSON list: ghcr.io/<owner>/<repo><suffix>, as ship release names the images
// (lower case: ghcr refuses upper case).
func packages(repo string, images []config.Image) string {
	var names []string
	for _, im := range images {
		if n := strings.ToLower(repo) + im.Suffix; !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	b, _ := json.Marshal(names) // a []string always marshals
	return strings.ReplaceAll(string(b), `","`, `", "`)
}

// headArg is the "head" template's argument: the weekly run's weekday and hour, and whether the entry skips the
// cooldown.
type headArg struct {
	Day, Time string
	Own       bool
}

// funcs: quote writes a YAML double-quoted scalar (Go's quoting is a subset of YAML's for single-line strings),
// quoteList a flow sequence of them.
var funcs = template.FuncMap{
	"head":  func(day, time string, own bool) headArg { return headArg{Day: day, Time: time, Own: own} },
	"quote": strconv.Quote,
	"quoteList": func(ss []string) string {
		q := make([]string, len(ss))
		for i, s := range ss {
			q[i] = strconv.Quote(s)
		}
		return "[" + strings.Join(q, ", ") + "]"
	},
}

func render(name string, d data) (string, error) {
	t, err := template.New(name).Delims("[[", "]]").Funcs(funcs).ParseFS(templates, "templates/"+name)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, d); err != nil {
		return "", err
	}
	return b.String(), nil
}

// blockRange finds the owned block: the begin marker's line through the end marker's line, end included.
func blockRange(have []byte) (start, end int, ok bool) {
	s := string(have)
	i := lineStart(s, Begin)
	if i < 0 {
		return 0, 0, false
	}
	j := lineStart(s[i:], End)
	if j < 0 {
		return 0, 0, false
	}
	j += i
	k := strings.IndexByte(s[j:], '\n')
	if k < 0 {
		return i, len(s), true
	}
	return i, j + k + 1, true
}

// outsideBlock is have without its owned block: the repo's own lines.
func outsideBlock(have []byte) string {
	s := string(have)
	if i, j, ok := blockRange(have); ok {
		s = s[:i] + s[j:]
	}
	return s
}

// lineStart is the offset of the first line of s starting with prefix, -1 without one.
func lineStart(s, prefix string) int { return strings.Index("\n"+s, "\n"+prefix) }

// replaceBlock is have with its owned block replaced, or why ship cannot (Manual); neither when have has no block. A
// marker without its other half, or a second begin before the end, leaves open where the block stops: replaced or
// added to, the repo's own lines would sooner or later count as the block's and go.
func replaceBlock(have []byte, block string) (want []byte, manual string) {
	s := string(have)
	i, j, ok := blockRange(have)
	if !ok && lineStart(s, Begin) < 0 && lineStart(s, End) < 0 {
		return nil, ""
	}
	if !ok || lineStart(s[i+len(Begin):j], Begin) >= 0 {
		return nil, fmt.Sprintf("unpaired %s/%s marker: where the block ends is unknown; delete the marker and what is "+
			"left of the block, then ship init", Begin, End)
	}
	return slices.Concat(have[:i], []byte(block), have[j:]), ""
}

// prepend puts the block first: a .dockerignore allowlist (`*`) must come before the repo's own lines, later
// lines win.
func prepend(have []byte, block string) ([]byte, string) {
	if b, manual := replaceBlock(have, block); b != nil || manual != "" {
		return b, manual
	}
	if len(have) == 0 {
		return []byte(block), ""
	}
	return slices.Concat([]byte(block+"\n"), have), ""
}

// appendBlock adds the block last, so the Makefile's default goal stays the repo's. Targets of the same name
// outside the block, one already there or not, would override each other: those are resolved by hand.
func appendBlock(have []byte, block string) ([]byte, string) {
	if _, manual := replaceBlock(have, block); manual != "" {
		return nil, manual
	}
	if t := ownTarget(have); t != "" {
		return nil, fmt.Sprintf("Makefile has its own %s outside the %s/%s block: rename or remove it, the block "+
			"brings ship's", t, Begin, End)
	}
	return appendPlain(have, block)
}

// ownTarget is the first name of the block's the repo's own lines define, "" for none. Beside a block already there
// only what overrides the block's target counts: make merges a line of prerequisites alone (check: generate) into it,
// and its SHIP_CMD ?= is made to be set.
func ownTarget(have []byte) string {
	_, _, hasBlock := blockRange(have)
	lines := strings.Split(strings.ReplaceAll(outsideBlock(have), "\\\n", " "), "\n")
	for i, l := range lines {
		if !hasBlock && strings.HasPrefix(l, "SHIP_CMD") {
			return "SHIP_CMD"
		}
		for _, t := range []string{"check", "hooks", "lint"} {
			rest, ok := strings.CutPrefix(l, t+":")
			if ok && (!hasBlock || strings.HasPrefix(rest, ":") || hasRecipe(rest, lines[i+1:])) {
				return t
			}
		}
	}
	return ""
}

// hasRecipe: a rule has one behind a ; or on the next line that is neither blank nor a comment. rest is what follows
// the target's colon, below the lines after it.
func hasRecipe(rest string, below []string) bool {
	rest, _, _ = strings.Cut(rest, "#")
	if strings.Contains(rest, ";") {
		return true
	}
	for _, l := range below {
		if t := strings.TrimSpace(l); strings.HasPrefix(l, "\t") && t != "" {
			return true
		} else if t != "" && !strings.HasPrefix(t, "#") {
			return false
		}
	}
	return false
}

// appendPlain adds the block last, the repo's lines above it: in a .gitignore later lines win, so the block's
// patterns stand over an earlier line naming the same paths. A line excluding a whole directory is the one thing
// no later line undoes (Files refuses it for the embed dir).
func appendPlain(have []byte, block string) ([]byte, string) {
	if b, manual := replaceBlock(have, block); b != nil || manual != "" {
		return b, manual
	}
	if len(have) == 0 {
		return []byte(block), ""
	}
	if !bytes.HasSuffix(have, []byte("\n")) {
		have = append(have, '\n')
	}
	return slices.Concat(have, []byte("\n"+block)), ""
}

// ignoresDir is the line of have, outside the owned block, that ignores dir itself or a dir above it; "" when none or
// dir is empty. Anchored (a slash at the start or inside: /dir, backend/web/, /backend/) it names dir or an ancestor
// from the root; unanchored (dist, dist/, **/dist, **/web/dist) a path git matches at any depth, so the tail of dir
// or of an ancestor. dir/* and the like are patterns below the dir: git re-includes under those. Literal names only,
// no other globs. The last line naming a directory decides for it, a ! line re-includes it (never a dir below one still
// ignored).
func ignoresDir(have []byte, dir string) string {
	if dir == "" {
		return ""
	}
	// dirs is dir and every dir above it: backend, backend/web, backend/web/dist.
	var dirs []string
	for i, c := range dir {
		if c == '/' {
			dirs = append(dirs, dir[:i])
		}
	}
	dirs = append(dirs, dir)
	by := make([]string, len(dirs)) // the line ignoring each dir, "" for none
	for _, l := range strings.Split(outsideBlock(have), "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		p, negated := strings.CutPrefix(t, "!")
		p = strings.TrimSuffix(p, "/")
		q, deep := strings.CutPrefix(p, "**/")
		if !deep && !strings.Contains(p, "/") {
			q, deep = p, true
		}
		for i, d := range dirs {
			switch {
			case deep && d != q && !strings.HasSuffix(d, "/"+q), !deep && d != strings.TrimPrefix(p, "/"):
			case negated:
				by[i] = ""
			default:
				by[i] = t
			}
		}
	}
	return cmp.Or(by...)
}

// Write writes every file that differs and ship can render; it returns the paths written.
func Write(root string, files []File) ([]string, error) {
	var wrote []string
	for _, f := range files {
		if f.Manual != "" || !f.Differs() {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return wrote, err
		}
		if err := os.WriteFile(p, f.Want, 0o644); err != nil { //nolint:gosec // repo files, not secrets
			return wrote, err
		}
		wrote = append(wrote, f.Path)
	}
	return wrote, nil
}

// PrintDiff writes a diff of every differing file to w and reports whether any differs.
func PrintDiff(w io.Writer, files []File) bool {
	differs := false
	for _, f := range files {
		if !f.Differs() {
			continue
		}
		differs = true
		if f.Manual != "" {
			_, _ = fmt.Fprintf(w, "%s: %s\n", f.Path, f.Manual)
			continue
		}
		_, _ = io.WriteString(w, Diff(f.Path, f.Have, f.Want, f.Exists))
	}
	return differs
}
