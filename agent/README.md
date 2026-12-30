# ship-agent

The deploy agent of one docker host: it lists the host's compose services and runs `docker compose pull` + `up`
for one of them on request. Image `ghcr.io/trick77/ship-agent`, built from this module (`agent/Containerfile`) by
its release: tags follow `agent/vX.Y.Z`, not ship's version.
It writes one thing on the host, the `compose.yaml` of a stack switched to "Managed stacks"; a request never names an
image, a path or an argument, only a project, a service and a version.

## API

Every route wants `Authorization: Bearer <token>`.

| Route | Body | Answer |
| --- | --- | --- |
| `GET /v1/inventory` | | `{version, host, targets: [...]}`: every compose service with `project`, `service`, `image`, `image_id`, `version` (label `org.opencontainers.image.version`), `state`, `deployable`, `reason`, `last_deploy` |
| `POST /v1/deploys` | `{"project", "service", "expect_version", "request_id"}` | 202 with the deploy (`id`, `state`, `before`, `after`, …); 200 for a replayed `request_id` |
| `GET /v1/deploys/{id}` | | the deploy, `log` holds the tail of compose's output (stderr and stdout, failed or not) |

Status codes: 400 malformed body or invalid `request_id`; 401 no or wrong token; 403 the caller's address is not in
`BACKEND_ALLOW_FROM`; 404 unknown route, service or deploy id; 409 a deploy of the same project is in progress, or
the `request_id` names a run of another project/service; 422 the service is not deployable, `{"error": "not deployable", "reason": "<reason>"}`.

`request_id` (optional, at most 128 bytes of printable ASCII without spaces) makes a start safe to re-send after a
lost reply or a caller restart: while the agent still holds the run that id started (running or ended), the repeat
gets that run back with 200 and starts nothing. Runs live in memory, 50 at most: a new run drops the oldest finished
one, running ones are always kept. The guarantee ends with an agent restart or once the run has aged out.

`host` is the docker daemon's name (`docker info`), the agent's hostname when docker cannot tell.

States: `queued` → `pulling` → `starting` → `done`, or `failed` (with `error`). A run first asks compose which image
ref the service names now (`compose config --format json`; a changed `.env` can name a new tag), then pulls and starts
that ref. `expect_version` set: after the pull, the ref's version label must match (a leading `v` ignored), else
the run fails and the ref is pointed back at the image it named before the pull (none when it was absent or is a
digest), so no later `up` picks up the rejected pull; the same when the pulled image cannot be inspected, or when the
pull itself fails or is cancelled after the ref moved, unless the ref then names an image of the expected version
(another project's deploy may have pulled it). When docker cannot tell the image before the pull, the run fails
without pulling (`image before pull: …`).
After `up` the running image's label must match too (`pull_policy: always` pulls again), else, or when that image cannot
be inspected (`after: inspect: …`), the run fails and the service stays on what `up` started.
Stopping the agent fails a run that has not reached `up`; an `up` already running is left to finish. So is one that
takes longer than `BACKEND_WAIT_TIMEOUT` plus a minute: its run fails (`up: still running after …`), and the project's
next deploy first waits for it, just as long at most, after an agent restart too. Still running then, it counts as
hung: the agent removes it, logs a warning and goes on. When docker cannot list, wait for or remove it, the deploy
fails (`earlier up …`). Deploys are kept in memory only.

A managed stack (see there) differs: `expect_version` is required and exact (`1.2.3`, a leading `v` ignored), the whole
project is updated whatever service was named, nothing is re-tagged. `done` with an empty `after` when the named service
is not part of the release, and with a version other than the release's when it runs a third-party image there (the log
says so).

A service that is `not_running` and otherwise deployable is accepted with an `expect_version`: a release that crashes at
start must not block its own retry or rollback. Only the run sees whether the stack is managed; an unmanaged one fails
(`deploy: service not deployable: not_running`). Without `expect_version` it is a 422.

