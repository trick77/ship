package conform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trick77/ship/internal/config"
	"github.com/trick77/ship/internal/gitx"
	"github.com/trick77/ship/internal/scaffold"
)

const appShip = "go:\n  dir: backend\nui:\n  lint: npm run lint\nimages:\n  - {}\n  - { suffix: -ui, target: core-ui }\n"

// appShipEmbed: the UI builds into the Go tree.
var appShipEmbed = strings.Replace(appShip, "  lint: npm run lint\n", "  lint: npm run lint\n  embed: backend/web/dist\n", 1)

const appContainerfile = `# Two images from one file.
FROM node:26-alpine AS ui
WORKDIR /ui
COPY ui/ ./
RUN npm ci && npm run build

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY backend/ ./
COPY --from=ui /ui/dist ./web/dist
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
      # stamped through kit
      -ldflags="-s -w -X github.com/trick77/ship/kit/version.Version=${VERSION}" \
      -o /out/app ./cmd/app

FROM gcr.io/distroless/static-debian13:debug-nonroot AS core-ui
COPY --from=build /out/app /app
USER 65532:65532

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/app /app
ENTRYPOINT ["/app"]
`

const appPackageJSON = `{
  "scripts": {
    "dev": "vite",
    "build": "tsc -b && vite build",
    "lint": "eslint . --max-warnings 0 && npm run format:check",
    "format": "prettier --write 'src/**/*.{ts,tsx,css}' '*.ts'",
    "format:check": "prettier --check 'src/**/*.{ts,tsx,css}' '*.ts'",
    "test": "vitest run"
  },
  "devDependencies": {
    "@eslint/js": "10.0.1",
    "eslint": "10.12.0",
    "eslint-config-prettier": "10.1.8",
    "eslint-plugin-react-hooks": "7.1.1",
    "prettier": "3.9.9",
    "typescript": "6.0.3",
    "typescript-eslint": "8.71.1",
    "vite": "^8.3.4"
  }
}
`

// JSONC, as transmission-ui's: a comment, own spacing.
const appTSConfig = `{
  // vite.config.ts is typechecked through the reference.
  "compilerOptions": { "strict": true },
  "include": ["src"],
  "references": [{"path":"./tsconfig.node.json"}]
}
`

// lens's, trimmed.
const appViteConfig = `import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

export default defineConfig({
  plugins: [react()],
  test: {
    environment: "jsdom",
    globals: true,
    setupFiles: ["./src/test/setup.ts"],
    coverage: {
      provider: "v8",
      reportsDirectory: "../coverage/ui",
    },
  },
});
`

// transmission-ui's shape: a leading comment, the import, the repo's stubs.
const appSetup = `// jest-dom matchers on vitest's expect.
import "@testing-library/jest-dom/vitest";

globalThis.ResizeObserver = class {} as never;
`

// appModel declares the store's row types: one per table, one for an aggregate (Table: -).
const appModel = `package store

// Video is a row of videos.
//
// Table: videos
type Video struct {
	ID    int64
	Title string
}

// Count is an aggregate.
//
// Table: -
type Count struct{ N int }
`

// appStore scans into them.
const appStore = `package store

import "database/sql"

func get(db *sql.DB) (Video, Count, error) {
	var v Video
	c := &Count{}
	err := db.QueryRow("SELECT id, title FROM videos").Scan(&v.ID, &v.Title)
	if err == nil {
		err = db.QueryRow("SELECT count(*) FROM videos").Scan(&c.N)
	}
	return v, *c, err
}
`

// appSchemaTest keeps the app's docs/schema.md current.
const appSchemaTest = `package store_test

import (
	"testing"

	"github.com/trick77/ship/kit/schemadoc"
)

func TestSchemaDoc(t *testing.T) { schemadoc.Golden(t, nil) }
`

// The headers kit/schemadoc wrote: up to v0.19.x, and since.
const (
	schemaDocHeaderOld = SchemaDocPrefix + " Regenerate: SCHEMADOC_UPDATE=1 go test ./... -run TestSchemaDoc -->"
	schemaDocHeader    = SchemaDocPrefix + " Regenerate in the Go module directory: SCHEMADOC_UPDATE=1 go test ./... -run TestSchemaDoc -->"
)

const agentsMD = "# AGENTS.md\n\n- Commit subjects + PR titles: Go style `area: what` (`api: …`), gated by ship; release notes list them " +
	"by area.\n- " + HooksLine + "\n- Schema: `docs/schema.md`, generated.\n"

// repo is a fixture: a git repo with a GitHub origin and the given files.
type repo struct {
	t    *testing.T
	dir  string
	out  strings.Builder
	opts Options
}

