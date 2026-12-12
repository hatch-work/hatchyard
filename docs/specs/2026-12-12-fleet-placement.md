# Fleet placement and scaling: customers get workspaces, Hatchyard runs the servers

Status: design for the owner, 2026-12-12. No code yet. Revised the same day
for the two decisions below.

The owner, 2026-12-12: "the user never puts an order in if they provision
resources we should be able to create a droplet for them if they need to
resize we do it automatically there is no allow users to create servers."

## Decisions 2026-12-12

Two owner decisions, made after the first draft. They override anything
below that reads otherwise.

1. **Plans are soft.** A workspace has a plan (Standard $19, Plus $49, or
   Enterprise). Its apps may use more than the plan includes. We bill the
   difference as **overage at the end of the period**, from measured usage;
   reserved memory over time is the main measure (section 9). Nothing is
   cut off or slowed for using more than the plan. The spend ceiling
   (`HATCHYARD_CONSOLE_FLEET_MAX_MONTHLY_USD`) protects us from runaway
   server costs: it limits our fleet, never a customer. Customers see their
   usage and the expected extra charge in plain words before the bill.
2. **No automatic restarts of customer work.** Customers may run long
   processes, and a restart interrupts them. Placing a workspace that is
   running, moving a workspace to another server, resizing a server (the
   provider powers it off to resize), and moving a server to a fresh one
   (data disk detach and attach, for an OS refresh or a system-level
   upgrade) are **never done automatically while apps are running**. When
   the fleet needs one, it becomes a **proposed maintenance** that the
   workspace's admins schedule, or that runs in the workspace's
   maintenance window if it has set one (section 8). Until then the
   workspace keeps running where it is, using more than its plan and
   paying overage. Two exceptions, stated in 8.5: a failing or unreachable
   server is recovered at once (its apps are already down), and security
   emergencies are announced and scheduled for the earliest window.
   In-place upgrades that keep apps running continue automatically
   (section 10).

New workspaces are placed on servers with room, so placement itself never
restarts anything.

Builds on, and does not repeat:

- `docs/superpowers/specs/2026-12-08-shared-servers-design.md` (approved
  2026-12-09): many workspaces per machine, one gateway per workspace,
  gVisor, admission policies, $19 and $49 plans.
- `docs/specs/2026-12-11-hatchyard-keep-disk.md`: data disk, setup record,
  park and restore (verified live).
- `docs/specs/2026-12-05-hatchyard-backups.md`: per-item backup and
  restore, `--from-stack`, "a restore onto another stack is a migration".
- `docs/specs/2026-12-12-operations-panel.md`: where the operators see
  everything below.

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

From today: plans are soft and billed by use (section 9), and the fleet
never restarts customer work on its own (section 8).

## 2. What exists today

- A paid plan makes **one dedicated server per team** (`orders_paid.go`):
  Stripe Checkout, then an order, then a server tagged
  `hatchyard-order-<order id>` with a data disk, first boot, then
  `/api/register`. About 15 minutes from payment to Running.
- Customers can also order servers themselves from **Your servers**
  (`orders.go`). That goes away (section 4).
- `billing_plans.go` already carries `MemoryMB` (Standard 1024, Plus 3072)
  and `Builds` as internal data, never shown and not enforced. From today
  `MemoryMB` is what the plan **includes**, the line overage is measured
  against (section 9).
- Each server runs **one workspace**: one gateway in the `hatchyard`
  namespace, apps in `app-<name>` namespaces, each with its own quota and
  network policy. The gateway has cluster-wide rights. Nothing yet lets two
  workspaces share a k3s.
- The gateway's room check (`gateway/room.go`) compares a new app's
  requests with what the server has left, keeping 15% free, and refuses
  with `no_room`. On a hosted workspace the console turns that into "We've
  been told and are making room" (`capacity.go`).
- Check-ins (`checkin.go`): every 5 minutes, signed with the operator key,
  carrying address, release and a server reading (CPU, memory, load, disks,
  traffic), kept in `server_metrics`: raw readings for 48 hours, hourly
  rows for 30 days. These are per **server**, not per workspace, and say
  nothing about what apps have reserved.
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
- **Billed room** of a workspace: the memory its apps have reserved, as
  measured for billing (section 9.1). Not the same number as reserved
  memory: placement adds our own overhead and margins, billing does not.
- **Included room**: the plan's `MemoryMB`. Billed room above it, averaged
  over the period, is overage.
- **Placement line**: a server takes new workspaces only while its reserved
  memory stays under 80% of what k3s can give pods.
- **Spare**: a ready fleet server holding no workspace.
- **Running work**: any app of the workspace that is not stopped by the
  customer. A workspace with none has no running work; its gateway does not
  count.
- **Proposed maintenance**: a restart the fleet needs and the workspace's
  admins schedule (section 8).
- **Maintenance window**: a weekly two-hour slot a workspace may set, off
  by default (8.3).
- **Autoscaler**: the console sweeps that place, create spares, grow disks,
  propose maintenance, carry out scheduled maintenance and recover lost
  servers. Every action is written to the fleet actions log.

## 4. Decision: customers never order servers

- The **Your servers** pages and the order form are removed for customers.
  Billing is the only way in: pay, and the workspace is set up.
- Site admins keep a server list in the operations panel, and one action:
  **Make a spare now**. They never pick a server for a team by hand except
  through the move action in section 15 (for support cases), and that move,
  too, runs only at a time the workspace's admins chose.
