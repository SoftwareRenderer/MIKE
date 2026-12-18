# The application image

Read this before touching `Dockerfile`, `compose.yaml`, `scripts/docker-entrypoint.sh` or
`scripts/mike-healthcheck.sh`.

## What this owns

How this tree becomes an image, and how that image becomes a running server: the flags and volumes a
container needs, the two required values, the three build stages, and what to expect on first boot. It
stops at the container's edge. What runs inside a task is the gVisor container
(`docs/sandbox-runtime.md`), what a variable means is `docs/configuration.md`, and how the process
stops is `docs/lifecycle.md`.

## What must stay true

- **Build images from source, never from existing artifacts.** `.dockerignore` keeps `frontend/dist`, `dist/` packages, the committed bridge, and `node_modules` out of the context. Stage 2 copies `frontend/dist` from Stage 1 so that `//go:embed` can bundle it into the binary. `prompts/` are included in full, including tracked skill packages, so deployed tasks have the same skills as source runs.
- **The server binary is a release build and is CGO-free.** A `-tags release` build serves its own embedded frontend and refuses `--frontend-dist`. `CGO_ENABLED=0` ensures the bridge is statically linked, allowing it to run on guests with different C libraries.
- **gVisor is installed as a release bundle with its sidecar tree.** The bundle's sha512 is verified before execution. `runsc` uses binaries in `gvisor-bin/` and expects that directory to be adjacent; the extraction must be complete. Installing a single binary from the bundle is insufficient.
- **Each stage defines its own `ARG` defaults.** Whether a global `ARG` default reaches a stage that re-declares the name depends on the builder; we use podman/buildah 5.8. A `:=` default in the stage costs nothing, and `--build-arg` still takes precedence. `VERSION` takes its default in the build stage's shell instead, because the string stamped there is `docker-<tag>` rather than the argument itself.
- **Stages verify tool availability without root privileges.** `podman --runtime-flag ignore-cgroups=true --version`, `runsc --version`, the `runsc` PATH name, and the sidecar tree are all checked at build. `podman info` is not checked because it requires privileges available only at runtime; the entrypoint probes it instead. The same step parses the entrypoint and requires its sweeper to be installed, since a missing helper only shows up as a container that will not start.
- **`privileged` and `seccomp=unconfined` enable the nested runtime.** `compose.yaml` binds to `127.0.0.1` for this reason; TLS is mandatory, and the Host allowlist defaults to `localhost` to prevent unauthorized access. Task work runs with `--cap-drop ALL` inside gVisor.
- **Storage is kept separate from the engine's overlayfs.** Podman refuses `overlay` on `overlayfs`, so `compose.yaml` provides a volume for `/var/lib/containers`. The entrypoint falls back to `fuse-overlayfs` or `vfs` if needed.
- **Podman's transient state is cleared at every start, by the image.** `/run` is a tmpfs on a host and part of the container's writable layer here, so `/run/libpod` and `/run/containers/storage` arrive at every start from the previous one. After a host reboot the boot ID cached in them names a boot the kernel has left behind. Podman calls that an unhandled reboot and refuses every command, the entrypoint's own storage probe included. `scripts/docker-podman-state.sh` names the directories it clears, the mount point it leaves alone, and why the graph root is not in the list: clearing transient state rebuilds no image. `compose.yaml` sets no `/run` tmpfs, because this belongs to the image rather than to the flags an operator types.
- **The checkouts mount is the container's `$HOME`.** The endpoints that carry no project see only `$HOME` plus the worktrees and extensions dirs, so `compose.yaml` mounts the projects at `/projects` and sets `HOME` there: those two lines are one decision.
- **`MIKE_ENCRYPTION_KEY` is required and has no default.** `compose.yaml` fails if it is missing, and the entrypoint exits with an error naming the variable. The image does not include an agent CLI; adapters requiring a host binary must use a derived image.
- **`safe.directory` is granted at runtime, by the image, for this server's own git — and for no other.** A mounted checkout keeps its host uid while this server runs as root, so git would refuse every project the person adds. The build cannot make the grant: `git config --global` writes `$HOME/.gitconfig`, which the documented mount covers with the checkouts. `GIT_CONFIG_GLOBAL` is the other wrong file — it replaces the one `resolveGitIdentity()` reads the author from. A task container's git is a different git, and the binary grants it the worktree it mounted: `docs/sandbox-runtime.md → A task container's git is granted the worktree it mounted`.
- **The container does not update itself.** Installs that are not unpacked release directories are refused. A container is refused before this check: `classifyInstall` checks the runtime's marker file before the layout. Even if a container looks like a release, it will refuse to update because a restart preserves the state, but a new `compose up` replaces the container. See `docs/auto-update.md`.

