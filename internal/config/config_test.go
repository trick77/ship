package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/pins"
)

func TestParse_whenEmpty_thenFamilyDefaults(t *testing.T) {
	c, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Base != "master" || c.Lint != pins.Golangci || c.Patch != 75 || c.Go.Dir != "." || c.Go.Floor != 75 {
		t.Fatalf("defaults: %+v", c)
	}
	if !c.Go.RaceOn() || len(c.Go.Exclude) != 1 || c.Go.Exclude[0] != "cmd/" || c.Go.CoverpkgArg() != "./..." || c.UI != nil {
		t.Fatalf("go defaults: %+v", c.Go)
	}
}

// An empty or null coverpkg is no -coverpkg, unset the default, the narrow one stays as written.
func TestParse_whenCoverpkgSet_thenItWins(t *testing.T) {
	for in, want := range map[string]string{
		"go:\n  coverpkg: \"\"\n":           "",
		"go:\n  coverpkg:\n":                "",
		"go:\n  coverpkg: ~\n":              "",
		"go:\n  coverpkg: null\n":           "",
		"go:\n  dir: .\n":                   "./...",
		"go:\n  coverpkg: ./internal/...\n": "./internal/...",
	} {
		c, err := Parse([]byte(in))
		if err != nil || c.Go.CoverpkgArg() != want {
			t.Errorf("%q: %q %v", in, c.Go.CoverpkgArg(), err)
		}
	}
}

