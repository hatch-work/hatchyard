# Hatchyard console: design

**Status:** design draft, 2026-12-04, written before the code. Every choice below is marked as a ruling with what it costs if it's wrong.

## 1. What it is

The console is a web app where a person signs in and manages **their own** Hatchyard installs:
- browse the marketplace and install, upgrade or remove tools
- make and revoke AI keys
- read the call log and the latest scan results

The operator hosts one console for everyone who uses their hosted offering. It runs on any container host, from a generic container image. Each person sees only their own account and installs, never anyone else's.

It is a client of each install's gateway, the same way Hatch is. It never holds cluster credentials and never reaches into a cluster. Changes to a cluster happen on the box, by an **installer agent** that only makes outbound calls.

## 2. Pieces

```
 person (browser) ──HTTPS, session cookie──> console (hosted)
                                               │  per-install operator key, encrypted at rest
                                               v
                                   gateway of that install  (/api/installs, /api/keys, /api/calls, /api/scans …)
                                               ^
                                               │  long-poll, operator key from /etc/hatchyard/operator.key
                                   hatchyard agent (on the box, systemd) ── kubeconfig ──> cluster
```

### 2.1 Gateway: an install-request queue (`internal/gateway`)

Requests are stored and served, never executed. The gateway still has no cluster power.

- `POST /api/installs`, operator key: queue a request. The body is `{action: add|upgrade|remove, bundle, set: {k: v}, purge: bool, requested_by: string}`. The gateway assigns `id`, a random nonce, and `state: pending`. It refuses a second pending request for the same bundle with 409 and a plain message.
- `GET /api/installs/next?wait=60s`, operator key: the agent's long-poll. It returns the oldest pending request and moves it to `running` under a lease. While working, the agent sends `PATCH /api/installs/{id}` with `{state: running, progress}` every minute, and each heartbeat extends the lease by 5 minutes. A running request goes back to `pending` only after 5 minutes without a heartbeat. Installs can take a long time (Jenkins alone can take over ten minutes on a small server, and a first k3s install on a slow box can pass thirty), so the lease expires on silence, not on duration.
- `PATCH /api/installs/{id}`, operator key: `{state: done|failed, message}`. The message is scrubbed and limited to 4 KB.
- `GET /api/installs`, operator key: the last 100 requests, newest first.
- Every change writes an audit row: who queued it (`requested_by` and the key name), and what the agent reported.

**Ruling C1:** the queue uses the existing operator key on both sides, not new grants.
- Why: the console needs operator power anyway (keys, calls), and the agent sits on the box that already holds the operator key file.
- Cost if wrong: a later split into `installs:queue` and `installs:run` grants, an additive change.

### 2.2 The installer agent (`hatchyard agent`)

- It is the same binary. `hatchyard agent` runs in the foreground; `hatchyard agent install` writes and starts a systemd unit (`hatchyard-agent.service`, root, restart always) on a k3s box.
- It reads the install config and the operator key like the other commands, then loops:
  1. long-poll the queue
  2. run the request through **the same code paths** as `hatchyard add/upgrade/remove`
  3. report the result
- The bundle must be in this binary's embedded catalog. The request can't choose a version: the agent installs its own catalog's revision. If the console's catalog is newer, the agent reports "update hatchyard on the box" and fails the request.
- It is idempotent by request id: it keeps the last 100 finished ids in the config dir, and a repeat is acknowledged, not re-run.
- Nothing is accepted from the request except `action`, `bundle`, `set` and `purge`. `set` keys and values go through the same checks as `--set`, and keys the bundle doesn't declare are refused. No secret ever goes through `set`, because `set` values are stored and listed in plain text; secrets come from the bundle's `secrets:` block.
- Every request carries the gateway's install id. The agent refuses a request whose install id doesn't match its own config, so an operator key copied between installs can't queue work across them.

**Ruling C2:** a pull-only agent, not install RBAC on the gateway pod.
- Why: the internet-facing pod must never be cluster-admin.
- Cost if wrong: one more process to run on the box.

**Ruling C3:** `hatchyard up` prints the one line to run the agent and does not install it on its own.
- Why: nothing new runs as root without the person seeing it.
- Cost if wrong: one extra command in the install guide.

### 2.3 The console (`hatchyard console`, `internal/console`)

