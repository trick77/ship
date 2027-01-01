# ship

The gate, pre-push hook and release for the trick77 and ipverse Go repos, as one versioned tool instead of
scripts copied into every repo.

Also here: `kit/` (base plumbing for the apps: httpx, sqlitex, auth, …) and `agent/`, the deploy agent of a docker
host, image `ghcr.io/trick77/ship-agent` ([agent/README.md](agent/README.md)).

GitHub must never be first to find a failure. `ship check` runs everything CI checks, locally; the pre-push hook
runs it before every push; CI runs the same command on Dependabot's pull requests, which have no hook. Own ones are
skipped there, the hook had them, and an outside contributor's: nothing checks it before the merge.

## Use in a repo

Unpinned: every run is the ship on branch `stable`, the newest master commit ship's own CI passed (no pin to bump; CI
moves the branch forward minutes after a merge, a red master never reaches a repo). A proxy may lag on `@stable`:
resolve stable's sha on GitHub, as the hook does, and run that. The reusable workflows' YAML is called `@master` and
live at the merge.

```sh
ship() {
  local sha
  sha="$(git ls-remote https://github.com/trick77/ship refs/heads/stable | awk '$2 == "refs/heads/stable" { print $1 }')"
  printf '%s\n' "$sha" | grep -Eqx '[0-9a-f]{40}' ||
    { echo "ship: cannot resolve ship's stable on GitHub: '$sha' (git ls-remote, error above)" >&2; return 1; }
  go run "github.com/trick77/ship@$sha" "$@"
}
ship hooks   # once per clone: the pre-push hook (runs stable's ship on every push)
ship check   # the gate by hand
```

`ship.yaml` at the repo root (every key optional):

```yaml
base: master          # patch gate diffs against origin/<base>; release requires HEAD = origin/<base>
lint: v2.16.0         # golangci-lint, built by go run; leave unset: ship's version, the same everywhere
postgres: "17"        # go test gets postgres:17-alpine (or a tagged image: timescale/timescaledb:2.29.1-pg17, or compose:db: that root compose service's image), DSN in SHIP_TEST_DSN
shell: [hooks/pre-commit]   # shellcheck these too (*.sh and sh/bash shebangs are found by themselves)
patch: 75             # min coverage of changed lines, %
tag_prefix: ""        # "v" for a Go module
go:                   # omit with ui: and no go.mod at the root: a repo of UI alone, see below
  dir: .              # module dir, e.g. backend
  floor: 75           # min line coverage, %
  race: true
  coverpkg: ./...     # go test -coverpkg (cross-package attribution); e.g. ./internal/... to narrow, "" or null = none
  exclude: [cmd/]     # not counted by either coverage gate
  modules: [kit, kit/auth]   # nested modules (own go.mod), gated like go.dir; see below
  testflags: []       # go test alone: -gcflags -ldflags -asmflags -timeout -parallel -p -short -failfast -shuffle (-x=value)
ui:                   # omit for no UI
  dir: ui
  floor: 75
  build: npm ci && npm run build      # tsc -b && vite build: the typecheck; the only value conform passes
  lint: npm run lint                  # oxlint / prettier --check, the only value conform passes; "" = none, needs a ui allow
  test: npm run test -- --coverage --coverage.reporter=lcov --coverage.reporter=text-summary --bail=10  # must write lcov
  lcov: coverage/ui/lcov.info         # repo-relative, vite reportsDirectory "../coverage/ui" ("coverage/ui" for ui.dir .); SF: paths relative to ui.dir
  embed: backend/web/dist             # go:embed dir, emptied but for .gitkeep before ui.build (no make target for it); omit for none
steps:                # repo-specific checks, run after lint
  - { name: openapi lint, run: npx spectral lint api.yaml }
images:               # release builds these; none = tag + GitHub release only
  - { suffix: "", target: "", containerfile: Containerfile, platforms: [linux/amd64] }
  - { suffix: -agent, accept: [{ id: CVE-2026-1234, path: usr/bin/x, why: not called }] }   # scan findings let through, why required
  - { suffix: -tools, vendored: [{ path: usr/bin/y, why: copied from y's image }] }   # findings in that file only warn
  - { suffix: -worker, module: worker }   # one of go.modules: its release (-dir) builds it; needs a workflow running that
assets:               # release builds these and attaches them to the GitHub release; the repo's own release only, never -dir
  - kind: freebsd-pkg                 # the only kind; amd64, prefix /usr/local, root:wheel, no dependencies
    name: homeguard                   # package name, default: the repo's; the asset is <name>-freebsd-amd64.pkg
    comment: Network guard for OPNsense   # pkg's one-line summary, required
    desc: Longer text                 # default: comment
    main: ./cmd/homeguard             # Go main package, relative to go.dir; must import github.com/trick77/ship/kit/version (gets the version)
    bin: /usr/local/sbin/homeguard    # the binary's install path, 0755
    files:                            # src repo-relative, dst absolute, mode default "0644"
      - { src: packaging/freebsd/rc.d/homeguard, dst: /usr/local/etc/rc.d/homeguard, mode: "0755" }
    scripts:                          # pre-install, post-install, pre-deinstall, post-deinstall
      post-install: packaging/freebsd/post-install.sh
    message: packaging/freebsd/pkg-message   # file with the text pkg shows after the install
visibility: private   # conform checks it against GitHub's; unset = GitHub's
allow:                # conform exceptions, why required (see Conform)
  - { rule: distroless, image: -agent, why: smartctl needs root }
  - { rule: scaffold, path: ui/.oxlintrc.json, why: the thin-space number rule }
dependabot:           # ignores for ship's dependabot.yaml: under every entry of the ecosystem, why as a comment;
  ignore:             # an ecosystem the file has no entry for fails init and conform
    - { ecosystem: npm, dependency: mermaid, versions: [">=12.1.0"], why: drops a diagram type }
    - { ecosystem: gomod, dependency: example.com/pair, why: bumped by hand with its twin }   # no versions: all
  release: false      # true: an auto-merged bump of go.dir's go.mod/go.sum releases (auto); public Go repos only
  day: tuesday        # weekday of the weekly run; omit it: derived from the repo name
```

