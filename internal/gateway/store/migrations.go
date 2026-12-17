package store

// migrations run in order inside one transaction each; schema_version records
// the last one applied. Add a new entry, never edit an old one.
var migrations = []string{
	`
CREATE TABLE schema_version (version INTEGER NOT NULL);
INSERT INTO schema_version (version) VALUES (0);

CREATE TABLE keys (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  name         TEXT NOT NULL UNIQUE,
  hash         TEXT NOT NULL UNIQUE,
  grants       TEXT NOT NULL,            -- JSON array of "<bundle>:<scope>" or "operator"
  created_at   TEXT NOT NULL,            -- RFC 3339 UTC
  last_used_at TEXT,
  revoked      INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE bundles (
  name          TEXT PRIMARY KEY,
  revision      INTEGER NOT NULL DEFAULT 0,
  registered_at TEXT NOT NULL
);

CREATE TABLE tools (
  bundle       TEXT NOT NULL REFERENCES bundles(name) ON DELETE CASCADE,
  name         TEXT PRIMARY KEY,         -- "<bundle>.<snake_case>", unique across bundles
  description  TEXT NOT NULL,
  input_schema TEXT NOT NULL,
  upstream     TEXT                      -- raw JSON or NULL for in-process tools
);

CREATE TABLE scopes (
  bundle TEXT NOT NULL REFERENCES bundles(name) ON DELETE CASCADE,
  scope  TEXT NOT NULL,
  tool   TEXT NOT NULL,
  PRIMARY KEY (bundle, scope, tool)
);

CREATE TABLE secrets (
  bundle     TEXT NOT NULL,
  name       TEXT NOT NULL,
  ciphertext BLOB NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (bundle, name)
);

CREATE TABLE calls (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  at           TEXT NOT NULL,
  key_name     TEXT NOT NULL,
  tool         TEXT NOT NULL,
  args_summary TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL,
  error        TEXT NOT NULL DEFAULT '',
  duration_ms  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX calls_at ON calls(at);
CREATE INDEX calls_key_at ON calls(key_name, at);
`,
	`
CREATE TABLE scans (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  repo        TEXT NOT NULL,
  commit_sha  TEXT NOT NULL,
  image       TEXT NOT NULL DEFAULT '',
  verdict     TEXT NOT NULL,
  blocking    INTEGER NOT NULL DEFAULT 0,
  summary     TEXT NOT NULL,            -- JSON ScanSummary
  report_url  TEXT NOT NULL DEFAULT '',
  findings    TEXT NOT NULL DEFAULT '[]',
  truncated   INTEGER NOT NULL DEFAULT 0,
  received_at TEXT NOT NULL,
  key_name    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX scans_repo_received ON scans(repo, received_at DESC, id DESC);
`,
	`
CREATE TABLE keys_v3 (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  name         TEXT NOT NULL,
  hash         TEXT NOT NULL UNIQUE,
  grants       TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  last_used_at TEXT,
  revoked      INTEGER NOT NULL DEFAULT 0
);
INSERT INTO keys_v3 (id, name, hash, grants, created_at, last_used_at, revoked)
  SELECT id, name, hash, grants, created_at, last_used_at, revoked FROM keys;
DROP TABLE keys;
ALTER TABLE keys_v3 RENAME TO keys;
-- A name is unique among active keys only: a revoked key frees its name.
CREATE UNIQUE INDEX keys_active_name ON keys(name) WHERE revoked = 0;
`,
	`
-- The install's own id: one row, made at first start, never changed.
CREATE TABLE install (
  one INTEGER PRIMARY KEY CHECK (one = 1),
  id  TEXT NOT NULL
);

-- Install requests are stored and served, never executed: the installer agent
-- on the box takes them, runs them and reports back.
CREATE TABLE install_requests (
  seq            INTEGER PRIMARY KEY AUTOINCREMENT, -- queue order
  id             TEXT NOT NULL UNIQUE,
  nonce          TEXT NOT NULL,
  action         TEXT NOT NULL,                     -- add, upgrade, remove
  bundle         TEXT NOT NULL,
  set_json       TEXT NOT NULL DEFAULT '{}',
  purge          INTEGER NOT NULL DEFAULT 0,
  requested_by   TEXT NOT NULL DEFAULT '',
  key_name       TEXT NOT NULL DEFAULT '',
  state          TEXT NOT NULL,                     -- pending, running, done, failed
  progress       TEXT NOT NULL DEFAULT '',
  message        TEXT NOT NULL DEFAULT '',
  heartbeats     INTEGER NOT NULL DEFAULT 0,
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL,
  lease_until_ns INTEGER,                           -- unix nanoseconds, compared as numbers
  finished_at    TEXT
);
-- One open request per bundle, enforced by the database itself.
CREATE UNIQUE INDEX install_requests_open ON install_requests(bundle) WHERE state IN ('pending', 'running');
CREATE INDEX install_requests_state ON install_requests(state, seq);
`,
	`
-- When an agent was handed the request, and when it last reported.
ALTER TABLE install_requests ADD COLUMN started_at TEXT;
ALTER TABLE install_requests ADD COLUMN heartbeat_at TEXT;
`,
	`
-- Recipe apps (section 4 of the engine spec). An app record holds no
-- secret value: credentials live sealed in secrets under bundle "app/<id>".
-- hash_key is the app's private key for its pods' config hash; only the
-- agent reads it.
CREATE TABLE apps (
  id              TEXT PRIMARY KEY,
  name            TEXT NOT NULL UNIQUE,
  recipe          TEXT NOT NULL,
  recipe_version  TEXT NOT NULL,
  recipe_revision INTEGER NOT NULL,
  recipe_sha256   TEXT NOT NULL,
  namespace       TEXT NOT NULL UNIQUE,
  size            TEXT NOT NULL,
  config_json     TEXT NOT NULL DEFAULT '{}', -- settings only, never a secret
  state           TEXT NOT NULL,
  message         TEXT NOT NULL DEFAULT '',
  hosts_json      TEXT NOT NULL DEFAULT '[]',
  hash_key        TEXT NOT NULL,
  created_by      TEXT NOT NULL DEFAULT '',
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
);

-- Requests now come in two kinds. target is what one open request at a time
-- is about: the bundle's name, or "app:<id>".
ALTER TABLE install_requests ADD COLUMN kind TEXT NOT NULL DEFAULT 'bundle';
ALTER TABLE install_requests ADD COLUMN app_id TEXT NOT NULL DEFAULT '';
ALTER TABLE install_requests ADD COLUMN recipe TEXT NOT NULL DEFAULT '';
ALTER TABLE install_requests ADD COLUMN target TEXT NOT NULL DEFAULT '';
UPDATE install_requests SET target = bundle;
DROP INDEX install_requests_open;
CREATE UNIQUE INDEX install_requests_open ON install_requests(target) WHERE state IN ('pending', 'running');
`,
	`
-- placed: the app's namespace exists on the box. data_kept: a remove kept
-- its volumes, which only this app (by id) may reuse or purge.
ALTER TABLE apps ADD COLUMN placed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE apps ADD COLUMN data_kept INTEGER NOT NULL DEFAULT 0;
`,
	`
-- Domains of an app's own (www.example.org), applied by its next deploy.
ALTER TABLE apps ADD COLUMN extra_hosts_json TEXT NOT NULL DEFAULT '[]';
`,
	`
-- Template installs: an app record naming a template instead of a recipe,
-- and the cluster work a {kind: template} request carries (no secret).
ALTER TABLE apps ADD COLUMN template TEXT NOT NULL DEFAULT '';
ALTER TABLE install_requests ADD COLUMN payload_json TEXT NOT NULL DEFAULT '';
-- A key may expire: after expires_at it is refused as revoked. NULL never.
ALTER TABLE keys ADD COLUMN expires_at TEXT;
`,
	`
-- The stack's backup status as the agent last reported it: one row, JSON
-- that names no credential and no key (model.BackupStatus).
CREATE TABLE backup_status (
  one         INTEGER PRIMARY KEY CHECK (one = 1),
  status_json TEXT NOT NULL,
  reported_at TEXT NOT NULL
);
`,
	`
-- A bundle's grant-only scopes (scopes with no tools, such as
-- registry:push). The scopes table holds one row per tool, so these had
-- no row and were lost when the gateway restarted.
ALTER TABLE bundles ADD COLUMN grant_only_json TEXT NOT NULL DEFAULT '[]';
`,
	// An install request keeps the trace ID of the request that queued it.
	// Rows from before this read as ''.
	`ALTER TABLE install_requests ADD COLUMN trace_id TEXT NOT NULL DEFAULT '';`,
	`
-- The audit log, for the activity dashboard: the tool's bundle (to filter
-- by), the HTTP status a tool's API failed with, and the request's trace ID.
-- Old rows get their bundle from the tool's name; the other two stay empty.
ALTER TABLE calls ADD COLUMN bundle TEXT NOT NULL DEFAULT '';
ALTER TABLE calls ADD COLUMN upstream_status INTEGER NOT NULL DEFAULT 0;
ALTER TABLE calls ADD COLUMN trace_id TEXT NOT NULL DEFAULT '';
UPDATE calls SET bundle = substr(tool, 1, instr(tool, '.') - 1)
  WHERE instr(tool, '.') > 1 AND substr(tool, 1, 1) <> '/';
CREATE INDEX calls_tool_at ON calls(tool, at);
CREATE INDEX calls_bundle_at ON calls(bundle, at);
`,
	`
-- Upgrading an app to a newer revision of its recipe. upgrade_*: the
-- revision an open upgrade moves the app to; the recipe_* columns change to
-- it only once the agent reports the app running on it. '' and 0: none.
-- An install request's recipe_sha256 names that revision ('' on every
-- other request).
ALTER TABLE apps ADD COLUMN upgrade_version TEXT NOT NULL DEFAULT '';
ALTER TABLE apps ADD COLUMN upgrade_revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE apps ADD COLUMN upgrade_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE install_requests ADD COLUMN recipe_sha256 TEXT NOT NULL DEFAULT '';
`,
	`
-- Values an app takes from other apps of its app stack (model.AppWire):
-- where each goes and which app and value it comes from, never a value.
-- Set when the app is recorded and never changed.
ALTER TABLE apps ADD COLUMN wires_json TEXT NOT NULL DEFAULT '[]';
`,
	`
-- How each recipe the app requires is met (model.AppDependency): a
-- database on the server's shared instance, or an instance of the app's
-- own. Set when the app is recorded and never changed; '[]' (every app
-- recorded before) means an instance of its own for each.
ALTER TABLE apps ADD COLUMN deps_json TEXT NOT NULL DEFAULT '[]';
`,
	`
-- The build queue (internal/builds, model.Build): one row per image build
-- of a repository in the stack's Gitea. No secret is stored; log is the
-- end of the build's log (at most 256 KiB), with its tokens taken out.
CREATE TABLE builds (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  repo         TEXT NOT NULL,
  commit_sha   TEXT NOT NULL,
  ref          TEXT NOT NULL,
  component    TEXT NOT NULL DEFAULT '',
  dockerfile   TEXT NOT NULL DEFAULT '',
  context_dir  TEXT NOT NULL DEFAULT '',
  planned      INTEGER NOT NULL DEFAULT 0,
  image        TEXT NOT NULL DEFAULT '',
  app          TEXT NOT NULL DEFAULT '',
  trigger      TEXT NOT NULL,                   -- push, manual
  requested_by TEXT NOT NULL DEFAULT '',
  state        TEXT NOT NULL,                   -- queued, running, succeeded, failed, cancelled
  phase        TEXT NOT NULL DEFAULT '',        -- plan, build, scan, deploy
  job          TEXT NOT NULL DEFAULT '',
  attempts     INTEGER NOT NULL DEFAULT 0,
  digest       TEXT NOT NULL DEFAULT '',
  message      TEXT NOT NULL DEFAULT '',
  log          TEXT NOT NULL DEFAULT '',
  cancel       INTEGER NOT NULL DEFAULT 0,
  created_at   TEXT NOT NULL,
  started_at   TEXT,
  finished_at  TEXT,
  updated_at   TEXT NOT NULL
);
CREATE INDEX builds_state ON builds(state, id);
CREATE INDEX builds_repo ON builds(repo, id DESC);
-- One open build per repository, component and commit: a webhook sent
-- twice queues one build.
CREATE UNIQUE INDEX builds_open ON builds(repo, component, commit_sha) WHERE state IN ('queued', 'running');
`,
	`
-- Sleeping apps (lean servers, gateway/sleep.go): the app's own sleep value
-- set through the API ('' means its recipe's), when a request last reached
-- it ('' unknown), and while it sleeps or wakes its sleep record
-- (model.AppAsleep: the phase, since when, and the replicas to start it
-- again with; '' while it runs).
ALTER TABLE apps ADD COLUMN sleep_override TEXT NOT NULL DEFAULT '';
ALTER TABLE apps ADD COLUMN last_request TEXT NOT NULL DEFAULT '';
ALTER TABLE apps ADD COLUMN asleep_json TEXT NOT NULL DEFAULT '';
`,
	`
-- Request IDs (X-Request-ID): the request that queued an install request
-- or a build, so the gateway's, the agent's and the build's log lines
-- about it can be matched. '' for rows from before.
ALTER TABLE install_requests ADD COLUMN request_id TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN request_id TEXT NOT NULL DEFAULT '';
`,
	`
-- The host prefixes chosen for an app's public ports when it was recorded
-- (model.App.Prefixes), by port name, so a second app of the same recipe
-- gets its own address and every app keeps its address. '{}' (every app
-- recorded before) means the recipe's own prefixes, as before.
ALTER TABLE apps ADD COLUMN prefixes_json TEXT NOT NULL DEFAULT '{}';
`,
	`
-- The daily roll-up of the audit log (gateway/callstats.go): per UTC day,
-- key and tool, how many calls there were and their results. It keeps
-- no arguments, errors or times, and is kept 30 days whatever the audit
-- log's own retention. call_days_done lists the days rolled up.
CREATE TABLE call_days (
  day      TEXT NOT NULL,                   -- 2006-01-02, UTC
  key_name TEXT NOT NULL,
  tool     TEXT NOT NULL,
  bundle   TEXT NOT NULL DEFAULT '',
  calls    INTEGER NOT NULL DEFAULT 0,
  ok       INTEGER NOT NULL DEFAULT 0,
  errors   INTEGER NOT NULL DEFAULT 0,
  denied   INTEGER NOT NULL DEFAULT 0,
  running  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, key_name, tool, bundle)
);
CREATE TABLE call_days_done (
  day       TEXT PRIMARY KEY,
  rolled_at TEXT NOT NULL
);
`,
	`
-- Stopped apps (gateway/appctl.go): while a person has an app stopped,
-- its stop record (model.AppStopped: since when, by which key, and the
-- replicas to start it again with); '' otherwise. A visit never starts a
-- stopped app; only a start through the API does.
ALTER TABLE apps ADD COLUMN stopped_json TEXT NOT NULL DEFAULT '';
`,
	`
-- How big each tool call's arguments and answer were, in bytes, for the
-- call archive (gateway/archive.go). 0 for rows from before, and for
-- calls with no arguments or answer.
ALTER TABLE calls ADD COLUMN request_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE calls ADD COLUMN response_bytes INTEGER NOT NULL DEFAULT 0;
`,
	`
-- The workspace hold (gateway/hold.go): '' when none, unpaid or ended
-- while the hosted console holds the workspace. Nothing is started,
-- restarted, installed or deployed while it is on.
ALTER TABLE install ADD COLUMN hold TEXT NOT NULL DEFAULT '';
`,
	`
-- Console-issued access tokens (gateway/tokens.go). trusted_issuer is the
-- issuer policy the console set, as JSON, or '' for none: no token is
-- accepted then. A call made with a token records the member (the
-- token's sub) and the OAuth client it was issued to; '' for calls made
-- with a key and for rows from before.
ALTER TABLE install ADD COLUMN trusted_issuer TEXT NOT NULL DEFAULT '';
ALTER TABLE calls ADD COLUMN member TEXT NOT NULL DEFAULT '';
ALTER TABLE calls ADD COLUMN client_id TEXT NOT NULL DEFAULT '';
`,
	`
-- Template installs and removes an AI asked for (gateway/templates_run.go):
-- per template install, the gateway's run of its steps, as JSON (the
-- plan, each step's state and what it started). A run is kept after it
-- ends, so the AI reads how it went; it goes with its app's record.
CREATE TABLE template_runs (
  app_id     TEXT PRIMARY KEY,
  run_json   TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
`,
	`
-- What a Hatchyard upgrade request did to each installed building block
-- with a newer version (model.BlockUpgrade), as a JSON list; '' for none
-- and on every other request.
ALTER TABLE install_requests ADD COLUMN blocks_json TEXT NOT NULL DEFAULT '';
`,
	`
-- The console link (gateway/console_link.go): where the installer agent
-- checks in, and the console's id for this install there, as the JSON the
-- console set, or '' for none.
ALTER TABLE install ADD COLUMN console_link TEXT NOT NULL DEFAULT '';
`,
	`
-- Who can reach an app (model/allow.go), as JSON {"mode":..,"from":[..]}:
-- '' for anyone, as every app recorded before was.
ALTER TABLE apps ADD COLUMN allow_json TEXT NOT NULL DEFAULT '';
`,
	`
-- Pull requests a propose-only caller opened through the MCP tools
-- (gateway/gitea_proposals.go), so the console can ask a person to review
-- each until it is merged or closed. repo is "owner/repo" in lower case.
-- closed_at is NULL while it is open; a closed row is removed 30 days on.
CREATE TABLE gitea_proposals (
  repo       TEXT NOT NULL,
  number     INTEGER NOT NULL,
  url        TEXT NOT NULL,
  state      TEXT NOT NULL,
  key_name   TEXT NOT NULL,
  opened_at  TEXT NOT NULL,
  checked_at TEXT NOT NULL,
  closed_at  TEXT,
  PRIMARY KEY (repo, number)
);
`,
	`
-- The front door of private apps (gateway/door.go). access_json is who
-- may open an app, as JSON {"access":..,"member_scope":..,"members":[..]}:
-- '' for anyone, as every app recorded before was. member_scope "listed"
-- limits a private app to the members listed (none: team admins only);
-- left out, it is the whole team. door_client is the console's OAuth
-- client for this server's door, as JSON with its secret sealed, or ''
-- for none: no app can be private then. door_sessions are the people
-- signed in to a private app: one row per browser and app, under the
-- SHA-256 of its cookie (never the cookie itself), with the console's
-- refresh token sealed.
ALTER TABLE apps ADD COLUMN access_json TEXT NOT NULL DEFAULT '';
ALTER TABLE install ADD COLUMN door_client TEXT NOT NULL DEFAULT '';
CREATE TABLE door_sessions (
  id_hash    TEXT PRIMARY KEY,
  app_id     TEXT NOT NULL,
  sub        TEXT NOT NULL,
  email      TEXT NOT NULL DEFAULT '',
  team_id    TEXT NOT NULL,
  role       TEXT NOT NULL,
  refresh    BLOB NOT NULL,
  checked_at INTEGER NOT NULL,          -- Unix seconds
  expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX door_sessions_app ON door_sessions(app_id);
CREATE INDEX door_sessions_expires ON door_sessions(expires_at);
`,
	`
-- Per-member app accounts (gateway/appaccounts.go). app_signin is an
-- app's personal sign-in: its state (off, turning_on, on, turning_off,
-- failed), whether the app is to have it (want_on), its client at the
-- console with the secret sealed, client_live while the console's client
-- is on (so a DELETE is owed once sign-in is off), and people_json, the
-- people who could sign in to it at the last push ({"<account id>":
-- "<email>"}), to find who came off, and hosts_json, the hosts the
-- console's client was last given (a JSON list). people_version is the
-- last version of the people list sent to the console.
-- app_account_drops are the people to switch off inside an app, with the
-- same back-off and 7-day give-up as the console's door_member_drops.
CREATE TABLE app_signin (
  app_id      TEXT PRIMARY KEY,
  state       TEXT NOT NULL,
  want_on     INTEGER NOT NULL DEFAULT 0,
  message     TEXT NOT NULL DEFAULT '',
  client_id   TEXT NOT NULL DEFAULT '',
  issuer      TEXT NOT NULL DEFAULT '',
  secret      BLOB,
  client_live INTEGER NOT NULL DEFAULT 0,
  people_json TEXT NOT NULL DEFAULT '',
  hosts_json  TEXT NOT NULL DEFAULT '',
  updated_at  TEXT NOT NULL
);
CREATE TABLE people_version (
  one     INTEGER PRIMARY KEY CHECK (one = 1),
  version INTEGER NOT NULL
);
CREATE TABLE app_account_drops (
  app_id      TEXT NOT NULL,
  account_id  INTEGER NOT NULL,
  email       TEXT NOT NULL DEFAULT '',
  seen_at     TEXT,
  next_try_at TEXT,
  tries       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (app_id, account_id)
);
`,
	`
-- Personal sign-in for the building blocks Gitea and Jenkins
-- (gateway/appaccounts_bundles.go). Their sign-in is an app_signin row
-- under the id "bundle:<name>". bundle_roles are the people whose role
-- in the block differs from their team role, as JSON {"<email>":
-- "<role>"}; kept while sign-in is off, so turning it on again keeps them.
CREATE TABLE bundle_roles (
  bundle     TEXT PRIMARY KEY,
  roles_json TEXT NOT NULL DEFAULT ''
);
-- The block's own record of its sign-in, kept until the block is removed:
-- source_id is Gitea's id of the "hatchyard" sign-in source (0 until it is
-- learnt from an account the source made), the only source whose accounts
-- the gateway changes.
CREATE TABLE bundle_signin_source (
  bundle    TEXT PRIMARY KEY,
  source_id INTEGER NOT NULL
);
-- The people the gateway keeps in line inside a block: the role it last
-- set (or found) for them, and whether it switched their account off, so it
-- only ever lifts a lock it set.
CREATE TABLE bundle_accounts (
  bundle     TEXT NOT NULL,
  account_id INTEGER NOT NULL,
  role       TEXT NOT NULL DEFAULT '',
  locked     INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (bundle, account_id)
);
`,
	`
-- A scan's vulnerability findings (gateway/scans.go): vulns_json is the
-- list as JSON, NULL for a scan that sent none (every scan stored before
-- this), so scans.latest can tell "no list" from "nothing found".
-- vulns_truncated is 1 when entries were cut. Secrets are never listed.
ALTER TABLE scans ADD COLUMN vulns_json TEXT;
ALTER TABLE scans ADD COLUMN vulns_truncated INTEGER NOT NULL DEFAULT 0;
`,
	`
-- Environment of built components (gateway/env.go). Every save is a new,
-- immutable version: vars_sealed is the whole set sealed under the master
-- key, bound to app, component and version; names_json the names, secret
-- flags, plain values and who set each when (never a secret's value); mac
-- the set's keyed HMAC (model.EnvMAC). app_env_state is where each
-- component stands: saved, written to its Secret by the agent, used by
-- the last restart, and whether its deploy file reads it.
CREATE TABLE app_env_versions (
  app_id      TEXT NOT NULL,
  component   TEXT NOT NULL,
  version     INTEGER NOT NULL,
  created_at  TEXT NOT NULL,
  created_by  TEXT NOT NULL DEFAULT '',
  note        TEXT NOT NULL DEFAULT '',
  vars_sealed BLOB NOT NULL,
  names_json  TEXT NOT NULL,
  mac         TEXT NOT NULL,
  PRIMARY KEY (app_id, component, version)
);
CREATE TABLE app_env_state (
  app_id            TEXT NOT NULL,
  component         TEXT NOT NULL,
  saved_version     INTEGER NOT NULL DEFAULT 0,
  written_version   INTEGER NOT NULL DEFAULT 0,
  written_mac       TEXT NOT NULL DEFAULT '',
  written_at        TEXT NOT NULL DEFAULT '',
  restarted_version INTEGER NOT NULL DEFAULT 0,
  read_ok           INTEGER NOT NULL DEFAULT 0,
  read_checked      INTEGER NOT NULL DEFAULT 0,
  wired_at          TEXT NOT NULL DEFAULT '',
  failures          INTEGER NOT NULL DEFAULT 0,
  problem           TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (app_id, component)
);
-- The team's settings the console sends (PUT /api/team-settings), whole.
CREATE TABLE team_settings (
  one           INTEGER PRIMARY KEY CHECK (one = 1),
  version       INTEGER NOT NULL,
  content_hash  TEXT NOT NULL,
  settings_json TEXT NOT NULL,
  updated_at    TEXT NOT NULL
);
`,
	`
-- Public hosts an app has claimed before it serves them: a template
-- install's planned hosts, claimed with its record. host is unique, so of
-- two installs planned at once that want one host, only the first is
-- recorded. The claim goes with the app's record.
CREATE TABLE app_host_claims (
  host   TEXT PRIMARY KEY,
  app_id TEXT NOT NULL REFERENCES apps(id) ON DELETE CASCADE
);
CREATE INDEX app_host_claims_app ON app_host_claims(app_id);
`,
	`
-- Each app's traffic per UTC day (gateway/traffic_days.go): bytes Traefik
-- received for it (in) and sent for it (out), and requests, added each
-- minute. Kept 400 days (model.TrafficKeepDays) for usage pricing; a
-- removed app's rows stay until the prune.
CREATE TABLE app_traffic_days (
  app_id    TEXT NOT NULL,
  day       TEXT NOT NULL,
  bytes_in  INTEGER NOT NULL DEFAULT 0,
  bytes_out INTEGER NOT NULL DEFAULT 0,
  requests  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (app_id, day)
);
CREATE INDEX app_traffic_days_day ON app_traffic_days (day);
`,
	`
-- The uptime probe of apps' public addresses (gateway/probe.go). app_probes
-- is where each probed app stands: its health state (up, down or unknown)
-- and since when, the failed or good checks in a row and when that run
-- began, the last check (when, HTTP status, milliseconds, ok and cause),
-- and its open incident (0: none). incidents are the times an address was
-- not answering; they are records, not customer data, and ended ones are
-- pruned after model.ProbeIncidentKeepDays. app_name and app_url are kept
-- as they were, so an incident still reads after its app is gone.
CREATE TABLE app_probes (
  app_id      TEXT PRIMARY KEY,
  state       TEXT NOT NULL DEFAULT 'unknown',
  since       TEXT NOT NULL DEFAULT '',
  fails       INTEGER NOT NULL DEFAULT 0,
  oks         INTEGER NOT NULL DEFAULT 0,
  streak_at   TEXT NOT NULL DEFAULT '',
  checked_at  TEXT NOT NULL,
  status      INTEGER NOT NULL DEFAULT 0,
  ms          INTEGER NOT NULL DEFAULT 0,
  ok          INTEGER NOT NULL DEFAULT 0,
  cause       TEXT NOT NULL DEFAULT '',
  incident_id INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE incidents (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  app_id        TEXT NOT NULL,
  app_name      TEXT NOT NULL,
  app_url       TEXT NOT NULL,
  started_at    TEXT NOT NULL,
  ended_at      TEXT,
  cause         TEXT NOT NULL,
  detail        TEXT NOT NULL,
  last_status   INTEGER NOT NULL DEFAULT 0,
  checks_failed INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX incidents_app ON incidents (app_id, id);
CREATE INDEX incidents_ended ON incidents (ended_at);
`,
	`
-- The change queue (gateway/changes.go, model/change.go). changes are the
-- changes, numbered by id and never reused; their candidates are the
-- built and scanned components of a code change; change_events are each
-- change's history, and their seq is the cursor clients poll with.
-- change_policy is the team's windows, freezes and members as the console
-- last sent them. The keys' columns say how a key's changes are decided:
-- its owner (the console account that made it, '' on the box), its mode
-- (admin: grandfathered, as only admins made keys so far), the apps its
-- free rein covers ('[]' all), who approves its changes, and whether it
-- may approve others' (off until the owner turns it on).
CREATE TABLE changes (
  id               INTEGER PRIMARY KEY AUTOINCREMENT,
  kind             TEXT NOT NULL,
  state            TEXT NOT NULL,
  state_reason     TEXT NOT NULL DEFAULT '',
  app_id           TEXT NOT NULL DEFAULT '',
  app_name         TEXT NOT NULL DEFAULT '',
  repo             TEXT NOT NULL DEFAULT '',
  commit_sha       TEXT NOT NULL DEFAULT '',
  ref              TEXT NOT NULL DEFAULT '',
  summary          TEXT NOT NULL DEFAULT '',
  risk             TEXT NOT NULL DEFAULT 'unknown',
  estimate_minutes INTEGER NOT NULL DEFAULT 0,
  pages_json       TEXT NOT NULL DEFAULT '[]',
  checks_json      TEXT NOT NULL DEFAULT '[]',
  preview_url      TEXT NOT NULL DEFAULT '',
  pr_url           TEXT NOT NULL DEFAULT '',
  client_id        TEXT NOT NULL DEFAULT '',
  client_ref       TEXT NOT NULL DEFAULT '',
  requested_json   TEXT NOT NULL,
  approval_needed  INTEGER NOT NULL,
  approver_set     TEXT NOT NULL DEFAULT 'approvers',
  decided_json     TEXT NOT NULL DEFAULT '',
  decision_note    TEXT NOT NULL DEFAULT '',
  rollback_of      INTEGER NOT NULL DEFAULT 0,
  superseded_by    INTEGER NOT NULL DEFAULT 0,
  release_json     TEXT NOT NULL DEFAULT '',
  goes_live_at     TEXT,
  opened_at        TEXT NOT NULL,
  ready_at         TEXT,
  decided_at       TEXT,
  going_live_at    TEXT,
  live_at          TEXT,
  ended_at         TEXT,
  rolled_back_at   TEXT,
  error            TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX changes_client_ref ON changes (client_id, coalesce(json_extract(requested_json, '$.member'), ''), client_ref) WHERE client_ref <> '';
CREATE INDEX changes_open ON changes (state, app_id);
CREATE INDEX changes_commit ON changes (repo, commit_sha);
CREATE TABLE change_candidates (
  change_id INTEGER NOT NULL,
  component TEXT NOT NULL,
  build_id  INTEGER NOT NULL DEFAULT 0,
  image     TEXT NOT NULL,
  digest    TEXT NOT NULL,
  scan      TEXT NOT NULL,
  PRIMARY KEY (change_id, component)
);
CREATE TABLE change_events (
  seq        INTEGER PRIMARY KEY AUTOINCREMENT,
  change_id  INTEGER NOT NULL,
  at         TEXT NOT NULL,
  what       TEXT NOT NULL,
  actor_json TEXT NOT NULL DEFAULT '',
  detail     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX change_events_change ON change_events (change_id, seq);
CREATE TABLE change_policy (
  one          INTEGER PRIMARY KEY CHECK (one = 1),
  version      INTEGER NOT NULL,
  content_hash TEXT NOT NULL,
  policy_json  TEXT NOT NULL,
  updated_at   TEXT NOT NULL
);
ALTER TABLE keys ADD COLUMN owner TEXT NOT NULL DEFAULT '';
ALTER TABLE keys ADD COLUMN change_mode TEXT NOT NULL DEFAULT 'admin';
ALTER TABLE keys ADD COLUMN change_apps_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE keys ADD COLUMN change_approver_set TEXT NOT NULL DEFAULT 'approvers';
ALTER TABLE keys ADD COLUMN may_approve INTEGER NOT NULL DEFAULT 0;
`,
	`
-- The change queue enforced (gateway/changes_release.go). releases are what
-- each change put live, per app and component: the ArgoCD application,
-- the commit and the image by digest a rollback puts back ('' digest: the
-- manifests' own image, no override); sync_pending marks one whose sync
-- did not start, started again each round. An install request a change
-- holds waits in state 'held' with its change_id; it is outside the open
-- index, so it blocks no other request. An environment's released_version
-- is the version the agent writes to the Secret: until a change is live a
-- newer saved version waits. It is backfilled from written_version: what
-- the Secret holds now. baseline_at is when the first start pinned what
-- ran (changes_baseline.go); '' until it has. baseline_apps is that pinning
-- per ArgoCD application: pinned, skipped or failed, with why. A template
-- removal's request carries argo_clear = 1 until the gateway has removed
-- the install's ArgoCD applications: no agent is handed it before.
-- starter_commits are the commits a console template install's own key
-- pushed as its starter code: only such a commit's first deploy is
-- covered by the install's approval.
CREATE TABLE starter_commits (
  repo       TEXT NOT NULL,
  commit_sha TEXT NOT NULL,
  install    TEXT NOT NULL,
  at         TEXT NOT NULL,
  PRIMARY KEY (repo, commit_sha)
);
CREATE TABLE releases (
  app_id       TEXT NOT NULL,
  component    TEXT NOT NULL,
  change_id    INTEGER NOT NULL,
  argo_app     TEXT NOT NULL DEFAULT '',
  commit_sha   TEXT NOT NULL,
  image        TEXT NOT NULL DEFAULT '',
  digest       TEXT NOT NULL,
  sync_pending INTEGER NOT NULL DEFAULT 0,
  at           TEXT NOT NULL,
  PRIMARY KEY (app_id, component, change_id)
);
CREATE INDEX releases_sync_pending ON releases(sync_pending) WHERE sync_pending = 1;
ALTER TABLE install_requests ADD COLUMN change_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE install_requests ADD COLUMN argo_clear INTEGER NOT NULL DEFAULT 0;
CREATE INDEX install_requests_change ON install_requests(change_id) WHERE change_id <> 0;
ALTER TABLE app_env_state ADD COLUMN released_version INTEGER NOT NULL DEFAULT 0;
UPDATE app_env_state SET released_version = written_version;
ALTER TABLE install ADD COLUMN baseline_at TEXT NOT NULL DEFAULT '';
CREATE TABLE baseline_apps (
  argo_app  TEXT PRIMARY KEY,
  repo      TEXT NOT NULL,
  outcome   TEXT NOT NULL,
  reason    TEXT NOT NULL DEFAULT '',
  change_id INTEGER NOT NULL DEFAULT 0,
  head      TEXT NOT NULL DEFAULT '',
  at        TEXT NOT NULL
);
`,
	`
-- The team's private network (gateway/network.go; design 2026-12-14
-- private network connector, §3.5). network_settings is its one row: the
-- switch (off by default: no device is accepted) and rev, a counter every
-- write to the network moves on, so the tunnel sees a change. tunnel_peers
-- are its connectors and its people's VPN devices: public keys and
-- addresses only, never a private key. A connector has no key or address
-- until it joins; member is the console's account id of a person's
-- device. revoked_at is 0 for a device in use: a revoked one is kept for
-- the record, its key and address free again. Live state (last handshake,
-- transport) comes from the tunnel and is never stored. office_targets
-- are the names the team gives the office systems a connector reports.
-- network_join_codes are connectors' single-use join codes, by sha256 of
-- the code in hex only.
CREATE TABLE network_settings (
  one     INTEGER PRIMARY KEY CHECK (one = 1),
  enabled INTEGER NOT NULL DEFAULT 0,
  rev     INTEGER NOT NULL DEFAULT 0
);
INSERT INTO network_settings (one, enabled, rev) VALUES (1, 0, 0);
CREATE TABLE tunnel_peers (
  id          TEXT PRIMARY KEY,
  kind        TEXT NOT NULL CHECK (kind IN ('connector', 'person')),
  member      TEXT NOT NULL DEFAULT '',
  public_key  TEXT,
  address     TEXT,
  name        TEXT NOT NULL,
  version     TEXT NOT NULL DEFAULT '',
  lan_address TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  revoked_at  INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX tunnel_peers_key ON tunnel_peers(public_key) WHERE public_key IS NOT NULL AND revoked_at = 0;
CREATE UNIQUE INDEX tunnel_peers_address ON tunnel_peers(address) WHERE address IS NOT NULL AND revoked_at = 0;
CREATE INDEX tunnel_peers_member ON tunnel_peers(member) WHERE member <> '';
CREATE TABLE office_targets (
  connector TEXT NOT NULL,
  target    TEXT NOT NULL,
  name      TEXT NOT NULL,
  PRIMARY KEY (connector, target)
);
CREATE TABLE network_join_codes (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  connector  TEXT NOT NULL,
  code_hash  TEXT NOT NULL UNIQUE,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER NOT NULL DEFAULT 0
);
`,
	`
-- The image cleanup (gateway/imagegc.go). registry_seen is when the
-- gateway first saw each manifest in the registry, by repository@digest:
-- nothing younger than the grace period is deleted, so a build in flight
-- is never hit; and the image's own creation time once read ('' until
-- then), which orders a repository's images. Rows of manifests no longer
-- there are dropped.
-- registry_purges are the apps removed with their data: their releases no
-- longer keep images, and their repositories are cleaned (done_at is when
-- that last succeeded, '' until then).
CREATE TABLE registry_seen (
  image      TEXT PRIMARY KEY,
  first_seen TEXT NOT NULL,
  created    TEXT NOT NULL DEFAULT ''
);
CREATE TABLE registry_purges (
  app_id  TEXT PRIMARY KEY,
  at      TEXT NOT NULL,
  done_at TEXT NOT NULL DEFAULT ''
);
`,
}