`/healthz` and `/readyz` (the docker daemon answers) need no token and answer only a loopback caller without
forwarding headers (`/agent -healthcheck` inside the container, the image's `HEALTHCHECK`); anyone else gets 404.

## Deployable

A service is deployable when, checked in this order (`reason` otherwise):

1. it is not the agent itself (`self`);
2. it runs (`not_running`; see "API" for a managed stack);
3. it carries compose's labels and `ship.deploy=true` (`no_label`); `image_unread` when it does, but docker could not
   inspect its image, so the label may be the image's: usually passing, the agent's log has the cause;
4. its working dir is below `BACKEND_STACKS_DIR` (`outside_stacks`);
5. its compose and env files are inside the working dir (`files_outside_stack`).

Opt in per service:

```yaml
services:
  app:
    image: ghcr.io/you/app:latest
    labels:
      ship.deploy: "true"
```

The label must be set in the compose file. Never bake `ship.deploy=true` into an image: the agent cannot tell the two
apart and reports `no_label`, even when the compose file sets it too.

## Managed stacks

A stack whose `compose.yaml` ends in the agent's marker line follows its repo's releases: a deploy installs the compose
file the release's signed image carries, own images pinned to version and digest. No line, no change: such a stack
deploys as above.

Switch on, by hand:

```sh
cd <stack> && printf '\n# ship-agent: owner/repo\n' >> compose.yaml
```

The first deploy replaces the file: compare local edits with the repo's `compose.yaml` first. `.env` stays yours, never
written.

The marker is the last line, once:

```
# ship-agent: <owner>/<repo>[ <version> sha256:<hash>][ allow <commit>]
```

The agent writes version and hash; the hash covers the file, repo and version. An edited file fails the next deploy
(`compose.yaml has local changes`). To take a changed file over, cut the line back to `# ship-agent: owner/repo`; the
next deploy replaces it.

A deploy:

1. pulls `<image>:<version>` of the service's own image (`ghcr.io/<owner>/<repo>` or `…/<repo>-<suffix>`), checks its
   signature and labels, takes the compose file out of its label;
2. does the same for every other own image the file names, a hook's too; own images must stand there as `:latest`, all
   must come from one commit and carry the same file. `…/<repo>-<suffix>` written any other way is refused, unless its
   source label does not name this repo: then it is another repo's and third-party;
3. resolves the new file with the stack's `.env`: a missing required variable fails here;
4. pulls the third-party images missing on the host, one by one (one that is there stays, `:latest` too), and checks what
   the release may do on the host (below);
5. pins third-party images to their digest when a registry has it: just pulled, pinned so in the installed file, or a
   pull by digest works. Any other (built on the host) stays as it is, the log says so; so does one named through a
   variable;
6. writes `compose.yaml`, unless it changed since the deploy began;
7. runs `up -d --wait --remove-orphans --pull never` for the whole project.

A failure before 6 leaves file and containers as they were. After 6 the new file stays: deploy the same version again
(pulls what is missing, brings the installed file up once more), or another one, even when the release crashed at start.
A version that is installed, every service of the file running and healthy, created from the config as it resolves now
(an edited `.env` changes it), its last deploy `done`, is `done` at once. With a service that uses another's network, ipc
or volumes (`service:x`, `volumes_from`) `up` runs every time.

### Checks

- Signature: cosign, keyless, against the Sigstore root baked into the agent's image. Signed by ship's release workflow
  on ship's master, run for `<owner>/<repo>` on its master at the commit in the image's label. No setting turns it off.
- Digest: what was verified is what the file names, a tag moved later changes nothing.
- Labels, trusted only once the signature holds: version, image name, source repo, commit, compose file.
- Rights: only what the new file asks for beyond the installed one needs approval. Free: images (a hook's too), commands,
  environment, healthchecks, limits, the stack's own plain networks (at most `internal` and `labels` set) and volumes (at
  most `labels`), read-only and other mounts of the stack's own files that no container can write to, `env_file` and
  `label_file` from among them; dropping capabilities,
  ports, devices, `privileged`, and `network_mode`, `pid`, `ipc` or `userns_mode` that shared the host's (the first three
  also another container's). Needs approval: anything else, e.g. new `ports`, `cap_add`, `privileged`, `devices`, a mount
  from elsewhere, of the docker socket, of `.env` or another env file compose gets, an external network or another alias or
  address on one, a subnet, `internal` dropped, another network for a service that was on `internal` ones only, another
  group in `user`, a hook changed in more than its image, Traefik labels added, changed or removed, Traefik labels a new
  image, a hook's too, brings along itself, hardening or isolation dropped (`network_mode: none`, `ipc: private`,
  `runtime`), `ulimits`, `sysctls`, `logging` or `dns` changed or removed. Never: `build`, `extends`, `include` (looked up
  in the parsed YAML, one document per file), a symlink in a path of the stack it newly uses, approved or not.

New rights fail the deploy; the error names the commit, the log lists them all. Approve by appending it to the marker,
then deploy again:

```
# ship-agent: owner/repo 1.2.3 sha256:… allow <commit>
```

The next written file drops the approval. A rollback to a version with more rights needs one too, one to a
version with fewer does not.

### What it does not protect against

- Write and release access to the app's master: that release is validly signed. The rights check keeps it off the host,
  not off the stack's own data and secrets.
- trick77/ship's master and the agent's image: the trust anchor.
- The deploy token starting an older genuine version.
- Third-party images: unsigned, pinned to the digest found at install time, not at all when no registry has it.
- root on the host: the hash catches accidental edits, no attacker.

