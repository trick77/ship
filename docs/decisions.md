# Decisions and measurements

Why the rules in `AGENTS.md` are what they are. Read the section before changing its area.

## Pins

- Tool versions ship runs or demands (golangci-lint default, govulncheck, trivy) live in `internal/pins`, nowhere else.
  A version Dependabot cannot read (a `with:` string, a Go const) needs an updater: `tracked` in internal/pins/update.
- GitHub's releases/download 504s intermittently, any version, unannounced (2026-11): stale cosign-installer v4.1.2 had no
  retry (v4.1.3 has), every image release failed.
- Auto-landed bumps (Pins, Dependabot) reach every consumer the same day, unchecked against their code (lint findings,
  trivy CVEs): wanted, a stale pin broke them all at once.
- Third-party actions by sha + version comment: they run beside packages/id-token: write, a tag can be moved. Dependabot
  moves both. binfmt/buildkit images (`with:`) stay on tags: nothing would move a pin. The sha of
  snok/container-retention-policy pins its action.yaml only: that runs its image by tag.
- npm versions never: Dependabot moves them per repo, an equality pin turns every bump PR red. conform wants the UI tools
  present at an exact version (save-exact). kit's version is never conform's: Dependabot moves it.
- UI lint is Oxlint, not ESLint (2026-12): typescript-eslint's peer range (`<6.1.0`) held every UI on TypeScript 6.
  Measured on loom, rongo and scener: the same findings, 0.3 s instead of 2-4 s. Biome rejected: React Compiler rules only
  as one nursery rule, every `eslint-disable` to rewrite. Prettier stays, oxfmt was beta.
- `.oxlintrc.json` turns `correctness` off and lists its rules: the default set grows with every Oxlint minor, a Dependabot
  bump would bring new findings. On beyond the default, because ESLint's recommended had them: `no-useless-assignment` and
  `no-undef` (JS files, tsc skips those; `env` names the globals, Oxlint reads no `/* global */` comment),
  `no-irregular-whitespace` in JSX text, templates and regexes.
- `--disable-nested-config`: Oxlint reads a `.oxlintrc.json` in any subdirectory, one there would switch the owned rules off
  for its tree with conform green.
- Go and Node are floors (`pins.GoMin`, `pins.NodeMin`), never equality: Dependabot moves builders up per repo; conform
  keeps go.mod = golang builder and CI node-version = node builder within a repo.
- ship's own `go 1.26` floor is x/tools'; consumers are at `pins.GoMin` anyway.

## golangci-lint

- Never the action's release binary: built with an older Go than consumers' go.mod (v2.14.0 binary = go1.27.0).
- `--allow-serial-runners`: several checks share one machine (Flow sandbox); golangci's default fails a second run after
  ~5 s on its lock.

## Go cache

check.yaml and release.yaml keep their own (`ship-go-<os>-<arch>-go<version>-<hash go.mod, go.sum>-<tool token>`), not
setup-go's.

- setup-go gave both one key: the release saved its small cache first (41 MB, trick77/ovh-restock, 2026-12-25), check hit
  it exactly and never saved its own (~400 MB). No restore-keys either: a go.sum bump, so every Dependabot Go PR, missed.
  golangci-lint (built from source, 51-54 s) was rebuilt on every run, gate 116 s.
- GitHub scopes a cache a PR run saves to that PR (`refs/pull/N/merge`); other PRs see the default branch's alone. So PRs
  restore and never save: ~400 MB each of the repo's 10 GB, for nobody.
- The release writes it: consumers never run check on master (Dependabot PRs and dispatch), Release is their only regular
  master run. It runs `ship lint` after releasing, only when the key is new.
- The tool token (`ship check -cache-key`, the golangci-lint version) is in the key: a cache is never overwritten, after a
  golangci bump the old key would hit exactly and never be saved again. Restore goes by prefix, so the old one still helps.
  `none`: a ship without the flag, the workflows' YAML is live before stable moves.