- It is the same binary, with the subcommand `console`. It renders HTML on the server, has no JavaScript framework and no inline script, and uses a strict CSP: `default-src 'self'; frame-ancestors 'none'`. It stores everything in SQLite (modernc, already a dependency) on a persistent volume, like the gateway.
- **Accounts.** Email and password, with passwords hashed by argon2id. Sessions are random 32-byte ids, stored hashed. The cookie is `HttpOnly; Secure; SameSite=Strict`, idles out after 12 hours, and lasts 7 days at most. Every form gets a CSRF token. Failed logins are rate-limited per IP and per account.
- **Sign-up is closed.**
  - The first admin comes from `HATCHYARD_CONSOLE_ADMIN_EMAIL` plus a one-time setup token printed to the log at first start. The token is shown once, and only its hash is kept.
  - Admins create invite links (single use, 7 days).
  - Nobody can sign up without an invite.
- **Installs.**
  - A person adds an install with its gateway URL (https only) and its operator key.
  - The console checks it: `/healthz`, then an authenticated `GET /api/bundles`.
  - It stores the key encrypted with AES-256-GCM under `HATCHYARD_CONSOLE_MASTER_KEY_FILE`, with the install's id as additional data. Reuse the gateway's secret-store sealing if it can be shared cleanly; otherwise write a small helper with the same construction.
  - The key is never shown again or logged, and never sent anywhere except that install's gateway.
- **Pages:**
  - sign in and out
  - install list
  - an install's overview: installed bundles from the gateway, the agent's last contact, and recent install requests
  - marketplace: the embedded catalog, with install, upgrade and remove buttons that queue requests and show progress by polling the request list. The polling is a plain meta refresh, with no script.
  - keys: create (shown once), list, revoke
  - calls: the last 200
  - scans: latest per repo
  - account: change password, sign out everywhere
  - admin: invites, accounts (disable only)
- **Isolation.**
  - Every database read and write is scoped by the session's account id in the query itself, never filtered afterwards.
  - Every handler that takes an install id loads it with `WHERE id = ? AND account_id = ?`. A miss is 404, so another person's install looks like one that doesn't exist.
  - A table-driven test hits every route as a second account and expects 404 or 403.
- **Hosting.** `deploy/console/Dockerfile` (distroless or alpine, non-root, pinned by digest) and the env vars documented in `docs/console.md`. Nothing in the repo names the provider. Deploying to it is an operator action done with the provider's own tooling.

**Ruling C4:** email and password with invites, not OAuth or magic links.
- Why: it needs no mail relay and no OAuth app registration, both of which the operator would have to set up by hand.
- Cost if wrong: adding a login method later. The session layer doesn't change.

**Ruling C5:** SQLite on a volume, not Postgres.
- Why: it matches the gateway and is one less service. One console instance is enough for the early hosted offering.
- Cost if wrong: a migration if the console ever needs several instances.

**Ruling C6:** server-rendered HTML with no JavaScript.
- Why: it's the smallest attack surface and the CSP stays simple.
- Cost if wrong: less interactive pages. Progress updates by refresh.

### 2.4 Keys for other clients (Hatch)

Hatch and other clients need only the gateway: a person pastes a gateway URL and a client key with grants, exactly as for Claude Code. The console's keys page mints that key through the gateway's own `/api/keys` and shows it once, for copy-paste. A redirect hand-off flow can come later. Hatch never needs console access.

### 2.5 Ordering a server (the provisioner)

Decision, 2026-12-04: a company can order its own server from the console. The console creates a DigitalOcean droplet in **the operator's** DigitalOcean account, and the install shows up in their console about 15 minutes later with nothing else for them to do. Billing comes later; every order is recorded (account, region, size, image, created, deleted) so it can be billed.

**Settings.** `HATCHYARD_CONSOLE_DO_TOKEN_FILE` names a file holding the DigitalOcean API token. The token is never in env, logs, errors or pages. `HATCHYARD_CONSOLE_DO_REGION` (default `nyc3`), `HATCHYARD_CONSOLE_DO_SIZE` (default `s-4vcpu-8gb`) and `HATCHYARD_CONSOLE_DO_IMAGE` (default `ubuntu-24-04-x64`) choose the droplet. Without a token file, the order pages say that ordering is not set up yet. Ordering also needs workspace names (`HATCHYARD_WORKSPACE_DOMAIN`, see `docs/workspace-names.md`): every ordered server gets its own name, and without names the order pages say new servers can't be ordered yet and `POST /servers` refuses (owner rule: no IP addresses, a domain for every site).