## Environment

| Variable | Default | |
| --- | --- | --- |
| `BACKEND_DEPLOY_TOKEN` | | the bearer token, at least 32 bytes; or |
| `BACKEND_DEPLOY_TOKEN_FILE` | | a file holding it (one of the two, never both) |
| `BACKEND_STACKS_DIR` | required | absolute host path below which deployable stacks live |
| `BACKEND_ADDR` | `:8080` | listen address |
| `BACKEND_ALLOW_FROM` | everyone | addresses and CIDR networks let in, comma-separated (see "Allowed callers") |
| `BACKEND_DOCKER_SOCKET` | `/var/run/docker.sock` | host path of the docker socket, mounted into the helper |
| `BACKEND_DOCKER_CONFIG_FILE` | | host path of a docker `config.json` with registry logins, for private images (see "Private images") |
| `BACKEND_WAIT_TIMEOUT` | `2m` | `compose up --wait` timeout |
| `BACKEND_HELPER_IMAGE` | the agent's own image | image the helper runs; a ref the daemon can pull, not an id; must carry the agent and cosign at the agent image's paths |
| `LOG_LEVEL` | info | |

## Helper container

The agent runs as uid 65532 with only the docker socket. A stack's `.env` is often mode `600 root`: the agent cannot
read it, and compose must. So each compose call (`config`, `pull`, `up`) runs in a short-lived helper container
from the agent's own image: `docker compose` as root with only `DAC_READ_SEARCH` (read any file, write none),
`--read-only`, `--network none` (the daemon pulls, not the helper), `no-new-privileges`, the stack dir mounted
read-only at its host path, `--log-driver none` (`config` prints the stack's environment values). Its labels
`ship.deploy.project` and `ship.deploy.step` are how a later deploy finds an `up` still running.

Further helpers get neither the socket nor, but for one, a network. Every deploy: the agent's own binary reads the
compose files, to look for the marker. Managed stacks: it looks for symlinks; it writes `compose.yaml` with
`DAC_OVERRIDE`, that one file mounted and nothing else; cosign checks signatures, with network and registry login but
without the stack's files.

The helper's image is named `repo@digest` (the agent's own, read at start): no container keeps it between deploys,
so a prune or a newer pull of the agent's tag may drop it. A deploy pulls it back first, under the pull timeout. An
id could not be pulled; every deploy failed at `config` with `No such image` until the agent was recreated. An
image with no registry digest (built on the host) still runs by id, never by its tag: a tag may name another image
by then, and the helper runs as root with the socket. Under docker's containerd image store a locally built image does
get a digest, one no registry knows: the helper runs by it, but a prune drops it for good, so such an agent needs
`BACKEND_HELPER_IMAGE` or an image from a registry.

The helper gets none of the agent's environment. Compose interpolates `${VAR}` from its own process env before
`.env`, so a stack must take its variables from its files (`.env`, `env_file:`), not from a shell environment
exported when it was first started.

## Allowed callers

`BACKEND_ALLOW_FROM=203.0.113.9,2001:db8::/64` lets in only these addresses, in addition to the token; anyone else
gets 403. List the caller's IPv4 and IPv6 address: it may use either. With a compose file of your own, hand it on
in the agent's `environment`: in `.env` alone it never reaches the container. The `started` log line names the active list as `allow_from`.

The address is the one the proxy in front reports (the last `X-Forwarded-For` entry). Before setting it, read in the
proxy's access log what it sees: docker's port forwarding can hide IPv6 callers behind the bridge's gateway address,
and allowing that one allows them all. The list holds only behind exactly one proxy that appends to the header: never
publish the agent's port. Whoever reaches the agent directly, a container on the proxy's network too, can forge the
header; then only the token stands in the way.

## Private images

`BACKEND_DOCKER_CONFIG_FILE=/root/.docker/config.json` in the agent's `environment` lets a deploy pull with the
host's own `docker login`. It is a host path: do not mount the file into the agent, which never reads it. Only the
helpers of `pull` and `up` get it, read-only, in a managed stack those of `pull` and of the signature check, not `up`; a
later `docker login` counts from the next deploy, without a restart.

The login must stand in the file itself (`auths`): the helper has no credential helpers (`credsStore`,
`credHelpers`). For ghcr.io use a token with `read:packages` and nothing else. A missing file fails every pull,
public images too.

## Compose file

[`compose.yaml`](compose.yaml) runs the agent behind Traefik, the same file on every host:

```sh
curl -fsSLO https://raw.githubusercontent.com/trick77/ship/master/agent/compose.yaml
```