- **Connect an install** (a self-hoster linking their own server) leaves the
  hosted console. Owner decision 2026-12-12: self-hosters run the Docker
  edition instead, one package on one machine with its own console
  (docs/specs/2026-12-12-docker-edition.md). Installs already connected keep
  working until they are moved; none is ever part of the fleet.
- `HATCHYARD_CONSOLE_DO_SIZE` stops deciding what a paid team gets. The
  fleet picks sizes (section 6.3).

Why: it is the owner's instruction, and it is the only way density works.
A server a customer "owns" cannot be packed or replaced; a workspace on a
fleet server can be moved, at a time its admins choose.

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

Nothing is running yet, so placement restarts nothing. Customer sees
Setting up from step 1 and Running after step 5. Target: **under 3 minutes
from payment to Running** when a server has room, which is always, because
of the spare (section 6).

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
  (section 12), plus 20%.
- **A new workspace** has no history and usually no apps yet. For its first
  7 days it counts at least half its plan's included room: Standard 512 MB,
  Plus 1536 MB. Early customers install marketplace apps soon after paying;
  this keeps a fresh server from being packed with empty workspaces that
  all fill up in week one.

The plan's included room is **not a cap** (Decision 1). It is the line
overage is billed from (section 9), and it sets the new-workspace minimum
above. Placing by measured use is deliberate overcommit: most workspaces
sit well under what they could reach.

What does bound a workspace, so one team cannot take a whole shared server
from its neighbours: each app's memory request equals its limit (11.3,
Quotas), and the workspace's total quota across
its namespaces is **half of what its server can give pods**. That bound
protects neighbours; it is not the plan, and a workspace near it is a sales
conversation for an Enterprise server (7.1), never a refusal.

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
gaps for Plus workspaces and keeps the spare rule cheap. Neighbours that
are busy on CPU are handled by the busy line (7.1), not by spreading.

Because a workspace, once placed, moves only at a time its admins choose,
the placement line also has to leave **room to grow in place**: the 20%
above the line is that room. Workspaces that outgrow it wait for a
scheduled move (7.1); they are never moved on their own.

A server is skipped when it:

- is a spare still being set up, draining, parked, or lost;
- is a one-workspace server from before this design (11.1);
- has not checked in for 15 minutes, or the network watch has a liveness
  problem open for it;
- is not on the pinned release;
- has a scheduled maintenance of its own (8.4) in the next 7 days;
- is marked busy (7.1).

**No anti-affinity for now.** Two workspaces of one company may share a
server; there is one team per account anyway. **Enterprise** is the one
exception: an Enterprise workspace is placed **alone** on a server of its
own size. It is still a fleet server, run by us.

One region for now: the console's region setting.

### 5.4 Installs on a full server

Today the gateway refuses an install with `no_room` when the server is
full, and the console tells a hosted customer "we are making room". On a
fleet server, with soft plans:

- The workspace's gateway **never refuses an install for the plan**. The
  install goes ahead; if it takes the workspace over its included room, the
  Billing page shows the expected extra charge from the next reading
  (section 9.3). The plan-room message ("Plus has more room") is retired.
- If the **server** has no room for the new app, the install is accepted
  and waits in Setting up. The gateway reports `waiting_for_room` to the
  trusted agent, which tells the console at once (not at the next 5-minute
  check-in). The workspace's running apps are not touched.
- The console looks for room **without restarting anyone**:
  1. If another workspace on the server has **no running work**, it is
     moved to another server at once: nothing of the customer's is running
     to interrupt. Its admins are not asked; the move is in the fleet
     actions log.
  2. Otherwise, the installing workspace gets a **proposed maintenance**
     (section 8): "To finish adding Grafana, your workspace needs a short
     maintenance: your apps restart and are unreachable for about 5
     minutes." The app shows Needs your input until a time is chosen, then
     Setting up until the move is done. If the workspace has a maintenance
     window, the move is scheduled into the next one and the admins are
     told; they can choose "Now" instead.
  3. Never: moving a third workspace with running work so the installing
     one can stay. That would restart someone who did not ask.
- If the install takes the workspace past the neighbour bound (5.2), it
  waits in Setting up the same way and the owner is emailed: the workspace
  belongs on an Enterprise server.

Rare by design: placement keeps 20% of every server above the placement
line, and the spare rule keeps whole empty servers ready.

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

A **spare** may be resized, refreshed or replaced at any time without
asking anyone: it holds no workspace. The same goes for a server whose
workspaces all have no running work. Every other server changes size only
through proposed maintenance (7.5).

### 6.4 Cost limits

These limit **our fleet**, never a customer (Decision 1).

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
- **The owner is emailed** for every server created, every maintenance
  proposed and every one carried out, every limit that stopped an action,
  and every customer kept waiting for room.
- A limit that stops a server **never stops a customer's running apps, an
  install or a payment**, and never slows them: an install waits in Setting
  up, and the owner is told why. Overage keeps being measured and billed
  as usual.

## 7. Growing without restarting anyone

A move restarts one workspace's apps; a resize restarts every workspace on
the server. Under Decision 2 neither happens on its own while apps are
running. So the autoscaler does what needs no restart at once (stop placing
on the server, grow disks, move workspaces with no running work), and turns
everything else into proposed maintenance (section 8). Until a time comes,
the workspace keeps running where it is and its use is billed (section 9).