**Order flow.**
1. `GET /servers/new`: the person picks a name and the workspace address (`<slug>.<workspace domain>`). `POST /servers` stores an `orders` row under their account with a one-time **registration token** (32 random bytes, kept as its SHA-256 alone, expiring 2 hours after the order), then asks DigitalOcean for a droplet (`POST /v2/droplets`) tagged `hatchyard-order-<order id>`, with a generated first-boot script as `user_data`.
2. The script, run once by cloud-init as root:
   - waits for the droplet's public IPv4 from the metadata service (`169.254.169.254/metadata/v1/interfaces/public/0/ipv4/address`), then reports the `naming` step until the console says the workspace's DNS records exist; the domain is `<slug>.<workspace domain>` and the gateway is `https://yard.<slug>.<workspace domain>`. The first-boot script is never made without that domain: there is no fallback to `<ip>.sslip.io`.
   - runs `deploy/install.sh` (embedded in the console binary, so it is the reviewed copy; it downloads the console's own release, pinned with `HATCHYARD_VERSION` when the console is a release build, and checks it) with `--domain <slug>.<workspace domain> --email <account email>`
   - runs `hatchyard add gitea`, `hatchyard add argocd`, `hatchyard add jenkins` (`add` takes one tool at a time), then `hatchyard agent install`
   - sends `{token, gateway_url, operator_key}` to `POST /api/register` over https. That POST is the only time the operator key leaves the box.
   - reports each step to `POST /api/register/progress` with `{token, step, failed}`, step names only.
   All output goes to `/var/log/hatchyard-order.log`, readable only by root, because `hatchyard up` prints the operator key.
3. `POST /api/register` needs no session; the registration token is its only credential. It is not a form, so it skips the CSRF check, but it needs `Content-Type: application/json`, is rate-limited per address, and:
   - finds the order by the token's SHA-256 (looking up the hash of a 256-bit random token is safe, so there is no separate compare); a used, unknown or voided token is refused alike, an expired one also fails the order
   - asks DigitalOcean for the order's droplet, checks it carries the order's tag, and requires `gateway_url` to be exactly `https://yard.<slug>.<workspace domain>` (an order stored before every order got a name has no slug; for it alone, `https://yard.<that droplet's public ip>.sslip.io`). Anyone else who reads the token (it sits in the droplet's user data) still cannot register a different gateway.
   - checks the gateway as the add-install flow does (`/healthz`, `/api/install`, `/api/bundles`) with the key, connecting to the droplet's IP as DigitalOcean reported it, never to what DNS says for the name. TLS and Host still use the name, and the dial guard still checks the IP.
   - in one transaction: burns the token, stores the install (sealed key, and that IP as its pin) under the order's account, marks the order ready. Every later call to that install's gateway is pinned to the IP too.
   A failed gateway check keeps the token, so the box retries (every 30 seconds, 10 times).
4. `GET /servers/{id}` shows `creating → booting → installing → ready`, or `failed` with a plain reason, refreshing by meta refresh. An order not ready 2 hours after it was made turns failed (the sweeper does it, and the pages do it on sight).
5. Delete: the account that placed the order (or an admin, from `/admin/servers`) types the order's name to confirm. The console deletes droplets **by the order's tag, never otherwise** (`DELETE /v2/droplets?tag_name=hatchyard-order-<id>`), so it can never delete a droplet that is not this order's. The console's install row goes too; the order row stays, marked deleted, for billing. A delete while DigitalOcean is still creating the droplet marks the order `deleting`; the droplet id is recorded as soon as the create call returns, and that request (or else the sweeper) deletes the droplet by tag.
6. The **sweeper** runs in the console at start and every 5 minutes, from the database alone, so a restart loses nothing. It fails orders past their 2 hours; deletes, by tag, the droplet of an order failed longer than `HATCHYARD_CONSOLE_DO_FAILED_RETENTION_HOURS` (default 24); finishes `deleting` orders; and lists every droplet with a `hatchyard-order-` tag in the operator's account. A droplet whose order is missing or deleted is recorded as an orphan and deleted after the same retention. `/admin/servers` lists every order (account email, state, created, droplet id) and the orphans.
7. Order rows outlive their account: the foreign key is `ON DELETE RESTRICT`, so an account with orders is turned off, never deleted, and its billing rows stay.

**Limits.** Each one costs money, so these are checked in the same SQL statement that inserts the order (parallel orders cannot get past them), and the hourly counts come from the orders table itself (a restart resets nothing):
- per account: 3 servers that are not deleted, 5 orders an hour
- in total: `HATCHYARD_CONSOLE_DO_MAX_SERVERS` (default 10) servers that are not deleted, `HATCHYARD_CONSOLE_DO_MAX_ORDERS_PER_HOUR` (default 10) orders an hour
A refused order is audited and logged.

**Isolation.** Order rows are only read and written with `account_id = ?` in the query; the `/servers/{id}` routes go through one loader like installs, and the cross-account sweep covers them. The registration token and operator key never appear in a page; the response scanner learns both.

**Ruling C7 (superseded 2026-12-08):** ordered servers now always get a workspace name under the operator's DNS; the console never orders one at an sslip.io name. The pin to the droplet's own IP stays. The original ruling, kept for history: sslip.io names and the droplet's own IP, not the operator's DNS.
- Why: no DNS provider setup is needed, and binding the gateway address to the IP that DigitalOcean reports stops a leaked token from registering another gateway.
- sslip.io is a third party we trust only for names: the console never relies on its answers, because it dials the pinned IP. Anyone controlling sslip.io could still get a certificate for the name, but could not make the console send a key anywhere but the droplet.
- Cost if wrong: when customers want their own domain, a rename flow (`hatchyard up` again with a new domain) and an install URL update.

**Ruling C8:** a failed or expired order keeps its droplet for the retention time (24 hours by default), then the sweeper deletes it.
- Why: what went wrong can be read on the box, and the cost stops on its own.
- Cost if wrong: a day of droplet cost per failure; the retention is a setting.

**Known and accepted:** the registration token is readable through the metadata service by any process on the droplet until it is used, pods included once k3s is up. Such a process can report the order failed, which voids the token: a denial of service against that one order, nothing more.

**Open questions:** the DigitalOcean token the operator provides (a scoped token with droplet create, read and delete, and tag create), whether to add an SSH key so the operator can reach ordered boxes if needed (none is added now; DigitalOcean emails a root password to the holder of the DigitalOcean account), and billing.

## 3. Security

- The console holds the most sensitive data in the hosted offering: operator keys for many installs. It's protected by:
  - encryption at rest under a master key file that lives on the volume and is never in env, logs or the image
  - no endpoint that returns a stored key
  - the strict CSP
  - CSRF tokens
  - SameSite=Strict cookies
  - rate limits
  - audit rows for every action, in the console's own table: who, what and when, never key material
- An attacker with the console's database file and the master key gets every stored operator key. The docs say this plainly, so the operator can decide on backups and access.
- The agent widens nothing. It does what the CLI on the box could already do for that person, and it only connects outward to the person's own gateway.
- The gateway queue rejects bundle names that aren't in the gateway binary's embedded catalog, so a stolen operator key can't queue arbitrary names. That key could already do far more than queue installs.

## 4. Testing

- Gateway queue: lifecycle, lease timeout, the 409, auth, audit rows, scrubbing, the size limit.
- Agent: against a fake queue and a fake installer:
  - idempotency
  - refusing an unknown bundle or a catalog mismatch
  - bad `set` values
  - reporting failures with scrubbed messages
- Console:
  - an `httptest` gateway
  - every route for the right account, another account, and signed out
  - CSRF missing or wrong
  - session expiry
  - argon2id parameters
  - the first-admin setup token works once
  - invites are single use and expire
  - no stored key ever appears in any response body (checked by scanning every response in the test run)
- The live test (plan 4) later gains: queue an `add gitea` through the API, let the agent run it, and see `done`.

## 5. Build order (plan 5)

1. gateway install queue
2. `hatchyard agent` and `agent install`
3. console skeleton: store, migrations, crypto, setup token, sessions, CSRF, rate limit
4. accounts, invites and the admin pages
5. installs: add, check, encrypted storage, isolation
6. marketplace and install requests
7. keys, calls and scans pages
8. Dockerfile, docs and the cross-account test sweep

## 6. Open questions

- The domain for the hosted console. Until hatchyard.dev exists, it runs on the container host's generated URL.
- Customers can bring their own box or order one (§2.5). Either way, the console only ever sees a gateway URL and a key.
- Pricing and billing: not in scope.

## 7. Future work: the hosted service as a sign-in broker

Owner decision, 2026-12-09. Self-hosted servers may run with no domain:
`hatchyard up --ip <ip>` runs IP mode, ports on the server with the
self-hoster's own reverse proxy and TLS in front (design spec §3.6,
`docs/specs/notes/ip-mode.md`). Hosted servers keep the domains-only rule.

Connecting a tool such as GitHub by sign-in (OAuth) needs a fixed, public
redirect address and an app registered with the provider. A self-hoster on an
IP has neither. Later, the hosted service may act **only** as a sign-in
broker for them:

- It holds the provider app registrations and receives the redirect.
- It passes the resulting token straight to the self-hosted gateway, sealed
  to that gateway, and keeps no copy.
- It sees no other data from the self-hosted server and runs nothing there.

Not built. Open points: how a self-hosted gateway proves who it is to the
broker without an account, how a token is refreshed with no copy held, and
what a self-hoster does when the broker is down (pasting a token by hand stays
possible).