This overwrites a `compose.yaml` already there: first move values written into it (`BACKEND_ALLOW_FROM`,
`BACKEND_DOCKER_CONFIG_FILE`, the entrypoint, the certresolver) to `.env`, else they are silently off. Then
`docker compose pull && docker compose up -d --wait`: without the pull an older cached image ignores new variables.
Check `allow_from` in the `started` log line.

`.env` next to it holds what differs:

```dotenv
PUBLIC_FQDN=box.example.com
DOCKER_GID=988
PROXY_NETWORK=traefik
TIMEZONE=Europe/Zurich
BACKEND_STACKS_DIR=/srv/stacks
# optional
BACKEND_ALLOW_FROM=203.0.113.9,2001:db8::1
BACKEND_DOCKER_CONFIG_FILE=/root/.docker/config.json
TRAEFIK_ENTRYPOINT=websecure
TRAEFIK_CERTRESOLVER=letsencrypt
```

`PUBLIC_FQDN`: the host's public name; the agent answers below `/ship-agent` on it.
`DOCKER_GID`: the docker socket's group (`stat -c %g /var/run/docker.sock`).
`PROXY_NETWORK`: Traefik's docker network, default `traefik`.
`TIMEZONE`: a TZ database name, the zone of the API's timestamps, default UTC; log lines are always UTC.
`BACKEND_STACKS_DIR`: the host directory your stacks live under, e.g. where their repos are checked out; no default,
a service outside it is listed `outside_stacks`.
`BACKEND_ALLOW_FROM`, `BACKEND_DOCKER_CONFIG_FILE`: see "Allowed callers" and "Private images"; empty → off.
`TRAEFIK_ENTRYPOINT`: Traefik's name for its TLS entrypoint, default `websecure`.
`TRAEFIK_CERTRESOLVER`: the ACME resolver that issues the host name's certificate, e.g. a TLS-challenge resolver.
Leave it out when a certificate of Traefik's already covers the name (a wildcard).

The token stays in the `token` file, not in `.env`, so it does not show in `docker inspect`.

`./token` readable by uid 65532.
First start and the check below, as root:

```sh
[ -e token ] || { openssl rand -hex 32 > token && chmod 400 token && chown 65532 token; }; docker compose up -d --wait
```

The agent reads the token only at start: a new token needs the file replaced and
`docker compose up -d --force-recreate`.

Base URL for a client: `https://<PUBLIC_FQDN>/ship-agent`, without a trailing slash (the client appends
`/v1/…`). Check:

```sh
curl -s -H "Authorization: Bearer $(cat token)" https://box.example.com/ship-agent/v1/inventory
```

If the host's name already routes to another service, the explicit priority puts `/ship-agent/…` ahead of the
host's other routers: it reaches the agent, the rest stays with that service. Traefik routes to the agent only
once it is healthy; while the agent is unhealthy or stopped, that other service answers `/ship-agent/…`. A host name of its own works too: drop `&& PathPrefix(...)` and the strip
middleware.

`BACKEND_STACKS_DIR` is a host path: the agent never reads the stacks itself, it hands their paths to the helper.

## Limits

- No automatic rollback: a failed `up` leaves what compose left, in a managed stack the new `compose.yaml` too; deploy
  the previous version again.
- No self-update: the agent never deploys its own container.
- The agent finds its own image through its container's id, read from `/proc/self/mountinfo`: an updater that keeps
  the old container's hostname (Watchtower) does no harm. When no id stands there it goes by its hostname, which must
  then be docker's default, the container id.
- Not in another container's network (`network_mode: service:x` or `container:x`): the id found there is that
  container's, and the agent refuses to start unless `BACKEND_HELPER_IMAGE` is set.
- Every container sharing the agent's hostname counts as `self`, under `network_mode: host` all others that use it.
- Private images only with `BACKEND_DOCKER_CONFIG_FILE`: without it the helper has no registry credentials.
- `.env` is never written, `compose.yaml` only in a managed stack.

Managed stacks:

- A release built before ship wrote the compose label can be neither deployed nor rolled back to.
- Images must be released from master by ship's release workflow.
- Not a git checkout: the file changes on every deploy.
- A rollback reaches as far as the registry keeps versions (ship's cleanup: 10).
- Old images keep their tags on the host, `docker image prune` leaves them: `docker image prune -a` removes them.
- One-shot services do not get along with `up --wait`: it fails once one exits.
- An own image named anywhere but in an `image:` line (an environment value, an image volume) fails the deploy: it would
  not be pinned.
- A third-party image is pulled for the host's platform, a service's `platform:` does not count.
- Private images need `BACKEND_DOCKER_CONFIG_FILE`, for the signature check too.
- A custom `BACKEND_HELPER_IMAGE` must carry cosign, its trusted root and the agent binary (`/agent`); the binary for
  unmanaged stacks too.