- A red check does not save: a half-built cache under the key would never be replaced. Nor does a failed warm-up (a proxy
  5xx during golangci-lint's download): `lint || lint -version`, red only when the linter does not build. A red lint alone
  saves: a release has no node, a go:embed of the UI build fails typecheck there.
- Go deletes build entries unused for 5 days, at most once a day (`trim.txt`). A restore brings back old mtimes and the old
  trim.txt, so the job's first go command deleted golangci-lint's build before lint ran (go1.27.5). Runs that cannot save
  write trim.txt anew; runs on the default branch let Go trim, else what they restore by prefix and save grows with
  every bump.
- Step timeouts on key, warm-up and save, the release job's above their sum with the release step's: continue-on-error does
  not cover the job's timeout, a multi-arch release (~28 min) would be cancelled by its warm-up after it is out.
- Stays cold: govulncheck's build and the test builds (-race, coverage), `ship lint` does not build them. Hence no
  govulncheck version in the token.

## Image build cache

- Exported by a second buildx call after the release, not by the build's own `--cache-to`. Measured on the agent image
  (2026-12-30): build 87 s, 54 s of it the export to the GitHub Actions cache, the image was pushed 47 s before the build
  command returned. Scan, signature, release and moving tags waited for it.
- The second call builds nothing: same builder, and labels, SBOM and provenance are in no step's cache key (buildx 0.39.1,
  every step CACHED).
- Exported after a red scan or signature too: the rerun with the fix builds warm.
- Noted per image right after its build: a later image's failed build keeps the earlier ones' caches.
- One 10 min budget for all images: one each could add up to the release step's 30 min timeout. A release already close
  to that can still be cut off during the export: it is out by then, the run red; a failed one's error is printed before
  the export too.
- A failed export only warns: it costs the next build time, nothing of the release.

## Release auto at a released HEAD

- Skipped, exit 0, with images too: two dispatches for one commit are harmless, so ship's CI dispatches after a Dependabot
  merge without looking for a run first. That lookup had a window of seconds (a run not listed yet) in which two jobs both
  dispatched, and was there only because a second `release auto` with images failed red "already tagged".
- Moving tags compared with the version by digest: the GitHub release is created before them, it alone would skip a
  release that died in between.
- Price: two Dependabot bumps landing close together run CI on master twice, each with the gate (~3 min, public repo).

## Repo of UI alone

`config.HasGo` false: `ui:`, no `go:`, no root go.mod in git's listing (an ignored one would make hook and CI disagree).
Narrow on purpose, a Go repo that forgot `go:` must still fail (any go.mod fails gomod; images, postgres:, a vuln caller
fail too). The workflows' go step mirrors it in awk (top-level keys, quoted or not, BOM dropped; Go must exist before ship
can run), for ship's own Go (stable, uncached: no go.sum). trick77/diagram (TS lib, `ui.dir: .`) is why.

## Dependabot canon

A changed dependabot.yaml makes GitHub run Dependabot in every consumer on push, schedule ignored: the weekday (2026-12-20)
and hour-spread (2026-12-22, v0.41.0) rollouts each opened the same bumps in ~27 repos within ~2h, a build storm. Hash and
salt: `dependabotSalt` in internal/scaffold.

## stable

Waits for `check`, not `release`: an agent image finding kept ship's release red for days (2026-12) with ship itself fine.

## FreeBSD package

- Written by ship in Go (stdlib tar + gzip), not by freebsd/pkg built on the runner: no C build per release, no new pin,
  testable byte for byte. Price: the format is ship's to get right.
- Format, read from freebsd/pkg's source at 2.10.0 and 1.17.5/1.19.2/1.21.3; supported: pkg 1.17 and later.
  - `pkg_open2` (libpkg/pkg.c) reads tar under any libarchive filter, entries starting with `+` first:
    `+COMPACT_MANIFEST`, then `+MANIFEST` (pkg_create.c), both JSON. Compact = all fields but files and scripts
    (`pkg_emit_object`).
  - `is_valid_abi` (libpkg/utils.c) is `fnmatch(package abi, system ABI)`: `FreeBSD:*:amd64` installs on every major
    version, a static Go binary has no libc to match.
  - `is_valid_os_version` fires on the annotation `FreeBSD_version` only: ship writes none.
  - `pkg_is_valid` requires origin, name, comment, version, desc, maintainer, www, prefix.
  - desc, scripts and file keys are url-decoded on read: `%` and non-ASCII are written as `%xx`, else a `%41` in a script
    comes out as `A`.
  - `files` maps path to the plain string `1$<sha256>`, as `pkg create` writes it; owner and mode are the tar headers'.
    Never the object form (`sum`, `uname`, `perm`): pkg before 2.4 (`pkg_set_files_from_object`, seen at 1.21.3 and
    2.3.0) takes a `sum` of exactly 64 characters only, drops this one (66) and dereferences the missing sum later.
  - `pkg add` wants a file extension.
