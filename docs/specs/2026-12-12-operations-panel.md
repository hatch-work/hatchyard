# Operations panel

Date: 2026-12-12. Status: Phases 1 and 2 built; Phase 3 specified.

Hatchyard's site admins (the owner and staff) need one place to see every
server Hatchyard runs, how each is doing, which workspaces are on it and
what is wrong with it; a safe way into a customer's account to help them;
a shell on a server without shared keys; and every image's known
vulnerabilities as soon as they are known.

Customers never create or order servers. Hatchyard runs the whole fleet:
when a customer provisions something, Hatchyard puts it on a server, adds
servers when the fleet is full, and moves or resizes a workspace's server
only at a time the workspace's admins choose (no automatic restarts of
customer work, owner decision 2026-12-12). Placement and scaling are
specified in [2026-12-12-fleet-placement.md](2026-12-12-fleet-placement.md).
Today each paid plan gets one server the console creates. A server added by
hand to a console someone runs themselves is marked "self-hosted"; nothing
else separates servers.

## Rules every phase keeps

- Site admins only. Every new route answers "Page not found" to anyone
  else, signed in or not (`requireSiteAdmin`). Deny by default.
- Every admin action is audited (`s.audit`), and what support does in a
  customer's account shows in that team's own activity.
- No server IP address on any page, in any message, or printed by the CLI,
  even to admins. Servers are named by their workspace's name.
- Plain, professional words: server, app, workspace, building block. Never
  "droplet" or "bundle" in what a person reads.
- The look is the console's own (app.css, hatchwork.dev): cards, tables,
  pills and the existing inline-SVG charts. No chart library, no script.

## Phase 1: one place to see every server

### Readings from every server

The installer agent already checks in every 5 minutes with a signed body
(`gateway.Checkin`, `internal/cli/agent_checkin.go`). It now adds a small
`metrics` block (`gateway.CheckinMetrics`), read from `/proc` and `statfs`
with no tool on the server:

| Field | Source |
|---|---|
| `cpu_pct` | `/proc/stat` first line, busy share since the last reading; -1 on the first reading after the agent starts |
| `mem_pct` | `/proc/meminfo`, MemTotal less MemAvailable |
| `load1` | `/proc/loadavg` |
| `root_disk_pct` | statfs of `/` |
| `data_disk_pct` | statfs of the data disk's mount point, only when `/proc/mounts` shows it mounted |
| `rx_bytes`, `tx_bytes`, `interval_s` | `/proc/net/dev` since the last reading, without loopback and pod interfaces (lo, veth, cni, flannel) |

The body stays well under the 4 KiB cap and the signature scheme is
unchanged. Compatibility both ways:

- An old agent sends no block; the console takes the check-in as before.
- An old console refuses unknown fields with 400 "the body is not a
  check-in" (`gateway.CheckinNotUnderstood`). On that answer only, the
  agent checks in
  again at once without the block and stops sending it until it restarts.
- A block with a value out of range is left out with a log line; the
  check-in still counts.

### Storage and retention

`server_metrics` (console migration 50), keyed by the install row the
check-in named and whose key signed it. Check-in times are kept per row
too; a server's latest is the newest on any row with its gateway's install
id **and** address, so a gateway that only reports another's install id
is not taken for it. The Servers page groups install rows into servers the
same way.

- `res 0`: one raw row per check-in, kept 48 hours.
- `res 1`: one row per hour holding the sums and counts of that hour's
  readings (added at check-in, no batch job), kept 30 days.
- `PruneSessions`, which the console runs hourly, drops rows past their time.

### Servers page (GET /admin/servers)

The page is the fleet, titled "Servers". Its first card lists every server,
worst first:

1. not reachable (no check-in for 15 minutes): "Not reachable since 20
   minutes ago";
2. no check-in yet;
3. by open problems;
4. by the fullest of CPU, memory, root disk and data disk.

Each row: the server (its first workspace's name, linking to its page, a
"self-hosted" pill for servers added by hand, the size it was created
with), the workspaces on it with their team and plan, status, CPU, memory,
disk, data disk, load, open problems, release and last check-in. Fill is
the share of the server's own size in use, so it reads the same on any
size.

