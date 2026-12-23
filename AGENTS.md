# AGENTS.md

Shared gate/hook/release tool. Consumers run it unpinned, branch `stable`: CI moves it to a master commit once `check`
passed there, and every repo's next push runs it. Change carefully, release deliberately.

- Gate here: `go run . check` before every push, by hand (ship is not a go tool of itself, `ship hooks` would gate with
  stable's ship). Flow clones: `.flow/setup.sh` installs a hook running the branch's own; Flow refuses a merge without.
  CI runs automatically here (public: free minutes), full gate on Linux.
- Release: automatic, CI on every master push (`release auto`: patch; docs/tests-only → none). Breaking
  `ship.yaml` or behavior change = minor: `Release: minor` + `Release-note: …` lines in the commit message, same
  PR (minor without note fails the run). Fallback by hand: the Ship release workflow (root: images build on GitHub
  only); a module also `go run . release <bump> -dir <m>`.
- Nested modules `kit/`, `kit/auth/`, `agent/`: own tags `<m>/vX.Y.Z`, CI `release auto -dir <m>` per module,
  only that module's commits (and their `Release:` lines) count; first auto run cuts v0.1.0. Module list =
  ship.yaml `go.modules` (Parse cleans entries, `./kit/auth/` is `kit/auth`): CI's release matrix and
  ship-release's dispatch options are literals, a test keeps both equal to the cleaned list.
  kit is base plumbing only (httpx, sqlitex, auth, run, …); libraries shared by apps go to trick77/toolkit.
  kit never moves out of this repo: the gate is built on its import path.
- Stable-sha resolver (`git ls-remote … refs/heads/stable | awk …`) runs before ship, so it is copied (check.yaml,
  release.yaml, vuln.yaml, hook.go, Makefile template, README); a test keeps the copies one. Hook script bytes
  changed = every clone's hook rewritten on its next push.
- Workflow YAML is live at the merge, before any CI: the reusable workflows are consumed `@master` and run the previous
  ship until stable moves (minutes; for good while master is red). A workflow must work with that ship too; keep
  workflow inputs and ship.yaml backward compatible.
- stable waits for `check`, not `release`: an agent image finding kept ship's release red for days (2026-12) with ship
  itself fine. Never delete stable or move it back: without it no repo can push. The consumers' `@master` (caller
  `uses:`, AGENTS.md's hooks line) stays: changing it is a rollout for nothing.
- Dependencies stay minimal (stdlib, yaml, x/tools for conform's `model` type check): `go run ...@<sha>` builds
  them on every machine. `go 1.26` floor (x/tools' own; consumers are at `pins.GoMin` anyway).
- golangci-lint runs via `go run ...@<ship.yaml lint>`, never the action's release binary (built with an older Go
  than consumers' go.mod: v2.14.0 binary = go1.27.0). `--allow-serial-runners`: several checks share one
  machine (Flow sandbox); golangci's default fails a second run after ~5 s on its lock.
- Tool versions ship runs or demands (golangci-lint default, govulncheck, trivy) live in `internal/pins`, nowhere
  else. ship must never go stale, every repo runs it: a version Dependabot cannot read (a `with:` string, a Go
  const) needs an updater. GitHub's releases/download 504s intermittently, any version, unannounced (2026-11): stale
  cosign-installer v4.1.2 had no retry (v4.1.3 has), every image release failed. New pin → `tracked` in
  internal/pins/update. Auto-landed bumps (Pins, Dependabot) reach every consumer the same day, unchecked against
  their code (lint findings, trivy CVEs): wanted, a stale pin broke them all at once.
  Third-party actions by sha + version comment (they run beside packages/id-token: write; a tag can be moved),
  Dependabot moves both. binfmt/buildkit images (`with:`) stay on tags: nothing would move a pin. The
  sha of snok/container-retention-policy pins its action.yaml only: that runs its image by tag.
  npm versions never: Dependabot moves them per repo, an equality pin turns every bump PR red. conform wants the
  UI tools present at an exact version (save-exact), typescript < `pins.TypescriptCap` (typescript-eslint; dependabot's
  ignore renders from it). kit's version is never conform's: Dependabot moves it. Go and Node are floors
  (`pins.GoMin`, `pins.NodeMin`), never equality: Dependabot moves builders up per repo; conform keeps go.mod =
  golang builder and CI node-version = node builder within a repo.
  `internal/check/golangci.yaml` is the family's golangci config, byte-identical to the repos' old copies.
- Commit subjects + PR titles: Go style `area: what` (`hook: …`, `release: …`), gated, and the release notes.
- Conform (`ship conform`, check's first step) is the canon gate: a consumer's owned files are byte-equal to
  internal/scaffold's templates; change the canon there, never in a consumer. Exceptions: ship.yaml `allow` + why.
- Coverage: comment/blank lines never count (go/scanner, not a regex). Floors and patch share one line model.
- Repo of UI alone (`config.HasGo` false): `ui:`, no `go:`, no root go.mod in git's listing (an ignored one would
  make hook and CI disagree); narrow on purpose, a Go repo that forgot `go:` must still fail (any go.mod fails
  gomod; images, postgres:, a vuln caller fail too). The workflows' go step mirrors it in awk (top-level keys, quoted
  or not, BOM dropped; Go must exist before ship can run), for ship's own Go (stable, uncached: no go.sum).
  trick77/diagram (TS lib, `ui.dir: .`) is why.
- Dependabot's weekday = hash of the repo name: one shared failure (bad bump, new pin's lint finding, image CVE)
  otherwise turned every repo red the same day. Hash + salt frozen (a change moves every repo's day), salt measured.
  Changed dependabot.yaml canon = GitHub runs Dependabot in every consumer on push, schedule ignored: weekday
  (2026-12-20) and hour-spread (2026-12-22, v0.41.0) rollouts each opened the same bumps in ~27 repos within ~2h,
  a build storm. Bundle changes to it, rarely.