- No `config` list yet, no consumer needs it. Price: an upgrade overwrites an edited packaged file (README: `.sample`).
- gzip, not zstd or xz: stdlib, and pkg reads every filter.
- No FreeBSD in CI: vmactions/freebsd-vm (374 stars) and cross-platform-actions/action (205) are under the bar for a new
  action. Tests read the package back (structure, manifests, checksums, ELF OS ABI), nothing installs it: that is a
  `pkg add` of the `-dry-run` file by hand.
- Draft first, then publish, as two explicit gh calls: gh's own draft-while-uploading could change with the runner's
  unpinned gh, and a published release without its asset is a 404 on `releases/latest/download`.
- The version variable is fixed (kit/version), no ship.yaml key: the linker ignores `-X` on a missing symbol silently, so
  check requires the import.
- Reproducible: every entry's mtime is HEAD's commit time, the gzip header has no timestamp.

## Deploy agent: managed stacks

- compose.yaml travels in an image label, not fetched from GitHub: private repos would need a token on the host, GitHub
  down would stop deploys, and one signed artifact covers image and file alike.
- State in the file itself, a marker line. Not in `.env`: it holds secrets, and loom loads `.env` whole into its
  container. Not an override file: the owner wants no extra file.
- The marker is the opt-in. Rejected: taking over every stack whose image carries the label, it would replace every
  existing file unasked.
- cosign as a binary in the agent's image, ~148 MB. Rejected: sigstore-go, 100 stars, under the bar (cosign: 6581).
- Sigstore's trusted root is baked in per agent version: verification needs the registry alone (proven: TUF, Rekor and
  Fulcio hosts blackholed, exit 0). Price: a key rotation needs a new agent image, until then it fails closed.
- The certificate's identity is ship's reusable release workflow for every consumer; the consumer shows in the
  workflow-repository claim only (decoded from ghcr.io/trick77/loom:0.19.7). Pinning the identity alone would accept any
  consumer's image.
- compose.yaml is written in place, not temp file + rename: a rename needs the directory mounted read-write, and `.env`
  is in it. Hence the write outlives an agent shutdown: killed halfway it would leave the file cut off.
- An approval of new rights names the commit, not the version: a version's tag can be built again from something else.
- `extends`, `include` and `build` are looked up in the parsed YAML, hence go.yaml.in/yaml/v3 in the agent: a text scan was
  bypassed through anchors and flow style, and compose's resolved config no longer shows the first two. Compose merges
  every `---` document of a file, so a second one is refused.
- Networks, volumes and dropped keys go by allowlists: `network_mode: none`, `internal` or a sandboxed runtime dropped is
  more on the host, not less.
- An approval does not cover a symlink in a path of the stack: a container that can write there chooses its target after
  the owner has read the path.
- Traefik labels in an image count like the compose file's: docker merges them into the container's, where Traefik reads
  them. Compared with the image the container runs, an unpinned ref may name a newer one already. A hook leaves no
  container: compared with its installed ref, if that has a digest.
- The same version again is `done` without `up` only if compose's config hashes equal the containers' labels: the file is
  unchanged after an `.env` edit. Compose 5.8.1 hashes `service:x` and `volumes_from` with the container id at `up`, not
  in `config --hash`: such a service never compares equal, one `up` too many is harmless.
- One image id can have several digests in its repository (a release run again pushes a new index over the same image),
  the first may be unsigned: every one is tried, 8 at most, the verified one is pinned.
- Third-party images may change without approval: else every Dependabot bump needs a hand on the host. They are pinned
  to the digest found at install, if a registry is known to have it: under docker's containerd image store one built on
  the host has a digest too, and pinned to that a prune would lose it for good.
- Images are pulled one by one, not by `compose pull --policy missing`: that pulls a present `:latest` all the same, and
  one built on the host is in no registry.
- The write helper gets the new content's hash: stdin of a docker client that died ends like a complete one.
- A not running service is accepted with `expect_version`, checked in the run: refused at the start, a release that
  crashes at start could be neither retried nor rolled back, and only the compose file tells whether a stack is managed.
- `up` gets no registry login: with the socket in the same container a compose file could read it. All images are pulled
  before.