## How it is held

Stage `web` runs `npm ci` against the lockfile, then `npm run build`. Stage `go` builds `mike` and
`sandbox-bridge` from `pkg/bridge/agent`, so a sandbox can never run a bridge older than this tree.
Stage `runtime` installs Debian stable's podman (5.x, which this app's global `--runtime-flag` call
needs), crun, netavark and aardvark-dns, then the gVisor bundle.

The layout is what the binary's sibling lookups require: `WORKDIR /mike`, the bridge beside the
executable (`AgentBinaryPath`), `prompts/` beside it (`resolvePromptDir`), and `extensions/`
relative to the working directory. `/mike/data` is `0700`: `kanban.db`, the local CA and its key.

`scripts/docker-entrypoint.sh` is the part that cannot be a build-time check. It refuses a missing
`MIKE_ENCRYPTION_KEY`, defaults `MIKE_LISTEN` to `0.0.0.0` and `MIKE_ALLOWED_HOSTS` to `localhost`, and
clears podman's transient state through `scripts/docker-podman-state.sh`. It then probes `podman info`
for the graph driver, writes `/etc/containers/storage.conf` when the kernel refuses `overlay`, and
`exec`s the server so SIGTERM reaches the bounded shutdown path. The
`MIKE_LISTEN` default is why no example below sets it: the server's own default is loopback, and a
published port cannot reach it.
`MIKE_PREPULL_IMAGE=1` pulls the default sandbox image in the background instead of during the first
task.

`scripts/docker-podman-state.sh` clears `/run/libpod` and `/run/containers/storage`, the two
directories podman names as belonging to a boot. The first is its tmp dir, whose `alive` file holds
the boot ID read from `/proc`; the second is the storage run root, whose mount files name mounts that
are already gone. The image store and libpod's database live under the graph root instead, which
`compose.yaml` gives a volume, so the sweep costs no rebuilt image. A directory that is itself a mount
point is skipped rather than emptied, since its contents belong to whoever mounted it.
The sweeper prints `mike-podman-state:` for every directory it clears, and stays silent on a tree that
holds nothing.

The entrypoint also grants git every repository uid by appending `[safe] directory = *` to
`/etc/gitconfig`, the image's own file, so no mount can cover it and no rebuilt container loses it.
The grant belongs to the image because the only other uid inside this container is the operator's own;
the server binary refuses to carry it, since a host install runs git over several people's checkouts.
`docs/git-operations.md → Whose repository git will open`.

`scripts/mike-healthcheck.sh` answers three questions separately — runsc, the podman store, and two
HTTPS requests where one cannot say both: `/api/health` proves the listener, an unauthenticated
`/api/config` proves the gate.

## Start it

Everything below assumes the image exists — built here or pulled, it makes no difference. The name
used is the one `compose.yaml` gives a local build. One value has no default, `MIKE_ENCRYPTION_KEY`,
and the entrypoint exits naming it. `MIKE_ALLOWED_HOSTS` defaults to `localhost`, which is all the
loopback every example here publishes needs; the name a browser types instead — a proxy's domain,
`hostname.local`, a LAN IP — has to be listed.

### From this checkout

```bash
cp .env.example .env      # fill in the one required value, then:
docker compose up -d
docker compose logs mike  # a data directory with no passkey prints a boxed pairing code here
```

`up` builds only when the image named under `image:` is absent; `--build` forces a rebuild. Set
`MIKE_IMAGE_TAG` to the tag of an image you already built and it is used as-is. A compose build takes its
version from `MIKE_VERSION`, because compose cannot run git, and an unset one leaves the image reporting
only docker. Open `https://localhost:3000` and register a passkey with the code from the log.