func TestParse_whenUIAndImages_thenTheirDefaults(t *testing.T) {
	c, err := Parse([]byte("ui: {}\nimages:\n  - suffix: -dashboard\n    target: dashboard\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.UI.Dir != "ui" || c.UI.Floor != 75 || c.UI.Lcov != filepath.Join("coverage", "ui", "lcov.info") ||
		!strings.Contains(c.UI.Build, "npm ci") || c.UI.Lint != "npm run lint" || c.UI.Embed != "" || !strings.Contains(c.UI.Test, "--coverage.reporter=lcov") ||
		!strings.Contains(c.UI.Test, " -- ") || !strings.HasSuffix(c.UI.Test, " --bail=10") {
		t.Fatalf("ui: %+v", c.UI)
	}
	im := c.Images[0]
	if im.Containerfile != "Containerfile" || im.Context != "." || im.Platforms[0] != "linux/amd64" || im.Target != "dashboard" {
		t.Fatalf("image: %+v", im)
	}
}

// accept is ship.yaml with one image accepting entries, a comma-separated list of flow mappings.
func accept(entries string) string {
	return "images:\n  - accept: [" + entries + "]\n"
}

func TestParse_whenImageAccepts_thenListedInOrder(t *testing.T) {
	c, err := Parse([]byte("images:\n  - {}\n  - suffix: -agent\n    accept:\n      - id: CVE-2026-1234\n        why: not called\n" +
		"      - id: GHSA-2c8m-v9jq-xr4p\n        why: no fix released\n" +
		"      - id: CVE-2026-1234\n        path: usr/local/bin/x\n        why: \"another binary: same\"\n" +
		"      - id: CVE-2026-1234\n        path: usr/local/bin/y\n        why: and another\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Accept{{ID: "CVE-2026-1234", Why: "not called"}, {ID: "GHSA-2c8m-v9jq-xr4p", Why: "no fix released"},
		{ID: "CVE-2026-1234", Path: "usr/local/bin/x", Why: "another binary: same"},
		{ID: "CVE-2026-1234", Path: "usr/local/bin/y", Why: "and another"}}
	if len(c.Images[0].Accept) != 0 || !slices.Equal(c.Images[1].Accept, want) {
		t.Fatalf("accept: %+v", c.Images)
	}
}

func TestParse_whenImageNamesModule_thenCleanedAndSplit(t *testing.T) {
	c, err := Parse([]byte("go:\n  modules: [kit, agent]\nimages:\n  - {}\n  - { suffix: -agent, module: ./agent/ }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Images[1].Module != "agent" {
		t.Fatalf("module: %q", c.Images[1].Module)
	}
	root, agent, kit := c.ImagesOf(""), c.ImagesOf("agent"), c.ImagesOf("kit")
	if len(root) != 1 || root[0].Suffix != "" || len(agent) != 1 || agent[0].Suffix != "-agent" || len(kit) != 0 {
		t.Fatalf("root %+v, agent %+v, kit %+v", root, agent, kit)
	}
	// A module release -dir never runs would leave its image unbuilt.
	for _, in := range []string{"go:\n  modules: [kit]\nimages:\n  - { module: agent }\n", "images:\n  - { module: . }\n",
		"images:\n  - { module: ../x }\n"} {
		if _, err := Parse([]byte(in)); err == nil || !strings.Contains(err.Error(), "module") {
			t.Errorf("%q: %v", in, err)
		}
	}
}

// vendored is ship.yaml with one image listing vendored entries, as accept does.
func vendored(entries string) string {
	return "images:\n  - vendored: [" + entries + "]\n"
}

func TestParse_whenImageVendors_thenListed(t *testing.T) {
	c, err := Parse([]byte(vendored("{ path: usr/local/bin/x, why: copied }, { path: y, why: too }")))
	if err != nil {
		t.Fatal(err)
	}
	want := []Vendored{{Path: "usr/local/bin/x", Why: "copied"}, {Path: "y", Why: "too"}}
	if !slices.Equal(c.Images[0].Vendored, want) {
		t.Fatalf("vendored: %+v", c.Images[0].Vendored)
	}
}

// A bad entry must fail, never skip more of the image than one file.
func TestParse_whenVendoredInvalid_thenErrorNamesEntry(t *testing.T) {
	for in, want := range map[string]string{
		"{ path: usr/bin/x }":                            "needs path and why",
		"{ path: usr/bin/x, why: \" \" }":                "needs path and why",
		"{ why: x }":                                     "needs path and why",
		"{ path: /usr/bin/x, why: x }":                   "want one file",
		"{ path: usr/../x, why: x }":                     "want one file",
		"{ path: usr/bin/, why: x }":                     "want one file", // a directory
		"{ path: ., why: x }":                            "want one file",
		"{ path: \"**\", why: x }":                       "want one file", // trivy reads globs
		"{ path: \"usr/bin/x,agent\", why: x }":          "want one file", // trivy splits at commas
		"{ path: x, why: \"::error::forged\" }":          "one plain line",
		"{ path: x, why: \"a\\nb\" }":                    "one plain line",
		"{ path: x, why: a }, { path: x, why: b }":       "listed twice",
		"{ id: CVE-2026-1234, path: x, why: a finding }": "field id not found",
	} {
		if _, err := Parse([]byte(vendored(in))); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", in, err, want)
		}
	}
}

func TestParse_whenAcceptIDInvalid_thenErrorNamesTheForms(t *testing.T) {
	_, err := Parse([]byte(accept("{ id: GO-2026-1234, why: x }")))
	if err == nil || !strings.Contains(err.Error(), "CVE-YYYY-NNNN or GHSA-xxxx-xxxx-xxxx") {
		t.Fatalf("err = %v", err)
	}
	_, err = Parse([]byte(accept("{ id: CVE-2026-1234, why: \"a\\nb\" }")))
	if err == nil || !strings.Contains(err.Error(), "images[0].accept[0]: why must be one plain line") {
		t.Fatalf("err = %v", err)
	}
}

// A suffix lands in an image ref and a single-quoted YAML list: a ghcr name's characters only, each once.
func TestParse_whenImageSuffix_thenRefCharsOnceEach(t *testing.T) {
	for _, s := range []string{`""`, "-agent", "-ui", "-dashboard", "tools", "-a.b_c-d", "-v2"} {
		if _, err := Parse([]byte("images:\n  - { suffix: " + s + " }\n")); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{"-Agent", `"-a'b"`, "--x", "-x-", `"-"`, `"-a b"`, "/x", "-a:1", "-a..b"} {
		_, err := Parse([]byte("images:\n  - { suffix: " + s + " }\n"))
		if err == nil || !strings.Contains(err.Error(), "images[0]: suffix") {
			t.Errorf("%s: err = %v", s, err)
		}
	}
	for _, s := range []string{"images:\n  - {}\n  - {}\n", "images:\n  - { suffix: -ui }\n  - { suffix: -ui }\n"} {
		if _, err := Parse([]byte(s)); err == nil || !strings.Contains(err.Error(), "images[1]: suffix") ||
			!strings.Contains(err.Error(), "listed twice") {
			t.Errorf("%q: err = %v", s, err)
		}
	}
}

func TestParse_whenRaceOff_thenOff(t *testing.T) {
	c, err := Parse([]byte("go:\n  race: false\n  exclude: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Go.RaceOn() || len(c.Go.Exclude) != 0 {
		t.Fatalf("%+v", c.Go)
	}
}

func TestParse_whenExplicitZero_thenZeroNotDefault(t *testing.T) {
	c, err := Parse([]byte("patch: 0\ngo:\n  floor: 0\nui:\n  floor: 0\n  dir: web\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Patch != 0 || c.Go.Floor != 0 || c.UI.Floor != 0 {
		t.Fatalf("explicit 0 replaced: patch %v go %v ui %v", c.Patch, c.Go.Floor, c.UI.Floor)
	}
	if c.Go.Dir != "." || c.UI.Build == "" || c.UI.Lcov != filepath.Join("coverage", "ui", "lcov.info") {
		t.Fatalf("defaults beside the zeros lost: %+v %+v", c.Go, c.UI)
	}
}

func TestParse_whenBareUIKey_thenUIWithDefaults(t *testing.T) {
	for _, in := range []string{"ui:\n", "ui: ~\n", "ui: {}\n"} {
		c, err := Parse([]byte(in))
		if err != nil || c.UI == nil || c.UI.Dir != "ui" || c.UI.Floor != 75 || c.UI.Lcov == "" {
			t.Errorf("%q: %+v %v", in, c, err)
		}
	}
}

func TestParse_whenUnknownKeyOrBadValue_thenError(t *testing.T) {
	for _, in := range []string{
		"pach: 80\n",            // typo must not silently drop a gate
		"patch: 101\n",          // out of range
		"go:\n  floor: -1\n",    // out of range
		"ui:\n  floor: 200\n",   // out of range
		"steps:\n  - name: x\n", // no run
		"go: [1, 2]\n",          // wrong type
		"ui:\n  flor: 80\n",     // typo inside the ui block
		"ui: [\n",               // malformed
		"shell: [/etc/x.sh]\n",  // outside the repo
		"shell: [../x.sh]\n",    // outside the repo
		"postgres: latest\n",
		"postgres: 17-alpine\n",
		"postgres: timescale/timescaledb\n", // untagged: :latest, a moving target
		"postgres: \"compose:\"\n",
		"postgres: \"compose:${DB}\"\n",
		"postgres: \"compose:a b\"\n",
		"ui:\n  embed: .\n",
		"ui:\n  embed: ../x\n",
		"ui:\n  lcov: lcov.info\n",      // .gitignore's line would be ./, which matches nothing
		"ui:\n  lcov: ../x/lcov.info\n", // outside the repo, and check removes it
		"ui:\n  lcov: /x/lcov.info\n",
		"shell: [\".\"]\n", // the root itself
		"go:\n  modules: [../x]\n",
		"go:\n  modules: [kit/../../x]\n",
		"go:\n  modules: [/kit]\n",
		"go:\n  dir: /backend\n",
		"go:\n  dir: ../backend\n",
		"go:\n  dir: backend/../..\n",
		"go:\n  modules: [.]\n",                                                // go.dir itself
		"go:\n  dir: backend\n  modules: [backend/]\n",                         // go.dir itself
		"go:\n  modules: [kit, ./kit]\n",                                       // twice
		"patch: .nan\n",                                                        // passes every comparison: no gate
		"go:\n  floor: .nan\n",                                                 // no gate
		"ui:\n  floor: .nan\n",                                                 // no gate
		"go:\n  testflags: [-timeout]\n",                                       // no value
		"go:\n  testflags: [--timeout=]\n",                                     // empty value
		"go:\n  testflags: [-p, -short]\n",                                     // -p would take -short as its value
		"go:\n  testflags: [-race=false]\n",                                    // ship sets it
		"go:\n  testflags: [--coverprofile=x]\n",                               // ship sets it
		"go:\n  testflags: [-c]\n",                                             // a binary, no tests run
		"go:\n  testflags: [-args]\n",                                          // the rest goes to the test binary
		"go:\n  testflags: [./pkg]\n",                                          // not a flag: a package, cuts the list
		"go:\n  testflags: [-test.coverprofile=x]\n",                           // test. alias of a flag ship sets
		"go:\n  testflags: [-test.timeout=1m]\n",                               // test. aliases are refused, even of an allowed one
		"go:\n  testflags: [-list=.]\n",                                        // lists tests, runs none
		"go:\n  testflags: [-run=X]\n",                                         // narrows which tests run
		"go:\n  testflags: [-tags=foo]\n",                                      // a tag go test alone gets: the repo gated half tagged
		"go:\n  testflags: [\"--\"]\n",                                         // ends the flags: the rest is no flag at all
		"go:\n  testflags: [\"-\"]\n",                                          // no name
		"go:\n  testflags: [-timeout, 20m]\n",                                  // value not attached with =
		accept("{ id: CVE-2026-1234 }"),                                        // no why
		accept("{ id: CVE-2026-1234, why: \" \" }"),                            // blank why
		accept("{ why: x }"),                                                   // no id
		accept("{ id: CVE 2026-1234, why: x }"),                                // not a vulnerability id
		accept("{ id: \"-CVE-2026-1234\", why: x }"),                           // not a vulnerability id
		accept("{ id: cve-2026-1234, why: x }"),                                // trivy reports upper case
		accept("{ id: CVE-2026-123, why: x }"),                                 // too few digits
		accept("{ id: GO-2026-1234, why: x }"),                                 // trivy reports the CVE or GHSA
		accept("{ id: GHSA-abcd-efgh-ijkl, why: x }"),                          // outside GHSA's alphabet
		accept("{ id: GHSA-2c8m-v9jq, why: x }"),                               // too short
		accept("{ id: CVE-2026-1234, path: /usr/bin/x, why: x }"),              // trivy's targets have no leading slash
		accept("{ id: CVE-2026-1234, path: usr/bin/a b, why: x }"),             // whitespace
		accept("{ id: CVE-2026-1234, path: usr/../etc, why: x }"),              // ..
		accept("{ id: CVE-2026-1234, why: \"line one\\nline two\" }"),          // multi-line why
		accept("{ id: CVE-2026-1234, why: \"tab\\there\" }"),                   // control character
		accept("{ id: CVE-2026-1234, why: \"::error::forged\" }"),              // workflow command
		accept("{ id: CVE-2026-1234, why: \"  ::warning::x\" }"),               // workflow command after trimming
		accept("{ id: CVE-2026-1234, why: x }, { id: CVE-2026-1234, why: y }"), // twice
		accept("{ id: CVE-2026-1234, path: a, why: x }, { id: CVE-2026-1234, path: a, why: y }"), // twice, same path
		accept("{ id: CVE-2026-1234, why: x, until: 2027 }"),                                     // unknown key
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%q: no error", in)
		}
	}
}

func TestLoad_whenMissing_thenError(t *testing.T) {
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), File) {
		t.Fatalf("err = %v", err)
	}
}

func TestLoad_whenPresent_thenParsed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, File), []byte("patch: 80\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil || c.Patch != 80 {
		t.Fatalf("c=%+v err=%v", c, err)
	}
}

func TestParse_whenUILintEmpty_thenNone(t *testing.T) {
	c, err := Parse([]byte("ui:\n  lint: \"\"\n  embed: backend/web/dist\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.UI.Lint != "" || c.UI.Embed != "backend/web/dist" {
		t.Fatalf("ui: %+v", c.UI)
	}
}

func TestParse_whenModules_thenListed(t *testing.T) {
	c, err := Parse([]byte("go:\n  modules: [kit, kit/auth]\n"))
	if err != nil || len(c.Go.Modules) != 2 || c.Go.Modules[1] != "kit/auth" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestParse_whenTestFlags_thenListed(t *testing.T) {
	c, err := Parse([]byte("go:\n  testflags: [\"-gcflags=example.com/x/...=-race=false\", -timeout=20m, --short, -p=2]\n"))
	want := []string{"-gcflags=example.com/x/...=-race=false", "-timeout=20m", "--short", "-p=2"}
	if err != nil || !slices.Equal(c.Go.TestFlags, want) {
		t.Fatalf("%q %v", c.Go.TestFlags, err)
	}
	if c, err := Parse(nil); err != nil || len(c.Go.TestFlags) != 0 {
		t.Fatalf("default: %q %v", c.Go.TestFlags, err)
	}
}

// go.dir reaches the rendered callers as listed: cleaned once here, ./backend/ is backend; backend and the default
// . stay as written.
func TestParse_whenGoDirUnclean_thenCleaned(t *testing.T) {
	c, err := Parse([]byte("go:\n  dir: ./backend/\n  modules: [kit/auth, lib]\n"))
	if err != nil || c.Go.Dir != "backend" || !slices.Equal(c.Go.Modules, []string{"kit/auth", "lib"}) {
		t.Fatalf("%q %q %v", c.Go.Dir, c.Go.Modules, err)
	}
	for in, want := range map[string]string{"": ".", "go:\n  dir: backend\n": "backend", "go:\n  dir: .\n": "."} {
		if c, err := Parse([]byte(in)); err != nil || c.Go.Dir != want {
			t.Errorf("%q: %v %v", in, c, err)
		}
	}
}

// ui.dir is cleaned like go.dir, and the lcov default follows the clean form.
func TestParse_whenUIDirUnclean_thenCleaned(t *testing.T) {
	c, err := Parse([]byte("ui:\n  dir: ./backend/ui/\n"))
	if err != nil || c.UI.Dir != "backend/ui" || c.UI.Lcov != filepath.Join("backend", "coverage", "ui", "lcov.info") {
		t.Fatalf("%+v %v", c.UI, err)
	}
}

// An escaping dir is quoted as written, not as cleaned: backend/../.. is what the user finds in ship.yaml.
func TestParse_whenDirEscapes_thenRawQuoted(t *testing.T) {
	for in, want := range map[string]string{
		"go:\n  dir: backend/../..\n": `go.dir: "backend/../.." is not a directory inside the repo`,
		"ui:\n  dir: ui/../../x\n":    `ui.dir: "ui/../../x" is not a directory inside the repo`,
		"ui:\n  dir: /ui\n":           `ui.dir: "/ui" is not a directory inside the repo`,
	} {
		if _, err := Parse([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
}

// go.modules is cleaned like go.dir, as before the clean dirs: ./lib and lib/ keep parsing, release and CI's release
// matrix get the clean form.
func TestParse_whenModuleUnclean_thenCleaned(t *testing.T) {
	for in, want := range map[string]string{
		"./kit":      "kit",
		"kit/":       "kit",
		"./kit/":     "kit",
		"kit//auth":  "kit/auth",
		"kit/./auth": "kit/auth",
		"kit/../lib": "lib",
		"kit/auth":   "kit/auth",
	} {
		c, err := Parse([]byte("go:\n  modules: [" + in + "]\n"))
		if err != nil || !slices.Equal(c.Go.Modules, []string{want}) {
			t.Errorf("%s: %v, want [%s]", in, err, want)
		}
	}
}

// Only what escapes the repo, the root (go.dir's default) and a duplicate after cleaning fail; an escaping entry gets
// go.dir's message, quoted as written.
func TestParse_whenModuleInvalid_thenError(t *testing.T) {
	for in, want := range map[string]string{
		"/kit":        `go.modules: "/kit" is not a directory inside the repo`,
		"..":          `go.modules: ".." is not a directory inside the repo`,
		"../x":        `go.modules: "../x" is not a directory inside the repo`,
		"kit/../../x": `go.modules: "kit/../../x" is not a directory inside the repo`,
		".":           `go.modules: "." is the repo root, want a dir inside the repo like kit/auth`,
		`""`:          `go.modules: "" is the repo root, want a dir inside the repo like kit/auth`,
		"./":          `go.modules: "./" is the repo root, want a dir inside the repo like kit/auth`,
		"kit, kit":    `go.modules: "kit", want a dir inside the repo, not go.dir, listed once`,
		"kit, ./kit/": `go.modules: "./kit/", want a dir inside the repo, not go.dir, listed once`,
		"kit/auth, x": "",
	} {
		_, err := Parse([]byte("go:\n  modules: [" + in + "]\n"))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
}

func TestCleanDir_whenOutside_thenEscapes(t *testing.T) {
	for p, want := range map[string]bool{"kit": false, "kit/auth": false, ".": false, "./kit/": false,
		"kit/../lib": false, "..": true, "../x": true, "kit/../../x": true, "/kit": true} {
		if _, got := CleanDir(p); got != want {
			t.Errorf("CleanDir(%q) escapes = %v, want %v", p, got, want)
		}
	}
}

func TestPostgresImage_whenVersionOrRef_thenImage(t *testing.T) {
	for in, want := range map[string]string{
		"postgres: 17\n": "postgres:17-alpine",
		"postgres: timescale/timescaledb:2.29.1-pg17\n":                   "timescale/timescaledb:2.29.1-pg17",
		"postgres: \"postgres@sha256:" + strings.Repeat("a", 64) + "\"\n": "postgres@sha256:" + strings.Repeat("a", 64),
	} {
		c, err := Parse([]byte(in))
		if err != nil || c.PostgresImage() != want {
			t.Errorf("%q: %q %v", in, c.PostgresImage(), err)
		}
	}
}

func TestPostgresCompose_whenComposeForm_thenService(t *testing.T) {
	for in, want := range map[string]string{"postgres: compose:db\n": "db", "postgres: compose:pg_test.1\n": "pg_test.1",
		"postgres: compose:_db\n": "_db", "postgres: compose:.db\n": ".db", "postgres: compose:-db\n": "-db",
		"postgres: 17\n": "", "postgres: timescale/timescaledb:2.29.1-pg17\n": ""} {
		c, err := Parse([]byte(in))
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if svc, ok := c.PostgresCompose(); svc != want || ok != (want != "") {
			t.Errorf("%q: %q %v", in, svc, ok)
		}
	}
}

func TestParse_whenPostgresUnquoted_thenString(t *testing.T) {
	for in, want := range map[string]string{"postgres: 17\n": "17", "postgres: \"17.6\"\n": "17.6", "": ""} {
		c, err := Parse([]byte(in))
		if err != nil || c.Postgres != want {
			t.Errorf("%q: %q %v", in, c.Postgres, err)
		}
	}
}

func TestParse_whenEmbedSpelledLoosely_thenCleaned(t *testing.T) {
	c, err := Parse([]byte("ui:\n  embed: ./backend/web/dist/\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.UI.Embed != "backend/web/dist" || c.UI.EmbedFromDir() != "../backend/web/dist" {
		t.Errorf("embed %q, from ui.dir %q", c.UI.Embed, c.UI.EmbedFromDir())
	}
	if _, err := Parse([]byte("ui:\n  embed: ../x\n")); err == nil {
		t.Error("an embed outside the repo passed")
	}
}

// A repo of UI alone: ui: and no go:, no go.mod at the root. Anything less stays a Go repo, so a Go repo that
// forgot go: still fails where it always did.
// The go.mod is git's view of it (tracked or untracked, not ignored), as check's go modules step and CI see it: an
// ignored one on a laptop must not make the hook gate Go that CI never sees.
func TestHasGo_whenUIOnlyAndNoGoMod_thenFalse(t *testing.T) {
	for _, tc := range []struct {
		yaml           string
		gomod, ignored bool
		want           bool
	}{
		{"ui: { dir: . }\n", false, false, false},
		{"ui: {}\n", false, false, false},
		{"ui: {}\n", true, false, true},
		{"ui: {}\n", true, true, false},
		{"ui: {}\ngo:\n  dir: backend\n", false, false, true},
		{"ui: {}\ngo:\n", false, false, true},
		{"", false, false, true},
		{"patch: 80\n", false, false, true},
	} {
		dir := t.TempDir()
		if _, err := gitx.Git(dir, "init", "-q"); err != nil {
			t.Fatal(err)
		}
		if tc.gomod {
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if tc.ignored {
			if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("/go.mod\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		c, err := Parse([]byte(tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		if got := c.HasGo(dir); got != tc.want {
			t.Errorf("%q, go.mod %v, ignored %v: HasGo %v, want %v", tc.yaml, tc.gomod, tc.ignored, got, tc.want)
		}
	}
	if !(&Config{}).HasGo(t.TempDir()) {
		t.Error("a Config not from Parse lost its Go")
	}
	// No git listing (not a repo): Go, never a gate silently dropped.
	c, err := Parse([]byte("ui: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.HasGo(t.TempDir()) {
		t.Error("outside a repo a UI lost its Go gate")
	}
}

// vite's reportsDirectory lands beside ui.dir, coverage/ui at the root for a root UI: never outside the repo.
func TestUI_whenDirRootOrNested_thenReportsDirectoryAndLcovAgree(t *testing.T) {
	for _, tc := range []struct{ yaml, reports, lcov string }{
		{"ui: {}\n", "../coverage/ui", "coverage/ui/lcov.info"},
		{"ui: { dir: web/ui }\n", "../coverage/ui", "web/coverage/ui/lcov.info"},
		{"ui: { dir: ./ }\n", "coverage/ui", "coverage/ui/lcov.info"},
		{"ui: { dir: ., lcov: out/lcov.info }\n", "coverage/ui", "out/lcov.info"},
	} {
		c, err := Parse([]byte(tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		if got := c.UI.ReportsDirectory(); got != tc.reports {
			t.Errorf("%q: reportsDirectory %q, want %q", tc.yaml, got, tc.reports)
		}
		if got := filepath.ToSlash(c.UI.Lcov); got != tc.lcov {
			t.Errorf("%q: lcov %q, want %q", tc.yaml, got, tc.lcov)
		}
	}
}
