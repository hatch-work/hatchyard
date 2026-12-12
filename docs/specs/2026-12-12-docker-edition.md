# Hatchyard on Docker: the self-host edition

**Status:** design, 2026-12-12. No code yet. Choices are marked as rulings
(D1, D2, ...) with what they cost if wrong.

## 0. Why, and the short version

The owner, 2026-12-12: people who self-host want something that works out of
the box, on one machine. Docker solves that. No hand-added servers, no
blue/green, no multi-node.

Today self-hosting means `hatchyard up`: k3s, Traefik, a gateway pod, an
installer agent under systemd, a firewall, building blocks on demand, data
disks, park and restore. That is the right machinery for the hosted fleet we
run. It is too much for one person with one box.

So there are two editions from now on:

| | Hosted (hatchyard.dev) | Docker edition (self-host) |
|---|---|---|
| Who runs it | us | the user, on one machine |
| Runs apps on | a fleet of k3s servers Hatchyard creates and manages ([fleet placement](2026-12-12-fleet-placement.md)) | the local Docker daemon |
| Console, gateway, MCP | console on hatchyard.dev, a gateway per server | one container, one process |
| Installs | `docker compose up -d` with one file (or the install script, which does that) | |
| Catalog | the same `recipes/<app>/recipe.yaml`, rendered to Kubernetes | the same recipes, rendered to containers, volumes and networks |
| Deploys | as today | replace the container, health check, keep the old one until the new one is healthy |
| "Add your own server" | removed from the product (section 7) | not a thing: the box is the server |

The decisions, in one place:

- **D1.** One image, one compose file, four fixed containers: `hatchyard` (console + gateway + MCP), `runner` (the only holder of the Docker socket, no network), `caddy` (TLS and routing) and, made on demand by the runner, the shared databases. Section 3.
- **D2.** Caddy, not Traefik, for TLS: on-demand certificates gated by an "ask" URL, and an admin API on a unix socket, so the proxy needs no Docker socket. Section 2.3.
- **D3.** Recipes stay one source. A second renderer (`internal/engine/dockerrender`) turns a resolved recipe into containers; the engine core is shared behind a `Runtime` interface. Section 6.
- **D4.** Every container spec is built from a zero value and checked by an allowlist guard just before it is created. Recipes can never ask for privileged, host network, host mounts, devices or added capabilities. Section 4.
- **D5.** Each app gets its own network. Only Caddy and the shared database instances join app networks; apps never share one. Section 4.4.
- **D6.** No builds in the Docker edition in Phase 1 or 2. Catalog apps first, like the hosted plan's early customers. A sketch for later is in section 5.4.
- **D7.** Backups are "back up this box": Hatchyard's data volume, every app volume and the database dumps, into one restic repository. Phase 2.
- **D8.** `hatchyard up` (k3s) stays, because the hosted fleet runs it. For self-hosters it is called the "server edition" and no longer recommended.

## 1. Words

| Word | Meaning |
|---|---|
| **Box** | The one machine with Docker where the Docker edition runs. |
| **Runner** | The `runner` container: the engine with the Docker renderer. It alone talks to the Docker daemon. |
| **Standalone** | The `hatchyard` container: console, gateway and MCP in one process (`hatchyard standalone`). |
| **Domain mode** | The box has a domain; Caddy gets certificates. |
| **Local mode** | No domain: everything answers on `http://*.localhost:8080`, on this computer only. For trying it on a laptop. |

## 2. The first five minutes

### 2.1 On a Linux server (domain mode)