### 7.1 When something must give

Read every 5 minutes from check-ins, per server:

| Line | Condition | At once, automatically | Proposed maintenance |
|---|---|---|---|
| Placement | reserved over 80% | no new workspaces | none |
| Move-out | reserved over 90%, or real memory use over 85% for 15 min | no new workspaces; move off any workspace with no running work | move one workspace off (7.2, 7.3) |
| Busy | load over 1.5 per vCPU for an hour, or CPU 95th percentile over 85% for a day | no new workspaces | move the busiest workspace off |
| Disk | data disk over 80% full | grow the disk online (7.5) | none |

No line is an emergency for the apps already running: every app's memory
request equals its limit, so k3s never schedules more than the server can
hold, and a full server only means new installs wait (5.4). The lines
decide what to propose, and how early.

At most **one open move proposal per server** at a time. A workspace that
declines or ignores one is not asked again for 30 days, unless it is
waiting for room for its own install.

A workspace that alone needs more than half of the biggest server is
flagged to the owner: it belongs on an Enterprise server, and that is a
sales conversation, not an automatic action.

### 7.2 Which workspace is asked

The one whose move copies the least data and brings the server back under
the placement line, among workspaces **not** asked in the last 30 days.
Busy proposals pick the workspace using the most CPU instead. A workspace
with a maintenance window set is preferred over one without, at equal cost:
it needs no answer.

### 7.3 How a workspace moves

A move runs only at a time chosen through section 8, or at once for a
workspace with no running work, or as part of a recovery (section 13).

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

1. **Prepare the target** (before the chosen time, with nothing stopped).
   Create the workspace's namespaces, quota and policies on the target.
   Take a fresh snapshot of every item on the source while it runs
   (incremental, so quick when backups are current). Restore the gateway
   and every app on the target, **stopped**.
2. **Freeze** (at the chosen time). The source gateway takes a new hold,
   `moving`: reads still work, changes wait (MCP and API answer 409 with a
   retry hint, as the unpaid hold does). The workspace shows Setting up.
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
6. **Unfreeze** on the target. The console records the new placement. The
   workspace shows Running.