func newRepo(t *testing.T, files map[string]string) *repo {
	t.Helper()
	r := &repo{t: t, dir: t.TempDir()}
	for _, args := range [][]string{{"init", "-q", "-b", "master"}, {"remote", "add", "origin", "git@github.com:o/app.git"}} {
		if _, err := gitx.Git(r.dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	for p, s := range files {
		r.write(p, s)
	}
	r.opts = Options{
		Out:    &r.out,
		Getenv: fakeEnv(map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_EVENT_PATH": r.event(true)}),
	}
	return r
}

func fakeEnv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// event writes an Actions event payload outside the repo.
func (r *repo) event(private bool) string {
	p := filepath.Join(r.t.TempDir(), "event.json")
	s := `{"repository": {"private": false}}`
	if private {
		s = `{"repository": {"private": true}}`
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *repo) write(p, s string) {
	r.t.Helper()
	full := filepath.Join(r.dir, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) remove(p string) {
	r.t.Helper()
	if err := os.Remove(filepath.Join(r.dir, p)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) edit(p, old, new string) {
	r.t.Helper()
	s := r.read(p)
	if !strings.Contains(s, old) {
		r.t.Fatalf("%s lacks %q", p, old)
	}
	r.write(p, strings.Replace(s, old, new, 1))
}

func (r *repo) config(s string) *config.Config {
	r.t.Helper()
	c, err := config.Parse([]byte(s))
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

// run conforms with ship.yaml s and returns the output.
func (r *repo) run(s string) (string, error) {
	r.out.Reset()
	err := Run(r.dir, r.config(s), r.opts)
	return r.out.String(), err
}

// app is a private service with a UI and two images, conforming after init.
func app(t *testing.T) *repo {
	t.Helper()
	r := newRepo(t, map[string]string{
		"Containerfile":                         appContainerfile,
		"ui/package.json":                       appPackageJSON,
		"ui/tsconfig.json":                      appTSConfig,
		"ui/vite.config.ts":                     appViteConfig,
		"ui/src/test/setup.ts":                  appSetup,
		"backend/go.mod":                        "module example.com/app\n\ngo 1.27.1\n\nrequire (\n\tgithub.com/trick77/ship/kit v0.2.0 // indirect\n)\n",
		"backend/cmd/app/x.go":                  "package main\n\nfunc main() {}\n",
		"backend/internal/store/model.go":       appModel,
		"backend/internal/store/store.go":       appStore,
		"backend/internal/store/schema_test.go": appSchemaTest,
		SchemaDoc:                               schemaDocHeader + "\n\n## videos\n",
		"AGENTS.md":                             agentsMD,
		"Makefile":                              "build:\n\tgo build ./...\n",
	})
	if err := Init(r.dir, r.config(appShip), r.opts, false); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRun_whenAppConforms_thenEveryRuleOK(t *testing.T) {
	r := app(t)
	out, err := r.run(appShip + "postgres: \"17\"\n")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, rl := range rules() {
		if !strings.Contains(out, "ok "+rl.name+"\n") {
			t.Errorf("no ok %s:\n%s", rl.name, out)
		}
	}
	for _, p := range []string{scaffold.ESLint, scaffold.TSConfigNode, scaffold.NPMRC} {
		if _, err := os.Stat(filepath.Join(r.dir, "ui", p)); err != nil {
			t.Errorf("init did not write ui/%s: %v", p, err)
		}
	}
}

func TestRun_whenOneThingDrifts_thenThatRuleFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ship  string
		mut   func(r *repo)
		fails []string
	}{
		{"scaffold edited", appShip, func(r *repo) { r.edit(scaffold.CI, "cancel-in-progress: true", "cancel-in-progress: false") },
			[]string{"FAIL scaffold: differs from ship's template (ship init -diff) (.github/workflows/ci.yaml)"}},
		// A stale owned file, not allowed: scaffold's finding alone, workflows' and visibility's dropped.
		{"scaffold missing", appShip, func(r *repo) { r.remove(scaffold.Cleanup) }, []string{
			"FAIL scaffold: missing (ship init) (.github/workflows/cleanup-images.yaml)"}},
		{"caller pinned", appShip, func(r *repo) { r.edit(scaffold.CI, "check.yaml@master", "check.yaml@v1") },
			[]string{"FAIL scaffold: differs from ship's template (ship init -diff) (.github/workflows/ci.yaml)"}},
		// An allowed scaffold diff keeps every rule's findings there: its one guard.
		{"scaffold missing allowed", appShip + allowScaffold(scaffold.Cleanup), func(r *repo) { r.remove(scaffold.Cleanup) }, []string{
			"FAIL workflows: missing (ship init) (.github/workflows/cleanup-images.yaml)"}},
		{"caller pinned allowed", appShip + allowScaffold(scaffold.CI), func(r *repo) { r.edit(scaffold.CI, "check.yaml@master", "check.yaml@v1") },
			[]string{"FAIL workflows: trick77/ship/.github/workflows/check.yaml@v1: call it @master"}},
		{"caller gone", appShip + allowScaffold(scaffold.Release), func(r *repo) {
			r.edit(scaffold.Release, "trick77/ship/.github/workflows/release.yaml", "./x.yaml")
		}, []string{"FAIL workflows: no job calls trick77/ship/.github/workflows/release.yaml@master"}},
		{"dependabot caller gone", appShip + allowScaffold(scaffold.CI), func(r *repo) {
			r.edit(scaffold.CI, "trick77/ship/.github/workflows/dependabot.yaml", "./x.yaml")
		}, []string{"FAIL workflows: no job calls trick77/ship/.github/workflows/dependabot.yaml@master"}},
		{"release perms and bumps", appShip + allowScaffold(scaffold.Release), func(r *repo) {
			r.edit(scaffold.Release, "      packages: write\n", "")
			r.edit(scaffold.Release, ", auto]", "]")
		}, []string{"FAIL workflows: ship.yaml has images: the release job needs permissions packages: write",
			"FAIL workflows: workflow_dispatch bump options lack auto"}},
		// An allowed scaffold diff still needs the grant cosign signs with.
		{"release without id-token", appShip + allowScaffold(scaffold.Release),
			func(r *repo) { r.edit(scaffold.Release, "      id-token: write\n", "") },
			[]string{"FAIL workflows: ship.yaml has images: the release job needs permissions id-token: write (cosign)"}},
		{"release id-token without images", "go:\n  dir: backend\nui:\n  lint: npm run lint\n" + allowScaffold(scaffold.Release), func(*repo) {},
			[]string{"FAIL workflows: id-token: write without images in ship.yaml: drop it",
				"FAIL workflows: packages: write without images in ship.yaml: drop it"}},
		{"foreign cleanup", appShip, func(r *repo) {
			r.write(".github/workflows/prune.yml", "on: push\njobs:\n  x:\n    steps:\n      - uses: dataaxiom/ghcr-cleanup-action@v1\n")
		}, []string{"FAIL workflows: image cleanup by dataaxiom/ghcr-cleanup-action: use the cleanup-images caller (.github/workflows/prune.yml)"}},
		{"broken workflow", appShip, func(r *repo) { r.write(".github/workflows/x.yaml", "jobs: [\n") },
			[]string{"FAIL workflows: .github/workflows/x.yaml: yaml"}},
		{"private without if", appShip, func(r *repo) { r.edit(scaffold.CI, "    if: github", "    x-if: github") },
			[]string{"FAIL scaffold: differs from ship's template (ship init -diff) (.github/workflows/ci.yaml)"}},
		{"private without if allowed", appShip + allowScaffold(scaffold.CI), func(r *repo) { r.edit(scaffold.CI, "    if: github", "    x-if: github") },
			[]string{"FAIL visibility: private repo: the check job needs if:"}},
		{"private vuln scheduled allowed", appShip + allowScaffold(scaffold.Vuln), func(r *repo) {
			r.edit(scaffold.Vuln, "on:\n  workflow_dispatch:", "on:\n  schedule:\n    - cron: \"17 5 * * 1\"\n  workflow_dispatch:")
		}, []string{"FAIL visibility: private repo: no schedule (Actions minutes), workflow_dispatch only (.github/workflows/vuln.yaml)"}},
		{"private ungrouped", appShip, func(r *repo) {
			r.edit(scaffold.Dependabot, "open-pull-requests-limit: 5", "open-pull-requests-limit: 10")
		}, []string{"FAIL scaffold: differs from ship's template (ship init -diff) (.github/dependabot.yaml)"}},
		{"private ungrouped allowed", appShip + allowScaffold(scaffold.Dependabot), func(r *repo) {
			r.edit(scaffold.Dependabot, "      npm-major:", "      npm-x:")
			r.edit(scaffold.Dependabot, "      - major\n    ignore", "      - premajor\n    ignore")
			r.edit(scaffold.Dependabot, "open-pull-requests-limit: 5", "open-pull-requests-limit: 10")
		}, []string{"FAIL visibility: npm /ui: not every update grouped", "FAIL visibility: gomod /backend: open-pull-requests-limit 10"}},
		{"visibility mismatch", "visibility: public\n" + appShip, func(*repo) {},
			[]string{"FAIL visibility: visibility: public, GitHub says private (ship.yaml)"}},
		{"dependabot prefix and docker", appShip, func(r *repo) {
			r.edit(scaffold.Dependabot, "{ prefix: deps }", "{ prefix: chore }")
		}, []string{"FAIL scaffold: differs from ship's template (ship init -diff) (.github/dependabot.yaml)"}},
		{"dependabot prefix and docker allowed", appShip + allowScaffold(scaffold.Dependabot), func(r *repo) {
			r.edit(scaffold.Dependabot, "{ prefix: deps }", "{ prefix: chore }")
			r.edit(scaffold.Dependabot, "package-ecosystem: docker", "package-ecosystem: dockerx")
		}, []string{`FAIL dependabot: gomod /backend: commit-message prefix "chore", want deps`,
			"FAIL dependabot: no docker entry for /"}},
		// transmission-ui's dev compose pins the daemon's image: only the docker-compose ecosystem bumps it.
		{"dependabot compose", appShip + allowScaffold(scaffold.Dependabot), func(r *repo) {
			r.write("compose.yaml", "services:\n  app:\n    image: ghcr.io/o/app:latest\n")
			r.write("compose.dev.yaml", "services:\n  d:\n    image: \"ghcr.io/linuxserver/transmission:4.1.3-r0-ls360\"\n")
		}, []string{"FAIL dependabot: no docker-compose entry for /"}},
		// netra's drift: the compose pin bumped, ship.yaml's not.
		{"postgres duplicated", appShip + "postgres: timescale/timescaledb:2.29.0-pg17\n", func(r *repo) {
			r.write("compose.yaml", "services:\n  db:\n    image: timescale/timescaledb:2.29.1-pg17\n  app:\n    build: .\n")
		}, []string{"FAIL postgres: duplicates compose service db's image, use compose:db (ship.yaml)"}},
		{"postgres version duplicated", appShip + "postgres: \"17\"\n", func(r *repo) {
			r.write("compose.yaml", "services:\n  pg:\n    image: docker.io/library/postgres:17-alpine\n")
			r.write("compose.override.yaml", "services:\n  pg:\n    image: postgres:17-alpine\n")
		}, []string{"FAIL postgres: duplicates compose service pg's image, use compose:pg (ship.yaml)"}},
		{"postgres compose unresolved", appShip + "postgres: compose:db\n", func(*repo) {},
			[]string{"FAIL postgres: compose:db: no compose file at the repo root (ship.yaml)"}},
		{"postgres compose broken", appShip + "postgres: \"17\"\n", func(r *repo) { r.write("compose.yaml", "services: [\n") },
			[]string{"FAIL postgres: compose.yaml: yaml"}},
		{"dependabot nested module", strings.Replace(appShip, "dir: backend\n", "dir: backend\n  modules: [lib]\n", 1) +
			allowScaffold(scaffold.Dependabot),
			func(r *repo) { r.write("lib/go.mod", "module example.com/lib\n\ngo 1.27.1\n") },
			[]string{"FAIL dependabot: no gomod entry for /lib"}},
		{"dependabot yml", appShip, func(r *repo) { r.write(".github/dependabot.yml", "") },
			[]string{"FAIL dependabot: rename to dependabot.yaml"}},
		{"dependabot missing", appShip, func(r *repo) { r.remove(scaffold.Dependabot) },
			[]string{"FAIL scaffold: missing (ship init) (.github/dependabot.yaml)"}},
		{"dependabot missing allowed", appShip + allowScaffold(scaffold.Dependabot), func(r *repo) { r.remove(scaffold.Dependabot) },
			[]string{"FAIL dependabot: missing (ship init)"}},
		{"containerfile", appShip, func(r *repo) {
			r.edit("Containerfile", "-trimpath", "")
			r.edit("Containerfile", "ARG VERSION=dev\n", "")
			r.edit("Containerfile", "ship/kit/version", "app/internal/version")
			r.edit("Containerfile", "USER 65532:65532", "USER root")
			r.edit("Containerfile", "golang:1.27", "golang:1.26")
		}, []string{`FAIL containerfile: image "": no ARG VERSION`, `FAIL containerfile: image "": go build ldflags lack -X`,
			`FAIL containerfile: image "": go build without -trimpath`,
			`FAIL containerfile: image "-ui": final stage runs as root`,
			`FAIL containerfile: image "": builder golang:1.26, backend/go.mod says go 1.27`,
			`FAIL containerfile: image "": builder golang:1.26, want at least 1.27 (pins.GoMin)`,
			// The -ui image is built from the same build stage.
			`FAIL containerfile: image "-ui": no ARG VERSION`, `FAIL containerfile: image "-ui": go build ldflags lack -X`,
			`FAIL containerfile: image "-ui": go build without -trimpath`,
			`FAIL containerfile: image "-ui": builder golang:1.26`}},
		// A nested module's image is held to that module's go.mod, the others to go.dir's.
		{"module image", strings.Replace(appShip, "dir: backend\n", "dir: backend\n  modules: [worker]\n", 1) +
			"  - { suffix: -worker, module: worker, containerfile: worker/Containerfile }\n" + allowScaffold(scaffold.Dependabot),
			func(r *repo) {
				r.write("worker/go.mod", "module example.com/worker\n\ngo 1.28.0\n")
				r.write("worker/Containerfile", appContainerfile)
			}, []string{`FAIL containerfile: image "-worker": builder golang:1.27, worker/go.mod says go 1.28`,
				"FAIL kit: a service (images) requires " + KitModule + " (worker/go.mod)", "FAIL dependabot: ",
				`FAIL workflows: image "-worker": module worker: the release caller never runs release -dir worker`}},
		// Untagged is a floating :latest; scratch, a stage and an ARG's base are not refs to pin.
		{"containerfile untagged base", appShip, func(r *repo) {
			r.edit("Containerfile", "static-debian13:debug-nonroot AS core-ui", "static-debian13 AS core-ui")
			r.edit("Containerfile", "FROM node:26-alpine AS ui", "FROM scratch AS empty\nARG BASE=x\nFROM ${BASE} AS arg\n"+
				"FROM empty AS again\nFROM node:26-alpine AS ui")
			r.edit("Containerfile", "COPY --from=ui /ui/dist ./web/dist",
				"COPY --from=ui /ui/dist ./web/dist\nCOPY --from=arg / /\nCOPY --from=again / /")
		}, []string{`FAIL containerfile: image "-ui": base gcr.io/distroless/static-debian13 has no tag or digest`}},
		{"containerfile no build", appShip, func(r *repo) { r.write("Containerfile", "FROM gcr.io/distroless/static:nonroot\n") },
			[]string{`FAIL containerfile: image "": no RUN go build`, `FAIL containerfile: image "-ui": no stage "core-ui"`}},
		// A global ARG reaches no stage that does not redeclare it: ${VERSION} would build empty.
		{"containerfile global arg", appShip, func(r *repo) {
			r.edit("Containerfile", "ARG VERSION=dev\n", "")
			r.edit("Containerfile", "# Two images from one file.\n", "ARG VERSION=dev\n")
		}, []string{`FAIL containerfile: image "": ARG VERSION before the first FROM reaches no stage: redeclare it in the stage running go build`,
			`FAIL containerfile: image "-ui": ARG VERSION before the first FROM reaches no stage`}},
		{"containerfile missing", appShip, func(r *repo) { r.remove("Containerfile") }, []string{
			`FAIL containerfile: image "": missing (Containerfile)`, `FAIL containerfile: image "-ui": missing (Containerfile)`}},
		{"bad target", strings.Replace(appShip, "target: core-ui", "target: nope", 1), func(*repo) {},
			[]string{`FAIL containerfile: image "-ui": no stage "nope"`}},
		{"distroless", appShip, func(r *repo) {
			r.edit("Containerfile", "FROM gcr.io/distroless/static-debian13:nonroot", "FROM alpine:3.24")
		},
			[]string{`FAIL distroless: image "": final stage base alpine:3.24, not gcr.io/distroless/ (Containerfile)`,
				`FAIL containerfile: image "": final stage runs as root`}},
		{"dockerignore", appShip, func(r *repo) { r.write(scaffold.Ignore, "*\n") },
			[]string{"FAIL scaffold: differs from ship's template (ship init -diff) (.dockerignore)"}},
		{"dockerignore allowed", appShip + allowScaffold(scaffold.Ignore), func(r *repo) { r.write(scaffold.Ignore, "*\n") },
			[]string{"FAIL dockerignore: does not exclude ui/node_modules", "FAIL dockerignore: does not exclude ui/dist"}},
		{"dockerignore missing", appShip, func(r *repo) { r.remove(scaffold.Ignore) },
			[]string{"FAIL scaffold: missing (ship init) (.dockerignore)"}},
		{"dockerignore missing allowed", appShip + allowScaffold(scaffold.Ignore), func(r *repo) { r.remove(scaffold.Ignore) },
			[]string{"FAIL dockerignore: missing (ship init) (.dockerignore)"}},
		{"ui", strings.Replace(appShip, "npm run lint", "npm run format:check", 1), func(r *repo) {
			r.write("ui/package.json", `{"scripts": {"build": "tsc --noEmit && vite build", "lint": "eslint ."},
				"devDependencies": {"prettier": "^3.9.9"}}`)
			r.remove("ui/" + scaffold.ESLint)
		}, []string{`FAIL ui: ui.lint "npm run format:check", want npm run lint (ship.yaml)`,
			`FAIL ui: script lint "eslint .", want`, `FAIL ui: script format:check "", want`,
			`FAIL ui: script build "tsc --noEmit && vite build", want "tsc -b && vite build"`,
			`FAIL ui: script format "", want`, `FAIL ui: script test "", want "vitest run"`,
			`FAIL ui: devDependency prettier "^3.9.9": want an exact version (.npmrc save-exact) (ui/package.json)`,
			"FAIL ui: devDependency typescript missing", "FAIL ui: devDependency eslint missing",
			"FAIL ui: devDependency typescript-eslint missing", "FAIL ui: devDependency eslint-config-prettier missing",
			"FAIL ui: devDependency @eslint/js missing", "FAIL ui: devDependency eslint-plugin-react-hooks missing",
			"FAIL scaffold: missing (ship init) (ui/eslint.config.js)"}},
		{"ui build", strings.Replace(appShip, "  lint: npm run lint\n", "  lint: npm run lint\n  build: cd .. && make fe-build\n", 1),
			func(*repo) {}, []string{`FAIL ui: ui.build "cd .. && make fe-build", want npm ci && npm run build (check empties ui.embed itself; a make target stays for local builds) (ship.yaml)`}},
		// With an embed, vite must build into it and leave .gitkeep alone; init carries it into the ignore blocks.
		{"ui vite embed", appShipEmbed, func(r *repo) {
			if err := Init(r.dir, r.config(appShipEmbed), r.opts, false); err != nil {
				r.t.Fatal(err)
			}
		}, []string{`FAIL ui: no "../backend/web/dist": want build.outDir "../backend/web/dist" (ship.yaml ui.embed, from ui.dir) (ui/vite.config.ts)`,
			`FAIL ui: no emptyOutDir: false: want build.emptyOutDir: false (explicit: vite's default empties an outDir inside the UI dir, .gitkeep with it; check empties ui.embed) (ui/vite.config.ts)`}},
		{"ui eslint config missing allowed", appShip + allowScaffold("ui/"+scaffold.ESLint), func(r *repo) { r.remove("ui/" + scaffold.ESLint) },
			[]string{"FAIL ui: missing (ship init) (ui/eslint.config.js)"}},
		// Dependabot moves a version per repo: any exact one passes, a range or TypeScript 6.1+ does not.
		{"ui devDependency versions", appShip, func(r *repo) {
			r.edit("ui/package.json", `"eslint": "10.12.0"`, `"eslint": "~10.13.0"`)
			r.edit("ui/package.json", `"typescript": "6.0.3"`, `"typescript": "6.1.0"`)
			r.edit("ui/package.json", `"prettier": "3.9.9"`, `"prettier": "3.10.0"`)
		}, []string{`FAIL ui: devDependency eslint "~10.13.0": want an exact version`,
			"FAIL ui: devDependency typescript 6.1.0: want below 6.1, typescript-eslint does not support it"}},
		{"ui script extra flag", appShip, func(r *repo) { r.edit("ui/package.json", `"vitest run"`, `"vitest run --passWithNoTests"`) },
			[]string{`FAIL ui: script test "vitest run --passWithNoTests", want "vitest run"`}},
		{"ui tsconfig without reference", appShip, func(r *repo) {
			r.edit("ui/tsconfig.json", `"./tsconfig.node.json"`, `"./tsconfig.app.json"`)
		}, []string{`FAIL ui: no reference to ./tsconfig.node.json`}},
		{"ui tsconfig missing", appShip, func(r *repo) { r.remove("ui/tsconfig.json") },
			[]string{"FAIL ui: missing (ui/tsconfig.json)"}},
		{"ui vite config", appShip, func(r *repo) {
			r.edit("ui/vite.config.ts", `from "vitest/config"`, `from "vite"`)
			r.edit("ui/vite.config.ts", "globals: true", "globals: false")
			r.edit("ui/vite.config.ts", "./src/test/setup.ts", "./src/setupTests.ts")
			r.edit("ui/vite.config.ts", "../coverage/ui", "coverage")
		}, []string{`FAIL ui: no from "vitest/config"`, "FAIL ui: no globals: true",
			`FAIL ui: no setupFiles: ["./src/test/setup.ts"]`, `FAIL ui: no reportsDirectory: "../coverage/ui"`}},
		{"ui vite config missing", appShip, func(r *repo) { r.remove("ui/vite.config.ts") },
			[]string{"FAIL ui: missing (ui/vite.config.ts)"}},
		{"ui setup import late", appShip, func(r *repo) {
			r.write("ui/src/test/setup.ts", "import { vi } from \"vitest\";\n"+appSetup)
		}, []string{`FAIL ui: first statement is not import "@testing-library/jest-dom/vitest"; (ui/src/test/setup.ts)`}},
		{"ui setup missing", appShip, func(r *repo) { r.remove("ui/src/test/setup.ts") },
			[]string{"FAIL ui: missing (first statement import"}},
		{"ui npmrc", appShip, func(r *repo) { r.write("ui/.npmrc", "save-exact=false\n") },
			[]string{"FAIL scaffold: differs from ship's template (ship init -diff) (ui/.npmrc)"}},
		{"ui no package.json", appShip, func(r *repo) { r.remove("ui/package.json") },
			[]string{"FAIL ui: missing (ui/package.json)"}},
		{"ui bad package.json", appShip, func(r *repo) { r.write("ui/package.json", "{") },
			[]string{"FAIL ui: ui/package.json: unexpected end of JSON input"}},
		{"golangci", appShip, func(r *repo) { r.write("backend/.golangci.yml", "") },
			[]string{"FAIL golangci: own golangci-lint config: ship's is the family's (backend/.golangci.yml)"}},
		{"golangci toml and json", appShip, func(r *repo) {
			r.write("backend/.golangci.toml", "")
			r.write(".golangci.json", "{}\n")
		}, []string{"FAIL golangci: own golangci-lint config: ship's is the family's (.golangci.json)",
			"FAIL golangci: own golangci-lint config: ship's is the family's (backend/.golangci.toml)"}},
		{"gomod", appShip, func(r *repo) { r.edit("backend/go.mod", "go 1.27.1", "go 1.27") },
			[]string{"FAIL gomod: go 1.27: want x.y.z (backend/go.mod)"}},
		{"kit missing", appShip, func(r *repo) { r.edit("backend/go.mod", "github.com/trick77/ship/kit", "example.com/other") },
			[]string{"FAIL kit: a service (images) requires github.com/trick77/ship/kit (backend/go.mod)"}},
		// Below the floor, go.mod and builder agreeing: both fail.
		{"go below floor", appShip, func(r *repo) {
			r.edit("backend/go.mod", "go 1.27.1", "go 1.26.4")
			r.edit("Containerfile", "golang:1.27", "golang:1.26")
		}, []string{"FAIL gomod: go 1.26.4: want at least go 1.27.0 (pins.GoMin) (backend/go.mod)",
			`FAIL containerfile: image "": builder golang:1.26, want at least 1.27`,
			`FAIL containerfile: image "-ui": builder golang:1.26, want at least 1.27`}},
		{"go.modules", strings.Replace(appShip, "dir: backend\n", "dir: backend\n  modules: [backend/tools, lib]\n", 1), func(r *repo) {
			r.write("backend/tools/go.mod", "module tools\n\ngo 1.26.0\n")
		}, []string{"FAIL gomod: go 1.26.0: want at least go 1.27.0 (pins.GoMin) (backend/tools/go.mod)",
			"FAIL gomod: missing (ship.yaml go.modules) (lib/go.mod)"}},
		{"node below floor", appShip, func(r *repo) { r.edit("Containerfile", "node:26-alpine", "node:24-alpine") },
			[]string{`FAIL containerfile: image "": builder node:24, want at least 26 (pins.NodeMin)`,
				`FAIL containerfile: image "-ui": builder node:24, want at least 26 (pins.NodeMin)`}},
		// Dependabot moved the node builder up: the CI caller follows it (ship init), never a hand edit.
		{"node bumped", appShip, func(r *repo) { r.edit("Containerfile", "node:26-alpine", "node:27-alpine") },
			[]string{"FAIL scaffold: differs from ship's template (ship init -diff) (.github/workflows/ci.yaml)"}},
		// An unnumbered tag would pass every floor unseen.
		{"builders unnumbered", appShip, func(r *repo) {
			r.edit("Containerfile", "node:26-alpine", "node:lts-alpine")
			r.edit("Containerfile", "golang:1.27-alpine", "golang:alpine")
		}, []string{`FAIL containerfile: image "": builder node:lts-alpine names no node version`,
			`FAIL containerfile: image "": builder golang:alpine names no golang version`,
			`FAIL containerfile: image "-ui": builder node:lts-alpine names no node version`,
			`FAIL containerfile: image "-ui": builder golang:alpine names no golang version`}},
		{"go.mod missing", appShip, func(r *repo) { r.remove("backend/go.mod") },
			[]string{"FAIL gomod: missing (backend/go.mod)"}},
		{"handrolled", appShip, func(r *repo) {
			r.write("backend/internal/version/version.go", "package version\n\nvar Version = \"dev\"\n")
			r.write("backend/internal/api/api.go", "package api\n\nconst p = \"GET /api/v1/"+"health\"\n")
			// The probes kit's httpx.Health serves, written by hand: rongo's GET /healthz went unflagged.
			r.write("backend/internal/api/live.go", "package api\n\nconst p = \"GET /"+"healthz\"\n")
			r.write("backend/internal/api/ready.go", "package api\n\nfunc f() { mux.HandleFunc(\"/api/"+"readyz\", h) }\n")
			// Handle without Func, its argument on the next line, a raw string; a method pattern with a tab and a host.
			r.write("backend/internal/api/handle.go", "package api\n\nfunc f() {\n\tmux.Handle(\n\t\t`/api/v1/"+"healthz`, h)\n}\n")
			r.write("backend/internal/api/host.go", "package api\n\nconst p = \"GET\\tapp.example/"+"readyz\"\n")
			// A path named as a URL, not a route: kit's own probe call, a client of someone's /health. Never a finding.
			r.write("backend/cmd/app/probe.go", "package main\n\nfunc g() {\n\thttpx.Healthcheck(httpx.LocalURL(addr, \"/"+
				"healthz\"))\n\t_, _ = http.Get(base + \"/"+"health\")\n}\n")
			// kit's probes on a sub-mux, mounted under a prefix (transmission-ui): a route to kit's, never a finding.
			r.write("backend/internal/api/mount.go", "package api\n\nfunc f() {\n\thttpx."+"Health(probes, log)\n"+
				"\tmux.Handle(p(\"GET /"+"healthz\"), http.StripPrefix(base, probes))\n}\n")
			r.write("backend/cmd/app/main.go", "package main\n\nfunc init() { signal."+"NotifyContext(nil) }\n")
			r.write("backend/cmd/app/main_test.go", "package main\n\nconst p = \"GET /"+"health\"\n")
			r.write("backend/testdata/x.go", "package x\n\nconst p = \"GET /"+"health\"\n")
			r.write("backend/tools/go.mod", "module tools\n")
			r.write("backend/tools/x.go", "package x\n\nconst p = \"GET /"+"health\"\n")
			r.write("backend/internal/auth/oidc.go", "package auth\n\nimport (\n\toidc \"github.com/coreos/"+"go-oidc/v3/oidc\"\n)\n")
			r.write("backend/internal/auth/oidc_test.go", "package auth\n\nimport _ \"github.com/coreos/"+"go-oidc/v3/oidc\"\n")
		}, []string{"FAIL handrolled: own version package: use github.com/trick77/ship/kit/version (backend/internal/version)",
			"FAIL handrolled: own health route: use kit's (backend/internal/api/api.go)",
			"FAIL handrolled: own health route: use kit's (backend/internal/api/handle.go)",
			"FAIL handrolled: own health route: use kit's (backend/internal/api/host.go)",
			"FAIL handrolled: own health route: use kit's (backend/internal/api/live.go)",
			"FAIL handrolled: own health route: use kit's (backend/internal/api/ready.go)",
			"FAIL handrolled: own shutdown signal handling: use kit's (run.Context, httpx.Serve) (backend/cmd/app/main.go)",
			"FAIL handrolled: own OIDC: use github.com/trick77/ship/kit/auth (backend/internal/auth/oidc.go)",
			// Fragments, not a program: model's load (the app has a store) fails on them as the build would.
			"FAIL model: cannot load: "}},
		{"model schema doc missing", appShip, func(r *repo) { r.remove(SchemaDoc) },
			[]string{"FAIL model: missing: generate it with kit/schemadoc (TestSchemaDoc) (docs/schema.md)"}},
		{"model schema doc by hand", appShip, func(r *repo) { r.write(SchemaDoc, "# Schema\n\n## videos\n") },
			[]string{"FAIL model: not generated by kit/schemadoc (first line) (docs/schema.md)"}},
		{"model schema doc header cut", appShip, func(r *repo) { r.write(SchemaDoc, SchemaDocPrefix+"\n\n## videos\n") },
			[]string{"FAIL model: not generated by kit/schemadoc (first line) (docs/schema.md)"}},
		// A generated file's call is no test of the doc; another package's Golden neither.
		{"model no golden test", appShip, func(r *repo) {
			r.write("backend/internal/store/schema_test.go", "// Code generated by gen. DO NOT EDIT.\n\n"+appSchemaTest)
			r.write("backend/internal/store/other_test.go", "package store_test\n\nimport \"example.com/golden\"\n\n"+
				"// "+SchemadocImport+"\nfunc TestX(t *testing.T) { golden.Golden(t, nil) }\n")
		}, []string{"FAIL model: no schemadoc.Golden call in a test: docs/schema.md goes stale unchecked (TestSchemaDoc) " +
			"(backend/go.mod)"}},
		{"model agents without schema", appShip, func(r *repo) {
			r.write("AGENTS.md", strings.Replace(agentsMD, "- Schema: `docs/schema.md`, generated.\n", "", 1))
		}, []string{"FAIL model: no docs/schema.md mention: the schema an agent reads first (AGENTS.md)"}},
		{"agents", appShip, func(r *repo) { r.write("AGENTS.md", "# AGENTS.md\n") },
			[]string{"FAIL agents: no commit-subject line", "FAIL agents: no hooks line", "FAIL model: no docs/schema.md mention"}},
		{"agents without hooks line", appShip, func(r *repo) {
			r.write("AGENTS.md", strings.Replace(agentsMD, "- "+HooksLine+"\n", "", 1))
		}, []string{"FAIL agents: no hooks line"}},
		{"agents missing", appShip, func(r *repo) { r.remove("AGENTS.md") },
			[]string{"FAIL agents: missing (AGENTS.md)"}},
		{"unknown allow", appShip + "allow:\n  - { rule: scafold, why: typo }\n", func(*repo) {},
			[]string{`FAIL allow: "scafold" names no conform rule (ship.yaml)`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := app(t)
			tc.mut(r)
			out, err := r.run(tc.ship)
			if err == nil || !strings.Contains(err.Error(), " failed (") {
				t.Errorf("err = %v", err)
			}
			for _, f := range tc.fails {
				if !strings.Contains(out, f) {
					t.Errorf("no %q in:\n%s", f, out)
				}
			}
			// Every FAIL is expected, but an owned file edited by hand also fails scaffold.
			for _, l := range strings.Split(out, "\n") {
				if !strings.HasPrefix(l, "FAIL ") || strings.HasPrefix(l, "FAIL scaffold: ") {
					continue
				}
				if !slices.ContainsFunc(tc.fails, func(f string) bool { return strings.Contains(l, f) }) {
					t.Errorf("unexpected %q", l)
				}
			}
		})
	}
}

// Only the header's prefix counts: a doc an older kit wrote, its regenerate hint worded otherwise, conforms while
// its repo moves to the new kit.
func TestModel_whenSchemaDocHeaderOldOrNew_thenOK(t *testing.T) {
	for _, h := range []string{schemaDocHeaderOld, schemaDocHeader, schemaDocHeader + "\r", schemaDocHeader + " \r",
		string(rune(0xFEFF)) + schemaDocHeader} {
		r := app(t)
		r.write(SchemaDoc, h+"\n\n## videos\n")
		if out, err := r.run(appShip); err != nil || !strings.Contains(out, "ok model\n") {
			t.Errorf("header %q: %v\n%s", h, err, out)
		}
	}
}

// SchemaDocPrefix is a copy (ship's root module does not import kit): kit's own golden doc, written from its
// Header, keeps the two one, and the newest header the tests use is that Header.
func TestSchemaDocPrefix_whenKitHeader_thenMatches(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "kit", "schemadoc", "testdata", "fixture.md"))
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(string(b), "\n")
	if first != schemaDocHeader {
		t.Errorf("kit's header %q: want the tests' header %q (prefix %q)", first, schemaDocHeader, SchemaDocPrefix)
	}
}

// ship itself has no pre-push hook (its gate is the branch's own ship, by hand): no hooks line wanted there.
func TestRun_whenShipItself_thenNoHooksLine(t *testing.T) {
	r := app(t)
	r.write("AGENTS.md", strings.Replace(agentsMD, "- "+HooksLine+"\n", "", 1))
	r.write("go.mod", "module github.com/trick77/ship\n\ngo 1.27.0\n")
	out, _ := r.run(appShip)
	if strings.Contains(out, "no hooks line") || strings.Contains(out, "no commit-subject line") {
		t.Fatalf("agents in ship itself:\n%s", out)
	}
}

// The hooks line before `make hooks` still conforms while the consumers move over.
func TestRun_whenOldHooksLine_thenAgentsOK(t *testing.T) {
	r := app(t)
	r.write("AGENTS.md", strings.Replace(agentsMD, "- "+HooksLine+"\n", "- "+oldHooksLine+"\n", 1))
	out, _ := r.run(appShip)
	if strings.Contains(out, "no hooks line") {
		t.Fatalf("old hooks line:\n%s", out)
	}
}

func TestComposePins(t *testing.T) {
	for _, tt := range []struct {
		files map[string]string
		want  bool
	}{
		{map[string]string{"compose.yaml": "    image: postgres:17-alpine\n"}, true},
		{map[string]string{"docker-compose.override.yml": "  image: 'nginx:1.29@sha256:abc' # pinned\n"}, true},
		{map[string]string{"compose.yaml": "    image: ghcr.io/o/app:latest\n    build: .\n"}, false},
		{map[string]string{"compose.yaml": "    image: ghcr.io/o/app\n    image: localhost:5000/x\n"}, false},
		{map[string]string{"compose.yaml": "    image: ghcr.io/o/app:${TAG}\n"}, false},
		{map[string]string{"compose.yaml": "    image: timescale/timescaledb-ha:pg17.2-ts2.29.1\n"}, true},
		{map[string]string{"compose.yaml": "    image: ghcr.io/linuxserver/transmission:4.1.3-r0-ls360\n"}, true},
		{map[string]string{"compose.yaml": "    image: ghcr.io/o/tool@sha256:0123abcd\n"}, true},
		{map[string]string{"compose.yaml": "    image: \"redis:alpine@sha256:0123abcd\"\n"}, true},
		{map[string]string{"compose.yaml": "    image: ghcr.io/o/tool@${DIGEST}\n"}, false},
		// A channel name is no version.
		{map[string]string{"compose.yaml": "    image: redis:alpine\n    image: debian:stable\n    image: node:lts\n"}, false},
		// Flow style; an anchored image is one Dependabot cannot rewrite.
		{map[string]string{"compose.yaml": "services:\n  db: { image: postgres:17 }\n"}, true},
		{map[string]string{"compose.yaml": "services: {db: {ports: [\"1:1\"], image: \"postgres:17\", user: x}}\n"}, true},
		{map[string]string{"compose.yaml": "services:\n  db: { image: redis:alpine, mem_limit: 17m }\n"}, false},
		{map[string]string{"compose.yaml": "services:\n  db: { image: \"app:${TAG:-17}\" }\n  # x: { image: postgres:17 }\n"}, false},
		{map[string]string{"compose.yaml": "services:\n  db:\n    image: &pg postgres:17\n"}, false},
		// Dependabot's "/" entry reads the root only.
		{map[string]string{"deploy/compose.yaml": "    image: postgres:17\n"}, false},
		{map[string]string{"stack.yaml": "    image: postgres:17\n"}, false},
	} {
		r := newRepo(t, tt.files)
		if got := (&env{root: r.dir}).composePins(); got != tt.want {
			t.Errorf("%v: %v, want %v", tt.files, got, tt.want)
		}
	}
	// A conforming app gets the entry from init.
	r := app(t)
	r.write("compose.dev.yaml", "services:\n  db:\n    image: postgres:17-alpine\n")
	if err := Init(r.dir, r.config(appShip), r.opts, false); err != nil {
		t.Fatal(err)
	}
	if out, err := r.run(appShip); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestPostgres_whenComposeOrAllowed_thenOK(t *testing.T) {
	r := app(t)
	r.write("compose.yaml", "services:\n  db:\n    image: timescale/timescaledb:2.29.1-pg17\n")
	if err := Init(r.dir, r.config(appShip), r.opts, false); err != nil {
		t.Fatal(err)
	}
	out, err := r.run(appShip + "postgres: compose:db\n")
	if err != nil || !strings.Contains(out, "ok postgres: timescale/timescaledb:2.29.1-pg17\n") {
		t.Errorf("%v\n%s", err, out)
	}
	out, err = r.run(appShip + "postgres: timescale/timescaledb:2.29.1-pg17\n" +
		"allow:\n  - { rule: postgres, why: a second server }\n")
	if err != nil || !strings.Contains(out, "allowed postgres: a second server\n") {
		t.Errorf("%v\n%s", err, out)
	}
	if out, _ := r.run(appShip); !strings.Contains(out, "skip postgres: no postgres\n") {
		t.Error(out)
	}
}

func TestRun_whenAllowed_thenWhyPrinted(t *testing.T) {
	r := app(t)
	r.edit("Containerfile", "USER 65532:65532", "USER 0")
	r.edit("Containerfile", "FROM gcr.io/distroless/static-debian13:debug-nonroot AS core-ui", "FROM alpine:3.24 AS core-ui")
	r.write("backend/.golangci.yaml", "")
	r.edit(scaffold.CI, "cancel-in-progress: true", "cancel-in-progress: false")
	r.write("backend/internal/legacy/legacy.go", "package legacy\n\nimport \"database/sql\"\n\ntype Row struct{ ID int }\n\n"+
		"func get(r *sql.Row) (x Row) {\n\t_ = r.Scan(&x.ID)\n\treturn\n}\n")
	ship := appShip + "allow:\n" +
		"  - { rule: containerfile, image: -ui, why: smartctl needs root }\n" +
		"  - { rule: distroless, image: -ui, why: busybox healthcheck }\n" +
		"  - { rule: golangci, path: backend/.golangci.yaml, why: legacy lint }\n" +
		"  - { rule: model, path: backend/internal/legacy/legacy.go, why: moves with the legacy store }\n" +
		"  - { rule: scaffold, path: .github/workflows/ci.yaml, why: long CI }\n"
	out, err := r.run(ship)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{"allowed containerfile: smartctl needs root\n", "allowed distroless: busybox healthcheck\n",
		"allowed golangci: legacy lint\n", "allowed model: moves with the legacy store\n", "allowed scaffold: long CI\n"} {
		if !strings.Contains(out, s) {
			t.Errorf("no %q in:\n%s", s, out)
		}
	}
}

func TestRun_whenLibrary_thenAppRulesSkipped(t *testing.T) {
	r := newRepo(t, map[string]string{"go.mod": "module example.com/lib\n\ngo 1.27.1\n", "lib.go": "package lib\n",
		"AGENTS.md": agentsMD})
	r.opts.Getenv = fakeEnv(map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_EVENT_PATH": r.event(false)})
	if err := Init(r.dir, r.config(""), r.opts, false); err != nil {
		t.Fatal(err)
	}
	if r.out.String() != "ship: wrote .github/workflows/ci.yaml\nship: wrote .github/workflows/release.yaml\nship: wrote .github/workflows/vuln.yaml\n"+
		"ship: wrote .github/dependabot.yaml\n" {
		t.Errorf("init:\n%s", r.out.String())
	}
	out, err := r.run("")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{"skip containerfile: no images", "skip distroless: no images", "skip dockerignore: no images",
		"skip ui: no ui", "skip kit: no images", "skip model: no database/sql or pgx import (no database)", "ok scaffold", "ok visibility"} {
		if !strings.Contains(out, s+"\n") {
			t.Errorf("no %q in:\n%s", s, out)
		}
	}
	// A public repo's CI has no if: of its own: one is scaffold's finding alone; an allowed diff, visibility's.
	r.edit(scaffold.CI, "  check:\n", "  check:\n    if: false\n")
	if out, _ := r.run(""); !strings.Contains(out, "FAIL scaffold: differs from ship's template (ship init -diff) (.github/workflows/ci.yaml)") ||
		strings.Contains(out, "FAIL visibility") {
		t.Errorf("public with if:\n%s", out)
	}
	if out, _ := r.run(allowScaffold(scaffold.CI)); !strings.Contains(out, "FAIL visibility: public repo: check.yaml picks the PRs it runs on, drop the check job's if:") {
		t.Errorf("public with if, allowed:\n%s", out)
	}
}

// dependabot.release: init writes the extra job and every rule takes it; private by GitHub's word alone fails.
func TestRun_whenDependabotRelease_thenPublicOnly(t *testing.T) {
	r := newRepo(t, map[string]string{"go.mod": "module example.com/lib\n\ngo 1.27.1\n", "lib.go": "package lib\n",
		"AGENTS.md": agentsMD})
	const ship = "dependabot:\n  release: true\n"
	const private = "ship.yaml: dependabot.release: a private repo releases on the owner's word only"
	if err := Init(r.dir, r.config(ship), r.opts, false); err == nil || err.Error() != private {
		t.Errorf("private init: %v", err)
	}
	if out, err := r.run(ship); err == nil || !strings.Contains(out, "FAIL scaffold: "+private) {
		t.Errorf("private: %v\n%s", err, out)
	}
	r.opts.Getenv = fakeEnv(map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_EVENT_PATH": r.event(false)})
	if err := Init(r.dir, r.config(ship), r.opts, false); err != nil {
		t.Fatal(err)
	}
	if ci := r.read(scaffold.CI); !strings.Contains(ci, "\n  release-bump:\n") {
		t.Errorf("init wrote no release-bump job:\n%s", ci)
	}
	out, err := r.run(ship)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{"ok scaffold", "ok workflows", "ok visibility", "ok dependabot"} {
		if !strings.Contains(out, s+"\n") {
			t.Errorf("no %q in:\n%s", s, out)
		}
	}
}

// A repo of UI alone at the root (no go:, no go.mod): the Go rules skip, no vuln caller or gomod entry is wanted,
// and vite's coverage lands at the root's coverage/ui. A go.mod anywhere is a Go repo that forgot go:.
func TestRun_whenUIOnlyAtRoot_thenGoRulesSkipped(t *testing.T) {
	r := newRepo(t, map[string]string{
		"package.json":      appPackageJSON,
		"tsconfig.json":     appTSConfig,
		"vite.config.ts":    strings.Replace(appViteConfig, `"../coverage/ui"`, `"coverage/ui"`, 1),
		"src/test/setup.ts": appSetup,
		"AGENTS.md":         agentsMD,
	})
	r.opts.Getenv = fakeEnv(map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_EVENT_PATH": r.event(false)})
	const ship = "ui:\n  dir: .\n"
	if err := Init(r.dir, r.config(ship), r.opts, false); err != nil {
		t.Fatal(err)
	}
	out, err := r.run(ship)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{"ok scaffold", "ok workflows", "ok dependabot", "ok ui", "skip golangci: no go",
		"skip gomod: no go", "skip kit: no images", "skip handrolled: no go", "skip model: no go"} {
		if !strings.Contains(out, s+"\n") {
			t.Errorf("no %q in:\n%s", s, out)
		}
	}
	if _, err := os.Stat(filepath.Join(r.dir, scaffold.Vuln)); err == nil {
		t.Error("init wrote a vuln caller without Go")
	}
	r.write("vite.config.ts", appViteConfig)
	if out, _ := r.run(ship); !strings.Contains(out, `FAIL ui: no reportsDirectory: "coverage/ui"`) {
		t.Errorf("reportsDirectory outside the repo passed:\n%s", out)
	}
	r.write("vite.config.ts", strings.Replace(appViteConfig, `"../coverage/ui"`, `"coverage/ui"`, 1))
	r.write("lib/testdata/m/go.mod", "module example.com/fixture\n")
	if out, err := r.run(ship); err != nil {
		t.Errorf("a fixture go.mod failed: %v\n%s", err, out)
	}
	r.write("backend/go.mod", "module example.com/app\n\ngo 1.27.1\n")
	if out, _ := r.run(ship); !strings.Contains(out, "FAIL gomod: a Go module, but ship.yaml has no go: (go.dir, "+
		"go.modules) (backend/go.mod)") {
		t.Errorf("go.mod below a repo of UI alone passed:\n%s", out)
	}
	r.remove("backend/go.mod")
	// What only Go uses fails, never a silent skip: a leftover vuln caller, go test's postgres, images (built from Go).
	r.write(scaffold.Vuln, publicVulnCaller)
	out, _ = r.run(ship + "postgres: \"17\"\nimages:\n  - {}\n")
	for _, s := range []string{
		"FAIL workflows: no Go: govulncheck has nothing to scan, drop the vuln caller (" + scaffold.Vuln + ")",
		"FAIL postgres: no Go: postgres is go test's database, drop postgres: (ship.yaml)",
		"FAIL kit: no Go: images are built from a Go side (go.mod, ship.yaml go:) (ship.yaml)",
	} {
		if !strings.Contains(out, s+"\n") {
			t.Errorf("no %q in:\n%s", s, out)
		}
	}
}

const publicVulnCaller = "name: Vuln\non:\n  workflow_dispatch:\njobs:\n  vuln:\n" +
	"    uses: trick77/ship/.github/workflows/vuln.yaml@master\n"

// Every rule reads the owned files as rendered: a value wrong in a template fails its rule (the conforming app run
// proves the templates pass). On a stale owned file report shows scaffold's finding alone.
func TestRules_whenOwnedFileBroken_thenRuleFailsReportShowsScaffold(t *testing.T) {
	for _, tc := range []struct {
		name, rule string
		mut        func(r *repo)
		want       string
	}{
		{"caller pinned", Workflows, func(r *repo) { r.edit(scaffold.CI, "check.yaml@master", "check.yaml@v1") },
			"check.yaml@v1: call it @master"},
		{"release without id-token", Workflows, func(r *repo) { r.edit(scaffold.Release, "      id-token: write\n", "") },
			"needs permissions id-token: write (cosign)"},
		{"private without if", Visibility, func(r *repo) { r.edit(scaffold.CI, "    if: github", "    x-if: github") },
			"private repo: the check job needs if:"},
		{"cleanup missing", Workflows, func(r *repo) { r.remove(scaffold.Cleanup) }, "missing (ship init)"},
		{"dependabot prefix", Dependabot, func(r *repo) { r.edit(scaffold.Dependabot, "{ prefix: deps }", "{ prefix: chore }") },
			`commit-message prefix "chore", want deps`},
		{"dockerignore", Dockerignore, func(r *repo) { r.write(scaffold.Ignore, "*\n") }, "does not exclude ui/node_modules"},
		{"eslint config missing", UI, func(r *repo) { r.remove("ui/" + scaffold.ESLint) }, "missing (ship init)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := app(t)
			tc.mut(r)
			e := newEnv(r.dir, r.config(appShip), r.opts)
			i := slices.IndexFunc(rules(), func(rl rule) bool { return rl.name == tc.rule })
			if i < 0 {
				t.Fatalf("no rule %q", tc.rule)
			}
			fs := rules()[i].fn(e).findings
			if !slices.ContainsFunc(fs, func(f finding) bool { return strings.Contains(f.what, tc.want) }) {
				t.Errorf("%s: no %q", tc.rule, tc.want)
			}
			// The rule's findings are dropped, not hidden: its ok line counts them.
			out, _ := r.run(appShip)
			note := fmt.Sprintf("ok %s: %d finding(s) on owned files scaffold re-renders\n", tc.rule, len(fs))
			if !strings.Contains(out, "FAIL scaffold: ") || !strings.Contains(out, note) {
				t.Errorf("want scaffold's finding alone:\n%s", out)
			}
		})
	}
}

// A rule still failing on a file of its own counts what it dropped on a stale owned file too.
func TestReport_whenStaleAndForeignFinding_thenFailAndDroppedCount(t *testing.T) {
	r := app(t)
	r.edit(scaffold.CI, "check.yaml@master", "check.yaml@v1")
	r.write(".github/workflows/prune.yaml",
		"on: push\njobs:\n  x:\n    steps:\n      - uses: dataaxiom/ghcr-cleanup-action@v1\n")
	out, err := r.run(appShip)
	for _, s := range []string{
		"FAIL scaffold: differs from ship's template (ship init -diff) (.github/workflows/ci.yaml)",
		"FAIL workflows: image cleanup by dataaxiom/ghcr-cleanup-action: use the cleanup-images caller " +
			"(.github/workflows/prune.yaml)",
		"also workflows: 1 finding(s) on owned files scaffold re-renders",
	} {
		if err == nil || !strings.Contains(out, s+"\n") {
			t.Errorf("no %q (%v):\n%s", s, err, out)
		}
	}
	if strings.Contains(out, "check.yaml@v1") {
		t.Errorf("stale ci.yaml's workflows finding shown:\n%s", out)
	}
}

// A finding the repo allows for its rule stays allowed on a stale owned file: reported, never counted as dropped.
func TestReport_whenStaleAndAllowedFinding_thenAllowedNotDropped(t *testing.T) {
	r := app(t)
	r.edit(scaffold.CI, "check.yaml@master", "check.yaml@v1")
	out, err := r.run(appShip + "allow:\n  - { rule: workflows, why: x }\n")
	if err == nil || !strings.Contains(out, "FAIL scaffold: differs from ship's template (ship init -diff) "+
		"(.github/workflows/ci.yaml)\n") || !strings.Contains(out, "allowed workflows: x\n") ||
		strings.Contains(out, "re-renders") {
		t.Errorf("want workflows allowed, nothing dropped (%v):\n%s", err, out)
	}
}

// Scaffold's stale set is known before any rule runs, whatever its place. Paths compare as they are: an unclean
// ui.dir (./ui/) is cleaned by config, so scaffold's file and a rule's uiPath spell the same ui/eslint.config.js.
func TestReport_whenScaffoldLastAndUncleanUIDir_thenDropped(t *testing.T) {
	r := app(t)
	r.remove("ui/" + scaffold.ESLint)
	e := newEnv(r.dir, r.config(strings.Replace(appShip, "ui:\n", "ui:\n  dir: ./ui/\n", 1)), r.opts)
	r.out.Reset()
	other := rule{"other", func(e *env) result {
		return result{findings: []finding{{what: "x", file: e.uiPath(scaffold.ESLint)}}}
	}}
	scaff := rule{Scaffold, (*env).scaffold}
	if err := e.reportOf([]rule{other, scaff}); err == nil {
		t.Fatal("no error")
	}
	out := r.out.String()
	if !strings.Contains(out, "ok other: 1 finding(s) on owned files scaffold re-renders\n") ||
		!strings.Contains(out, "FAIL scaffold: ") {
		t.Errorf("want other's finding dropped:\n%s", out)
	}
}

// allowScaffold is a ship.yaml allow entry for a scaffold diff on p.
func allowScaffold(p string) string {
	return "allow:\n  - { rule: scaffold, path: " + p + ", why: own }\n"
}

// Any kit version passes: Dependabot moves it, a kit release never fails a consumer's push.
func TestRun_whenKitOld_thenOK(t *testing.T) {
	r := app(t)
	r.edit("backend/go.mod", "kit v0.2.0", "kit v0.0.1")
	if out, err := r.run(appShip); err != nil || !strings.Contains(out, "ok gomod\n") || !strings.Contains(out, "ok kit\n") {
		t.Errorf("old kit: %v\n%s", err, out)
	}
}

func TestVisibility_whenAPI_thenAnsweredAndCached(t *testing.T) {
	status := http.StatusNotFound
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		if req.URL.Path != "/repos/o/app" {
			t.Errorf("path %s", req.URL.Path)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	r := newRepo(t, nil)
	now := time.Now()
	r.opts = Options{Out: &r.out, API: srv.URL, Getenv: fakeEnv(nil), Now: func() time.Time { return now }}.withDefaults()
	e := &env{root: r.dir, c: r.config(""), o: r.opts, owner: "o", repo: "app"}
	if v, err := e.visibility(); v != "private" || err != nil {
		t.Fatalf("404: %q %v", v, err)
	}
	status = http.StatusOK
	if v, err := e.visibility(); v != "private" || err != nil || calls != 1 {
		t.Fatalf("cached: %q %v, %d calls", v, err, calls)
	}
	now = now.Add(25 * time.Hour)
	if v, err := e.visibility(); v != "public" || err != nil || calls != 2 {
		t.Fatalf("expired: %q %v, %d calls", v, err, calls)
	}
	now = now.Add(25 * time.Hour)
	status = http.StatusForbidden
	if _, err := e.visibility(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("403: %v", err)
	}
	srv.Close()
	if _, err := e.visibility(); err == nil || !strings.Contains(err.Error(), "no cached answer") {
		t.Fatalf("offline: %v", err)
	}
	e.owner = ""
	if _, err := e.visibility(); err == nil || !strings.Contains(err.Error(), "no GitHub origin") {
		t.Fatalf("no origin: %v", err)
	}
}

func TestRun_whenVisibilityUnknown_thenScaffoldAndVisibilityFail(t *testing.T) {
	r := app(t)
	r.opts.Getenv = fakeEnv(map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_EVENT_PATH": "/nonexistent"})
	r.opts.API = "http://127.0.0.1:1"
	out, err := r.run(appShip)
	if err == nil || !strings.Contains(out, "FAIL visibility: cannot ask GitHub") ||
		!strings.Contains(out, "FAIL scaffold: repo visibility unknown") {
		t.Errorf("%v\n%s", err, out)
	}
	// ship.yaml's visibility stands in for the failed lookup: a note, no FAIL.
	out, err = r.run("visibility: private\n" + appShip)
	if err != nil || !strings.Contains(out, "ok visibility: GitHub lookup failed (cannot ask GitHub") ||
		!strings.Contains(out, "ship.yaml's visibility: private used") {
		t.Errorf("with visibility: %v\n%s", err, out)
	}
	if err := Init(r.dir, r.config(appShip), r.opts, false); err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Errorf("init: %v", err)
	}
}

func TestRun_whenSetupHasBlockComment_thenSkipped(t *testing.T) {
	r := app(t)
	r.write("ui/src/test/setup.ts", "/**\n * License header.\n */\n// and a line\n/* one */ "+appSetup)
	if out, err := r.run(appShip); err != nil || !strings.Contains(out, "ok ui\n") {
		t.Errorf("block comment: %v\n%s", err, out)
	}
	// The import inside the comment is no statement.
	r.write("ui/src/test/setup.ts", "/*\nimport \"@testing-library/jest-dom/vitest\";\n*/\nimport { vi } from \"vitest\";\n")
	if out, _ := r.run(appShip); !strings.Contains(out, "FAIL ui: first statement is not") {
		t.Errorf("commented import:\n%s", out)
	}
}

func TestRun_whenRateLimited_thenDeclaredVisibilityStands(t *testing.T) {
	status := http.StatusForbidden
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	r := app(t)
	r.opts.Getenv, r.opts.API = fakeEnv(nil), srv.URL
	out, err := r.run("visibility: private\n" + appShip)
	if err != nil || !strings.Contains(out, "ok visibility: GitHub lookup failed (GitHub API") {
		t.Errorf("403: %v\n%s", err, out)
	}
	// A lookup that answers and contradicts ship.yaml still fails.
	status = http.StatusOK
	out, err = r.run("visibility: private\n" + appShip)
	if err == nil || !strings.Contains(out, "FAIL visibility: visibility: private, GitHub says public") {
		t.Errorf("200: %v\n%s", err, out)
	}
}

func TestInit_whenDiff_thenNothingWritten(t *testing.T) {
	r := app(t)
	r.edit(scaffold.Release, "default: patch", "default: minor")
	r.out.Reset()
	err := Init(r.dir, r.config(appShip), r.opts, true)
	if err == nil || !strings.Contains(r.out.String(), "-        default: minor\n+        default: patch\n") {
		t.Fatalf("%v\n%s", err, r.out.String())
	}
	r.out.Reset()
	if err := Fix(r.dir, r.config(appShip), r.opts); err != nil {
		t.Fatalf("fix: %v\n%s", err, r.out.String())
	}
	if !strings.Contains(r.out.String(), "ship: wrote .github/workflows/release.yaml\n") {
		t.Errorf("fix:\n%s", r.out.String())
	}
	r.out.Reset()
	if err := Init(r.dir, r.config(appShip), r.opts, true); err != nil || r.out.Len() != 0 {
		t.Errorf("after fix: %v\n%s", err, r.out.String())
	}
}

func TestFix_whenManualLeft_thenListed(t *testing.T) {
	r := app(t)
	r.remove(scaffold.Dependabot)
	r.write("Makefile", "check:\n\tgo test ./...\n")
	r.write("AGENTS.md", "")
	r.out.Reset()
	err := Fix(r.dir, r.config(appShip), r.opts)
	out := r.out.String()
	if err == nil || !strings.Contains(out, "ship: wrote .github/dependabot.yaml\n") ||
		!strings.Contains(out, "FAIL scaffold: Makefile has its own check") || !strings.Contains(out, "FAIL agents:") ||
		strings.Contains(out, "FAIL dependabot") {
		t.Errorf("%v\n%s", err, out)
	}
}

// read returns p's content in the fixture.
func (r *repo) read(p string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, p))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

const ownTSNode = "{ \"own\": true }\n"

// A repo allowing its own ui/tsconfig.node.json by path: init writes the rest, keeps that one.
func TestInit_whenPathAllowedFileDiffers_thenKept(t *testing.T) {
	r := app(t)
	r.write("ui/"+scaffold.TSConfigNode, ownTSNode)
	r.edit(scaffold.Release, "default: patch", "default: minor")
	r.out.Reset()
	if err := Init(r.dir, r.config(appShip+allowScaffold("ui/"+scaffold.TSConfigNode)), r.opts, false); err != nil {
		t.Fatalf("%v\n%s", err, r.out.String())
	}
	if want := "ship: kept ui/tsconfig.node.json (allowed: own)\nship: wrote .github/workflows/release.yaml\n"; r.out.String() != want {
		t.Errorf("init:\n%s", r.out.String())
	}
	if r.read("ui/"+scaffold.TSConfigNode) != ownTSNode {
		t.Error("kept file overwritten")
	}
}

func TestInit_whenPathAllowedFileMissing_thenRestored(t *testing.T) {
	r := app(t)
	r.remove("ui/" + scaffold.TSConfigNode)
	r.out.Reset()
	if err := Init(r.dir, r.config(appShip+allowScaffold("ui/"+scaffold.TSConfigNode)), r.opts, false); err != nil ||
		r.out.String() != "ship: wrote ui/tsconfig.node.json\n" {
		t.Errorf("%v\n%s", err, r.out.String())
	}
}

func TestInit_whenPathlessAllow_thenWritten(t *testing.T) {
	r := app(t)
	r.write("ui/"+scaffold.TSConfigNode, ownTSNode)
	r.out.Reset()
	if err := Init(r.dir, r.config(appShip+"allow:\n  - { rule: scaffold, why: x }\n"), r.opts, false); err != nil ||
		r.out.String() != "ship: wrote ui/tsconfig.node.json\n" {
		t.Errorf("%v\n%s", err, r.out.String())
	}
}

// A kept file ship cannot write anyway: never counted, its kept line names the by-hand part.
func TestInit_whenKeptAndManual_thenNotCounted(t *testing.T) {
	r := app(t)
	r.write("Makefile", "check:\n\tgo test ./...\n")
	c := r.config(appShip + allowScaffold("Makefile"))
	r.out.Reset()
	err := Init(r.dir, c, r.opts, false)
	out := r.out.String()
	if err != nil || !strings.HasPrefix(out, "ship: kept Makefile (allowed: own); ") || strings.Count(out, "\n") != 1 {
		t.Errorf("init: %v\n%s", err, out)
	}
	line := out
	r.out.Reset()
	err = Init(r.dir, c, r.opts, true)
	if err != nil || r.out.String() != "ship: kept (allowed, not written):\n"+line {
		t.Errorf("-diff: %v\n%s", err, r.out.String())
	}
}

// -diff: what init writes first and counted, kept files by name after their header, not counted.
func TestInit_whenDiffAndKept_thenListedApart(t *testing.T) {
	r := app(t)
	r.write("ui/"+scaffold.TSConfigNode, ownTSNode)
	c := r.config(appShip + allowScaffold("ui/"+scaffold.TSConfigNode))
	r.out.Reset()
	if err := Init(r.dir, c, r.opts, true); err != nil {
		t.Fatalf("kept only: %v\n%s", err, r.out.String())
	}
	if out := r.out.String(); out != "ship: kept (allowed, not written):\n"+
		"ship: kept ui/tsconfig.node.json (allowed: own)\n" {
		t.Errorf("kept only:\n%s", out)
	}
	r.edit(scaffold.Release, "default: patch", "default: minor")
	r.out.Reset()
	err := Init(r.dir, c, r.opts, true)
	out := r.out.String()
	diff, header := strings.Index(out, "+        default: patch\n"), strings.Index(out, "ship: kept (allowed, not written):\n")
	if err == nil || diff < 0 || header < diff {
		t.Errorf("%v\n%s", err, out)
	}
}

// Conform is init's keeping's no concern: a path-allowed drift and a path-less allow report as before.
func TestRun_whenScaffoldAllowed_thenUnchanged(t *testing.T) {
	r := app(t)
	r.write("ui/"+scaffold.TSConfigNode, ownTSNode)
	for ship, want := range map[string]string{
		appShip + allowScaffold("ui/"+scaffold.TSConfigNode): "allowed scaffold: own\n",
		appShip + "allow:\n  - { rule: scaffold, why: x }\n": "allowed scaffold: x\n",
	} {
		out, err := r.run(ship)
		if err != nil || !strings.Contains(out, want) || strings.Contains(out, "FAIL") || strings.Contains(out, "kept") {
			t.Errorf("%v\n%s", err, out)
		}
	}
}

func TestParseOrigin(t *testing.T) {
	for u, want := range map[string]string{
		"https://github.com/trick77/ship.git\n": "trick77/ship",
		"git@github.com:ipverse/core.git":       "ipverse/core",
		"ssh://git@github.com/o/r":              "o/r",
		"https://gitlab.com/o/r.git":            "/",
		"https://github.com/o":                  "/",
		"https://github.com/o/r/x":              "/",
	} {
		if o, r := parseOrigin(u); o+"/"+r != want {
			t.Errorf("%q: %s/%s", u, o, r)
		}
	}
}

func TestAtLeast(t *testing.T) {
	for _, tc := range []struct {
		v, floor string
		want     bool
	}{{"1.27.0", "1.27", true}, {"1.27.9", "1.27", true}, {"1.28.0", "1.27", true}, {"2.0.0", "1.27", true},
		{"1.26.9", "1.27", false}, {"26", "26", true}, {"27", "26", true}, {"24", "26", false}} {
		if got := atLeast(tc.v, tc.floor); got != tc.want {
			t.Errorf("atLeast(%s, %s) = %v", tc.v, tc.floor, got)
		}
	}
}

// fixture is a repo of testdata/<dir>'s files.
func fixture(t *testing.T, dir string) *repo {
	t.Helper()
	src := filepath.Join("testdata", dir)
	files := map[string]string{}
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // the test's own fixture
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		files[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return newRepo(t, files)
}

// model reads types, not names: every way a scan reaches a field, credited to the struct declaring it, in its own
// package; go.modules read like go.dir, an unlisted module never.
func TestModel_whenRowTypes_thenFindingsByDeclaringFile(t *testing.T) {
	r := fixture(t, "model/rows")
	res := (&env{root: r.dir, c: r.config("go:\n  modules: [lib]\n")}).model()
	var got []string
	for _, f := range res.findings {
		got = append(got, f.what+" ("+f.file+")")
	}
	want := []string{
		"imports database/sql: model.go declares the rows, the store scans them (bad/model.go)",
		"calls Scan (line 13): model.go declares the rows, the store scans them (bad/model.go)",
		"calls Scan (line 14): model.go declares the rows, the store scans them (bad/model.go)",
		"User is a row type (scanned at api/api.go:13), declare it in model.go (domain/user.go)",
		"U is a row type (scanned at plain/builder.go:6), declare it in model.go (plain/builder.go)",
		"FV is a row type (scanned at plain/flow.go:48), declare it in model.go (plain/flow.go)",
		"N is a row type (scanned at plain/flow.go:51), declare it in model.go (plain/flow.go)",
		"T is a row type (scanned at plain/flow.go:57), declare it in model.go (plain/flow.go)",
		"X is a row type (scanned at plain/flow.go:54), declare it in model.go (plain/flow.go)",
		"CL is a row type (scanned at plain/more.go:47), declare it in model.go (plain/more.go)",
		"FE is a row type (scanned at plain/more.go:56), declare it in model.go (plain/more.go)",
		"G is a row type (scanned at plain/more.go:30), declare it in model.go (plain/more.go)",
		"ME is a row type (scanned at plain/more.go:50), declare it in model.go (plain/more.go)",
		"TB is a row type (scanned at plain/more.go:12), declare it in model.go (plain/more.go)",
		"P is a row type (scanned at plain/plain.go:9), declare it in model.go (plain/plain.go)",
		"CA is a row type (scanned at plain/shared.go:25), declare it in model.go (plain/shared.go)",
		"CB is a row type (scanned at plain/shared.go:28), declare it in model.go (plain/shared.go)",
		"SA is a row type (scanned at plain/shared.go:32), declare it in model.go (plain/shared.go)",
		"SB is a row type (scanned at plain/shared.go:34), declare it in model.go (plain/shared.go)",
		"CF is a row type (scanned at plain/third.go:51), declare it in model.go (plain/third.go)",
		"FW is a row type (scanned at plain/third.go:72), declare it in model.go (plain/third.go)",
		"IB is a row type (scanned at plain/third.go:6), declare it in model.go (plain/third.go)",
		"LB is a row type (scanned at plain/third.go:47), declare it in model.go (plain/third.go)",
		"PC is a row type (scanned at plain/third.go:85), declare it in model.go (plain/third.go)",
		"TF is a row type (scanned at plain/third.go:29), declare it in model.go (plain/third.go)",
		"V is a row type (scanned at plain/wrap.go:23), declare it in model.go (plain/wrap.go)",
		"W is a row type (scanned at plain/wrap.go:20), declare it in model.go (plain/wrap.go)",
		"appended is a row type (scanned at store/legacy.go:26), declare it in model.go (store/legacy.go)",
		"legacy is a row type (scanned at store/legacy.go:12), declare it in model.go (store/legacy.go)",
		`row type Note: no "Table: <name>" doc line (- when it maps no one table) (store/model.go)`,
		`row type Tag: no "Table: <name>" doc line (- when it maps no one table) (store/model.go)`,
		"H is a row type (scanned at store/named.go:16), declare it in model.go (store/named.go)",
		"M is a row type (scanned at store/named.go:19), declare it in model.go (store/named.go)",
		"Anon is a row type (scanned at store/nested.go:29), declare it in model.go (store/nested.go)",
		"Base is a row type (scanned at store/nested.go:19), declare it in model.go (store/nested.go)",
		"Inner is a row type (scanned at store/nested.go:19), declare it in model.go (store/nested.go)",
		"Rec is a row type (scanned at store/rec.go:8), declare it in model.go (store/rec.go)",
		"Row is a row type (scanned at lib/rows.go:9), declare it in model.go (lib/rows.go)",
		"missing: generate it with kit/schemadoc (TestSchemaDoc) (docs/schema.md)",
		"no schemadoc.Golden call in a test: docs/schema.md goes stale unchecked (TestSchemaDoc) (go.mod)",
	}
	if res.skip != "" || !slices.Equal(got, want) {
		t.Errorf("skip %q, findings:\n%s\nwant:\n%s", res.skip, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A module that does not build is one finding: its rows cannot be read.
func TestModel_whenLoadFails_thenOneFinding(t *testing.T) {
	r := fixture(t, "model/broken")
	res := (&env{root: r.dir, c: r.config("")}).model()
	load := slices.DeleteFunc(slices.Clone(res.findings), func(f finding) bool { return !strings.HasPrefix(f.what, "cannot load: ") })
	if len(load) != 1 || load[0].file != "go.mod" || !strings.Contains(load[0].what, "undefined") {
		t.Errorf("%+v", res)
	}
}

// Golden through an alias, in a module of go.modules, is the test; a repo of it all conforms.
func TestModel_whenSchemaDocAliasedInModule_thenOK(t *testing.T) {
	r := fixture(t, "model/rows")
	for _, f := range []string{"store/legacy.go", "store/nested.go", "store/rec.go", "api/api.go", "bad/model.go",
		"plain/plain.go", "plain/wrap.go", "plain/flow.go", "plain/builder.go", "plain/more.go", "plain/shared.go", "plain/third.go",
		"store/named.go"} {
		r.remove(f)
	}
	r.edit("store/model.go", "Table: Tags", "Table: tags")
	r.edit("store/model.go", "its table unnamed.", "its table unnamed.\n//\n// Table: notes")
	r.write("lib/model.go", "package lib\n\n// Row is a row of rows.\n//\n// Table: rows\ntype Row struct{ ID int64 }\n")
	r.edit("lib/rows.go", "// Row lives in a go.modules module: read like go.dir.\ntype Row struct{ ID int64 }\n", "")
	r.write("lib/schema_test.go", "package lib\n\nimport (\n\t\"testing\"\n\n\tsd \""+SchemadocImport+"\"\n)\n\n"+
		"func TestSchemaDoc(t *testing.T) { sd.Golden(t, nil) }\n")
	r.write(SchemaDoc, schemaDocHeader+"\n")
	r.write("AGENTS.md", agentsMD)
	res := (&env{root: r.dir, c: r.config("go:\n  modules: [lib]\n")}).model()
	if res.skip != "" || len(res.findings) != 0 {
		t.Errorf("%+v", res)
	}
}

// pgx is matched by import path: its module is not in reach of an offline test.
func TestDBImport(t *testing.T) {
	for p, want := range map[string]bool{"database/sql": true, "github.com/jackc/pgx/v5": true,
		"github.com/jackc/pgx/v5/pgxpool": true, "github.com/jackc/pgx/v5/pgtype": true, "github.com/jackc/pgx": true,
		"database/sql/driver": false, "github.com/jackc/puddle/v2": false, "example.com/sql": false} {
		if dbImport(p) != want {
			t.Errorf("%s: %v", p, !want)
		}
	}
}

// vite's own dist needs no outDir line: the want is skipped there, emptyOutDir's stays (vite's default empties it).
func TestViteWants_whenEmbedIsVitesDist_thenNoOutDirWant(t *testing.T) {
	r := newRepo(t, nil)
	e := newEnv(r.dir, r.config("ui:\n  embed: ui/dist\n"), r.opts)
	var lits []string
	for _, w := range e.viteWants() {
		lits = append(lits, w.lit)
	}
	if slices.Contains(lits, `"dist"`) || !slices.Contains(lits, "emptyOutDir: false") {
		t.Errorf("wants %q", lits)
	}
}

// A root UI (ui.dir .): init renders ./node_modules and ./dist, the rule reads them as node_modules and dist.
func TestDockerignore_whenRootUI_thenRenderedLinesPass(t *testing.T) {
	r := newRepo(t, map[string]string{"package.json": appPackageJSON})
	const ship = "ui:\n  dir: .\nimages:\n  - {}\n"
	if err := Init(r.dir, r.config(ship), r.opts, false); err != nil {
		t.Fatal(err)
	}
	if ig := r.read(scaffold.Ignore); !strings.Contains(ig, "\n./node_modules\n") {
		t.Fatalf("template no longer renders ./node_modules:\n%s", ig)
	}
	if fs := newEnv(r.dir, r.config(ship), r.opts).dockerignore().findings; len(fs) != 0 {
		t.Errorf("findings %v", fs)
	}
	r.write(scaffold.Ignore, "*\n")
	if fs := newEnv(r.dir, r.config(ship), r.opts).dockerignore().findings; len(fs) != 2 {
		t.Errorf("findings %v, want node_modules and dist", fs)
	}
}

// The findings follow the job names: the same FAIL lines in the same order on every run.
func TestForeignCleanup_whenManyJobs_thenOrderedByJobName(t *testing.T) {
	var wf strings.Builder
	var want []string
	wf.WriteString("on: push\njobs:\n")
	for i := range 30 {
		a := cleanupActions[i%len(cleanupActions)]
		fmt.Fprintf(&wf, "  job%02d:\n    steps:\n      - uses: %s@v1\n", i, a)
		want = append(want, "image cleanup by "+a+": use the cleanup-images caller")
	}
	r := newRepo(t, map[string]string{".github/workflows/prune.yaml": wf.String()})
	var got []string
	for _, f := range newEnv(r.dir, r.config(""), r.opts).foreignCleanup() {
		got = append(got, f.what)
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A workflow git still lists but gone from disk (tracked, deleted) is no workflow: no finding, no panic.
func TestRun_whenWorkflowTrackedThenDeleted_thenNoPanic(t *testing.T) {
	r := app(t)
	const p = ".github/workflows/old.yaml"
	r.write(p, "on: push\njobs:\n  x:\n    steps:\n      - uses: actions/checkout@v6\n")
	if _, err := gitx.Git(r.dir, "add", p); err != nil {
		t.Fatal(err)
	}
	r.remove(p)
	out, _ := r.run(appShip)
	if !strings.Contains(out, "ok workflows\n") {
		t.Errorf("no ok workflows:\n%s", out)
	}
}