Needs: Ubuntu 22.04 or 24.04 (any Linux with Docker Engine 25 or newer and
the compose plugin works; those two are tested), 2 CPUs, 4 GB memory, 20 GB
free disk, ports 80 and 443 open, and two DNS records pointing at the box:
`yard.example.com` and `*.example.com` (or one record per app; the console
says which name to add when an app's address does not answer yet).

```sh
curl -fsSL https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh \
  | sh -s -- --docker --domain example.com --email you@example.com
```

What the script does, and prints as it goes:

1. Checks Docker is there and new enough, the compose plugin is there, ports
   80 and 443 are free, and the names resolve to this box. Each failure says
   what is wrong and what to run. It never installs Docker itself; it prints
   the one command from Docker's documentation instead.
2. Downloads the release's `compose.yaml` (images pinned by digest) and
   checks its signature, the same way release files are checked today.
3. Writes `/opt/hatchyard/compose.yaml` and `/opt/hatchyard/.env` (domain,
   email, mode). Nothing else on the host.
4. `docker compose -p hatchyard up -d`, waits for `/healthz`.
5. Prints:

```
Hatchyard is running.
  Console:  https://console.example.com
  MCP:      https://yard.example.com/mcp
Make the first admin (this link works once, for 24 hours):
  https://console.example.com/setup?token=...
A new link at any time: docker compose -p hatchyard exec hatchyard hatchyard setup-link
```

People with the binary get the same with `hatchyard up --docker --domain
example.com --email you@example.com`. Someone who prefers to do it by hand
downloads `compose.yaml`, writes the two lines of `.env` and runs
`docker compose up -d`; the setup link is in `docker compose logs hatchyard`.

The first admin opens the link, sets a password, and lands on an empty
workspace with the catalog. Installing Uptime Kuma from the console takes
under two minutes on a fresh box (image pull included). **Connect your AI**
shows the MCP address, a **Make a key** button and the sign-in option.

### 2.2 On a laptop with Docker Desktop (local mode)

macOS and Windows (WSL 2 backend), Docker Desktop 4.30 or newer:

```sh
curl -fsSL https://github.com/hatch-work/hatchyard/releases/latest/download/compose.yaml -o compose.yaml
docker compose -p hatchyard up -d
docker compose -p hatchyard logs hatchyard | grep setup
```

On Windows the same works in PowerShell with `curl.exe`; the guide gives both.
No `.env` means local mode:

- Console at `http://console.localhost:8080`, MCP at
  `http://yard.localhost:8080/mcp`, apps at `http://<prefix>.localhost:8080`.
  `http://localhost:8080` redirects to the console.
- Caddy publishes `127.0.0.1:8080` only. Nothing is reachable from the
  network.
- Chrome, Edge and Firefox resolve `*.localhost` to this computer by
  themselves. Safari and some tools do not; the guide says to add the names
  to the hosts file, and the console's app page shows the exact line.
- Claude Code and other local MCP clients connect with a key, or with sign-in
  (http on localhost is allowed for both the resource and the redirect).
  Clients that run in the cloud cannot reach a laptop; the page says so
  instead of offering them.
- The egress rules of section 4.5 are required here too: Docker Desktop's
  VM keeps Docker's `DOCKER-USER` chain, and the runner applies the same
  rules there. Where it cannot, no app starts and the health page says why.

### 2.3 TLS: Caddy (Ruling D2)

Caddy terminates TLS for the console, the gateway and every app.

- **Why Caddy.** On-demand TLS: a certificate is fetched the first time a
  name is visited, and only if Hatchyard's ask URL says yes. That covers app
  hosts and an app's own custom domains without a DNS provider API and
  without Hatchyard handling certificates. Its admin API listens on a unix
  socket, so Hatchyard changes routes without a network port and without
  Caddy ever seeing the Docker socket. HTTP to HTTPS redirects, renewals and
  OCSP stapling are its defaults.
- **Why not Traefik.** Its Docker provider needs the Docker socket (a second
  root-equivalent holder, which section 4 refuses). Without it, its file or
  HTTP providers work, but it has no on-demand certificates, so every new app
  host waits for a config reload and a certificate run up front, and custom
  domains need more code on our side.
- **Cost if wrong:** routing code is written against Caddy's JSON config.
  It is one file in `internal/dockerrt/caddy.go`; replacing the proxy means
  replacing that file and the compose service.

Phase 1 turns no on-demand certificates on. Caddy fetches a certificate for
`console.<domain>`, `yard.<domain>` and each app host the runner adds a route
for (its automatic HTTPS acts on every config change), and for no other name,
so Let's Encrypt's rate limits are spent only on names we serve. On-demand
TLS, with an ask endpoint on the front network that answers 200 only for
those names and custom domains whose check passed, comes with custom domains;
until then nothing listens for it and the Caddyfile does not name it.

Local mode has no TLS: Caddy serves plain HTTP on 8080, cookies are not
marked Secure in that mode only, and the console refuses to start in local
mode on anything but a loopback-published port (the runner checks Caddy's
published address at start).

## 3. Architecture

### 3.1 Containers

```
                internet / browser / AI client
                          |
                     :443 / :80          (local mode: 127.0.0.1:8080)
                   +-------------+
                   |    caddy    |---------- joins every app network
                   +-------------+
                     | front net
                   +-------------+         +-----------+
                   |  hatchyard  |         |  runner   |  network: none
                   | console +   |         |  engine + |----- /var/run/docker.sock
                   | gateway+MCP |         |  docker   |
                   +-------------+         +-----------+
                         \  unix sockets in the run volume  /
                          \_______________________________/
                                         |
          app networks:  [hy-a-<app1>: app1 (+ its dedicated deps), caddy, shared pg]
                         [hy-a-<app2>: app2, caddy]  ...
```

| Container | Image | Mounts | Networks | Published |
|---|---|---|---|---|
| `hatchyard` | `ghcr.io/hatch-work/hatchyard-docker@sha256:...` | `hatchyard-data:/data`, `hatchyard-run:/run/hatchyard` | `hy-front` | nothing |
| `runner` | same image | `/var/run/docker.sock`, `hatchyard-run:/run/hatchyard`, `caddy-admin:/run/caddy` | none | nothing |
| `caddy` | `caddy` by digest | `caddy-data:/data`, `caddy-admin:/run/caddy` | `hy-front`, and every app network | 80, 443 (local: 127.0.0.1:8080) |
| shared databases | the `postgres` / `mysql` recipe images | their own volume | every consumer's app network | nothing |
| apps | the recipe's image | their own named volumes, the probe volume (read-only) | their own app network | nothing |

Compose owns the first three. The runner owns everything else and touches
only objects that carry its label `work.hatch.managed=1`. Other containers on
the box are never listed, changed or removed.

### 3.2 Why two Hatchyard containers (Ruling D1)

The owner asked for console and gateway in one container talking to Docker
directly. Console, gateway and MCP are one process (3.4). The Docker part is
split off into the runner, from the same image and the same compose file,
for one reason: **the Docker socket is root on the host, and the standalone
process faces the internet.** A bug in any page or tool handler must not be a
root shell. The runner has no network interface at all (`network_mode:
none`), listens on nothing but a unix socket, and accepts only typed requests
(section 6.3). It is today's agent: the gateway queues work, the agent runs
it. Here it runs the Docker renderer instead of k3s.

It is still one package and one command for the user. Cost if wrong: one more
line in `docker compose ps`. If the owner wants a single container anyway,
the fallback is the same split inside one container by user id (standalone as
one uid without the socket's group, runner as another with it); weaker,
because they share a filesystem.

### 3.3 Networks

- `hy-front`: Caddy and standalone. Not internal, so standalone can send mail
  and fetch the signed catalog index. IPv6 on (Docker picks a private /64):
  Docker then forwards an IPv6 client to Caddy with its own address instead
  of through its userland proxy, which shows the proxy's address on
  `hy-front` for every such client.
- `hy-a-<app id>`: one per installed app, made by the runner. Its subnet is a
  /27 the runner picks from one private /16 chosen at first start that
  overlaps no host route and no existing Docker network (kept in the runner's
  state on `/data`, see 3.5). That gives room for 2048 apps and avoids
  Docker's default pool, which runs out at about 30 networks. IPv6 off.
- The runner: no network. Standalone and runner talk over two unix sockets in
  the `hatchyard-run` volume (a tmpfs volume that only they mount):
  - `agent.sock`, served by standalone: the install queue, reports and the
    box report (today's agent routes, over a unix socket instead of https).
  - `runtime.sock`, served by the runner: the reads and controls the gateway
    needs (section 6.3).
- The agent key is made by standalone at each start and passed in the run
  volume, readable only by the runner's user. The runtime socket accepts only
  standalone's user (`SO_PEERCRED` check), the agent socket only the runner's.

### 3.4 One process: console, gateway and MCP

`hatchyard standalone` runs today's gateway (`serve`) and console
(`console`) in one process:

- **Two names, one listener.** Requests are routed by Host: `yard.<domain>`
  to the gateway handler (MCP at `/mcp`, its `/api/*`, the protected resource
  metadata), `console.<domain>` to the console. Two names keep the two
  cookie jars and route tables apart exactly as on the hosted service, so no
  path can collide and the gateway never sees a console cookie. `console`
  and `yard` are already reserved host labels.
- **The console reaches the gateway in memory.** The gateway client gets an
  in-process transport that calls the gateway's handler directly. All of the
  console's gateway code (`internal/gateway/client`) runs unchanged; nothing
  crosses a network.
- **One workspace, made at first start.** Standalone makes the operator key,
  stores it sealed in the console database, and creates the one install row
  and one team (one team per account holds anyway). There is no "Add an
  install" form.
- **Sign-in for MCP clients works the same.** The console is the
  authorization server, the gateway trusts it. Standalone sets the trusted
  issuer in-process at start (issuer `https://console.<domain>`, audience
  `https://yard.<domain>`); there is no sweep.
- **Sign in with Hatchyard for apps** (the console's OIDC) works unchanged.
  Apps call the token endpoint by its public name. In domain mode that leaves
  through the box's address and comes back through Caddy, which section 4.5
  allows (ports 80/443 of the host only). In local mode `console.localhost`
  would resolve to the app itself, so the runner gives Caddy the network
  aliases `console.localhost` and `yard.localhost` on every app network, and
  Caddy listens on 8080 inside too, so the same URL works from a browser and
  from an app.
- **People.** Accounts by invite, the first admin from the setup link,
  Admin/Developer/Contributor roles, the credential vault: as today. Mail is
  optional: with SMTP set (the same secrets files on `/data/secrets`), invites
  and Needs-you are mailed; without it the console shows the invite link to
  copy.
- **Edition, not flags.** The console gets `Edition: docker` from the
  standalone command. It decides what the navigation shows (section 5); it is
  not an on/off switch for fixes. Billing, domain buying and ordering stay
  off simply because their files are absent, as today.

### 3.5 Where state lives

| What | Where |
|---|---|
| Gateway database, console database, both master keys, policy, call archive, the runner's state (network range, previous container ids) | volume `hatchyard-data`, mounted at `/data` in standalone. The runner keeps its small state through standalone (agent API), so it needs no data mount. |
| App data | one named volume per recipe volume: `hy-<app id>-<volume>`, labelled with the app id and volume name |
| Shared databases | `hy-shared-<instance>-data` |
| Certificates | `caddy-data` |
| Sockets, agent key | `hatchyard-run` (tmpfs, gone at reboot, made again at start) |

Two SQLite files stay two files: their schemas and migrations stay as they
are. "Back up this box" (section 5) covers every volume above but the run
volume.

### 3.6 Deploy, upgrade, remove

- **Install.** Pull the image by digest; make the network and volumes;
  prepare the volumes (3.7); start dependencies first, each waited for
  healthy; start the app; run its bootstrap; then add its routes to Caddy. An
  app that waits for manual setup gets no route until it is published, as
  today.
- **Change or upgrade** (a new image digest, env, size or secret): pull first;
  back up first when the recipe says `upgrade.backup`; stop the old container
  and rename it `<name>-prev`; start the new one on the same volumes; wait for
  healthy within the recipe's `health.start` plus the pull grace. Healthy:
  remove `-prev`. Not healthy: remove the new one, start `-prev` again, report
  the failure with its last 50 log lines (scrubbed). Downtime is the app's
  start time. `strategy: bluegreen` recipes are deployed this way on Docker;
  the hosted edition is unchanged.
- **Restart / stop / start.** Container restart, stop (state `stopped`, the
  route answers the existing "stopped" page, served by standalone through
  Caddy), start.
- **Remove.** Containers and network go; volumes are kept and labelled
  `work.hatch.kept=<time>` unless purged. Kept data is never deleted on its
  own (owner, 2026-12-11). `app install --use-kept-data` works as today.

### 3.7 Volume ownership

Kubernetes makes a volume owned by the app's user through `fsGroup`. Docker
does not. Before an app with `run.user` first uses a volume, the runner runs a
one-shot Hatchyard container (`hatchyard volume-prepare`, network none, only
`CAP_CHOWN` and `CAP_FOWNER`, the volume mounted) that sets the owner when the
top folder's owner differs, like `FSGroupChangeOnRootMismatch`. It is
Hatchyard's own fixed container under its own guard profile (4.2), never
built from a recipe.

### 3.8 Health checks and bootstrap requests without network legs

The runner has no network, and must not share one with apps. So:

- The runner fills a read-only volume `hatchyard-probe` with `hy-probe`, a
  small static binary from the same image, and every app mounts it at
  `/.hatchyard/probe` read-only.
- A recipe's `health.http` / `health.tcp` becomes a Docker `HEALTHCHECK`
  running `hy-probe` against the container's own address (not 127.0.0.1, so
  an app that listens only on its interface address still passes).
  `health.exec` runs the recipe's command directly. The runner reads the
  state from Docker.
- Bootstrap steps and setup checks (including the socket.io check) run as an
  exec of `hy-probe request` in the app container, with the request as JSON
  on stdin and the answer on stdout, capped at the engine's `maxBody`. Nothing
  a person types ever reaches an argument list.
- Shared database SQL runs as today: the fixed commands from
  `internal/shareddb`, by exec in the instance container, input on stdin.

None of this is a general exec. No MCP tool, API or page can run a command in
a container.

## 4. Docker daemon security

### 4.1 Who holds the socket

Only the runner. It is never mounted into standalone, Caddy, a shared
database or an app; the guard (4.2) refuses any mount whose source is a
socket or any path at all. The runner runs as a non-root user with the
socket's group: its entrypoint starts as root only to read the socket's group
id, then drops to that user (the console image already starts this way for
its volume). Read-only root filesystem, every capability dropped, no network.

### 4.2 The guard (Ruling D4)

`internal/dockerrt.CheckSpec(spec, profile)` runs immediately before every
container create, after the renderer. It is an allowlist: the renderer starts
from a zero `HostConfig`, and a test fails if the renderer sets any field the
guard does not know. For the `app` profile it refuses:

- `Privileged`, any `CapAdd` except `NET_BIND_SERVICE` for a root program on
  a port below 1024 (the Kubernetes rule), `Devices`, `DeviceRequests`;
- network modes `host`, `container:*`, or any network not the app's own;
- `PidMode`, `IpcMode`, `UTSMode`, `UsernsMode`, `CgroupnsMode` set to host;
  `CgroupParent`, `Runtime`, `Sysctls`, `OomKillDisable`;
- mounts of type `bind` (any host path), volume drivers other than `local`,
  volumes not labelled for this app (except the probe volume, read-only);
- published ports (only Caddy publishes);
- `SecurityOpt` other than `no-new-privileges:true` (so no seccomp or AppArmor
  unconfined);
- an image not pinned by digest, or a digest not in the verified recipe;
- a missing memory limit, or a user other than the recipe's `run.user`.

The `volume-prepare`, `netguard` (4.5) and backup helper containers have their
own narrow profiles, each with a test. Recipes still pass today's checks
(only recipes built into the binary, bytes matching the recorded digest).

### 4.3 What every app container gets

| Recipe | Container |
|---|---|
| `run.user: N` | `User: N:N`; uid 0 is shown as "runs as root" as today |
| `readOnlyRoot: true` | `ReadonlyRootfs`, plus a tmpfs (size-capped) for each `run.tmp` path |
| always | `CapDrop: ALL`, `no-new-privileges`, Docker's default seccomp and AppArmor profiles, `PidsLimit: 1024`, `RestartPolicy: unless-stopped`, json-file logs capped at 3 x 10 MB |
| `sizes.<size>.cpu` | `NanoCpus` |
| `sizes.<size>.memory` | `Memory`, and `MemorySwap` equal to it (no swap) |
| `sizes.<size>.reserve` | `MemoryReservation` |
| `sizes.<size>.storage` | not enforced (see 4.6) |

### 4.4 Networks between apps (Ruling D5)

- An app and the dependencies installed for it alone (`dedicated`, or a
  non-shared requirement) share the app's network, as they share a namespace
  today.
- A shared database instance joins each consumer's network. Consumers never
  share a network with each other, so app A cannot reach app B through the
  database's network. Each consumer has its own database and login, as today.
- Caddy joins every app network to reach public ports.
- A wire of an app stack (one app reaches another) connects the reaching app
  to the other's network. Unlike the Kubernetes NetworkPolicy this opens every
  port of the other app, not one. Written down as a known difference; stacks
  are not in Phase 1 anyway.
- Standalone and the runner are on no app network.

### 4.5 Egress

On Linux, the runner keeps rules in Docker's `DOCKER-USER` chain, applied by a
one-shot `hatchyard netguard` container (host network, `NET_ADMIN` only,
Hatchyard's own image and profile). For traffic from the Hatchyard /16:

- allow replies, and traffic that stays on the same app network;
- allow the host's own addresses on TCP 80 and 443 only (Caddy, for an app
  that calls another app or the console by its public name);
- drop the rest of the host's addresses, link-local (the cloud metadata
  address), RFC 1918, CGNAT and IPv6 unique-local ranges: the same blocked
  ranges as `generate.BlockedV4/BlockedV6`;
- allow the internet.

The rules are required in every mode, local mode included: no app runs
without them. That is the safer choice, and it is the same code path
everywhere.

It fails closed, also across reboots:

- App, dependency and shared database containers have restart policy `no`
  (the guard refuses `unless-stopped` for them), so Docker never starts one by
  itself, not even at boot. The runner keeps what should run in its state
  (`/state/apps.json`: each app's hosts and whether it should run).
- At start the runner applies the rules first, then starts what should run.
  Every 30 seconds, while the rules are in place, it starts anything that
  should run and stopped by itself (what `unless-stopped` did before).
- It checks the rules every 5 minutes (Docker rebuilds its chains on
  restart) and puts them back when they are gone. Whenever it cannot put them
  in place, it stops every app, dependency and shared database container,
  refuses to start or restart any (also through the runtime socket), and says
  why and what to do in its log and on the health page (problem
  `egress_rules`). Once the rules are back it starts what should run again.

A host without Docker's `DOCKER-USER` chain (Docker's nftables backend,
`"iptables": false` in `/etc/docker/daemon.json`, or another firewall
manager) is not supported yet. The message says so and what to do: check
with `sudo iptables -S DOCKER-USER`, start Docker with its default firewall
settings (`sudo systemctl restart docker` after fixing `daemon.json`), then
`docker compose -p hatchyard restart runner`.

**Per-app allowlists (only these destinations) are not feasible with Docker
alone**: its filtering is by address, and allowlists are by name. They need
an egress proxy per app on an internal network. That is the "client network
only" design the owner asked for next; this layout leaves room for it (an app
network can be made `internal: true` with a proxy as its only way out).

Docker Desktop runs containers in a VM; netguard runs on that VM's network
and applies the same rules there (2.2).

### 4.6 Disk

Docker's local volumes have no size limit on ordinary filesystems. The
runner measures each volume (`/system/df`) every 10 minutes; the console
shows use against the size, an app at 90% of its size gets a Needs-you item,
and installs are refused when the box has less free disk than the sum of the
new app's sizes plus 2 GB. Container logs are capped (4.3), and unused images
are pruned after an upgrade.

## 5. Features: kept, changed, dropped

### 5.1 Kept as they are

Catalog (embedded recipes, the signed Community index), the `apps.*` MCP
tools, keys and grants, the policy file's app settings, call history (all 90
kept days shown: the box is the owner's), the call archive, Needs-you, sign-in
for MCP clients, Sign in with Hatchyard for apps, the credential vault, shared
databases per box with dedicated opt-in, app stop/start/restart, custom
domains for an app (Caddy on demand, ask-gated), the audit log, the first-run
setup of apps, kept data on remove.

Sizes are shown and chosen in the Docker edition: the owner of the box is the
one paying for it (the hosted rule "sizes only on Enterprise" does not apply).

### 5.2 Changed

| Area | Hosted | Docker edition |
|---|---|---|
| Deploy | Kubernetes objects; blue/green for recipes that ask | replace with health check, `-prev` kept until healthy (3.6) |
| Health page | nodes, pods, Traefik | the box: disk, memory, Docker version, egress rules, each app's container state |
| Room (fits / does not fit) | node allocatable | box memory and disk, minus what installed apps reserve |
| Logs | pod logs | container logs, through the runner |
| Hatchyard upgrade | agent upgrade, signed release | pull the new images and recreate (5.3) |
| Backups | per item, restic, from pods | per item, restic, from containers and volumes (Phase 2) |
| Words | "pods" in a few tool descriptions | neutral words in both: "its containers are replaced" |

### 5.3 Upgrades

- **An app**: the catalog carries a newer revision; `app upgrade` or the
  console's button pulls the new digest and deploys as in 3.6. Its volumes
  stay. Automatic patch upgrades follow `upgrade.auto` as today.
- **Hatchyard itself**: `docker compose pull && docker compose up -d` in
  `/opt/hatchyard`, or the console's **Update Hatchyard** button (Phase 2).
  The button makes the runner start a one-shot updater container that checks
  the release's signature, copies the two SQLite files and keys aside, pulls
  the pinned images, and recreates standalone, Caddy and finally the runner.
  If standalone is not healthy within 2 minutes it puts the previous images
  and the copied files back. Database migrations only append, as today.

### 5.4 Dropped

k3s; building blocks (Gitea, Jenkins, Argo CD, Rollouts, the registry) and
their MCP tools; `kube.*` tools; stack templates and `templates.*` tools
(they need the building blocks); firewall management; data disks,
`move-data`, park, restore of a parked server, the setup record and recovery
key; IP mode (owner: no IPs; local mode covers trying it); sleeping apps; the
console link, check-ins and the upgrade sweep; ordering, billing, domain
buying, netwatch, abuse handling; multi-node; the public marketplace front
page and landing page (signed out, `/` is the sign-in page; the catalog is
browsed signed in).

**Builds (Ruling D6): not in Phase 1 or 2.** Early users install catalog
apps; builds are the largest piece (Gitea, a builder, scans, a registry) and
the owner said build/deploy on Docker can come later. When a user asks, the
shape is: Gitea as a catalog recipe; each build a one-shot container running
BuildKit rootless (no Docker socket) that pushes to a registry recipe on the
box; gitleaks, semgrep and Trivy as one-shot containers under the same policy
file; deploy as 3.6. Cost if wrong: a self-hoster who wants Hatch-style
build-and-deploy waits for that phase or uses the hosted service.

## 6. The engine: one core, two runtimes

### 6.1 Today

`internal/engine` (deploy.go) does the runtime-neutral work: verify the recipe
against its recorded digest, check inputs, resolve requirements (shared or
not, `shared.go`), check host conflicts, scrub values from logs, bootstrap,
setup checks, snapshots before a change, reporting. It calls
`generate.Generate` for Kubernetes objects and a k8s-shaped `Cluster`
interface (`Apply`, `EnsureAppNamespace`, `IngressHosts`, ...).

### 6.2 The split

```go
// Runtime is where apps run: Kubernetes (internal/engine/kuberuntime) or
// Docker (internal/engine/dockerruntime). The engine core calls only this.
type Runtime interface {
    // Apply makes the plan's apps match: dependencies first, then the app.
    Apply(ctx context.Context, p Plan) error
    Ready(ctx context.Context, app AppRef, node string) (ready bool, why string, err error)
    LogTail(ctx context.Context, app AppRef, lines int) string
    Hosts(ctx context.Context) ([]HostClaim, error)
    AppRequest(ctx context.Context, app AppRef, port int, call HTTPCall, maxBody int64) (Answer, error)
    Remove(ctx context.Context, app AppRef, purge bool) (kept bool, err error)
    KeepData(ctx context.Context, app AppRef) error
    Prune(ctx context.Context, app AppRef, keep map[string]bool) ([]string, error)
    Control(ctx context.Context, app AppRef, op ControlOp) error // restart, stop, start

    EnsureShared(ctx context.Context, in shareddb.Instance, r *recipes.Resolved) error
    SharedAdmin(ctx context.Context, instance string) (shareddb.Admin, error)
    SharedSQL(ctx context.Context, instance string, cmd shareddb.Command, stdin io.Reader) error
    RemoveSharedAccess(ctx context.Context, appID string) error
}
```

`Plan` is runtime-neutral: the resolved nodes (`recipes.Resolved` for the app
and each dependency) and the placement facts `generate.App` has today
(domain, wildcard, setup port, reach, reached-by, shared uses, publish).
There is deliberately no generic exec.

- `kuberuntime` is today's code moved: `generate.Generate` + `cluster.Kube`.
  Behaviour does not change; the existing engine and generate tests keep
  passing as they are. This move is the first commit, on its own.
- `dockerruntime` = `dockerrender.Render(Plan)` (pure: plan in, a
  `DockerSet` of networks, volumes, containers and Caddy routes out) +
  `internal/dockerrt` (a small Docker Engine API client over the unix socket,
  API version 1.44 and up, only the ~25 calls used, each behind the guard).
  We write the client rather than import the Docker SDK: fewer dependencies
  for govulncheck, and no call exists in the code that we did not mean to
  allow.

### 6.3 Where the gateway switches

The gateway already reads the runtime through small interfaces that
`tools/kube` implements: `AppLogSource` (applogs.go), `HealthCluster`
(health.go), `AppUsage` (resources.go), `RoomCluster` (room.go),
`SleepCluster` (sleep.go) and the restart/stop/start calls in appctl.go. In
the Docker edition each gets a `runnerclient` implementation that calls the
runner's `runtime.sock`: `GET /logs/{app}?lines=`, `GET /box`, `GET
/usage/{app}`, `POST /control/{app}/{op}`. `SleepCluster` is nil: apps never
sleep. The kube tools, building blocks, templates and Traefik metrics are not
registered. Each of these places must handle "not here" with a plain answer
(a test per tool group).

`GET /api/install` gains `runtime: kubernetes | docker`, so the console and
tool descriptions pick their words, and the console hides what the runtime
lacks.

### 6.4 Tests

- **Golden files per recipe.** `internal/engine/dockerrender/testdata/<recipe>.json`
  for every recipe in `recipes/`, from a fixed plan (domain example.com, fixed
  ids). `go test ./internal/engine/dockerrender -update` rewrites them; a
  recipe change shows up as a reviewable diff, as Kubernetes snapshots do.
- **Parity.** For every recipe, render the same plan with both renderers and
  reduce each to the same neutral facts: image digest, user, env names and
  non-secret values, ports and which are public, volumes and their paths,
  CPU and memory limits, read-only root and tmp paths, health kind, port and
  path, hosts. They must be equal. A new recipe field that only one renderer
  reads fails this test.
- **Guard.** Every rendered container passes `CheckSpec`; a reflection test
  fails when the renderer sets a `HostConfig` field the guard does not know;
  a fuzz test feeds random specs to `CheckSpec` and checks every refused field
  is refused.
- **Engine core** against a fake `Runtime` (today's fake cluster, adapted).
- **Live, behind a build tag** (`dockerlive`, like `dockerdb` in shareddb):
  against a real daemon, install every catalog recipe, wait healthy, run its
  bootstrap, then check isolation from a container on app A's network: app B
  does not answer, the metadata address and the host's SSH port do not
  answer, the internet does. Remove with kept data, install again with it,
  purge. Tests listen on 127.0.0.1 only; nothing is published.

## 7. The hosted console: hand-added servers go

The hosted console stops offering "add your own server". Removed from the
product UI:

- **Add an install** (paste a gateway address and operator key) and its "start
  the agent" steps;
- the **Upgrade server** button (it exists only for hand-added workspaces);
- turning on MCP sign-in for a self-hosted workspace;
- `HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS`;
- the docs for all of these in console.md (moved to the server-edition part of
  install.md while they still exist).

Kept, because ordered servers use them: check-ins and the link sweep,
trusted-issuer sweep, upgrade sweep, the address change through a check-in,
the site admins' **This workspace moved** form (as the fallback it already
is), the health pages.

Order of work:

1. Hide **Add an install** for everyone at once, so no new hand-added
   workspace is made.
2. A line on `/admin/health`: "Workspaces added by hand: N", with their names.
3. The owner's own server stays hosted-managed: a site-admin action **Manage
   this server** turns a hand-added workspace into a managed one (it gets the
   console link, the upgrade sweep and sign-in like an ordered server). The
   owner's server is moved this way.
4. When N is 0, delete the code paths only hand-added workspaces use (the
   button, the form, the self-hosted sign-in toggle) and their tests.
   Database columns stay; migrations only append.

## 8. Migration

- **`hatchyard up` keeps working**, unchanged: the hosted fleet runs it. In
  README and install.md it becomes "Server edition (k3s)": for running many
  apps across our fleet, and for the few who already use it. New self-hosters
  are pointed to the Docker edition.
- **Moving a server-edition install to Docker** uses backups (Phase 2): a
  backup made on k3s holds each app as an item (volume files or a database
  dump) and the gateway item (database and master key). Restoring those items
  onto a Docker edition box brings the apps, keys and call history across, as
  the backups spec planned ("a restore onto a different stack is a
  migration"). Until then, the few installs (mostly ours) are moved by hand
  or stay.
- **Hosted customers** are not affected.

## 9. Phases

Sizes are for subagent-driven work with the usual review, in working days.

### Phase 1: the box works (about 12 days)

The all-in-one image, the Docker renderer, catalog apps, MCP, sign-in. No
builds, no backups.

| Package | Work |
|---|---|
| `internal/engine` | split into core + `Runtime`; `kuberuntime` (move only, first commit) |
| `internal/engine/dockerrender` (new) | plan to `DockerSet`; golden and parity tests |
| `internal/dockerrt` (new) | Docker API client, guard, Caddy admin client, netguard rules, `hy-probe` |
| `internal/engine/dockerruntime` (new) | `Runtime` on Docker: deploy with `-prev`, volume prepare, health, shared DBs |
| `internal/cli` | `standalone`, `runner`, `volume-prepare`, `netguard`, `setup-link`, `up --docker` |
| `internal/gateway` | `runnerclient` for the runtime reads and controls; `runtime` in `/api/install`; neutral tool words; nil-safe kube/sleep/templates |
| `internal/console` | `Edition: docker`: in-process gateway, one workspace at start, navigation, signed-out `/` |
| `deploy/docker` (new) | Dockerfile (multi-arch), `compose.yaml`, entrypoint; release signs `compose.yaml` |
| `deploy/install.sh` | `--docker` |
| docs | new `docs/docker.md`; README leads with the Docker edition |

Tests: section 6.4, plus `gofmt`, `go vet`, staticcheck, `go test ./...` and
race as in CI.

Live test 1, a fresh Ubuntu 24.04 VM with Docker Engine from Docker's own
packages and a test domain: the install script; the setup link; the first
admin; install Uptime Kuma (manual setup, then publish), Ghost (shared MySQL,
automatic owner) and Open WebUI; certificates issued for each host; connect
Claude Code with a key and with sign-in, `apps.install` over MCP; the
isolation checks of 6.4 by hand; reboot the VM: everything comes back and the
egress rules are back within 5 minutes; `docker compose down && up -d` keeps
all data.

Live test 2, Docker Desktop on macOS and on Windows: local mode, install Uptime
Kuma, open `http://status.localhost:8080`, connect Claude Code to
`http://yard.localhost:8080/mcp` with a key.

### Phase 2: look after the box (about 7 days)

Backups of the box (restic to S3-compatible storage or a local folder; the
backup plan's items with a Docker implementation of its helper; console page
and `hatchyard backup` through `docker compose exec`), restore onto a fresh
box, the **Update Hatchyard** button with rollback, app upgrades with a backup
first, changing the box's domain (`hatchyard set-domain`), restore of a
server-edition backup onto Docker.

Packages: `internal/backup` (a Docker runner beside the pod runner),
`internal/engine/dockerruntime`, `internal/cli`, `internal/console` (backup
and update pages), docs.

Live test: back up a box with three apps; destroy the VM; new VM, install,
restore: apps, keys and call history are back and AI clients work with their
old keys. Upgrade from the previous release with the button; then make the
new image fail its health check on purpose and see the rollback.

### Phase 3: hosted console cleanup (about 3 days)

Section 7, steps 1 to 4. Packages: `internal/console` (installs, upgrade
button, sign-in settings, health), docs. Tests: the removed pages answer
"Page not found"; ordered-server check-ins, sweeps and moves unchanged
(their tests stay green). Live test: on staging, order a server, see it check
in and upgrade; the owner's server after **Manage this server** gets the
sweep.

### Later, not scheduled

Builds (5.4); per-app egress allowlists through a proxy (4.5); the
docker-compose importer from the templates spec as a way to bring one's own
apps; rootless Docker and Podman.

## 10. Risks and open questions

- **Runner compromise is root.** Accepted: it has no network, a small typed
  API, and only standalone's user can call it. The guard is the second line.
- **Firewall backends.** `DOCKER-USER` with iptables-nft is tested; Docker's
  newer nftables mode needs its own rules. Call: support both in netguard,
  refuse to start apps on anything else, with a plain message.
- **Arm machines.** Apple Silicon and Arm servers need multi-arch images. Call:
  the catalog check verifies each recipe's digest is a multi-arch index with
  arm64; a recipe without it is hidden on Arm boxes with "Not available for
  this machine's processor."
- **Storage sizes are advice, not limits** on Docker (4.6). Accepted for one
  owner on one box.
- **Hairpin traffic** (an app calling the box's own public name) depends on
  the network in front of the box. Most clouds allow it; if not, the runner
  adds Caddy aliases for the console and gateway names, as in local mode.
- **Open:** whether the Docker edition should take a LAN address without a
  domain (owner: no IPs). Call for now: no; domain or local mode only.
- **Open:** the name users read. Call: "Hatchyard" on the box, "Docker
  edition" only where both editions are compared.

## 11. Implementation notes (Phase 1 groundwork, 2026-12-12)

Built first, without touching the engine, gateway, console or CLI:
`internal/dockerguard` (the guard and the create-body types),
`internal/dockerapi` (the Engine API client), `internal/dockerrender` (the
renderer) and `deploy/docker/compose.yaml`. What changed against the text
above, and what is still open:

- TODO **Front door:** Caddy forward_auth to /api/door/check, same as
  Traefik forwardAuth (c1-door).
- **Package names.** The guard and the client are two packages
  (`internal/dockerguard`, `internal/dockerapi`) rather than one
  `internal/dockerrt`; the renderer is `internal/dockerrender`, not under
  `internal/engine` (that tree is being changed by other work). The Caddy
  admin client, netguard and `hy-probe` are still to come; they can go in
  `internal/dockerrt` or beside these.
- **The guard is structural too.** The create body is a struct in
  `dockerguard` holding only the fields Hatchyard knows (`MaskedPaths`,
  `ReadonlyPaths` and the rest simply do not exist), and a test fails when
  `HostConfig` gains a field without a rule. Profiles today: app (also used
  for dependencies and shared instances), volume-prepare and Caddy. The
  netguard and backup-helper profiles come with those containers.
- **Labels** use the spec's prefix: `work.hatch.managed=1`,
  `work.hatch.app` (app id, `shared-<instance>`, or `hatchyard` for what
  compose makes), `work.hatch.node`, `work.hatch.role`, `work.hatch.recipe`,
  `work.hatch.volume`. The client never changes or removes an object of app
  `hatchyard` (standalone, the runner, Caddy, `hy-front`, their volumes,
  the probe volume).
- **Kept volumes cannot be labelled later.** Docker volume labels are fixed
  at create, so `work.hatch.kept=<time>` (3.6) cannot be added on remove.
  Kept data has to be recorded on Hatchyard's side (the gateway's app
  record already knows it), and the runner lists volumes by app id.
- **Names.** Volumes are `hy-<app id>-v-<volume>` for the app and
  `hy-<app id>-d-<alias>-v-<volume>` for a dependency (the `-v-` keeps them
  apart, as in the Kubernetes generator); containers `hy-<app id>` and
  `hy-<app id>-d-<alias>`; a shared instance `hy-shared-<instance>` with
  `hy-shared-<instance>-data`.
- **Addresses.** Recipes export `${app.name}.${app.namespace}.svc`. The
  renderer gives each container the network aliases `<app>` and
  `<app>.<namespace>.svc`, and a shared instance joins each consumer's
  network as `<instance>.hatchyard-data.svc`, so no recipe changes. Live
  test 1 should confirm Docker's DNS answers these dotted aliases.
- **A shared instance needs a home network** (`hy-shared-<instance>`):
  Docker cannot join a container made with network `none` to other
  networks later.
- **Credential files** (`needs[].files`) are refused by the renderer for
  now; no shipped recipe uses them. Later: a small per-app volume filled by
  volume-prepare, mounted read-only.
- **Volumes from an image's own `VOLUME` lines** that no recipe volume
  covers become anonymous, unlabelled volumes Docker makes by itself; the
  guard cannot see them. The runtime should read the image's
  `Config.Volumes` after the pull and refuse (or cover with a tmpfs) any
  path the recipe does not mount. Container removal never removes volumes
  (`v=false`).
- **Scratch folders** are tmpfs capped at the size's scratch disk, as each
  emptyDir is on Kubernetes. tmpfs pages count against the container's
  memory, so a full scratch folder can run an app out of memory where it
  would have used disk on Kubernetes.
- **Health checks** are `hy-probe http <port> <path> <host>` and
  `hy-probe tcp <port>`, run from the read-only probe volume; Docker's start
  period plays the startup probe's part.
- **Capabilities in compose.** Standalone's and the runner's entrypoints
  start as root and drop to their user, which needs `SETUID`/`SETGID`
  (standalone also `CHOWN`); "every capability dropped" in 4.1 is therefore
  "all but those two or three". `no-new-privileges` stays on.
- **One file.** Caddy's starting Caddyfile lives inside `compose.yaml` as a
  `configs:` entry (compose 2.23 or newer), so the package stays one file.
  Its admin socket is `unix//run/caddy/admin.sock|0660` (Caddy 2.8 or
  newer) on a volume only Caddy and the runner mount, shared through group
  10001. Compose cannot drop a port line by setting, so local mode also
  publishes an unused `127.0.0.1:8443`.
- **The catalog has 19 recipes**, each with a golden file
  (`internal/dockerrender/testdata`), plus one per shared instance. All
  render and pass the guard; none needed a recipe change.

### 11.1 The runtime pieces (second part, 2026-12-12)

Built next, still without touching the engine, gateway or console:
`cmd/hy-probe` (`internal/hyprobe`), `internal/caddyadmin`,
`internal/netguard`, `internal/subnets`, `internal/dockerruntime`, the
narrow exec in `internal/dockerapi`, `deploy/docker/Dockerfile`, and the
CLI commands `volume-prepare` and `netguard`. Then a live run
(`go test -tags dockerlive ./internal/dockerruntime`) on a throwaway Ubuntu
24.04 server with Docker Engine 29 from Docker's apt repository.

- **hy-probe** takes three forms: `http <port> <path> <host>` and
  `tcp <port>` (the health checks the renderer writes, against the
  container's own interface address) and `request <url>` (one GET, the
  status line and at most 1 MB of body on stdout). Exit 0 or 1, no flags,
  no environment, no proxy, redirects not followed. Static, standard
  library only, 6 MB. Section 3.8's "request as JSON on stdin" became a
  plain URL: only a GET of the container's own loopback is needed so far.
- **The probe volume** is a compose volume (`hatchyard-probe`, role
  `probe`) that only the runner mounts, read-write; the runner copies
  `/usr/local/bin/hy-probe` from its image into it at start
  (`dockerruntime.FillProbe`, an atomic rename, skipped when unchanged).
  Apps mount it read-only. Filling at every start keeps it in step with
  the image after an upgrade, which Docker's copy-on-first-mount would not.
- **One exec.** `dockerapi.ExecAllowed` takes the container and an argument
  list and refuses, before the daemon is asked, anything but: in an app or
  dependency, `hy-probe request http://127.0.0.1:<port>/<path>` (path
  limited to plain URL characters); in a shared instance, its own
  `ExecCommand`, `DumpCommand(db)` or `RestoreCommand(db)` from
  `internal/shareddb`, compared argument by argument. No user, environment,
  privileges or terminal is sent. stdin is written over the hijacked
  connection Docker gives an attached exec, then half-closed. A source
  scan holds `ExecAllowed` to one caller in the module
  (`dockerruntime.exec`). Live: the shared PostgreSQL took
  `ProvisionSQL`, `LockSQL` and `DropSQL` this way.
- **Image VOLUME lines** (the open point above): after the pull the
  runtime reads the image's `Config.Volumes`. A path a recipe volume or
  tmpfs covers exactly is fine; one inside a recipe volume is refused (a
  tmpfs there would hide the app's own data); any other gets a tmpfs capped
  at the size's scratch disk, as on Kubernetes, where such a path is part
  of the container's own files and goes with it. No anonymous volume is
  ever made.
- **Deploy and rollback** follow 3.6. A container is replaced only when
  the hash of its spec (label `work.hatch.spec`) changed. volume-prepare
  runs on every deploy (it does nothing when the owner is right already)
  and walks the volume only when its top folder's owner differs. A
  replaced shared instance rejoins its consumers' networks before it
  starts. A failed health check or a route Caddy refuses removes the new
  containers and renames each `-prev` back; the error carries the last 50
  log lines with the recipe's secret values replaced by `[hidden]`.
- **Status words.** `dockerruntime.Status` reports running, starting,
  stopped, failed or missing per app; the gateway maps them to the
  customer words (Running / Setting up / Needs your input) when it is
  wired.
- **Subnets.** The app range is the first of 10.200.0.0/16 to
  10.250.0.0/16 that overlaps no Docker network and no host route. The
  runner has no network, so the host's routes come from the netguard
  container's `hatchyard netguard routes` (the host's `/proc/net/route`).
  `dockerapi.NetworkSubnets` reads the ranges of every Docker network, and
  only the ranges: no names or ids of networks Hatchyard did not make.
- **Egress rules.** Two chains of Hatchyard's own, written in one
  `iptables-restore --noflush` step: `HY-EGRESS` from `DOCKER-USER` and
  `HY-INPUT` from `INPUT` (traffic an app sends to the host itself is
  delivered, not forwarded, so `DOCKER-USER` never sees it: the host's SSH
  port was reachable from an app network until `HY-INPUT` was added). An
  allowed packet RETURNs instead of being accepted, so Docker's own rules,
  which keep app networks apart, still run. Caddy's published 80/443 are
  matched by the port the packet was sent to (`--ctorigdstport`), since
  Docker has changed its destination to Caddy's container by then. The
  image carries Alpine's iptables, which is the nf_tables variant, the
  same as Ubuntu 22.04/24.04's; a box whose Docker uses the legacy
  backend would get its rules in the wrong place. `netguard check`
  compares `iptables -S` with the rules and reports differences for the
  5-minute check. A box without `DOCKER-USER` (Docker's nftables backend,
  `"iptables": false`) is refused with a plain message.
- **The netguard container** ran live as
  `docker run --rm --network host --cap-drop ALL --cap-add NET_ADMIN
  <image> netguard apply ...`: NET_ADMIN alone is enough. Its guard
  profile (host network) is still to add to `dockerguard`; the live run
  started it with the docker CLI.
- **Caddy routes.** One route per host with `@id` `hy-route_<app>_<host>`,
  inserted first in the one HTTP server (or the one on :443), replaced in
  place with PATCH, removed by id. The admin API over a unix socket accepts
  only the Host values "", 127.0.0.1 and ::1. Routes added through the API
  get Caddy's ordinary automatic certificates in domain mode; on-demand
  issuance (ask-gated) for an app's own domains still needs an on-demand
  automation policy, to add with the custom-domain work.
  `caddyadmin.AskHandler` and `HostSet` are the ask endpoint's logic;
  standalone serves it, and only the runner holds the admin socket, so the
  approved hosts come from the gateway's records, not from Caddy.

Found live and fixed in `compose.yaml`:

- **Caddy did not start in local mode**: `email {$HATCHYARD_EMAIL}` with
  no `.env` is an `email` directive with no argument. The line is gone
  (Let's Encrypt no longer mails about expiry; Caddy renews by itself),
  and a test now checks every value the Caddyfile reads has a non-empty
  default.
- **App hosts got TLS on port 8080 in local mode** ("Client sent an HTTP
  request to an HTTPS server"): Caddy counts a listener on any port but
  its HTTP port as HTTPS once it holds a host name. The Caddyfile now sets
  `http_port {$HATCHYARD_HTTP_PORT}`: 8080 by default (local mode), 80 in
  the `.env` the install script writes for domain mode.

Confirmed live: Docker's DNS answers the dotted aliases
(`postgres.hatchyard-data.svc` from an app network); volume-prepare from
Hatchyard's own image gives volumes to uid 999 (PostgreSQL) and 1000
(Uptime Kuma); before the egress rules both the metadata address and the
host's SSH port answered from an app network, after them neither did,
while the internet, the app's own network and the shared database did;
app networks cannot reach each other, also not through a shared instance
joined to both; remove keeps the volume and an install again uses it.

Still open:

- **Local mode's domain.** `recipes.Resolve` refuses a one-label domain
  such as `localhost`, so apps cannot be resolved for `*.localhost` yet;
  the live run used `example.test`. Local mode needs that rule relaxed
  for `localhost` only.
- **Caddy's default route.** A container on several networks takes its
  default gateway from one of them; Caddy, joined to app networks after
  `hy-front`, may send its own outgoing traffic (ACME) through an app
  network. That passes the egress rules (the internet is allowed) but
  should be pinned to `hy-front` with Docker's gateway priority (Engine 28
  and newer) when the runner joins Caddy. Likewise a shared instance's
  home network is internal, yet joining an app network gives it a way
  out.
- **Builds of the image** take about 8 minutes on 2 vCPUs (the hatchyard
  binary); the release should build it once per architecture and sign the
  digest into `compose.yaml`.
- Not built yet: the engine's `Runtime` split, `runnerclient` in the
  gateway, the runner and standalone commands (with their entrypoints and
  privilege drop), the netguard and backup-helper guard profiles, the
  5-minute rule check loop, disk measurement, and shared-database dumps
  through the runtime (the exec allowlist already takes them).

### 11.2 The runtime split, the runner and standalone (third part, 2026-12-12)

What is built since 11.1, and where it differs from the sections above:

- **The engine's runtime split is inside `internal/engine`**, not a
  separate `kuberuntime` package. The core (verify the recipe, check
  inputs, secrets, resolve, shared databases, bootstrap, report and scrub)
  ends in a `placement` that goes to `placeKube` (`kube.go`, the
  Kubernetes code moved unchanged) or `placeDocker` (`docker.go`, through
  the `DockerRuntime` interface that `dockerruntime.Runtime` meets). A
  package of its own would have meant exporting most of the engine's
  internals for one caller.
- **An app's allow list** (`AllowMode` / `AllowFrom`) is on its Caddy
  routes: a locked route is a subroute that proxies only for a
  `remote_ip` match (the connection's address, never `X-Forwarded-For`)
  and answers 403 to everyone else; a locked app with an empty list
  answers 403 to all. Before the list is read, the subroute answers 403 to
  the server's own ranges: the app range candidates (10.200 to 10.250),
  172.16.0.0/12, loopback, IPv6 unique local addresses, and the ranges of
  every Docker network (hy-front's among them). A request from there comes
  from an app, or from Docker's userland proxy, which shows its own address
  for whoever it carries, so letting it through would let anyone in. The
  gateway refuses a list that names one of those ranges, in plain words,
  and so does the runner.
- **First-run setup calls** (`bootstrap` requests to the app) go through
  `hy-probe call <url>` inside the app's container: the request as JSON on
  stdin, the status and body as JSON on stdout. The exec allowlist takes
  `request` or `call` against the app's own loopback address only.
- **The runner's state** (the app range, each app's network, and the shared
  databases' administrator values) is in a volume of its own,
  `hatchyard-runner` at `/state`, in files of mode 0600, not in
  standalone's database as section 3.5 had it: the runner has no other way
  to keep it, and standalone never needs it.
- **The runtime socket** (`/run/hatchyard/runtime.sock`): status, logs,
  restart, stop and start of an app, served by the runner to standalone's
  user only (`SO_PEERCRED`). The gateway reads app logs through it.
  `/api/install` says `runtime: docker`, and the gateway registers no
  Kubernetes tools then.
- **`hatchyard standalone`** makes the master key and the operator key on
  `/data` at first start (the operator key is in `/data/operator.key`) and
  a new agent key at each start, copies both keys onto the run volume for
  the runner, and serves the gateway on `:8080` (for Caddy) and on
  `agent.sock` (for the runner). **`hatchyard runner`** fills the probe
  volume, serves the runtime socket, and takes recipe requests over
  `agent.sock`, running them with the engine on Docker; other kinds of
  request are refused in plain words. Both start as root only to give
  their folders to their own user (10001 and 10002) and read the Docker
  socket's group, then drop to it for good (the runner needs `CHOWN` for
  that). **`hatchyard healthcheck`** is compose's check of standalone.
- **`hatchyard up --docker`** writes `compose.yaml` (and `.env` for a
  domain) to `/opt/hatchyard` and runs `docker compose up`. It refuses a
  development build's unpinned images; `--image` and `--caddy-image` pin
  others.
- **Caddy's starting config** is `HATCHYARD_CADDYFILE` in its environment,
  written to its tmpfs at each start: Docker Compose does not place an
  inline config into a read-only container (found live).
- **Local mode's domain**: `config.ValidateStackDomain` takes `localhost`
  as the stack's domain, so apps are `<name>.localhost`. A domain of an
  app's own and `up --domain` still need a public name.
- **Guard profiles** for the netguard container (the host's network,
  `NET_ADMIN` only, read-only root, no volumes; the only container with
  the host's network) and the backup helper (no network, the app's
  volumes read-only, only the backup's own volume writable,
  `DAC_READ_SEARCH` only).
- **The egress rules** are applied by the runner at start, whenever a new
  app network is made (before anything joins it) and after each request,
  and checked every 5 minutes, put back when missing. While they cannot be
  put in place the runner starts no apps, and the request says why and
  what to do. The netguard container also reads the host's routes for the
  choice of the app range.

Live run (a throwaway Ubuntu 24.04 server, Docker 29 from Docker's apt
repository, the image built from this source and pushed to a registry on
the server's loopback so it has a digest): `hatchyard up --docker` in local
mode brought up caddy, standalone (healthy) and the runner.
Standalone ran as 10001, the runner as 10002 with groups 10001 and the
Docker socket's, and no capabilities left. `/api/install` said `runtime:
docker`. Uptime Kuma, installed through the gateway's API with the
operator key, became healthy and stayed private as its manual setup asks.
listmonk (its database on the shared PostgreSQL) came up healthy and
answered through Caddy at `lists.localhost:8080` with its own page;
nothing answered on the server's public address. The egress rules were in
`DOCKER-USER` with one same-network rule per app network. From an app
network, the metadata address and the server's SSH port were blocked, and
the internet was reachable. The run found three faults, fixed before the
end:
- Compose refused Caddy's inline config.
- The client took the netguard container for one of compose's.
- The printed command for the operator key ran as root without
  capabilities, so it could not read the key.

Still open:

- A host Caddy has no route for answers 200 with an empty body (Caddy's
  default); a plain 404 would say more.
- App control (restart, stop, start) from the gateway still goes through
  the Kubernetes sleep code and answers "not available here" on Docker;
  the runtime socket already does it.
- An app whose first run needs a person (a manual setup page) cannot be
  shown that page on Docker yet.
- Log lines from the runtime socket carry no timestamps.
- The health page does not show the runner's egress refusal yet; the
  request's message does.
- `install.sh --docker`, the release's signed image digests in
  `compose.yaml`, disk measurement, shared-database dumps through the
  runtime, and Caddy's default route (11.1).