**Downtime target per app: under 5 minutes** for an app with up to 5 GB of
data, measured from stop on the source to answering on the target. The
proposal states the expected downtime from the measured copy speed and the
data size, rounded up to 5 minutes ("about 5 minutes", "about 15
minutes"), so an app with more data is announced honestly, not hidden.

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

A rolled-back move is not tried again on its own: a new proposal is made,
and the admins choose a time again. The workspace is Running on the source
meanwhile.

After a good move, the **source copy is kept, stopped, for 7 days** and
until the target has made its own good backup. Then the trusted agent
removes the copy. This is the only automatic removal in the design, and it
removes a **duplicate**: the customer's data is still on the target and in
the backup repository. It is written to the fleet actions log.

### 7.5 Resize in place, server refresh, and disks

**Resize in place** powers the server off: the provider requires it. It
restarts every workspace on the server, so it is proposed only where it
touches one workspace:

- an Enterprise server whose workspace has outgrown it;
- a legacy one-workspace server (11.1) whose workspace has outgrown it,
  until that workspace moves to a shared server.

Shared servers are not resized: their workspaces are moved off one by one,
each at its own chosen time, and a server left with no workspace (or none
with running work) may then be resized freely (6.3).

Rules:

- **CPU and memory only, never the disk**: that kind of resize can be
  undone. Data lives on the data disk, so the root disk never needs to
  grow.
- Only at the time chosen through section 8.
- The autoscaler checks that every workspace answers after the restart;
  if the server does not come back in 15 minutes, the recovery path
  (section 13) takes over.

**Server refresh** (move a server to a fresh one: detach the data disk,
attach it to a new server on a fresh OS, restore with the keep-disk path)
is for OS refreshes and for upgrades that need system-level changes (a new
kernel, a new k3s major version, a new disk layout). It restarts every
workspace on the server, so:

- on a one-workspace server (legacy or Enterprise) it is a proposed
  maintenance like a resize;
- on a shared server, the workspaces are moved off one at a time at their
  own chosen times, each to a server already refreshed, and the empty
  server is refreshed or parked (section 14). A shared server is never
  refreshed with running work on it, except in a recovery (section 13).

**Disks grow online**, with no notice and no downtime (`grow-data`, built):
at 80% full, by half its size or 20 GB, whichever is more. Disk growth
counts against the spend ceiling. A disk never shrinks.

## 8. Proposed maintenance and the maintenance window

### 8.1 What the admins see

When the fleet needs a restart of a workspace's apps, the console makes a
**proposed maintenance** for that workspace. Its team admins get:

- an item under **Needs your input** on the workspace (admins only; other
  members keep seeing Running), and the same in an email:

  > **A short maintenance for your workspace**
  > Why: so your apps have more room to grow.
  > What happens: your apps restart and are unreachable for about 5
  > minutes. Anything running inside them, such as a long job, is
  > interrupted.
  > Choose a time: [Now] [Pick a time] [In my maintenance window]

- **Pick a time** offers one-hour starts over the next 14 days, in the
  team's time zone, with the workspace's quietest two hours (from the
  gateway's call and traffic records of the last 14 days) shown first.
- **In my maintenance window** shows only when a window is set.

The reason is always in plain words and never names a server, a size,
memory, CPU or how full anything is. The reasons in use:

| Need | Words |
|---|---|
| Move-out line, waiting install | "so your apps have more room to grow" / "to finish adding Grafana" |
| Busy line | "to keep your apps fast" |
| Resize (one-workspace server) | "so your apps have more room to grow" |
| Server refresh, OS refresh | "to update the system your workspace runs on" |
| Legacy move (11.1), drain (14) | "to move your workspace to our newer setup" |
| Security emergency (8.5) | "a security update", with one sentence on what it fixes |

### 8.2 After a time is chosen

- The item leaves Needs your input; the workspace shows Running, with
  "Maintenance on 14 Jan at 03:00, about 5 minutes" on its page for admins.
- Admins get an email 24 hours before (unless they chose a time less than
  24 hours away, or Now), and can change the time or cancel up to the
  start. Cancelling puts the item back under Needs your input.
- During the maintenance the workspace shows **Setting up**, then
  **Running**. After it, admins get one line: "Maintenance done. Your apps
  were unreachable for 4 minutes."
- If it rolls back (7.4): "We stopped the maintenance and your apps are
  back where they were. Nothing was lost. We'll ask for a new time." A new
  proposal follows.

### 8.3 The maintenance window setting

A workspace setting for team admins, on the workspace's settings page:

- **Maintenance window**: off (the default), or one weekly two-hour slot:
  a day, a start hour, and the team's time zone.
- With a window set, a proposed maintenance is scheduled into the next
  window that is at least 24 hours away, without asking. Admins get the
  24-hour email and can still choose Now, another time, or cancel.
- With no window, nothing runs until an admin chooses a time.

Stored on the workspace (`maintenance_window`), shown and changed by admins
only. It is a customer setting, not an install setting, so it does not
break the few-settings rule.

### 8.4 Until then

- The workspace keeps running where it is, as it is. Its use above the
  plan is billed as overage (section 9), the same as on any server.
- Unanswered items get one reminder email after 7 days, then none. The
  item stays under Needs your input until answered or no longer needed
  (the workspace shrank, or another workspace's move made room), in which
  case it is withdrawn with one line: "No maintenance is needed any more."
- A server with an open proposal takes no new workspaces.
- Nothing is ever forced, apart from the two exceptions in 8.5.

### 8.5 The two exceptions

1. **A failing or unreachable server** is recovered without waiting
   (section 13): its apps are already down, so there is nothing to
   interrupt. "Failing" means the server is lost (section 13's three
   signals), or it still checks in but none of its workspaces' apps answer
   the network watch's outside probe for 10 minutes (k3s stopped, the data
   disk gone read-only). The workspace shows Setting up throughout, and the
   admins get one line afterwards.
2. **A security emergency** (a fix that cannot wait for admins to answer,
   such as a kernel or container escape fix, or a withdrawn app revision
   whose reason is a security hole) is **announced** to the admins of every
   workspace it touches, with the plain-words reason, at once. It runs in
   each workspace's earliest window at least 24 hours away. A workspace
   without a window gets the usual choice of time; if no admin has chosen
   within 72 hours, it runs at a time the owner sets and announces 24
   hours ahead. The owner declares each emergency in the operations panel;
   the autoscaler never declares one.

## 9. Plans are soft: usage and overage

### 9.1 What is measured

The main measure is **billed room**: the memory the workspace's apps have
reserved, over time.

- Every 5 minutes the trusted agent's check-in carries, per workspace, the
  sum of memory requests of its apps that are installed and not stopped by
  the customer, **sleeping apps included** (their room is reserved so they
  can wake; the same count placement uses, 5.2). Each app's request equals
  its limit, so this is exactly what the workspace holds on the server.
- Not counted: the workspace's gateway (our overhead), stopped apps, the
  20% margin and new-workspace minimum placement adds, and the server's
  fixed costs.
- On a legacy one-workspace server (11.1) the gateway already knows its
  apps' requests; the check-in carries the same per-workspace part for its
  one workspace, so billing does not wait for shared servers.

The console folds each reading into **`usage_hours`**: one row per
workspace per hour, with the hour's average billed room (MB), the number of
readings, CPU seconds and data size. Hourly rows are written as readings
arrive, so the 14-day limit on raw rows (section 12) does not matter for
billing. `usage_hours` rows are kept as long as the invoices they back and
are never deleted automatically.

- **CPU** stays as in the shared-servers design: shared and bursting, not
  part of a plan and not billed. It is recorded (CPU seconds) so the busy
  line and the operations panel can use it.
- **Disk** is not billed either: data disks grow online at our cost
  (7.5). Data size is recorded for move cost and for cost reports. Billing
  either later is a new owner decision, not this design.

### 9.2 The bill

- **Overage** for a period = (average billed room over the period −
  included room) × the period's hours × the hourly price, when positive.
  The average is over the whole period, so a busy week is offset by a quiet
  one, and a short burst over the plan costs little or nothing.
- **Hours without readings** (a server that did not check in) count as
  exactly the included room: we never bill for what we did not measure.
- **Price**: one per-GB-month price, in code (a month is 730 hours).
  Decided: **$10 per GB-month** (owner, 2026-12-12), under both plans' own price per GB
  (Standard $19 for 1 GB, Plus about $16 per GB), so overage never reads as
  a penalty. Approved.
- **Monthly plans**: when Stripe drafts the renewal invoice (the
  `invoice.created` webhook; a subscription's draft stays open for about an
  hour), the console adds one invoice item for the period just ended:
  "Extra room, 12 Dec 2026 to 12 Jan 2027". The plan itself stays paid up
  front.
- **Yearly plans**: overage is worked out per calendar month and charged as
  its own invoice on the first of the next month, to the card Stripe holds.
- An amount under $1 is carried to the next period, not charged.
- A failed overage payment follows the existing failed-payment rule: Needs
  your input, update the card, the workspace stops after 14 days, data is
  never deleted. Using more than the plan never stops anything by itself.
- **Enterprise**: billed directly as today. The console works out the same
  numbers for the owner's report; nothing is charged through Stripe.

### 9.3 What the customer sees before the bill

On the **Billing** page (team admins), a "This period" block, in words that
avoid memory and sizes (the existing plan copy already speaks of "room"):

> Since 12 Dec your apps have used, on average, about 60% more room than
> Standard includes. If that continues, your 12 Jan invoice adds about
> $6.00 for the extra room.
>
> Using the most room: Grafana (40%), Marketing kit (35%), n8n (25%).

- Under the included room: "Your apps are using about 70% of the room
  Standard includes." No charge line.
- When the expected extra charge is more than the price difference to
  Plus: "Plus includes three times the room for $30 more a month, which
  would cost less than the extra room." Shown, never pushed by email.
- Enterprise teams see the same in GB, as they may see sizes.
- Members who are not admins see nothing of this, as with the rest of
  Billing.

**Emails** to team admins, at most two per period: the first time in a
period the expected extra charge passes $5, and 3 days before the period
ends when there is any expected extra charge. Each repeats the block above
and links to Billing.

Never shown: "over your limit", "throttled", "slowed", a cap, a size, a
server, or anything about how full the fleet is.

### 9.4 The spend ceiling is ours

`HATCHYARD_CONSOLE_FLEET_MAX_MONTHLY_USD` caps what **we** spend on the
fleet. When it stops a new server, customers' apps keep running and keep
being billed by use; only new placements and waiting installs wait, and the
owner is emailed (6.4). The operations panel shows fleet cost against plan
revenue **plus overage**, so the owner can see when the ceiling should rise.

## 10. Upgrades: what restarts apps and what does not

**In place, automatic, as today.** The upgrade sweep keeps servers on the
pinned release, one server at a time. An in-place upgrade swaps the
agent's program and restarts the agent service, and restarts each
workspace's gateway. Apps keep running and their visitors notice nothing.
MCP and API calls that are in flight while a gateway restarts (a few
seconds) get an error and are retried by the client. These are not
restarts of customer work and continue automatically.

**What would restart apps**, from today's code, honestly:

- **Traefik.** A release that changes Traefik's settings on k3s (the
  certificate settings, the cookie filter) or the version of the Traefik
  that comes with k3s makes k3s restart Traefik. The apps keep running, but for a few
  seconds Traefik answers nothing: new requests fail, and open connections
  through it (websockets, long downloads, streamed responses) are cut.
  This is the only release step today that interrupts apps. It follows the
  window rule: the sweep applies the rest of the release at once, holds the
  Traefik step, and records it as pending on the server. It is applied
  with that server's next maintenance or refresh, or, on a one-workspace
  server, as a proposed maintenance of its own ("about a few seconds; open
  connections are cut"). A Traefik security fix is a security emergency
  (8.5).
- **App revisions and token rotations** (`hatchyard upgrade <app>`,
  `--rotate`) restart that app's pods. They run only when the customer
  asks, never from a fleet sweep. A revision withdrawn for a security hole
  is a security emergency (8.5).
- **System-level changes** (kernel, k3s major version, OS refresh) need a
  reboot or a fresh server: server refresh (7.5), by proposal.

A release that adds a new step of this kind must say so in its notes, and
the sweep must hold it the same way; a test in Phase A0 checks that the
sweep's in-place path never restarts an app's pods.

## 11. Today's servers

### 11.1 Migration path

Every server ordered before this (one per team) becomes a **fleet server
holding one workspace**, layout `legacy`:

- It joins the fleet tables, is measured, upgraded, watched and recovered
  like any fleet server, and its use is billed by section 9.
- Nothing is placed on it. Its gateway has cluster-wide rights; a second
  workspace there would not be isolated.
- Its team sees no change and no notice.

When Phase B is in, each legacy server is a candidate for a move: the owner
approves which legacy workspaces to ask, then each one gets a proposed
maintenance ("to move your workspace to our newer setup"), runs at its
admins' chosen time or window (7.3), and the empty legacy server is parked
(section 14). Nothing moves before its admins have chosen a time.

### 11.2 Before shared servers land (Phase A0)

Multi-workspace servers need the shared-servers design's phase 1 (11.3).
Until then, the spare still gives the owner's "never order, no wait" with
today's engine:

- A spare boots, installs k3s, mounts its data disk, pulls the common
  images, and then **waits for its assignment** instead of running
  `hatchyard up` (today the domain is baked into first boot).
- On payment, the console assigns the spare to the team: it hands the
  waiting first-boot script the domain, email and plan settings over the
  same registration token, and `hatchyard up` runs. Target: Running in
  under 5 minutes instead of about 15. Nothing is running before
  assignment, so nothing is restarted.
- A new spare is created at once (within the cost limits).

Each team still gets its own server in A0. A0 is legacy layout from the
start, and joins 11.1's path later. A full A0 server is not resized on its
own: its admins get a proposed maintenance (7.5), and until then new
installs wait in Setting up.

### 11.3 What the server half needs (from the shared-servers design)

- **Per-workspace namespaces**: the workspace's gateway in `w-<id>`, its
  apps in `w-<id>-<app>`, with a short workspace id so names stay under
  Kubernetes' 63 characters. Today's `app-<name>` stays for legacy servers.
- **The trusted agent** per server: the only thing that creates workspace
  namespaces, quotas, gateways and keys, and runs moves. It has
  cluster-wide rights; workspace gateways have rights only in their own
  namespaces.
- **Admission policies**: refuse workspace pods without gVisor, without
  Pod Security "restricted", or outside the workspace's namespaces.
- **Quotas**: memory request equals limit; small CPU request with burst;
  PID and ephemeral storage limits. The workspace's total across its
  namespaces is summed by the trusted agent and held under the neighbour
  bound (5.2), not the plan.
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
  workspace at a time. Builds are a plan feature, not room, and are not
  billed as overage.

## 12. Measurement

The check-in grows a per-workspace part, sent by the trusted agent every 5
minutes, next to the server reading it already sends:

- per server (built, `server_metrics`): CPU use, load, memory used, disks,
  traffic; added: memory requested and what k3s can give pods;
- per workspace (new): memory working set and requests of its pods,
  requests of its not-stopped apps (billed room, 9.1), CPU seconds, the
  size of its volumes and databases (for move cost), and
  `waiting_for_room`.

Read from `metrics.k8s.io` (RBAC added in c0-maxsize) and the node. Signed
with a **server key** the console issues at registration, separate from the
workspaces' operator keys: one server, one key, one check-in for all its
workspaces. Legacy servers keep signing with their operator key.

The console keeps 14 days at 5-minute steps (about 4,000 rows per server
and per workspace), then daily summaries for a year, for cost reports.
Billing reads `usage_hours` (9.1), which is kept with the invoices.

## 13. A lost server

This is exception 1 in 8.5: the apps are already down, so recovery does not
wait for anyone.

**Lost** means: the network watch's liveness has failed for 10 minutes,
there has been no check-in for 15 minutes, and the provider's API says the
server is off, missing or unreachable. All three, so a network blip does
not start a recovery. A **failing** server (8.5) is handled the same way.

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
server being declared lost. Pending Traefik steps (section 10) are applied
here, since everything is starting anyway.

If the restore fails, or the disk itself is lost: each workspace is
restored from the backup repository onto other servers, one workspace at a
time, through the move's restore steps (7.3 steps 1, 4, 5). Data since the
last backup is lost in that case; the owner is told at once and decides
what the affected teams are told.

What customers see the whole time: **Setting up**. Never "down". Their
apps' visitors get the gateway's starting page where the proxy still
answers, and nothing where it does not. Hours of a recovery count as
included room for billing (9.2).

Limits: one automatic recovery at a time. A second lost server while one
recovery runs waits, and the owner is emailed. Every recovery is in the
fleet actions log, with timings.

## 14. Scaling in

A server is a **drain candidate** when, for 7 days:

- its reserved memory stays under 30%, and
- every workspace on it fits elsewhere under the placement line, still
  leaving the spare rule (6.1) satisfied after they move, and
- the fleet keeps at least two servers plus the spare.

**The owner approves every drain** in the panel: a drain only saves money,
and costs each moved workspace a restart. Once approved:

- workspaces with no running work are moved at once;
- every other workspace gets a proposed maintenance ("to move your
  workspace to our newer setup") and moves at its admins' chosen time or
  window;
- the server takes no new workspaces while it drains.

A drain is never finished by force: a workspace that does not answer keeps
running on the draining server, and the panel shows it. When the server is
empty, it is **parked** (keep-disk path): the server goes, the disk is
kept. Nothing deletes the disk on its own: the operations panel lists it as
"empty after drain, every workspace confirmed running elsewhere with a good
backup", and the owner deletes it with one click.

Spares are never drained while the spare rule needs them.

## 15. Operations panel: the fleet section

What `docs/specs/2026-12-12-operations-panel.md` shows for the fleet (site
admins only):

- **Servers**: one row each with fleet name, size, release, layout (shared
  or legacy), role (spare, active, draining, parked, lost), last check-in,
  memory reserved / used / available as a bar with the 80% and 90% lines,
  CPU and load, data disk use, workspaces on it, pending Traefik step,
  monthly cost.
- **Workspaces on a server**: team, plan, reserved memory and how it was
  worked out (requests, measured, or new-workspace minimum), billed room
  against included room, expected overage this period, real use, data
  size, maintenance window, quietest hours.
- **Maintenance**: every proposed maintenance, with workspace, reason,
  expected downtime, state (waiting for a time, scheduled, running, done,
  rolled back, withdrawn), age, and the chosen time. Unanswered ones oldest
  first. **Declare security emergency** for a release or revision (8.5).
- **Autoscaler log**: every action (create, assign spare, place, move a
  workspace with no running work, propose, run scheduled maintenance,
  grow disk, drain, park, recover, remove a move's duplicate copy), with
  reason, numbers that triggered it, start, end, outcome, and per-app
  downtime for moves. Actions waiting for owner approval at the top, with
  Approve and Decline.
- **Cost**: run rate now against the monthly ceiling, servers created in
  the last 24 hours against the limit of 3, spend per workspace on average,
  plan revenue plus overage against fleet cost.
- **Actions**: Make a spare now; Propose a move for this workspace (to a
  server the placer picks, or a named one; it still waits for the admins'
  time); Approve drain.

## 16. Tables, sweeps and changes

Console migrations (appended at the end, as always):

- `fleet_servers`: id, order id (the order carries the provider tag and
  data disk), fleet name, region, size, layout, role, pinned release,
  pending Traefik step, allocatable memory, created, retired.
- `workspace_placements`: workspace (install) id, team, server, reserved
  memory and its source, placed, state (placing, running, moving).
- `fleet_metrics_server` and `fleet_metrics_workspace`: the 5-minute rows
  of section 12, and their daily summaries.
- `usage_hours`: workspace, hour, average billed room, readings, CPU
  seconds, data size (9.1). Never deleted automatically.
- `usage_periods`: workspace, period start and end, average billed room,
  included room, overage amount, carried amount, Stripe invoice item id,
  state (open, billed, carried).
- `maintenance`: workspace, server, kind (move, resize, refresh, Traefik
  step), reason, expected downtime, emergency flag, state, proposed,
  chosen time, chosen by (admin, window, owner), reminder sent, started,
  finished, outcome.
- A `maintenance_window` column on the workspace (day, start hour, time
  zone; empty means off).
- `fleet_actions`: kind, server, workspace, reason, trigger numbers, state,
  started, finished, by (autoscaler or an admin), approval, error,
  cost change.
- `fleet_moves`: one row per move, one row per step, so a move resumes or
  rolls back after a restart.

Console sweeps, each one action at a time, like the upgrade sweep:

- **Placer**: on payment and every minute for waiting workspaces.
- **Spare keeper**: every 5 minutes; the spare rule and the cost limits.
- **Pressure sweep**: every 5 minutes; the lines in 7.1; moves workspaces
  with no running work, otherwise **proposes** (one open proposal per
  server). It never starts a move, resize or refresh of running work.
- **Maintenance runner**: every minute; starts maintenance whose chosen
  time has come, at most two running in the fleet; sends the 24-hour and
  reminder emails.
- **Usage sweep**: hourly; folds readings into `usage_hours`, updates the
  expected overage, sends the overage emails (9.3); adds invoice items on
  `invoice.created`, and makes yearly plans' monthly overage invoices.
- **Recovery watch**: every minute; section 13.
- **Drain sweep**: daily; proposes drains to the owner.

Server side: the trusted agent, per-workspace namespaces, admission
policies, the `moving` hold, `waiting_for_room`, Traefik forwarding during
cut-over, the held Traefik step, per-workspace usage in the check-in, the
server key.

## 17. Phases

### Phase A0: spares, soft plans, and maintenance on one-workspace servers (today's engine)

- Console: remove ordering for customers; console-owned orders; spare
  keeper with the cost limits and owner emails; assign-on-payment;
  `fleet_servers`, `fleet_actions`. Soft plans: no refusal for the plan;
  `usage_hours`, `usage_periods`, the usage sweep, Stripe invoice items,
  the Billing page's "This period" block and the two emails. Proposed
  maintenance: `maintenance`, the maintenance window setting, the Needs
  your input item and emails, and the maintenance runner, used in A0 for
  resizes of full one-workspace servers and held Traefik steps.
- Server: first boot that waits for its assignment; per-workspace billed
  room in the check-in; the upgrade sweep holds the Traefik step.
- Removed: any automatic resize. Nothing in A0 restarts running apps on its
  own.
- Tests: unit tests for the spare rule and every cost limit with a fake
  provider; assignment races (two payments, one spare); a spare that never
  finishes setting up is replaced, not assigned; overage maths (period
  average, missing hours count as included, under-$1 carry, yearly
  monthly invoices); the invoice item is added once even if the webhook
  repeats; the spend ceiling never stops an install or a running app; a
  maintenance never starts before its chosen time or outside the window;
  the upgrade sweep's in-place path restarts no app pod.
- Live test on throwaway servers (staging console, Stripe test cards): pay
  for two teams, check the first is Running in under 5 minutes from the
  spare and a new spare is made; set the server limit to the current count
  and check the third payment waits in Setting up and the owner email is
  sent; install apps past Standard's included room and check the Billing
  page shows the expected extra charge and the test renewal invoice carries
  the item; fill a test server, check the install waits and a proposed
  maintenance appears, choose a time and check the resize runs then and
  not before. Delete every test server and disk at the end.

### Phase A: placement onto shared servers, and the spare

- Needs the shared-servers design's phase 1 (11.3).
- Console: placer (best fit, reserved memory, new-workspace minimum, skip
  servers with scheduled maintenance), `workspace_placements`, metrics
  tables, server key, urgent room requests, moving workspaces with no
  running work, and proposing a move for a waiting install (5.4).
- Server: trusted agent creates workspaces; per-workspace namespaces;
  quota at the neighbour bound, not the plan; `waiting_for_room`; metrics.
- Tests: placement table tests (best fit, skip rules, fragmentation,
  Enterprise alone); reserved memory from requests, measured and minimum;
  billed room per workspace on a shared server matches the sum of its own
  apps only; isolation tests in CI (a workspace cannot reach another's
  pods, database, gateway or Kubernetes objects); gVisor test passing for
  every recipe offered.
- Live test: two fleet servers, place six test workspaces with marketplace
  apps, check they pack as computed, fill one past 80% and check placement
  skips it while every app on it keeps running, check one workspace's apps
  cannot reach another's.

### Phase B: moves at a chosen time

- Needs a backup target on every fleet server.
- Console: pressure sweep (propose, never start), `fleet_moves`, move as a
  maintenance kind, quiet hours to suggest times, legacy-server moves
  proposed with owner approval.
- Server: the `moving` hold, per-app cut-over, Traefik forwarding, removal
  of the duplicate after 7 days.
- Tests: every move step resumed after a restart; rollback at each step,
  and a rollback makes a new proposal, not a retry; the duplicate is never
  removed before the target's good backup; the pressure sweep never starts
  a move of a workspace with running work.
- Live test: a workspace with Marketing kit and an app with a database and
  some data, an outside probe every 5 seconds on each app; propose a move,
  choose a time 10 minutes ahead, check nothing stops before then, then
  check each app's downtime is under 5 minutes and data matches; kill the
  target agent mid-move and check a clean rollback with no data lost; set a
  maintenance window and check the move lands in it; move a legacy
  server's workspace onto a shared server.

### Phase C: recovery, scale in, resize and refresh by proposal

- Console: recovery watch for lost and failing servers, provider power-off
  (new: the provider client today cannot power off a server), drain sweep
  with owner approvals and per-workspace proposals, parking of drained
  servers, resize and server refresh as maintenance kinds for
  one-workspace servers, refresh of emptied shared servers, security
  emergencies.
- Tests: "lost" needs all three signals (any two alone start nothing);
  "failing" needs the outside probe to fail for every workspace; one
  recovery at a time; a drain that would break the spare rule is not
  proposed; resize never changes the disk; a shared server with running
  work is never resized or refreshed outside a recovery; an emergency runs
  in the earliest window and, with no window, not before 72 hours plus the
  owner's 24-hour notice.
- Live test: power off a throwaway fleet server holding two test
  workspaces through the provider's API and check both are Running on a new
  server within 30 minutes with their data; approve a drain and check each
  workspace moves only at its chosen time, then the server is parked and
  its disk listed, not deleted; resize a one-workspace test server at a
  chosen time and check it comes back.

## 18. Risks, and what needs the owner

**Needs the owner:**

1. **The monthly spend ceiling** (`HATCHYARD_CONSOLE_FLEET_MAX_MONTHLY_USD`).
   No fleet server is created automatically until it is set.
2. **The overage price.** Decided 2026-12-12: $10 per GB-month, charged by
   the period's average (9.2).
3. **The cost of the spare.** One idle 8 GB server is paid for at all
   times once there is a paying team. With one or two teams, that roughly
   doubles hosting cost. It is the price of "never wait".
4. **The Public Suffix List filing** (already open): shared servers need it
   before two customers' workspaces share one.
5. **Backup target for the fleet** (Phase B): moves and disk-loss recovery
   use it. A self-hosted S3-compatible store keeps to "no outside
   platforms"; the backups design allows either.

**Decided here, tell us if you disagree:** removing a move's stopped
duplicate copy after 7 days and a good backup on the new server (7.4); the
owner approving drains and legacy moves; moving a workspace with no running
work without asking (its gateway restarts, nothing of the customer's is
interrupted); a security emergency with no answer in 72 hours runs at a
time the owner sets (8.5); overage averaged over the period, hours without
readings billed as included; CPU and disk not billed.

**Follow-ups, not written here:** the pricing page copy (plans include room
and extra room is billed by use, at the confirmed price); the Plans
paragraph and Billing table in `docs/console.md`; the plan cards' lines in
`billing_plans.go`; the hosted "making room" message in `capacity.go`,
which becomes the waiting-install wording of 5.4.

**Risks:**

- **Shared servers are the big build.** Phase A depends on per-workspace
  namespaces, the trusted agent and admission policies, none built yet.
  A0 gives the "no orders, no wait" and soft-plan halves first.
- **Proposals nobody answers.** A full server whose workspaces never choose
  a time stays full: it takes no new workspaces, and the fleet grows
  around it, at our cost, paid for by their overage. The panel shows the
  backlog and its cost; the 20% room above the placement line and the
  spare rule keep it from blocking new customers.
- **Overcommit by measured use.** If many workspaces grow at once, moves
  queue up behind admins' answers. Running apps are safe (request equals
  limit), but new installs wait longer. The 80%/90% lines, the
  two-Plus-room spare and the limit of two maintenances running at a time
  bound it.
- **A surprise bill.** A customer who installs a lot reads a charge they
  did not expect. The Billing block from the first reading, two emails per
  period and the "Plus would cost less" line are there so it is never a
  surprise.
- **Disk I/O is not capped** on a shared server. A busy database slows its
  neighbours. The busy line proposes moving the heavy workspace; until it
  is answered, neighbours share the slowdown. The true fix is Enterprise or
  microVMs later.
- **Move downtime for big apps** is longer than 5 minutes; the proposal
  says how long, and the admins choose when.
- **Traefik steps held for a long time** leave a server on an older
  Traefik setting. Security fixes go through the emergency path; the rest
  waits for a maintenance or a recovery.
- **A recovery on a false alarm** would restart a whole server. Three
  independent signals and the power-off-first step keep it to one copy of
  the data, never two.
- **Provider limits** (servers per account, disks per server, API rate
  limits) cap how fast the fleet grows; the 3-a-day limit sits under them.
