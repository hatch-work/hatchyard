# Hatchyard console: design

**Status:** draft, 2026-12-04. The owner asked for it on the night of 2026-12-03 and is asleep, so every choice below is marked as a ruling with what it costs if it's wrong. The owner reviews them in the morning. Nothing here runs yet.

## 1. What it is

The console is a web app where a person signs in and manages **their own** Hatchyard installs:
- browse the marketplace and install, upgrade or remove tools
- make and revoke AI keys
- read the call log and the latest scan results

We host one console for everyone who uses our hosted offering. It runs at our hosting provider, from a generic container image. Each person sees only their own account and installs, never anyone else's.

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
- `GET /api/installs/next?wait=60s`, operator key: the agent's long-poll. It returns the oldest pending request and moves it to `running` under a lease. While working, the agent sends `PATCH /api/installs/{id}` with `{state: running, progress}` every minute, and each heartbeat extends the lease by 5 minutes. A running request goes back to `pending` only after 5 minutes without a heartbeat. Installs can take a long time (Jenkins alone took over ten minutes on the test droplet, and a first k3s install on a slow box can pass thirty), so the lease expires on silence, not on duration.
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
- Why: the internet-facing pod must never be cluster-admin. Agreed with the peer session on 2026-12-03.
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
- Why: it needs no mail relay and no OAuth app registration, both of which only the owner can set up.
- Cost if wrong: adding a login method later. The session layer doesn't change.

**Ruling C5:** SQLite on a volume, not Postgres.
- Why: it matches the gateway and is one less service. One console instance is enough for the early hosted offering.
- Cost if wrong: a migration if the console ever needs several instances.

**Ruling C6:** server-rendered HTML with no JavaScript.
- Why: it's the smallest attack surface and the CSP stays simple.
- Cost if wrong: less interactive pages. Progress updates by refresh.

### 2.4 Keys for other clients (Hatch)

Hatch and other clients need only the gateway: a person pastes a gateway URL and a client key with grants, exactly as for Claude Code. The console's keys page mints that key through the gateway's own `/api/keys` and shows it once, for copy-paste. A redirect hand-off flow can come later. Hatch never needs console access.

## 3. Security

- The console holds the most sensitive data in the hosted offering: operator keys for many installs. It's protected by:
  - encryption at rest under a master key file that lives on the volume and is never in env, logs or the image
  - no endpoint that returns a stored key
  - the strict CSP
  - CSRF tokens
  - SameSite=Strict cookies
  - rate limits
  - audit rows for every action, in the console's own table: who, what and when, never key material
- An attacker with the console's database file and the master key gets every stored operator key. The docs say this plainly, so the owner can decide on backups and access.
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

## 6. Open, for the owner

- The domain for the hosted console. Until hatchyard.dev exists, it runs on the provider's generated URL.
- Whether customers bring their own box, or we create droplets for them, which is the later provisioner. Either way, the console only ever sees a gateway URL and a key.
- Pricing and billing: not in scope.
