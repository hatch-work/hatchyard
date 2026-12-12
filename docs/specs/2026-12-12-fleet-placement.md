# Fleet placement and scaling: customers get workspaces, Hatchyard runs the servers

Status: design for the owner, 2026-12-12. No code yet.

The owner, 2026-12-12: "the user never puts an order in if they provision
resources we should be able to create a droplet for them if they need to
resize we do it automatically there is no allow users to create servers."

Builds on, and does not repeat:

- `docs/superpowers/specs/2026-12-08-shared-servers-design.md` (approved
  2026-12-09): many workspaces per machine, one gateway per workspace,
  gVisor, admission policies, $19 and $49 plans.
- `docs/specs/2026-12-11-hatchyard-keep-disk.md`: data disk, setup record,
  park and restore (verified live).
- `docs/specs/2026-12-05-hatchyard-backups.md`: per-item backup and
  restore, `--from-stack`, "a restore onto another stack is a migration".
- `docs/specs/2026-12-12-operations-panel.md` (being written by another
  session): where the operators see everything below.

`docs/superpowers/specs/2026-12-09-pooled-servers-design.md` (one
Kubernetes pool, data and app nodes) is not what this builds: the owner
parked managed and multi-node Kubernetes on 2026-12-09. Each server here is
one machine running its own k3s.

## 1. The rules this design keeps

From the owner, in force before today:

- Customers own **workspaces**, never servers. They see Running, Setting up
  or Needs your input. Never a server, an IP, a size, CPU, memory, "down",
  "failed", "sleeping", "shared" or how full anything is. Enterprise teams
  may see sizes.
- Plans: Standard $19 and Plus $49, paid up front. Failed payment stops the
  workspace after 14 days. **Data is never deleted automatically.**
- Rented single-machine k3s servers, many workspaces per server.
- Memory is reserved by measured use.
- No outside platforms beyond the server provider's API (DigitalOcean
  today): no cloud KMS, no managed Kubernetes.
- Few settings: default or derive everything that is the same on every
  install.

## 2. What exists today

- A paid plan makes **one dedicated server per team** (`orders_paid.go`):
  Stripe Checkout, then an order, then a server tagged
  `hatchyard-order-<order id>` with a data disk, first boot, then
  `/api/register`. About 15 minutes from payment to Running.
- Customers can also order servers themselves from **Your servers**
  (`orders.go`). That goes away (section 4).
- `billing_plans.go` already carries `MemoryMB` (Standard 1024, Plus 3072)
  and `Builds` as internal placement data, never shown.
- Each server runs **one workspace**: one gateway in the `hatchyard`
  namespace, apps in `app-<name>` namespaces, each with its own quota and
  network policy. The gateway has cluster-wide rights. Nothing yet lets two
  workspaces share a k3s.
- The gateway's room check (`gateway/room.go`) compares a new app's
  requests with what the server has left, keeping 15% free, and refuses
  with `no_room`.
- Check-ins (`checkin.go`): every 5 minutes, signed with the operator key,
  carrying address and release. Metrics are not in them yet.
- The network watch (`netwatch.go`) sees every server from outside:
  liveness each tick, names, certificates, closed ports, traffic.
- The upgrade sweep (`upgrade.go`) keeps ordered servers on the pinned
  release, one server at a time.
- Park and restore of a whole server from its data disk works, with the
  recovery key the console keeps (`stopstart.go`, `datadisk.go`).
- The gVisor test for every recipe exists (`internal/livetest`), as phase 0
  of the shared-servers design.

## 3. Words

- **Workspace**: what a team pays for. One gateway, its apps, its data, its
  names (`yard.<workspace>.<workspace domain>` and
  `<app>.<workspace>.<workspace domain>`). Names never change when the
  workspace moves.
- **Fleet**: every server Hatchyard runs for paying teams. The console owns
  it. No customer account owns a fleet server.
- **Fleet server**: one rented machine, one k3s, one data disk, the
  server's trusted agent, and the gateways of the workspaces placed on it.
- **Reserved memory** of a workspace: what placement counts for it
  (section 5.2).
- **Placement line**: a server takes new workspaces only while its reserved
  memory stays under 80% of what k3s can give pods.
- **Spare**: a ready fleet server holding no workspace.
- **Autoscaler**: the console sweep that places, creates, moves, resizes and
  drains. Every action it takes is written to the fleet actions log.