A platform other than amd64 builds under QEMU on the amd64 runner: every `RUN` in its stages is emulated, several
times slower, inside the release job's 30 minutes. Cross-compile Go on the build platform
(`FROM --platform=$BUILDPLATFORM golang…`, `GOOS=$TARGETOS GOARCH=$TARGETARCH`) so only the runtime stage is emulated.

`go.modules`: every nested Go module (a go.mod below the repo other than go.dir's, outside `testdata/` and
`vendor/`) is listed, or check fails: `go ./...` stops at a nested go.mod, so nothing else would build, lint or test
it. Each listed module gets go.dir's gates (mod verify, tidy, build, govulncheck, golangci-lint, go test with
`go.race`), its own floor at `go.floor` (a module is released and imported on its own: the root's lines never carry
it), and its changed lines in the patch gate; `go.exclude` applies, `go.coverpkg` is go.dir's alone. Entries are
cleaned like go.dir (`./kit/auth/` is `kit/auth`); one outside the repo (absolute or through `..`), the root or a
duplicate fails.

A repo of UI alone: `ui:` and no `go:` in ship.yaml, no `go.mod` at the root (a TypeScript library, `ui.dir: .`:
npm installs a git dependency from the repo root only). Every Go step of check prints `(no go)`, `ship lint` and
`ship vuln` too; the UI steps, its floor and the patch gate run. conform skips `golangci`, `gomod`, `kit`,
`handrolled` and `model`; init writes no vuln caller and no gomod dependabot entry. A `go.mod` anywhere (`testdata/`,
`vendor/` aside) fails check's go modules step and conform's `gomod`: a Go repo that forgot `go:`. `images:`
(`kit`), `postgres:` (`postgres`) and a leftover vuln caller (`workflows`) fail without Go. The Check and
Release workflows set up the newest stable Go for ship itself; release tags and publishes the GitHub release.