### Your own compose file

The same service without the build stage. The flags belong to the nested runtime and the volumes to
the server's state; each line is load-bearing.

```yaml
services:
  mike:
    image: getmike/mike:local
    restart: unless-stopped
    privileged: true                       # nested podman + runsc need netlink, cgroup, devices
    security_opt: [seccomp=unconfined]     # docker's default profile blocks runsc's syscalls
    shm_size: 256m                         # sandbox containers take /dev/shm from here
    tmpfs: [/tmp]
    stop_grace_period: 40s                 # the server's own budget is 15s, then container teardown
    ports: ["127.0.0.1:3000:3000"]
    environment:
      HOME: /projects                         # the projects mount below is the picker's jail root
      MIKE_ENCRYPTION_KEY: ${MIKE_ENCRYPTION_KEY:?openssl rand -hex 32}
      MIKE_DATA_DIR: /mike/data
      MIKE_WORKTREES_DIR: /mike/worktrees   # unset, worktrees land in /mike/.worktrees instead
    volumes:
      - mike-data:/mike/data                # kanban.db, the local CA and its key
      - mike-worktrees:/mike/worktrees
      - mike-extensions:/mike/extensions    # installed extension code, deleted with the extension
      - mike-containers:/var/lib/containers # podman's store, off the engine's own overlayfs
      - /srv/projects:/projects    # the checkouts agents edit and commit into

volumes:
  mike-data:
  mike-worktrees:
  mike-extensions:
  mike-containers:
```

`docs/configuration.md` holds the optional variables. Nothing above sets `MIKE_ALLOWED_HOSTS`: the
entrypoint's `localhost` default is what a browser reaching the published loopback port presents, and
a name beyond that belongs in the list. `MIKE_PREPULL_IMAGE=1` pulls the default sandbox
image at boot instead of during the first task.

A certificate pair the operator owns arrives as `MIKE_TLS_CERT` and `MIKE_TLS_KEY`, beside a mount of
the files — a path inside the image is not a path on the host. The leaf under `/mike/data/tls` then
goes unused. **`docs/tls.md`**.

An operator's provider file arrives the same way: mounted, or baked into the image, at the path the
ladder resolves. The default is `providers.json` inside `/mike/data`, so a file dropped into the data
volume needs no variable. Each row's `api_key_env` names a variable, and `compose.yaml` lists its
environment explicitly — a key reaches the container only after its line is added there, or after
`-e MIKE_PROVIDER_KEY_OPENROUTER` takes it from the shell. **`docs/configuration.md → Operator-supplied provider file`**.

### docker run

```bash
docker run -d --name mike \
  --privileged --security-opt seccomp=unconfined \
  --shm-size 256m --tmpfs /tmp --stop-timeout 40 \
  -p 127.0.0.1:3000:3000 \
  -e HOME=/projects \
  -e MIKE_ENCRYPTION_KEY \
  -e MIKE_DATA_DIR=/mike/data -e MIKE_WORKTREES_DIR=/mike/worktrees \
  -v mike-data:/mike/data \
  -v mike-worktrees:/mike/worktrees \
  -v mike-extensions:/mike/extensions \
  -v mike-containers:/var/lib/containers \
  -v /srv/projects:/projects \
  getmike/mike:local

docker logs mike        # the pairing code, on a data directory with no passkey yet
```

`-e MIKE_ENCRYPTION_KEY` with no value takes it from the shell, so the secret stays out of the command
history and out of `docker inspect`. Losing every passkey is a one-shot command, not a GUI action:
stop the service, then run the same image with `--reset-passkeys` as its only argument, against the
same data volume and with the key in its environment. The entrypoint checks for it before
it hands anything to the server, and the server refuses a missing `MIKE_ENCRYPTION_KEY` on its own
too.

The browser warns on the first visit either way. The certificate is signed by the server's own CA in
the data volume, so import `data/tls/mike-ca.crt` from that volume or accept the warning; reaching the
server is the listen address plus the Host allowlist, never the certificate.

## Rebuild it