## 4. Decision: customers never order servers

- The **Your servers** pages and the order form are removed for customers.
  Billing is the only way in: pay, and the workspace is set up.
- Site admins keep a server list in the operations panel, and one action:
  **Make a spare now**. They never pick a server for a team by hand except
  through the move action in section 7 (for support cases).
- **Connect an install** (a self-hoster linking their own server) leaves the
  hosted console. Owner decision 2026-12-12: self-hosters run the Docker
  edition instead, one package on one machine with its own console
  (docs/specs/2026-12-12-docker-edition.md). Installs already connected keep
  working until they are moved; none is ever part of the fleet.
- `HATCHYARD_CONSOLE_DO_SIZE` stops deciding what a paid team gets. The
  fleet picks sizes (section 6.3).

Why: it is the owner's instruction, and it is the only way density and
automatic recovery work. A server a customer "owns" cannot be packed,
drained or replaced without asking them.

## 5. Placing a new workspace

### 5.1 The flow

1. Stripe confirms the payment (as today).
2. The console makes the workspace record and its names, then asks the
   placer for a server.
3. The placer picks a server (5.3) and records the placement **before**
   anything is sent to the server, so a retry places it on the same one.
4. The console asks that server's trusted agent to create the workspace:
   namespaces, quota, the workspace's gateway, its keys. DNS records for the
   workspace's names point at that server.
5. The workspace's gateway registers, as an ordered server does today.

Customer sees Setting up from step 1 and Running after step 5. Target:
**under 3 minutes from payment to Running** when a server has room, which
is always, because of the spare (section 6).

If no server has room and no spare is ready, the workspace waits in
Setting up, the placer marks it urgent, a server is created (within the
cost limits, 6.4), and the owner gets an email at once. Payment is never
refused for lack of room.

### 5.2 What a workspace counts for

Memory decides placement. CPU is shared and bursts (shared-servers design).

```
reserved = overhead + max(requests, measured)
```

- **overhead**: the workspace's own gateway (about 150 MB, measured).
- **requests**: the sum of memory requests of every app the workspace has
  installed, **including sleeping apps** (a sleeping app must be able to
  wake). Apps the customer stopped count zero; starting one goes through
  the room check again (5.4). Recipe `reserve` values are already measured
  per app, so requests already follow real use.
- **measured**: the 95th percentile of the workspace's real memory use
  (working set of all its pods) over the last 7 days, from check-ins
  (section 9), plus 20%.
- **A new workspace** has no history and usually no apps yet. For its first
  7 days it counts at least half its plan's room: Standard 512 MB, Plus
  1536 MB. Early customers install marketplace apps soon after paying; this
  keeps a fresh server from being packed with empty workspaces that all
  fill up in week one.

The plan's room (`MemoryMB`) is the workspace's **cap**, enforced by the
sum of its namespaces' quotas (shared-servers design, "Room and quota"). It
is not what placement reserves. Placing by measured use instead of by cap
is deliberate overcommit: most workspaces sit well under their cap. The
move-out line (7.1) catches the ones that grow.

Each server also carries fixed costs: Linux and k3s, Traefik, the shared
databases, the trusted agent, and, on servers holding Plus workspaces, the
shared build allowance of 4 GB. These are read from the server, not
assumed.

### 5.3 Which server

**Best fit**: the server where the workspace fits under the placement line
and leaves the least room free. Ties go to the server with fewer
workspaces, then the older one.

Why best fit and not "most free memory" (the shared-servers design said the
latter): best fit keeps some servers empty or nearly empty, which keeps big
gaps for Plus workspaces and makes scale-in cheap. Neighbours that are busy
on CPU are handled by the busy flag (7.1), not by spreading.

A server is skipped when it:

- is a spare still being set up, draining, parked, or lost;
- is a one-workspace server from before this design (8.1);
- has not checked in for 15 minutes, or the network watch has a liveness
  problem open for it;
- is not on the pinned release;
- is marked busy (7.1).

**No anti-affinity for now.** Two workspaces of one company may share a
server; there is one team per account anyway. **Enterprise** is the one
exception: an Enterprise workspace is placed **alone** on a server of its
own size. It is still a fleet server, run by us.

One region for now: the console's region setting.

### 5.4 Installs on a full server

Today the gateway refuses an install with `no_room` when the server is
full. On a fleet server that would show the customer our capacity. So:

- The workspace's gateway checks an install against the **workspace's plan
  cap** only. Over the cap, the customer gets the calm plan-room message
  they get today ("This workspace has no room for…; Plus has more room").
- If the workspace is under its cap but the **server** has no room, the
  install is accepted and waits in Setting up. The gateway reports
  `waiting_for_room` to the trusted agent, which tells the console at once
  (not at the next 5-minute check-in).
- The console makes room within 15 minutes: it moves the workspace whose
  move copies the least data and frees enough room (section 7), choosing
  another workspace than the one installing when that is cheaper. The
  install then goes ahead.

## 6. Scaling out: the spare

### 6.1 Rule

Keep **free room under the placement line, summed over servers that could
each take a whole Plus workspace, of at least two Plus rooms (6 GB)**, and
at least **one spare**. When either is short, create a server.

Why two Plus rooms: a server takes 10 to 15 minutes to create and set up;
two Plus sign-ups in that window must not wait. Why count only servers that
fit a whole Plus room: ten servers each 300 MB short of a workspace add up
to room nobody can use.

A server is created **ahead of demand**, never because a customer is
waiting, except when the spare was already used up (5.1).

### 6.2 What a new fleet server is

- Created through the existing order machinery as an order owned by the
  console itself, not by an account. So the order tag, the orphan sweep,
  the data disk code, the network watch, the upgrade sweep and the retry
  logic all apply unchanged.
- Always with a data disk, on the **pinned release** (the one the upgrade
  sweep enforces).
- Its own fleet name under the workspace domain (for example
  `s-7k2m.example.com`), used only by operators and the console. Customers
  never see it.
- Fully set up before it counts as a spare: k3s running, the trusted agent
  checked in, the shared databases up, common images pulled.

### 6.3 Sizes

One ladder of general-purpose, shared-CPU sizes: **8 GB, 16 GB, 32 GB**. A
new server takes:

- 8 GB while the fleet holds fewer than 10 workspaces;
- 16 GB up to 40 workspaces;
- 32 GB above that.

Why: the spare costs money while empty. Early on, a small spare is cheap;
later, bigger servers carry the fixed costs (k3s, Traefik, databases) over
more workspaces. The ladder is code, not a setting. An Enterprise workspace
gets the smallest size whose 80% holds its reserved memory plus its own
fixed costs.

### 6.4 Cost limits

- **Most servers**: the existing `HATCHYARD_CONSOLE_DO_MAX_SERVERS`, now
  counting fleet servers.
- **Most new servers in 24 hours**: 3, in code. Stops a loop from creating
  servers all day.
- **Monthly spend ceiling**: one new setting,
  `HATCHYARD_CONSOLE_FLEET_MAX_MONTHLY_USD`. The console adds up the
  provider's hourly price of every fleet server and data disk (read from
  the provider's API, never typed in) and does not create a server that
  would take the monthly run rate over it. No default: until the owner sets
  it, the console creates no fleet server on its own and says so on the
  Health page.
- **The owner is emailed** for every server created, every resize, every
  limit that stopped an action, and every customer kept waiting for room.
- A limit that stops a server **never stops a customer's install or
  payment**: they wait in Setting up, and the owner is told why.

## 7. Growing: move first, resize rarely

A resize powers the server off for a minute or more, for every workspace on
it. A move touches one workspace, one app at a time. So the autoscaler
**moves workspaces** to make room, and resizes in place only when a move is
worse.

### 7.1 When something must give

Read every 5 minutes from check-ins, per server:

| Line | Condition | Action |
|---|---|---|
| Placement | reserved over 80% | no new workspaces |
| Move-out | reserved over 90%, or real memory use over 85% for 15 min | move one workspace off (7.3) |
| Busy | load over 1.5 per vCPU for an hour, or CPU 95th percentile over 85% for a day | no new workspaces; move the busiest workspace off in the next quiet window |
| Disk | data disk over 80% full | grow the disk online (7.5) |

A workspace that alone needs more than half of the biggest server is
flagged to the owner: it belongs on an Enterprise server, and that is a
sales conversation, not an automatic action.

### 7.2 Which workspace moves

The one whose move copies the least data and brings the server back under
the placement line. Never the same workspace twice in 7 days, except to
recover from a lost server. Busy moves pick the workspace using the most
CPU instead.

### 7.3 How a workspace moves

A workspace's state on a server is:

- its gateway's database (on the data disk) and master key;
- its apps' Kubernetes objects;
- its apps' volumes (folders on the data disk);
- its apps' databases in the server's shared PostgreSQL or MySQL (one
  database and login per app).

The keep-disk path moves a **whole server's** state and cannot move one
workspace. Data disks cannot be split either, and a server takes only a few
disks, so a disk per workspace does not fit 20 workspaces on one machine.
**The move uses the backup path**: snapshots to the fleet's backup
repository, restored on the target with `--from-stack`, per item, as the
backups design already does for "own server to own server". One mechanism,
already tested, encrypted, and it leaves a backup behind as a side effect.
This makes a backup target a requirement for every fleet server (Phase B).

Steps, run by the console and carried out by the two servers' trusted
agents:

1. **Prepare the target.** Create the workspace's namespaces, quota and
   policies on the target. Take a fresh snapshot of every item on the
   source while it runs (incremental, so quick when backups are current).
   Restore the gateway and every app on the target, **stopped**.
2. **Freeze.** The source gateway takes a new hold, `moving`: reads still
   work, changes wait (MCP and API answer 409 with a retry hint, as the
   unpaid hold does). The console shows Setting up only if the move takes
   over 10 minutes.
3. **Cut over one app at a time.** For each app: stop it on the source,
   take the final snapshot (volumes, and a dump of its database), restore
   that delta on the target, start it, wait until it answers its check.
   The source's Traefik then forwards that app's name to the target, so
   visitors reach it before DNS changes.
4. **Gateway last.** Final snapshot of the gateway database, restore,
   start the gateway on the target, check that it answers with the same
   install id and keys.
5. **DNS.** Point the workspace's names at the target. Workspace records
   are kept at a 60-second time to live so this is quick. The source keeps
   forwarding for 10 minutes after.
6. **Unfreeze** on the target. The console records the new placement.

**Downtime target per app: under 5 minutes** for an app with up to 5 GB of
data, measured from stop on the source to answering on the target. An app
with more data, or one the measurement says copies slower than that, moves
only in the workspace's **quiet window** (the 2 hours with least traffic
over the last 14 days, from the gateway's call and traffic records), and
its team admins get an email 24 hours before: "Planned maintenance on
<date> at <time>: some apps restart and may be unreachable for up to
<n> minutes. Nothing for you to do." It never says why.

### 7.4 Rolling back

Until step 6, the source is untouched except that apps are stopped one at a
time. So:

- An app that does not answer on the target within 10 minutes: stop it
  there, start it again on the source, drop the forward. The move stops
  and rolls back every app already moved, in reverse order, the same way.
  Data written on the target since its cut-over is first snapshotted back
  to the source (the same final-snapshot step, in the other direction).
- The gateway failing on the target: DNS stays (or goes back) to the
  source, the source gateway unfreezes.
- The console or an agent restarting mid-move: each step is recorded in a
  moves table and runs again safely. A move older than 2 hours is rolled
  back and reported.

After a good move, the **source copy is kept, stopped, for 7 days** and
until the target has made its own good backup. Then the trusted agent
removes the copy. This is the only automatic removal in the design, and it
removes a **duplicate**: the customer's data is still on the target and in
the backup repository. It is written to the fleet actions log.

### 7.5 Resize in place, and disks

Resize in place only when:

- the server holds one or two workspaces whose moves would each copy more
  than 20 GB, and it has been over the move-out line for a day; or
- it is an Enterprise server whose workspace has outgrown it.

Rules:

- **CPU and memory only, never the disk**: that kind of resize can be
  undone. Data lives on the data disk, so the root disk never needs to
  grow.
- Only in the server's quiet window, with the same 24-hour notice to the
  admins of every workspace on it.
- The autoscaler checks that every workspace answers after the restart;
  if the server does not come back in 15 minutes, the recovery path
  (section 10) takes over.

**Disks grow online**, with no notice and no downtime (`grow-data`, built):
at 80% full, by half its size or 20 GB, whichever is more. Disk growth
counts against the spend ceiling. A disk never shrinks.

## 8. Today's servers

### 8.1 Migration path

Every server ordered before this (one per team) becomes a **fleet server
holding one workspace**, layout `legacy`:

- It joins the fleet tables, is measured, upgraded, watched and recovered
  like any fleet server.
- Nothing is placed on it. Its gateway has cluster-wide rights; a second
  workspace there would not be isolated.