Problem counts come from what the console already keeps, so drawing the
list calls no server: open console problems keyed to the server's install
rows (network watch: not answering, ports open, certificate, address) and
the problems its gateway reported at the last health sweep.

The cards that follow are unchanged: Orders (with suspend, restore, stop
and delete), Server checks from the network watch, and Orphan servers.

### One server (GET /admin/servers/{id})

`{id}` is any of the server's install rows. The page shows:

- Now: CPU, memory, disk, data disk, load, size, release, last check-in.
- Workspaces on this server: workspace, team, plan, the account (linking
  to it on People & invites) and **View as**.
- Open problems: the console's own and the gateway's live list (asked with
  the operator key within 10 seconds; when it does not answer the page says
  so in one line).
- Over time: CPU, memory, root disk, data disk, network in and out, each as
  a 24-hour chart (raw readings in 15-minute steps) and a 7-day chart
  (hourly rows in 2-hour steps), drawn by `drawSeries` like the app
  traffic charts. A chart with no readings is one sentence.
- Apps: each app on the server with what it is made from and its real
  state (admins see real states; customers still see only Running, Setting
  up, Needs your input).
- Recent changes: audit rows that name the server, its workspaces or its
  order, in words. **Room for the autoscaler**: its actions are audited
  with the server's ids ("server_added", "workspace_moved",
  "server_resized") and get their words in `fleetChangeWords`, so they show
  here without a new section. The placement spec owns those actions.

### View as (read-only impersonation)

People & invites gets **View as** on every account that is not a site
admin; each server's page has it for the accounts on it.

- POST `/admin/accounts/{id}/view-as` sets `view_as` and `view_as_until`
  (now + 30 minutes) on the admin's own session. The session stays the
  admin's; each request in it is drawn as the customer's account and team.
  Site admins' accounts, including one's own, cannot be viewed.
- Every page shows a banner: "Viewing as name (team) — read only. Nothing
  can be changed. N minutes left." with **Exit**.
- Every request but GET and HEAD is refused before its handler, with
  "You are viewing this account read only, so nothing was changed. Exit the
  view at the top of the page to work as yourself." The one exception is
  POST `/view-as/exit`, which still needs the CSRF token (the banner
  carries it, so Exit works on refusal pages too), and the sign-outs, which
  end the view first.
- GET pages that would act as the customer or show what they must prove
  themselves for are refused: `/oauth/*` (app sign-in and MCP consent),
  credential editing, invite and password links, sign-up and setup, and
  the billing and domain payment returns. Revealing an app login is a POST
  and refused with the rest. Recovery keys are never on a page.
- The Lax sign-in cookie never finds a view, so no app can be signed in to
  as the customer from another site.
- Browsing in a view does not move the customer's "last workspace".
- The admin menu is hidden in a view; admin pages answer as they do for
  the customer.
- It ends after 30 minutes (on the next page, or by the hourly prune if the
  admin never comes back; views past their time end before expired
  sessions are deleted), on Exit, on sign-out, or if the admin stops being a site
  admin. `view_as_started` and `view_as_ended` (with how it ended) are
  audited once each. A session deleted any other way with a view open (a
  new password, a turned-off account) ends it in the audit log through a
  database trigger.
- The customer's team sees "Hatchyard support viewed your account" in its
  activity (Overview and Activity; `support_access`). Contributors, who
  see only their own actions, do not.

## Phase 2: SSH access without shared keys

### The certificate authority

The console makes an ed25519 SSH CA key on first use, sealed with its
existing sealer (AAD `ssh-ca`) in the `ssh_ca` table. The private key
never leaves the console process.

### Which servers trust it

Only servers **the console created** (an order that is not stopped or
deleted). A server someone added by hand to their own console is theirs:
it never gets the key, and the console refuses certificates for it. Giving
staff a shell on a self-hosted server would need the owner's explicit
consent, which is out of scope.