```bash
make image                                            # This stamps docker-v0.1.1 when the tree is at v0.1.1.
docker build -t getmike/mike:local -f Dockerfile .    # This stamps a bare docker, because no tag was passed.
```

`make image` reads this tree's version from git, so the image names the release it was built from:
`docker-v0.1.1` at the tag, and `docker-v0.1.1-22-gfd0df1b98` 22 commits past it. `/api/version` and
Settings answer that string. The build context has no `.git` directory, so any other build has to be told
the tag with `--build-arg VERSION=v0.1.1`. `IMAGE_ENGINE` chooses docker or podman, `IMAGE_TAG` names the
image, and `GVISOR_RELEASE` pins the runtime.

| Build arg | Meaning |
|---|---|
| `GVISOR_RELEASE` | `latest`, or a release spelled as its bare date: `20260928` |
| `VERSION` | the release tag to stamp; the binary carries `docker-<tag>`, answered by `/api/version` |
| `GO_IMAGE`, `NODE_IMAGE`, `RUNTIME_IMAGE` | the three base images |

Pin the release when the runtime a rebuild downloads must be the one you tested; leave it `latest`
when a rebuild should pick up the runtime the way a fresh install does. Reproducing a whole rebuild
also needs `GO_IMAGE`, `NODE_IMAGE` and `RUNTIME_IMAGE` pinned by digest, because each tag floats.
Either way the bundle's published sha512 is verified before anything is executed.

## Limits an operator meets

- **A checkout tree outside `$HOME` is invisible.** Adding a project from it answers `path is outside
  the allowed host directories` with HTTP 403, and the picker cannot list it.
  **`docs/confinement.md → The no-project host jail`**.
- **A project row keeps the path it was added with.** Project-scoped file endpoints jail to that
  checkout, not to `$HOME`, so a registered project under another path keeps working while its mount
  stays; the picker opens at `$HOME`.
- **`MIKE_ALLOW_ROOT_FS` is not forwarded.** `compose.yaml` leaves it alone on purpose, so `.env`
  cannot widen the jail; the refusal names the variable because the widening is a boot decision.
- **A hostname nobody listed is HTTP 421.** `localhost`, `127.0.0.1`, `::1` and the listen host are
  accepted, and the entrypoint's `MIKE_ALLOWED_HOSTS` default adds nothing to them; a proxy's domain,
  `hostname.local` or a LAN IP goes into that list first.
- **A project must live under the bind mount** for its sandboxes to reach its `.git` at the same path.
- **The first image build fetches about 600 MB into this container's own store.** The nested builder image
  `quay.io/buildah/stable:latest` ships in no image MIKE builds. This container's podman store is its own, so a
  machine that built images before still starts empty here. MIKE pulls it when it is missing; pull it inside the
  container to skip that wait.
- **An agent adapter that shells out to a CLI fails until that CLI is installed** in a derived image;
  the base image ships no node or python.
- **A container restarted after its host rebooted starts anyway.** Podman's "current system boot ID
  differs from cached boot ID" refusal is what the sweeper clears before the first probe. If that
  message still ends the boot log, podman keeps its transient state somewhere this build does not
  name, and the directories in the message are the ones to delete by hand.

## Checking this

No gate builds this image: `make image` builds it only when invoked, and `make check` never reads
`Dockerfile` — the one step it adds here tests the sweeper, which needs no image. So three commands,
and be clear about what each one catches.

```bash
make docs-check          # a path or pointer in these lines that has stopped resolving
make test-podman-state   # the sweep that keeps a past start's /run out of this one
docker build -t mike-image-check -f Dockerfile .
```

That check build names no `VERSION`, so the image it produces reports only docker. The sweeper's own
test needs no image: it re-runs inside a user namespace for the cases that mount `/run`, and names the
ones that skip when the kernel declines one.

The build is the only thing that catches a wrong gVisor object, a missing package in the apt list or
a stage that lost its `ARG` default — it fails on the step, with the step printed. After a run, the
image's own `/usr/local/bin/mike-healthcheck` is the claim that the runtime is intact: the image
installs `scripts/mike-healthcheck.sh` under that name, and it is what `HEALTHCHECK` runs.