- Its team sees no change and no notice.

When Phase B is in, each legacy server is a candidate for a move: its one
workspace moves to a shared server (same steps as 7.3, run in its quiet
window with notice), and the empty legacy server is drained (section 11).
The owner approves each of these moves at first (they are saving money,
not fixing a problem); after five clean ones the autoscaler does the rest
on its own, at most one a day.

### 8.2 Before shared servers land (Phase A0)

Multi-workspace servers need the shared-servers design's phase 1 (8.3).
Until then, the spare still gives the owner's "never order, no wait" with
today's engine:

- A spare boots, installs k3s, mounts its data disk, pulls the common
  images, and then **waits for its assignment** instead of running
  `hatchyard up` (today the domain is baked into first boot).
- On payment, the console assigns the spare to the team: it hands the
  waiting first-boot script the domain, email and plan settings over the
  same registration token, and `hatchyard up` runs. Target: Running in
  under 5 minutes instead of about 15.
- A new spare is created at once (within the cost limits).

Each team still gets its own server in A0. A0 is legacy layout from the
start, and joins 8.1's path later.

### 8.3 What the server half needs (from the shared-servers design)

- **Per-workspace namespaces**: the workspace's gateway in `w-<id>`, its
  apps in `w-<id>-<app>`, with a short workspace id so names stay under
  Kubernetes' 63 characters. Today's `app-<name>` stays for legacy servers.
- **The trusted agent** per server: the only thing that creates workspace
  namespaces, quotas, gateways and keys, and runs moves. It has
  cluster-wide rights; workspace gateways have rights only in their own
  namespaces.
- **Admission policies**: refuse workspace pods without gVisor, without
  Pod Security "restricted", or outside the workspace's namespaces.
- **Quotas**: memory request equals limit; small CPU request with burst up
  to the plan's cap; PID and ephemeral storage limits. The workspace's total
  across its namespaces is summed by the trusted agent and enforced at
  install.
- **Network policies**: default deny between workspaces. A workspace's apps
  reach their own dependencies, the ingress and the egress allow-list. The
  shared databases take each app's login only from that app's namespace
  (built in lean change 3).
- **Per-workspace gateway, per-workspace keys**, as today on one-workspace
  servers. Not a shared gateway: one gateway per workspace holds only that
  team's tokens, so a gateway bug leaks one team, not twenty. About 150 MB
  each, counted in the workspace's overhead.
- **Cookies and certificates**: each workspace under its own
  `<workspace>.<workspace domain>`, the cookie guard as today, one wildcard
  certificate per workspace by DNS-01. The Public Suffix List entry still
  needs the owner's OK.
- **Builds** (Plus only): one-off rootless build jobs in the workspace's
  build namespace, drawing on the server's 4 GB build allowance, one per
  workspace at a time.

## 9. Measurement

The check-in grows a metrics part, sent by the trusted agent every 5
minutes:

- per server: CPU use, load, memory total, memory used, memory requested,
  what k3s can give pods, data disk size and use;
- per workspace: memory working set and requests of its pods, CPU use, the
  size of its volumes and databases (for move cost), and `waiting_for_room`.

Read from `metrics.k8s.io` (RBAC added in c0-maxsize) and the node. Signed
with a **server key** the console issues at registration, separate from the
workspaces' operator keys: one server, one key, one check-in for all its
workspaces. Legacy servers keep signing with their operator key.

The console keeps 14 days at 5-minute steps (about 4,000 rows per server
and per workspace), then daily summaries for a year, for cost reports.

## 10. A lost server

**Lost** means: the network watch's liveness has failed for 10 minutes,
there has been no check-in for 15 minutes, and the provider's API says the
server is off, missing or unreachable. All three, so a network blip does
not start a recovery.

Then, automatically:

1. **Make sure the old server is gone**: power it off through the API (or
   find it already gone). This is what stops two servers using one disk;
   the provider attaches a disk to one server at a time.
2. Create a new server of the same size in the same region with **the same
   data disk** attached, on the release the record names or the pinned one,
   and run the verified restore (`hatchyard up --data-disk auto
   --recovery-key-file -`) with the recovery key the console keeps.
3. Point every workspace's names at the new server. Check every gateway
   answers with its own install id.

The whole server comes back: every workspace on it, same apps, same data,
same keys. Target: **every workspace Running within 30 minutes** of the
server being declared lost.