The key travels in the check-in answer. To a check-in from such a server
the console answers 200 with `gateway.CheckinAnswer`
`{"ssh_ca": "<public key>", "ssh_principal": "hatchyard-<install id>"}`
instead of 204. To a hand-added server it answers 204, and an agent that
had set the key removes it. Old agents ignore the body.

### On the server

The agent (root, in its sandbox) writes, in this order, when the answer
differs from what is there (the drop-in that names the others last):

- `/etc/ssh/hatchyard/ca.pub`: the CA public key;
- `/etc/ssh/hatchyard/principals/root`: the one principal
  `hatchyard-<install id>`;
- `/etc/ssh/sshd_config.d/10-hatchyard.conf`:
  `TrustedUserCAKeys /etc/ssh/hatchyard/ca.pub` and
  `AuthorizedPrincipalsFile /etc/ssh/hatchyard/principals/%u`.

It makes `/run/sshd` when it is missing (sshd -t refuses to run without
it, and with Ubuntu 24.04's socket-activated ssh it exists only once
ssh.service has started), checks the result with `sshd -t`, and only then
reloads sshd: `systemctl reload` of ssh.service or sshd.service, whichever
is active; with only ssh.socket active, `systemctl restart ssh.socket`
(open sessions stay); with neither, nothing, since sshd reads it when it
starts. Any failure (a write, the check, the reload) removes all three
files, so sshd never points at a half-written trust; a failed reload is
owed and done at the next check-in. The agent's unit may write only these two
folders (`ReadWritePaths=-/etc/ssh/hatchyard -/etc/ssh/sshd_config.d`);
`/etc/ssh/hatchyard` is made, as root, when the unit is written (agent
install, or the unit refresh in `hatchyard upgrade`).
A server whose unit is older keeps working; the agent says once that
`sudo hatchyard upgrade` brings the unit up to date.

Why the files differ from `/etc/ssh/hatchyard_ca.pub`: keeping them in
their own folder lets the agent's sandbox write that folder and the
drop-in folder only, never the rest of `/etc/ssh` (host keys, the main
config).

### Principal: root, through a per-server principal

The certificate's principal is `hatchyard-<gateway install id>`, and the
server maps only that principal to root (`AuthorizedPrincipalsFile`).
Reasons:

- Ops work on a server is root work (k3s, systemd, journal, disks). A
  dedicated user would need passwordless sudo, which adds nothing.
- A per-server principal makes a certificate good on **one server** by
  the server's own check, not only by the console's promise: a
  certificate for server A is refused by server B even inside its 15
  minutes.
- No other user accepts certificates: the principals file exists for root
  only.

### Certificates

POST `/api/ops/ssh-cert` (bearer ops token, below) with
`{"server": "<workspace name or install row id>", "public_key": "ssh-ed25519 ..."}`:

- the account must still be an enabled site admin;
- the server must be one the console created and that checked in within
  15 minutes;
