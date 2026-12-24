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
  present at an exact version (save-exact), typescript < `pins.TypescriptCap` (typescript-eslint; dependabot's ignore
  renders from it). kit's version is never conform's: Dependabot moves it.
- Go and Node are floors (`pins.GoMin`, `pins.NodeMin`), never equality: Dependabot moves builders up per repo; conform
  keeps go.mod = golang builder and CI node-version = node builder within a repo.
- ship's own `go 1.26` floor is x/tools'; consumers are at `pins.GoMin` anyway.

## golangci-lint

- Never the action's release binary: built with an older Go than consumers' go.mod (v2.14.0 binary = go1.27.0).
- `--allow-serial-runners`: several checks share one machine (Flow sandbox); golangci's default fails a second run after
  ~5 s on its lock.
- `internal/check/golangci.yaml` is the family's config, byte-identical to the repos' old copies.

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