If the restore fails, or the disk itself is lost: each workspace is
restored from the backup repository onto other servers, one workspace at a
time, through the move's restore steps (7.3 steps 1, 4, 5). Data since the
last backup is lost in that case; the owner is told at once and decides
what the affected teams are told.

What customers see the whole time: **Setting up**. Never "down". Their
apps' visitors get the gateway's starting page where the proxy still
answers, and nothing where it does not.

Limits: one automatic recovery at a time. A second lost server while one
recovery runs waits, and the owner is emailed. Every recovery is in the
fleet actions log, with timings.

## 11. Scaling in

A server is a **drain candidate** when, for 7 days:

- its reserved memory stays under 30%, and
- every workspace on it fits elsewhere under the placement line, still
  leaving the spare rule (6.1) satisfied after they move, and
- the fleet keeps at least two servers plus the spare.

Draining moves each workspace off (7.3), one per quiet window. When the
server is empty, it is **parked** (keep-disk path): the server goes, the
disk is kept. Nothing deletes the disk on its own: the operations panel
lists it as "empty after drain, every workspace confirmed running elsewhere
with a good backup", and the owner deletes it with one click.

**The owner approves every drain** in the panel in Phase C. A drain only
saves money and costs each moved app a few minutes; that trade is the
owner's to make until it has been seen to work. After ten clean drains the
autoscaler drains on its own, at most one server a week, and still emails
the owner each time.

Spares are never drained while the spare rule needs them.

## 12. Operations panel: the fleet section

What `docs/specs/2026-12-12-operations-panel.md` shows for the fleet (site
admins only):

- **Servers**: one row each with fleet name, size, release, layout (shared
  or legacy), role (spare, active, draining, parked, lost), last check-in,
  memory reserved / used / available as a bar with the 80% and 90% lines,
  CPU and load, data disk use, workspaces on it, monthly cost.
- **Workspaces on a server**: team, plan, reserved memory and how it was
  worked out (requests, measured, or new-workspace minimum), real use,
  data size, quiet window.