The Go coverage report lives in the git dir (`.git/ship/`), never in the tree. What the UI side writes there (the
test runner's coverage output, `node_modules`, the tsbuildinfo, the embed dir but its `.gitkeep`) is `.gitignore`'s
ship block, written by `ship init`.

Every check run, passed or failed, leaves a record in the git dir: `.git/ship/runs/<start ns>.json` (per worktree;
the newest 50 kept) with HEAD (and whether the work tree differed from it), each step reached and its outcome (`ship.yaml`'s steps by their own names), and the
tests the run saw fail, read from go test's and vitest's output (`--- FAIL:`, a timeout's running tests, ` FAIL  file >
test`). A tool that watches the gate takes them from there (Flow lists a project's flaky tests from them).

## Commands

| | |
|---|---|
| `ship check [-cache-key]` | conform, fetch, commit subjects, secret scan, ui embed, ui build, npm audit, go modules, gofmt, go mod verify, go mod tidy, build, assets (only with `assets:`), govulncheck, golangci-lint (incl. govet), ui lint, shellcheck, steps, postgres, go test (-race, coverage), ui test, floors, patch gate. `-cache-key`: print the token the Check and Release workflows' Go cache key ends in, check nothing |
| `ship conform [-fix]` / `ship init [-diff]` | the repo against ship's canon / write the files ship owns (see Conform) |
| `ship lint [-version]` | golangci-lint alone, at the version `ship check` runs: a Makefile's quick lint, no version of its own. `-version`: build it and print its version, lint nothing |
| `ship vuln` | govulncheck alone, at the version `ship check` runs, every module: the Vuln workflow's scan (weekly in public repos) |
| `ship hooks` | install the pre-push hook (respects core.hooksPath, never overwrites a foreign or symlinked hook) |
| `ship release [patch\|minor\|major\|auto] [-cache gha] [-dry-run] [-dir <module>]` | next version from tags, notes from the subjects since the last tag (grouped by area), tag (API), images pushed (version + sha), scanned and signed, GitHub release, then :MAJOR.MINOR, :MAJOR, :latest. `-cache gha`: image builds read the GitHub Actions cache; each built image's cache is exported after the release, or after the failure that stopped it, and a failed export only warns. No `images:` and no `ui:`: `go build ./...` before the tag (in `-dry-run` too). With `images:` only on a GitHub-hosted runner (the Release workflow); elsewhere `-dry-run` only. The Release workflow inherits the caller's permissions: `packages: write` and `id-token: write` only with `images:`. With `assets:` they are built before the tag (in `-dry-run` too, which keeps the files and prints their paths at the end) and attached to the GitHub release, below. `-dir`: a nested Go module, below |

Gates beyond the build and tests, all hard failures:

- golangci-lint: the family config embedded in ship (`internal/check/golangci.yaml`), unless the repo keeps its own
  `.golangci.{yml,yaml,toml,json}` between `go.dir` and the root.
- govulncheck (pinned, `go run`, `-show verbose`): a known vulnerability the module's code reaches fails; an
  unreached one in a required module is listed, never fatal (the release's image scan refuses a HIGH one with a fix:
  read the list before a release). The Check and Release workflows
  run the newest patch of go.mod's major.minor (the higher of its `go` and `toolchain` lines), not the exact
  version: a pinned `go 1.x.0` would fail CI on stdlib fixes a newer local Go already has. A vulnerability published
  after the last push: the Vuln workflow (`vuln.yaml`: public weekly + by hand, private by hand only, Actions
  minutes) runs `ship vuln`.
- npm audit (with `ui:`, in `ui.dir`, after ui build): `npm audit --audit-level=high --omit=dev`, a high or
  critical advisory in what the UI ships; dev dependencies only build it.
- `go mod tidy -diff`: go.mod/go.sum as tidy leaves them.
- `assets:`: the files it names are tracked regular files, `main` imports kit/version, and it builds for freebsd/amd64
  (`CGO_ENABLED=0`).
- Secret scan: the tree and every line and message the commits not yet on origin/<base> add, for API key shapes
  (`sk-`, `tp-`, `xai-`, GitHub, Slack and Telegram bot tokens, AWS key ids, Google API keys, PEM private keys) and
  `.env` files. A fixture line carrying `ship:allow-secret` passes.
- shellcheck -x on `*.sh`, sh/bash shebang files and `shell:`; needs `shellcheck` on PATH (GitHub's ubuntu runners
  have it).
- `postgres:`: `SHIP_TEST_DSN` set already (a server of one's own) is used as is; else check starts the container
  (docker, loopback, free port), waits for it and removes it after go test, on failure and on Ctrl-C too.
  `compose:<service>`: the image that service names in the root compose files (`compose*.yaml`,
  `docker-compose*.yaml`, `.yml` too), the one pin Dependabot's docker-compose ecosystem bumps; a missing service, no `image:`,
  `${VAR}`, no tag or two files disagreeing fail. A literal image a compose service names too fails conform.

TypeScript/React: `ui.build` is the typecheck (`tsc -b && vite build`), `ui.lint` runs Oxlint/Prettier, `ui.test`
runs vitest with coverage; its lcov feeds the UI floor and the patch gate for changed `.ts`/`.tsx` lines.
Playwright e2e goes in `steps`. ship's CI proves this on `testdata/ui`, a real React + TypeScript + vite +
vitest project (npm ci, typecheck, build, coverage, an untested `.tsx` change failing the patch gate).

Commit subjects: Go style (go.dev/doc/contribute), `area: what`, e.g. `hook: pin GIT_DIR before cd` or
`net/http, net/url: fix parsing`. No trailing period, at most 76 characters (a squash merge's ` (#N)` not
counted). Every non-merge commit on origin/<base>..HEAD is checked, `[bot]` authors (Dependabot) skipped,
`Revert "…"` and `fixup!` commits judged by what they wrap. The Check workflow adds a pull request's title
(`SHIP_PR_TITLE`, not a bot's, so ship's own alone): a squash merge makes it master's subject, a consumer's is checked
by nobody. A PR from a fork (`SHIP_PR_FORK=true`): the title alone, an outside contributor's branch subjects never reach
master. Release notes group by the first area.

`release auto`: patch, unless a commit message since the last tag has a line `Release: minor` or `Release: major`
(highest wins; a minor or major also needs a `Release-note: …` line, which goes above the notes, a bump by hand
too). The gate checks these lines on the branch: a typo, `release: minor` or `Release-Note: …` in a body included,
fails the push, never a release after the merge (which reads the exact spelling only). Nothing but
`*.md`, `LICENSE`, `*_test.go` and `testdata/` changed: no release, exit 0 (a file `assets:` names always counts). HEAD behind origin/<base>: skipped, the
newer push's run releases both. HEAD already released: skipped, exit 0, when its GitHub release is published and, with
images, every moving tag (`X.Y`, `X`, `latest`) is on the version's digest; otherwise, or when a lookup fails, refused,
the error says how to finish it (a bump by hand is always refused there). No previous tag: refused, the first one is cut
by hand. The last tag without a published GitHub release (a run killed after its tag, a draft) or a failed lookup of it: refused, the error says how to finish it
(or, with images, or with assets and no `tag_prefix`, give the number back); a bump by hand only warns and counts on from it. ship releases itself this
way from CI on every master push.

Images: OCI labels (`org.opencontainers.image.version`, `.revision` = HEAD, `.source`, `.created` = HEAD's commit
time, so a rebuild labels the same), an SBOM and `mode=max` provenance as attestations. After the push, trivy (pinned,
`internal/pins`) scans each image by digest: a HIGH or CRITICAL with a fix available fails the release and gives the
tag back (the pushed version + sha tags stay until the rerun overwrites them; the moving ones never move). An image
may accept a finding by the id trivy reports (`accept:` entries: `id`, `CVE-…` or `GHSA-…`; `why`, one plain line,
required; optional `path`, the file in the image as trivy names its target, e.g.
`usr/local/libexec/docker/cli-plugins/docker-compose`, else anywhere in the image): its scan ignores exactly those,
lists what it suppressed (a stale entry shows), and the release prints each with its why and keeps it in the release
notes. Any other finding still fails. Remove the entry once the fix ships. A binary copied ready-built from upstream
goes under `vendored:` (`path`, one file, no pattern; `why`): the scan that fails leaves the file out, a second one
lists its findings as warnings, and the release notes name it. A library's fix reaches such a binary only with
upstream's next build, so failing on it would block every release with nothing to do about it. Then
cosign signs each digest keyless, with the workflow's OIDC token: the caller grants `id-token: write` along with
`packages: write`. The identity is ship's reusable workflow, the caller is the certificate's workflow repository. Verify:
`cosign verify --certificate-identity https://github.com/trick77/ship/.github/workflows/release.yaml@refs/heads/master --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-repository <owner>/<repo> ghcr.io/<owner>/<repo>:<version>`.

Two more labels for a deploy agent: `io.github.trick77.ship.image`, the image's own name without a tag, on every image;
`io.github.trick77.ship.compose`, the release commit's root `compose.yaml` (gzip, base64), only when that file names one
of the repo's own images (`ghcr.io/<owner>/<repo>` or `…-<suffix>`). Over 96 KiB encoded the release fails before any
image is built.

Assets: built in a temp dir outside the repo before the tag is claimed, with `ui:` after emptying `ui.embed` and
running `ui.build`; a failure tags nothing. The GitHub release is created as a draft holding the files, then published:
`releases/latest/download/<name>-freebsd-amd64.pkg` never 404s on a new release. The name has no version, the package has
(`pkg info`). If creating or publishing the release fails: publish the draft if it holds the assets, else delete it, give
the tag back and rerun (with a `tag_prefix` the tag stays, a Go module's version may be out: count on with a bump by
hand); the error prints the commands. An upgrade (`pkg add -f`) replaces every packaged file without a backup: pkg merges
only files on its `config` list, which ship does not write. Ship a config as `<name>.sample` and let post-install copy it
when the real file is missing. Before the first release, `pkg add` the file `-dry-run` keeps on a FreeBSD
box: nothing in CI installs it ([docs/decisions.md](docs/decisions.md), FreeBSD package).

Nested Go modules (`-dir kit`; the Release workflow's `dir` input): tags `<dir>/vX.Y.Z` (`tag_prefix: v` required),
`go build` in the dir, notes and `Release:` lines from the commits touching it, `release auto` counts only its
changes, never those of a `go.modules` module nested below it (kit's release ignores `kit/auth/`); the root's
release ignores every `go.modules` module too, unless it has images of its own (a build context may copy them).
Images with `module: <dir>` are the module's: built by its release, tagged with its version (`:X.Y.Z`, no dir
prefix), rebuilt only by its changes (its dir and their Containerfiles); the root's release leaves them out. Not
the repo's "Latest" release. No go.mod in the dir: auto skips (CI can list a module before it merges). No previous
tag: auto cuts 0.1.0, nothing to confuse a nested module's prefix with. ship's CI releases `kit`, `kit/auth` and
`agent` (with the agent image) this way; `go.modules` gates them in check.

Patch gate: changed lines (committed, staged, unstaged, untracked) against the merge-base with origin/<base>,
intersected with the coverage reports; comment and blank lines never count. `[skip patch-coverage]` in a commit
message skips it (floors still apply). A report path that names no file of the repo, exactly spelled, fails the
gate (paths off: wrong `go.dir`, `ui.dir`, `ui.lcov` or vitest root); with a report broken or missing, the patch
gate does not run rather than pass over the other side alone. Scope is the reports': Go packages outside
`go.coverpkg` and UI files outside vitest's `coverage.include` are not measured. The default `./...` instruments
every package for every test binary, the slower run; `./internal/...` or `""` narrows it.

First push: the fetch of origin/<base> fails and origin answers `git ls-remote` with no branch (tags do not count),
or with others but not <base> while this push creates it (the pre-push hook's refs name `refs/heads/<base>`; by
hand, HEAD is on <base>): no base yet, check says so and goes on. Subjects, `Release:` lines and the secret scan's
history take every commit of HEAD; the patch gate every line of the tree (diffed against the empty tree), unless
any commit of HEAD carries `[skip patch-coverage]`, and a `Release-note:` in any of them satisfies a `Release:
minor`: an existing history pushed to a new remote brings its old ones along. Any other failed fetch fails check: no
origin, network, auth, or origin without <base> while the push is another branch's (push <base> first, or fix a
mistyped `base:`).

Pre-push: deletes and tags pass; anything else must be HEAD with a clean tree (check tests the tree), then
`ship check`. A tree with no `ship.yaml` in the index (a branch cut before ship) is refused: rebase it. A hook
ship installed that is not this ship's script is rewritten with it (renamed over, so the running hook is
unharmed; the old one kept as `pre-push.ship-old`), one line says so; a foreign or symlinked hook is never touched, nor
one with ship's script merged in below its own commands (above them it counts as ship's). Under `SHIP_CMD` (not
stable's ship) a stale hook only gets a warning.

Merging by hand: git sends the refs on stdin once, and ship's part gates nothing when it reads none. A command above
it that reads stdin (`git lfs pre-push`) gets a copy:

```sh
refs="$(cat)"
printf '%s\n' "$refs" | git lfs pre-push "$@" || exit 1
exec <<EOF
$refs
EOF
# ship's script from here on
```

At least its stable-sha lookup and the `go run "github.com/trick77/ship@$sha" pre-push "$@"` line, fed the refs. By that
line (or `ship pre-push`) check, conform and init know the hook runs the gate, and do not warn.

## Workflows

Reusable, for running the same commands on GitHub:

```yaml
jobs:
  check:
    uses: trick77/ship/.github/workflows/check.yaml@master      # inputs: go-dir, node-version, ui-dir, postgres (deprecated: ship.yaml postgres:)
  release:
    uses: trick77/ship/.github/workflows/release.yaml@master    # inputs: bump, go-dir, dir, node-version (assets: with ui: only)
  vuln:
    uses: trick77/ship/.github/workflows/vuln.yaml@master       # inputs: go-dir
  cleanup:
    uses: trick77/ship/.github/workflows/cleanup-images.yaml@master   # inputs: packages (JSON), keep, dry-run
```

## Conform

`ship conform` checks the repo against ship's canon, first in every `ship check` (so on every push): every
divergence the consumer audit found was a copied file that drifted or an adoption step forgotten. Hard fail, no warn
mode. One line per rule: `ok`, `FAIL <rule>: <what> (<file>)`, `allowed <rule>: <why>`, `skip <rule>: <why>` (a
library without images or UI skips what does not apply). `ship conform -fix` runs `ship init`, then conforms:
what is left is by hand.

`ship init` writes the files ship owns, rendered from `ship.yaml` and the repo (origin, visibility, Containerfiles):
`.github/workflows/ci.yaml`, `release.yaml`, `vuln.yaml`, `cleanup-images.yaml` (images), `.github/dependabot.yaml`,
`<ui.dir>/.oxlintrc.json`, `tsconfig.node.json` and `.npmrc` (UI), and in `.dockerignore` (images), `.gitignore`
(UI) and `Makefile` (apps, or one that exists) only the block between `# ship:begin` and `# ship:end`; the rest of
those three is the repo's. Owned means byte-equal. With `ui.embed` the `.dockerignore` block keeps the host's build
out of the context (the image builds its own) and the `.gitignore` block ignores it but `.gitkeep`. A repo line above
the block ignoring the embed dir itself (`backend/web/dist/`) would keep `.gitkeep` out whatever the block says:
`ship init` refuses it, drop the line.
The CI caller's `node-version` is the Containerfile's `node:N` builder major (26 without one): Dependabot moves the
builder, `ship init` moves CI after it. Dependabot updates kit and toolkit in one group of their own (v0.x: a minor may break),
both skip the 7-day cooldown (schedule stays weekly). npm has one group for patch and minor, one for majors: PRs
sharing a `package-lock.json` hold each other up. The weekday and hour (07:00-18:00 Europe/Zurich) are per repo,
hashed from the repo name, so a problem shared by all repos does not hit them all at once; a renamed repo gets another
slot (`ship init`). `dependabot.day` overrides (the hour is then 07:00), and without a GitHub origin it is required.
The CI caller's `dependabot` job squash-merges a routine Dependabot PR once the gate passed and GitHub can merge it,
and assigns the rest to trick77 (semver-major in the head commit's `updated-dependencies`, no update-type there and
the PR title's from/to differing in the leading number or several dependencies, no block at all, a `*-major` group, a
red gate, a failed merge). The merge starts no release, unless ship.yaml says `dependabot: { release: true }`: a
`release-bump` job then dispatches the repo's `release.yaml` with `bump=auto` on the base branch (a GITHUB_TOKEN merge
starts no push run, a push trigger there never fires); a second dispatch for the same commit is a skip, with images
too. It runs after every bump that job merged and asks what is
unreleased, not what this PR changed: a Dependabot commit since the repo's last release touched go.dir's own `go.mod`
or `go.sum`, so the next merged bump picks up one whose release was skipped (the base moved on before it ran). The
release holds everything since the last tag, but a `go.mod` change by hand alone starts none. A bump merged by hand (a
major) starts none at once: release it by hand, or the next bump that job merges does, with `auto`. So does one
reverted before its release: the commit still counts. No release yet: none is dispatched, the first is cut by hand. A nested module's
bump (`go.modules`) releases nothing. A failed job assigns the PR to trick77, a failed Release run does not. The accepted risk of merging across disjoint files extends to that release: no gate ran on the combined
tree. Off by default; an error in a private repo (it releases on the owner's word only) and in one without Go.
`ship init -diff` prints the difference, writes nothing, exits 1 when anything differs.
A `scaffold` allow naming a `path` keeps that existing file out of `ship init`/`-fix` (canon updates stop reaching
it until the allow goes; `-diff` lists it by name, never counted); conform still reports it as allowed.

| rule | what | allowable |
|---|---|---|
| `scaffold` | every owned file equals ship's template. The rules below read the owned files too; on one `scaffold` fails, not allowed, their findings are dropped (`ship init` rewrites it); an allowed diff keeps them | per `path` |
| `workflows` | ci/release callers, the vuln caller with Go (none without), the cleanup caller with images use `trick77/ship/.github/workflows/<x>.yaml@master`; release: `packages: write` and `id-token: write` (cosign) ⇔ images, bump options include `auto`; no image with `module:` (the caller releases the repo only, never `-dir`); no other image cleanup action, in any workflow | yes |
| `visibility` | GitHub's visibility (Actions event, else the API unauthenticated, cached a day in the git dir) matches `visibility:`; a failed lookup: `visibility:` stands (a note), unset = FAIL; public: no `if:` of CI's own (check.yaml skips every PR but Dependabot's, all in a fork); private: Dependabot-only `if:`, every npm/docker/docker-compose update grouped, ≤ 5 open PRs, no vuln schedule | yes |
| `dependabot` | `commit-message: { prefix: deps }` everywhere; gomod (go.dir, go.modules; with Go), github-actions, npm (UI), docker (Containerfile), docker-compose `/` (a root `compose*.yaml` naming an image by a version tag) present | yes |
| `containerfile` | per image: `ARG VERSION` into `-X github.com/trick77/ship/kit/version.Version=${VERSION}`, `-trimpath`, non-root final stage, a `RUN` fetching packages (apt-get, apk, …) in the final stage or a stage it is `FROM` with `ARG VERSION` before it and `${VERSION}` in it (`echo "packages: ${VERSION}" && apt-get …`: the release's build cache otherwise answers it with an old release's packages and the scan fails on fixes long shipped), builder `golang:X.Y` = go.mod's (its `module:`'s with one) and ≥ ship's Go floor (1.27), floating its patch (`golang:1.27-alpine`, never `golang:1.27.0-alpine`: the image gets the newest patch's stdlib, as CI does; a `@sha256:` digest on the floating tag passes, Dependabot moves it with every patch), builder `node:N` ≥ ship's Node floor (26), every base (not a stage, `scratch` or `${ARG}`) with a tag or digest (untagged = a floating `:latest` Dependabot cannot track) | per `image` |
| `distroless` | final stage on `gcr.io/distroless/` | per `image` |
| `dockerignore` | exists with images; excludes `<ui.dir>/node_modules` and `<ui.dir>/dist` | yes |
| `ui` | `ui.build: npm ci && npm run build` (check empties `ui.embed` itself), `ui.lint: npm run lint`; scripts exactly `build` = `tsc -b && vite build`, `lint` = `oxlint . --disable-nested-config --max-warnings 0 --report-unused-disable-directives && npm run format:check`, `format` = `prettier --write 'src/**/*.{ts,tsx,css}' '*.ts'`, `format:check` = `prettier --check …` (same globs), `test` = `vitest run`; devDependencies `typescript`, `prettier`, `oxlint` present at an exact version (no range; the version is the repo's); .oxlintrc.json; no ESLint: no package with `eslint` in its name (`oxlint-*` passes), no `eslint.config.*` or `.eslintrc*` in `ui.dir`; tsconfig.json references `./tsconfig.node.json`; vite.config.ts: `defineConfig` from `vitest/config`, `globals: true`, `setupFiles: ["./src/test/setup.ts"]`, `reportsDirectory: "../coverage/ui"` (`"coverage/ui"` for `ui.dir: .`), with `ui.embed` its path from `ui.dir` (`"../backend/web/dist"`, the `outDir`; vite's own `dist` needs no line) and `emptyOutDir: false` (explicit); `src/test/setup.ts`'s first statement `import "@testing-library/jest-dom/vitest";` | yes |
| `golangci` | no `.golangci.yaml`/`.yml` in the repo: ship's config is the family's | per `path` |
| `gomod` | `go x.y.z` ≥ 1.27.0 in go.dir and every go.modules module; kit's version is Dependabot's to move | yes |
| `kit` | a repo with images requires kit, in each image's go.mod (its `module:`'s with one) | yes |
| `handrolled` | no `internal/version` package, `/health`, `/healthz` or `/readyz` route (a method pattern such as `"GET /healthz"`, or a `Handle`/`HandleFunc` argument; a URL such as `LocalURL(addr, "/healthz")` is none, nor a route in a file that calls `httpx.Health` (a mount of kit's probes, e.g. under a prefix); another router's methods and a path held in a constant are not seen), `signal.Notify`/`NotifyContext`, `github.com/coreos/go-oidc` import outside tests: kit (kit/auth) has them | per `path` |
| `model` | a row type, a named struct declaring a field a row's `Scan(…, dest ...any)` fills (type-checked: `sql.Row(s)`, pgx rows, a DBTX interface, a pool field, an own scanner, the module's own package `Scan` func, a method expression, a `row.Scan` handed on as a func value; bufio's `Scan()`, `fmt.Scan` and a `sql.Scanner`'s `Scan(any)` fill no row; pgx's `ForEachRow` scans slice counts too): `&x.F` among its dest arguments, also inside a wrapper there such as `timeAt(&p.At)` or a conversion, and the elements of a `[]any` that reaches it, followed through locals, fields, `append`, a dest builder's return (a tuple's too, a generic one's, one called on an interface or passed as a func value), a helper's parameters, a closure's too (`scanRun(rows, &x.F)` forwarding `extra...`), and a builder's pointer parameters (`stamps(&p.At)`); a `[]any` reaching no Scan (a query's arguments) fills nothing, but a builder one Scan reaches counts at every call (not context-sensitive); a slice in a map or an index is unseen; model.go's Scan check counts a row's Scan only (bufio's is no database code); `&x.y.F` and a promoted field credit the struct declaring the field), is declared in its own package's `model.go`, its doc comment a line `Table: <name>` (`[a-z0-9_]+`, a table or view; a join's row names the table one value stands for; `-` for none: an aggregate or DISTINCT); a `model.go` imports neither and calls no `Scan`. Type-checked (go/packages, go.dir and go.modules, no tests; a package that does not load is one finding): exported and unexported types alike, a function-local one exempt, another module's never. A row a helper fills without a `&x.F` in sight (`pgx.RowToStructByName`, reflection) is unseen. And the schema: `docs/schema.md` exists, its first line kit/schemadoc's header (generated, never by hand; only the prefix up to `do not edit.` and the closing `-->` are checked, so a doc from an older kit conforms); a non-generated `_test.go` of a checked module calls `schemadoc.Golden(` (else the doc goes stale unchecked; finding on the first such module's go.mod); AGENTS.md mentions `docs/schema.md`. No `database/sql` or pgx import: skip, the schema checks too (per module: one scanning only through another module's interface is skipped) | per `path` |
| `agents` | AGENTS.md has the commit-subject line and the hooks line (not in ship itself) | yes |
| `postgres` | `compose:<service>` resolves; a literal `postgres:` (a version too) names no repository a root compose service's `image:` names (`duplicates compose service <s>'s image, use compose:<s>`): two pins drift | yes |
| `compose` | no security option with `:` as separator (deprecated, dockerd warns on every container create): `no-new-privileges:…` anywhere, `apparmor:`, `seccomp:`, `label:` as a `security_opt` entry; write `no-new-privileges=true`. Every compose file at any depth (`compose*.yaml`, `docker-compose*.yaml`, `.yml`, also with `.tmpl` or `.example` appended), read line by line, comments aside | per `path` |

An exception lives in `ship.yaml`'s `allow:`, its why required (an entry without one fails the parse).

## Adopting ship

A repo moving to ship, in one PR (its own subject already Go style: the new gate checks it):

1. `ship.yaml` at the root: only the keys that differ from the defaults above.
2. `ship init`: the workflow callers, dependabot, the `.dockerignore`, `.gitignore` and `Makefile` blocks, the UI's Oxlint config,
   tsconfig.node.json and .npmrc. Drop the repo's own gate scripts and hooks.
3. `ship conform`: what init cannot write (Containerfile, package.json scripts and devDependencies, vite config, kit, AGENTS.md)
   by hand, or an `allow` entry with its why. AGENTS.md, verbatim with the repo's own areas:
   ``- Commit subjects + PR titles: Go style `area: what` (`<area>: …`, `<area>: …`), gated by ship; release notes list them by area.``
   ``- Fresh clone: `make hooks` before the first push (no Makefile: `go run github.com/trick77/ship@master hooks`; check, conform and init install it too); without the pre-push hook a push skips the gate.``
4. `ship hooks` in every clone. `.git/hooks` is in no commit, so conform cannot see it: `ship check`, `conform` and
   `init` run by hand (not in CI, not in ship itself) install it in a clone that has none, a hook ship cannot write
   (core.hooksPath elsewhere, a foreign pre-push) is a warning.
5. `ship check` green locally, then push: the hook runs it.
