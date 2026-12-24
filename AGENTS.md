# AGENTS.md

Shared gate/hook/release tool. Consumers run it unpinned, branch `stable`: CI moves it to a master commit once `check`
passed there, and every repo's next push runs it. Change carefully, release deliberately.

**Before changing pins, action versions, golangci, the UI-only path or the Dependabot canon, read its section in
`docs/decisions.md`.**

- Gate here: `go run . check` before every push, by hand (ship is not a go tool of itself, `ship hooks` would gate with
  stable's ship). Flow clones: `.flow/setup.sh` installs a hook running the branch's own; Flow refuses a merge without.
  CI runs automatically here (public: free minutes), full gate on Linux.
- Release: automatic, CI on every master push (`release auto`: patch; docs/tests-only → none). Breaking
  `ship.yaml` or behavior change = minor: `Release: minor` + `Release-note: …` lines in the commit message, same
  PR (minor without note fails the run). Fallback by hand: the Ship release workflow (root: images build on GitHub
  only); a module also `go run . release <bump> -dir <m>`.
- Nested modules `kit/`, `kit/auth/`, `agent/`: own tags `<m>/vX.Y.Z`, only that module's commits (and their `Release:`
  lines) count. New module → ship.yaml `go.modules` + the literals in CI's release matrix and ship-release's options (a
  test keeps them equal).
- kit is base plumbing only (httpx, sqlitex, auth, run, …); libraries shared by apps go to trick77/toolkit.
  kit never moves out of this repo: the gate is built on its import path.
- Stable-sha resolver (`git ls-remote … refs/heads/stable | awk …`) runs before ship, so it is copied (check.yaml,
  release.yaml, vuln.yaml, hook.go, Makefile template, README); a test keeps the copies one. Hook script bytes
  changed = every clone's hook rewritten on its next push.
- Workflow YAML is live at the merge, before any CI: the reusable workflows are consumed `@master` and run the previous
  ship until stable moves (minutes; for good while master is red). A workflow must work with that ship too; keep
  workflow inputs and ship.yaml backward compatible.
- Never delete stable or move it back: without it no repo can push. It waits for `check`, never for `release`. The
  consumers' `@master` (caller `uses:`, AGENTS.md's hooks line) stays: changing it is a rollout for nothing.
- Dependencies stay minimal (stdlib, yaml, x/tools for conform's `model` type check): `go run ...@<sha>` builds
  them on every machine.
- golangci-lint runs via `go run ...@<ship.yaml lint>`, never the action's release binary.
- Pins: `internal/pins`, nowhere else; every one needs an updater (Dependabot, or `tracked` in internal/pins/update): a
  stale pin breaks every repo at once. Third-party actions by sha + version comment. Never pin npm versions or kit in
  conform; Go and Node are floors, never equality.
- Commit subjects + PR titles: Go style `area: what` (`hook: …`, `release: …`), gated, and the release notes.
- Conform (`ship conform`, check's first step) is the canon gate: a consumer's owned files are byte-equal to
  internal/scaffold's templates; change the canon there, never in a consumer. Exceptions: ship.yaml `allow` + why.
- Coverage: floors and patch share one line model.
- UI-only repos (`config.HasGo` false) are a narrow case on purpose: a Go repo that forgot `go:` must still fail. The
  workflows mirror it in awk: change both.
- dependabot.yaml canon: a change makes GitHub run Dependabot in every consumer at once (~27 repos, a build storm, twice).
  Bundle changes, rarely. Weekday hash and salt are frozen.