- **Autoscaler log**: every action (create, assign spare, place, move,
  resize, grow disk, drain, park, recover, remove a move's duplicate copy),
  with reason, numbers that triggered it, start, end, outcome, and per-app
  downtime for moves. Actions waiting for owner approval at the top, with
  Approve and Decline.
- **Cost**: run rate now against the monthly ceiling, servers created in
  the last 24 hours against the limit of 3, spend per workspace on average,
  plan revenue against fleet cost.
- **Actions**: Make a spare now; Move this workspace (to a server the placer
  picks, or a named one); Approve drain.

## 13. Tables, sweeps and changes

Console migrations (appended at the end, as always):

- `fleet_servers`: id, order id (the order carries the provider tag and
  data disk), fleet name, region, size, layout, role, pinned release,
  allocatable memory, created, retired.
- `workspace_placements`: workspace (install) id, team, server, reserved
  memory and its source, placed, state (placing, running, moving).
- `fleet_metrics_server` and `fleet_metrics_workspace`: the 5-minute rows
  of section 9, and their daily summaries.
- `fleet_actions`: kind, server, workspace, reason, trigger numbers, state,
  started, finished, by (autoscaler or an admin), approval, error,
  cost change.
- `fleet_moves`: one row per move, one row per step, so a move resumes or
  rolls back after a restart.

Console sweeps, each one action at a time, like the upgrade sweep:

- **Placer**: on payment and every minute for waiting workspaces.
- **Spare keeper**: every 5 minutes; the spare rule and the cost limits.
- **Pressure sweep**: every 5 minutes; the lines in 7.1; at most one move
  started per server per hour, and at most two moves running in the fleet.
- **Recovery watch**: every minute; section 10.
- **Drain sweep**: daily; proposes drains (Phase C).

Server side: the trusted agent, per-workspace namespaces, admission
policies, the `moving` hold, `waiting_for_room`, Traefik forwarding during
cut-over, metrics in the check-in, the server key.

## 14. Phases

### Phase A0: spares for one-workspace servers (today's engine)

- Console: remove ordering for customers; console-owned orders; spare
  keeper with the cost limits and owner emails; assign-on-payment;
  `fleet_servers`, `fleet_actions`.
- Server: first boot that waits for its assignment.
- Tests: unit tests for the spare rule and every cost limit with a fake
  provider; assignment races (two payments, one spare); a spare that never
  finishes setting up is replaced, not assigned.
- Live test on throwaway servers (staging console, Stripe test cards): pay
  for two teams, check the first is Running in under 5 minutes from the
  spare and a new spare is made; set the server limit to the current count
  and check the third payment waits in Setting up and the owner email is
  sent. Delete every test server and disk at the end.

### Phase A: placement onto shared servers, and the spare

- Needs the shared-servers design's phase 1 (8.3).
- Console: placer (best fit, reserved memory, new-workspace minimum),
  `workspace_placements`, metrics tables, check-in metrics, server key,
  urgent room requests.
- Server: trusted agent creates workspaces; per-workspace namespaces;
  `waiting_for_room`; metrics.
- Tests: placement table tests (best fit, skip rules, fragmentation,
  Enterprise alone); reserved memory from requests, measured and minimum;
  isolation tests in CI (a workspace cannot reach another's pods, database,
  gateway or Kubernetes objects); gVisor test passing for every recipe
  offered.
- Live test: two fleet servers, place six test workspaces with marketplace
  apps, check they pack as computed, fill one past 80% and check placement
  skips it, check one workspace's apps cannot reach another's.

### Phase B: moves and rebalancing

- Needs a backup target on every fleet server.
- Console: pressure sweep, `fleet_moves`, quiet windows, maintenance
  emails, legacy-server moves with owner approval.
- Server: the `moving` hold, per-app cut-over, Traefik forwarding, removal
  of the duplicate after 7 days.
- Tests: every move step resumed after a restart; rollback at each step;
  the duplicate is never removed before the target's good backup.
- Live test: a workspace with Marketing kit and an app with a database and
  some data, an outside probe every 5 seconds on each app; move it and
  check each app's downtime is under 5 minutes and data matches; kill the
  target agent mid-move and check a clean rollback with no data lost; move
  a legacy server's workspace onto a shared server.

### Phase C: scale in and automatic recovery

- Console: recovery watch, provider power-off (new: the provider client
  today cannot power off a server), drain sweep with approvals, parking of
  drained servers, in-place resize in quiet windows.
- Tests: "lost" needs all three signals (any two alone start nothing); one
  recovery at a time; a drain that would break the spare rule is not
  proposed; resize never changes the disk.
- Live test: power off a throwaway fleet server holding two test
  workspaces through the provider's API and check both are Running on a new
  server within 30 minutes with their data; approve a drain and check the
  server is parked and its disk listed, not deleted; resize a test server
  in place and check it comes back.

## 15. Risks, and what needs the owner

**Needs the owner:**

1. **The monthly spend ceiling** (`HATCHYARD_CONSOLE_FLEET_MAX_MONTHLY_USD`).
   No fleet server is created automatically until it is set.
2. **The cost of the spare.** One idle 8 GB server is paid for at all
   times once there is a paying team. With one or two teams, that roughly
   doubles hosting cost. It is the price of "never wait".
3. **The Public Suffix List filing** (already open): shared servers need it
   before two customers' workspaces share one.
4. **Backup target for the fleet** (Phase B): moves and disk-loss recovery
   use it. A self-hosted S3-compatible store keeps to "no outside
   platforms"; the backups design allows either.

**Decided here, tell us if you disagree:** removing a move's stopped
duplicate copy after 7 days and a good backup on the new server (7.4); the
owner approving drains and legacy moves until they have run clean.

**Risks:**

- **Shared servers are the big build.** Phase A depends on per-workspace
  namespaces, the trusted agent and admission policies, none built yet.
  A0 gives the "no orders, no wait" half first.
- **Overcommit by measured use.** If many workspaces grow at once, moves
  queue up. The 80%/90% lines, the two-Plus-room spare and the limit of two
  moves at a time bound it; the panel shows the backlog.
- **Disk I/O is not capped** on a shared server. A busy database slows its
  neighbours. The busy line moves the heavy workspace; the true fix is
  Enterprise or microVMs later.
- **Move downtime for big apps** is longer than 5 minutes; those move only
  in quiet windows with notice.
- **A recovery on a false alarm** would restart a whole server. Three
  independent signals and the power-off-first step keep it to one copy of
  the data, never two.
- **Provider limits** (servers per account, disks per server, API rate
  limits) cap how fast the fleet grows; the 3-a-day limit sits under them.