- validity: from 1 minute ago to 15 minutes from now; one principal; key
  ID `hatchyard account <account id> install <install row id>` (no email
  in a server's logs); critical option `source-address` set to the address
  that asked, so only that machine can use it; extensions permit-pty only (no
  agent, port or X11 forwarding);
- at most 20 certificates an hour per admin;
- audited as `ssh_cert_issued` with the admin, server, serial and address;
  every team with a workspace on the server
  sees "Hatchyard support opened a shell on your server".

The answer holds the certificate, the address to connect to and a host
alias `hatchyard-<install row id>` (stable when a workspace is renamed),
and the workspace name for messages. The CLI never prints the address.

### The CLI: `hatchyard ops ssh <workspace-or-server>`

1. Signs in to the console. There was no CLI sign-in before, so this adds
   a device sign-in: POST `/api/ops/device` gives a device code and a user
   code; the CLI says "Open <console>/ops/device and enter ABCD-EFGH";
   a signed-in site admin enters it, is then shown "A sign-in for the
   hatchyard command line was started from <address>, <user agent>, N
   seconds ago. Approve only if you started it yourself." and approves or
   denies (both audited with the address); the CLI polls
   POST `/api/ops/device/token` and gets an ops token good for 8 hours,
   kept in the user's config folder (0600) and reused. A token ends with
   the account's other access: sign out everywhere, a new password, a
   turned-off account or lost site admin. Codes live 10
   minutes; tokens are stored only as hashes and can be ended with
   `hatchyard ops logout`.
2. Makes an ed25519 key in a fresh temporary folder (0700).
3. Asks for a certificate, writes it beside the key.
4. Runs the system `ssh` with `-i key -o CertificateFile=... -o
   HostKeyAlias=hatchyard-<install row id> -o UserKnownHostsFile=<config>/ops_known_hosts
   -o StrictHostKeyChecking=accept-new -o IdentitiesOnly=yes -o
   LogLevel=QUIET root@<address>`. QUIET keeps ssh from naming the address
   in its own errors; when ssh ends with 255 the command says in plain words
   that the connection failed, without the address.
5. Removes the folder when ssh ends.

Host certificates (so the first connection is checked, not trusted on
first use) are a follow-up.

## Phase 3: vulnerabilities (to build next)

### What is scanned and when

- **Every running image, nightly**: on each server the agent lists the
  images of running workloads (`k3s crictl images` digests), keeps an SBOM
  per digest (trivy `image --format cyclonedx`, made once per digest and
  kept in `/var/lib/hatchyard/sbom/<digest>.json`), and rescans every SBOM
  against a fresh trivy DB at a random time between 02:00 and 05:00 UTC.
  Trivy is the same pinned digest builds use (docs/builds.md); its DB is
  fetched once per night per server.
- **Every new deploy at once**: when a rollout's image digest is new to
  the server, the agent makes its SBOM and scans it within the minute.
- **Repositories**: on each push the build queue runs `trivy fs` on the
  lockfiles (or osv-scanner where trivy lacks the ecosystem), and
  `govulncheck` for Go modules, beside the image scan builds already run.
- **Building blocks** (Gitea, Jenkins, ArgoCD, shared databases) are images
  like any other and are covered by the nightly rescan.

### Results

- The agent keeps the full result per digest on the server and reports a
  summary in the check-in: `vulns: {scanned_at, db_at, images: n,
  critical, high, critical_fixable, high_fixable, digest_of_findings}`
  (under 300 bytes).
- When `digest_of_findings` changes, the console fetches the full findings
  from the gateway (new route `GET /api/vulns`, operator key; the agent
  posts them to the gateway as it does the data disk report) and stores
  them in `vulns_findings` (server, image digest, image name, app, package,
  installed version, fixed version, CVE id, severity, title, first seen,
  last seen) and `vulns_scans` (server, scanned at, DB date).
- Diff: a finding is new when (server, digest, CVE, package) was not in
  the previous scan. Only new findings alert. A finding absent from a scan
  is closed with `fixed_at`.

### Admin page: Vulnerabilities (GET /admin/vulns)

- Two views: **by CVE** (CVE, severity, fix version, how many images,
  servers and apps, first seen) and **by image** (image and digest,
  servers and apps running it, counts by severity, fixable counts).
- Filters: severity (Critical, High, all), fixable only, new in the last
  7 days, server, app.
- Each CVE row opens the images, servers and apps it affects, with the
  upgrade that fixes it when the catalog has one (the recipe revision that
  carries the fixed image).
- The scan freshness of every server: last scan, DB date, and servers
  whose scan is more than 36 hours old as a problem.

### Alerts

- A new Critical or High finding **with a fix** raises at once:
  - a Health problem `image_vulnerable` on the server (console problem,
    keyed by server and CVE), alerted to Sentry like any console problem;
  - a Needs-you item for the customer's team, in plain words: "An app on
    your workspace has a security fix waiting: update Uptime Kuma." with
    the Update action when the catalog has the fixed revision, else "We
    are preparing an update."
- Without a fix: listed and counted, no alert, until a fix appears; the
  appearance of a fix counts as new.
- Customers never see CVE ids, scores or image names; they see the app and
  the action.

### Limits

- Scans run with low CPU and IO priority (`nice`, `ionice`) and at most
  one at a time per server.
- The SBOM folder is capped (oldest unused digests go first).
- Findings older than 90 days after they were fixed are pruned.
