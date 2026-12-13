// Package console is the hosted web console: server-rendered HTML, no
// JavaScript, backed by its own SQLite file. A signed-in person manages only
// their own Hatchyard installs; every query is scoped by account id in the SQL.
package console

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/vault"
	_ "modernc.org/sqlite"
)

// ErrNotFound is a row that does not exist (or belongs to someone else).
var ErrNotFound = errors.New("not found")

// ErrEmailTaken is an account with that email already existing.
var ErrEmailTaken = errors.New("an account with that email already exists")

// ErrSetupClosed is a setup attempt when the token is wrong or gone, or an
// admin already exists.
var ErrSetupClosed = errors.New("setup is closed")

// Store is the console's database. It is separate from any gateway's.
type Store struct {
	db *sql.DB
}

// migrations run in order inside one transaction each; schema_version records
// the last one applied. Add a new entry, never edit an old one. An entry
// numbered in migrationSteps also runs that Go step, after its SQL, in the
// same transaction.
var migrations = []string{
	`
CREATE TABLE schema_version (version INTEGER NOT NULL);
INSERT INTO schema_version (version) VALUES (0);

CREATE TABLE accounts (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  email         TEXT NOT NULL UNIQUE,      -- lower case
  password_hash TEXT NOT NULL,             -- argon2id PHC string
  admin         INTEGER NOT NULL DEFAULT 0,
  disabled      INTEGER NOT NULL DEFAULT 0,
  created_at    TEXT NOT NULL              -- RFC 3339 UTC
);

-- At most one row: the SHA-256 of the first-admin setup token.
CREATE TABLE setup_token (
  only       INTEGER PRIMARY KEY CHECK (only = 1),
  hash       TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE sessions (
  id_hash      TEXT PRIMARY KEY,           -- SHA-256 of the cookie value
  account_id   INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  csrf         TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  last_seen_at TEXT NOT NULL
);
CREATE INDEX sessions_account ON sessions(account_id);

-- Who did what and when. Never key material, passwords or tokens.
CREATE TABLE audit (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  at         TEXT NOT NULL,
  account_id INTEGER,                      -- NULL when nobody is signed in
  action     TEXT NOT NULL,
  detail     TEXT NOT NULL DEFAULT ''
);
`,
	`
ALTER TABLE accounts ADD COLUMN last_signin_at TEXT;   -- RFC 3339 UTC, NULL until first sign-in

-- Invite links. Only the SHA-256 of the token is stored; used_at is set once.
CREATE TABLE invites (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  token_hash TEXT NOT NULL UNIQUE,
  email_lock TEXT NOT NULL DEFAULT '',     -- lower case; '' means any email
  created_by INTEGER REFERENCES accounts(id) ON DELETE SET NULL,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  used_at    TEXT,
  used_by    INTEGER REFERENCES accounts(id) ON DELETE SET NULL
);
`,
	`
-- An account's installs: a gateway address and its operator key, sealed with
-- AES-256-GCM under the master key with the row id as additional data.
CREATE TABLE installs (
  id         TEXT PRIMARY KEY,             -- 32 random hex characters
  account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  name       TEXT NOT NULL,
  url        TEXT NOT NULL,
  install_id TEXT NOT NULL,                -- the gateway's own install id
  sealed_key BLOB NOT NULL,
  created_at TEXT NOT NULL,
  UNIQUE (account_id, install_id)
);
`,
	`
-- Servers ordered from the console: one DigitalOcean droplet each, in our
-- DigitalOcean account. Rows stay after the server is deleted, for billing,
-- and an account with orders cannot be deleted (RESTRICT): turn it off
-- instead, so the account id and the billing rows stay.
CREATE TABLE orders (
  id               TEXT PRIMARY KEY,       -- 32 random hex characters
  account_id       INTEGER NOT NULL REFERENCES accounts(id) ON DELETE RESTRICT,
  name             TEXT NOT NULL,
  state            TEXT NOT NULL,          -- creating, booting, installing, ready, failed, deleting, deleted
  step             TEXT NOT NULL DEFAULT '',
  reason           TEXT NOT NULL DEFAULT '',
  token_hash       TEXT UNIQUE,            -- SHA-256 of the registration token; NULL once used or void
  token_expires_at TEXT NOT NULL,
  droplet_id       INTEGER NOT NULL DEFAULT 0,
  region           TEXT NOT NULL,
  size             TEXT NOT NULL,
  image            TEXT NOT NULL,
  install_row      TEXT REFERENCES installs(id) ON DELETE SET NULL,
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL,
  failed_at        TEXT,
  deleted_at       TEXT
);
CREATE INDEX orders_account ON orders(account_id);
CREATE INDEX orders_created ON orders(created_at);

-- Droplets in our DigitalOcean account that carry an order tag but have no
-- live order behind it. The sweeper deletes them after the retention time.
CREATE TABLE orphan_droplets (
  droplet_id    INTEGER PRIMARY KEY,
  tag           TEXT NOT NULL,
  first_seen_at TEXT NOT NULL
);

-- An ordered install's gateway is reached at the droplet's IP as
-- DigitalOcean reported it, whatever DNS says for its name.
ALTER TABLE installs ADD COLUMN pin_ip TEXT NOT NULL DEFAULT '';
`,
	`
-- Teams own credentials. For now every account is in exactly one team.
CREATE TABLE teams (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  name       TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE memberships (
  team_id    INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  role       TEXT NOT NULL CHECK (role IN ('admin', 'developer', 'contributor')),
  expires_at TEXT,                         -- RFC 3339 UTC; set for contributors only
  created_at TEXT NOT NULL,
  PRIMARY KEY (team_id, account_id)
);
CREATE UNIQUE INDEX memberships_one_team ON memberships(account_id);

-- An invite carries the team the new account joins and its role there. A
-- NULL team (every invite made before teams, and the admin page's invites)
-- gives the new account a team of its own, as its admin.
ALTER TABLE invites ADD COLUMN team_id INTEGER REFERENCES teams(id) ON DELETE CASCADE;
ALTER TABLE invites ADD COLUMN role TEXT NOT NULL DEFAULT 'admin';
ALTER TABLE invites ADD COLUMN member_days INTEGER;   -- contributors: days of access from sign-up

-- Every existing account gets a team of its own, as its admin.
INSERT INTO teams (id, name, created_at) SELECT id, email, created_at FROM accounts;
INSERT INTO memberships (team_id, account_id, role, created_at) SELECT id, id, 'admin', created_at FROM accounts;

-- The credential vault's tables follow (vault.SchemaV1, frozen).
` + vault.SchemaV1,
	`
-- A team admin can withdraw an invite; an invite also stops working when
-- its maker leaves the team or stops being its admin.
ALTER TABLE invites ADD COLUMN withdrawn_at TEXT;

-- Bindings record who made them active (vault.SchemaV2, frozen).
` + vault.SchemaV2,
	`
-- Apps a team installed from recipes, by stack, so every console install
-- of one gateway (one per account) sees the same record. A gateway reports
-- its install id itself, so the id alone proves nothing: the record also
-- keeps the gateway's address and the SHA-256 of the operator key it was
-- made with, and only an install with the same address and key may act on
-- the app or receive its values. Only the team that made the record may
-- change the app.
CREATE TABLE stack_apps (
  team_id    INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  stack_id   TEXT NOT NULL,                 -- the gateway's install id
  app_id     TEXT NOT NULL,                 -- the gateway's app id
  gateway_url TEXT NOT NULL,                -- the install's normalised gateway address
  key_sha256 TEXT NOT NULL,                 -- hex SHA-256 of the operator key
  app_name   TEXT NOT NULL,
  created_by INTEGER,
  created_at TEXT NOT NULL,
  PRIMARY KEY (team_id, stack_id, app_id)
);

-- Which credential each of those apps uses, per need: need -> credential
-- id, never a value. A row exists only once its values reached the stack;
-- a request waiting for an owner lives in the vault's bindings alone.
CREATE TABLE app_credentials (
  team_id       INTEGER NOT NULL,
  stack_id      TEXT NOT NULL,
  app_id        TEXT NOT NULL,
  need          TEXT NOT NULL,              -- the recipe's needs[].as
  credential_id TEXT NOT NULL,
  created_by    INTEGER,
  created_at    TEXT NOT NULL,
  PRIMARY KEY (team_id, stack_id, app_id, need),
  FOREIGN KEY (team_id, stack_id, app_id) REFERENCES stack_apps(team_id, stack_id, app_id) ON DELETE CASCADE
);
`,
	`
-- A stack's base domain: new apps also answer at <app>.<base>.
ALTER TABLE installs ADD COLUMN base_domain TEXT NOT NULL DEFAULT '';
`,
	`
-- Proving a team owns a domain: a TXT record _hatchyard-verify.<name>
-- holding the team's token. A proof is kept per team and name until the
-- team takes the name off (an app's domain removed, a base domain changed).
CREATE TABLE domain_tokens (
  team_id    INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  token      TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE TABLE verified_domains (
  team_id     INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  host        TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN ('host', 'base')),
  verified_at TEXT NOT NULL,
  PRIMARY KEY (team_id, host)
);
-- Each domain added to or removed from an app, by stack (the gateway's
-- install id): Let's Encrypt limits how often one server may ask.
CREATE TABLE domain_changes (
  stack_id TEXT NOT NULL,
  host     TEXT NOT NULL,
  action   TEXT NOT NULL CHECK (action IN ('add', 'remove')),
  at       TEXT NOT NULL
);
CREATE INDEX domain_changes_stack ON domain_changes(stack_id, at);
-- A base domain is used only once its TXT proof and its wildcard record
-- were both checked.
ALTER TABLE installs ADD COLUMN base_verified INTEGER NOT NULL DEFAULT 0;
`,
	`
-- The one-time token that opens an app's admin login, sealed under the
-- master key; NULL once the login was shown, or when there is none.
ALTER TABLE stack_apps ADD COLUMN reveal_sealed BLOB;
`,
	`
-- The token that asks the stack for an app's private setup page, sealed
-- under the master key; NULL for an app installed before there was one.
ALTER TABLE stack_apps ADD COLUMN setup_sealed BLOB;
`,
	`
-- Template installs the console runs step by step. The plan (no values) and
-- each step's state live here, so a restart carries on where it stopped.
-- The key the steps call tools with is made for the install, expires on the
-- stack after two hours, is sealed under the master key, and is revoked
-- when the install is done or fails (retried every tick until the stack
-- says so).
CREATE TABLE template_installs (
  id          TEXT PRIMARY KEY,             -- 32 hex, the console's own
  team_id     INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  stack_id    TEXT NOT NULL,                -- the gateway's install id
  stack_url   TEXT NOT NULL,                -- the gateway's address: with stack_id, any team member's row reaches it
  stack_pin   TEXT NOT NULL DEFAULT '',     -- the stack's pinned address, if any: requests go there whichever row reaches it
  install_row TEXT NOT NULL,                -- the account's installs.id, tried first
  account_id  INTEGER NOT NULL,             -- who started it
  template    TEXT NOT NULL,
  name        TEXT NOT NULL,
  app_id      TEXT NOT NULL,                -- the gateway's app id
  plan_json   TEXT NOT NULL,
  state       TEXT NOT NULL CHECK (state IN ('running', 'failed', 'done', 'removing', 'removed')),
  reason      TEXT NOT NULL DEFAULT '',
  key_name    TEXT NOT NULL DEFAULT '',     -- made on stack_id; revoked there
  key_sealed  BLOB,
  key_at      TEXT NOT NULL DEFAULT '',     -- when the key was made: one near its expiry is made again
  started_at  TEXT NOT NULL,                -- this run (install, retry or remove) began
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);
-- A removed install frees its name.
CREATE UNIQUE INDEX template_installs_name ON template_installs(stack_id, name) WHERE state <> 'removed';
CREATE TABLE template_steps (
  install_id TEXT NOT NULL REFERENCES template_installs(id) ON DELETE CASCADE,
  idx        INTEGER NOT NULL,
  kind       TEXT NOT NULL,
  title      TEXT NOT NULL,
  state      TEXT NOT NULL CHECK (state IN ('waiting', 'running', 'done', 'failed')),
  detail     TEXT NOT NULL DEFAULT '',
  ref        TEXT NOT NULL DEFAULT '',      -- a request id, commit or build queue id; never a value
  started_at TEXT NOT NULL DEFAULT '',      -- when it first ran this time
  updated_at TEXT NOT NULL,
  PRIMARY KEY (install_id, idx)
);
`,
	`
-- The overview's read-only key for each install: made with the operator
-- key, with the observer grant and bundle read scopes only, and sealed
-- under the master key. The overview reads with it, never with the
-- operator key.
CREATE TABLE overview_keys (
  install_id TEXT PRIMARY KEY REFERENCES installs(id) ON DELETE CASCADE,
  name       TEXT NOT NULL,
  grants     TEXT NOT NULL,                 -- comma-separated
  sealed_key BLOB NOT NULL,
  created_at TEXT NOT NULL
);
-- What the overview last read from each install, so the page is quick and
-- a stack that does not answer still shows its last data. body is the last
-- good read (JSON); problem is why the newest try failed, '' when it did not.
CREATE TABLE overview_cache (
  install_id TEXT PRIMARY KEY REFERENCES installs(id) ON DELETE CASCADE,
  tried_at   TEXT NOT NULL,
  read_at    TEXT,
  body       TEXT NOT NULL DEFAULT '',
  problem    TEXT NOT NULL DEFAULT ''
);
-- Overview keys still to revoke on their gateway: replaced keys, and the
-- keys of removed installs and of members who left. The operator key that
-- revokes one is sealed here under the key's name, so the revoke still
-- works after the install row is gone. Tried every tick until the gateway
-- says the key is gone, or the key has expired there anyway.
CREATE TABLE overview_revokes (
  key_name   TEXT PRIMARY KEY,
  url        TEXT NOT NULL,
  pin_ip     TEXT NOT NULL DEFAULT '',
  sealed_op  BLOB NOT NULL,
  expires_at TEXT NOT NULL,
  tried_at   TEXT NOT NULL DEFAULT ''
);
`,
	`
-- Each stack's backup repository key, sealed under the master key with
-- "backup-key/<stack id>" as additional data. Taken once from the stack's
-- gateway; never shown on a page. The fingerprint names it in words.
CREATE TABLE backup_keys (
  install_row TEXT PRIMARY KEY REFERENCES installs(id) ON DELETE CASCADE,
  sealed      BLOB NOT NULL,
  fingerprint TEXT NOT NULL,
  -- The stack id its snapshots are kept under: a new box finds them
  -- with hatchyard backup restore --from-stack <id>.
  stack_id    TEXT NOT NULL DEFAULT '',
  kept_at     TEXT NOT NULL
);
`,
	// Ask's tables, from the Ask feature that was removed. Kept as it was
	// so the migration history stays the same; a later migration drops them.
	`
-- Ask's agent and environment for each team, made once by a team admin in
-- the team's own Anthropic organisation with the team's Claude key. The
-- key's credential id and version are kept: a new key needs a new setup.
CREATE TABLE ask_agents (
  team_id        INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  agent_id       TEXT NOT NULL,
  agent_version  INTEGER NOT NULL,
  environment_id TEXT NOT NULL,
  config_version INTEGER NOT NULL,
  cred_id        TEXT NOT NULL,
  cred_version   INTEGER NOT NULL,
  -- The setup check: checking, ok or failed (check_detail says why). Ask
  -- answers only once it is ok.
  check_state    TEXT NOT NULL DEFAULT 'checking' CHECK (check_state IN ('checking', 'ok', 'failed')),
  check_detail   TEXT NOT NULL DEFAULT '',
  created_by     INTEGER,
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL
);

-- One conversation is one Managed Agents session.
CREATE TABLE ask_conversations (
  id              TEXT PRIMARY KEY,         -- 32 hex
  team_id         INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  account_id      INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  title           TEXT NOT NULL,
  want            TEXT NOT NULL DEFAULT 'any' CHECK (want IN ('any', 'xlsx', 'pptx', 'html')),
  session_id      TEXT NOT NULL DEFAULT '',
  goal_id         TEXT NOT NULL DEFAULT '', -- set for a goal's refresh
  input_tokens    INTEGER NOT NULL DEFAULT 0,
  output_tokens   INTEGER NOT NULL DEFAULT 0,
  cache_tokens    INTEGER NOT NULL DEFAULT 0,
  cost_cents      INTEGER NOT NULL DEFAULT 0,
  active_seconds  REAL NOT NULL DEFAULT 0,
  -- closed says why no more questions can go to this conversation (its
  -- session reached its budget or was ended), or ''.
  closed          TEXT NOT NULL DEFAULT '',
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
);
CREATE INDEX ask_conversations_account ON ask_conversations(account_id, updated_at);
CREATE INDEX ask_conversations_team ON ask_conversations(team_id, created_at);

-- One question and its answer.
CREATE TABLE ask_turns (
  id              TEXT PRIMARY KEY,
  conversation_id TEXT NOT NULL REFERENCES ask_conversations(id) ON DELETE CASCADE,
  idx             INTEGER NOT NULL,
  kind            TEXT NOT NULL DEFAULT 'ask' CHECK (kind IN ('ask', 'refresh', 'goal')),
  question        TEXT NOT NULL,
  state           TEXT NOT NULL CHECK (state IN ('running', 'done', 'failed', 'refused', 'stopped')),
  status          TEXT NOT NULL DEFAULT '',  -- what it is doing now, in words
  answer          TEXT NOT NULL DEFAULT '',
  reason          TEXT NOT NULL DEFAULT '',  -- why it failed, in words; the refusal category
  user_event_id   TEXT NOT NULL DEFAULT '',
  tool_calls      INTEGER NOT NULL DEFAULT 0,
  tool_errors     INTEGER NOT NULL DEFAULT 0,
  cost_cents      INTEGER NOT NULL DEFAULT 0,
  tokens          INTEGER NOT NULL DEFAULT 0,
  active_seconds  REAL NOT NULL DEFAULT 0,
  started_at      TEXT NOT NULL,
  ended_at        TEXT NOT NULL DEFAULT '',
  UNIQUE (conversation_id, idx)
);
CREATE INDEX ask_turns_state ON ask_turns(state);

-- Files Ask made. body is NULL once deleted; expires_at is '' while kept.
CREATE TABLE ask_artifacts (
  id              TEXT PRIMARY KEY,          -- 32 hex: the private link
  team_id         INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  conversation_id TEXT NOT NULL REFERENCES ask_conversations(id) ON DELETE CASCADE,
  turn_id         TEXT NOT NULL,
  account_id      INTEGER NOT NULL,
  kind            TEXT NOT NULL CHECK (kind IN ('xlsx', 'pptx', 'html')),
  name            TEXT NOT NULL,
  size            INTEGER NOT NULL,
  sha256          TEXT NOT NULL,
  file_id         TEXT NOT NULL,
  body            BLOB,
  kept            INTEGER NOT NULL DEFAULT 0,
  kept_by         INTEGER,
  created_at      TEXT NOT NULL,
  expires_at      TEXT NOT NULL,
  deleted_at      TEXT NOT NULL DEFAULT '',
  UNIQUE (conversation_id, file_id)
);
CREATE INDEX ask_artifacts_expiry ON ask_artifacts(expires_at) WHERE body IS NOT NULL;

-- What people did with answers: opened, downloaded, kept, opened by
-- someone else (shared), refreshed, saved as a goal.
CREATE TABLE ask_events (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  team_id         INTEGER NOT NULL,
  conversation_id TEXT NOT NULL,
  artifact_id     TEXT NOT NULL DEFAULT '',
  account_id      INTEGER NOT NULL,
  kind            TEXT NOT NULL,
  at              TEXT NOT NULL
);
CREATE INDEX ask_events_team ON ask_events(team_id, at);

-- A thumbs up or down on one answer, with an optional reason.
CREATE TABLE ask_feedback (
  turn_id    TEXT NOT NULL REFERENCES ask_turns(id) ON DELETE CASCADE,
  account_id INTEGER NOT NULL,
  team_id    INTEGER NOT NULL,
  rating     INTEGER NOT NULL CHECK (rating IN (-1, 1)),
  reason     TEXT NOT NULL DEFAULT '',
  at         TEXT NOT NULL,
  PRIMARY KEY (turn_id, account_id)
);

-- Living reports: a question saved to run again, with one number and its
-- target. schedule is stored for the scheduled refresh to come; phase 1
-- refreshes by hand.
CREATE TABLE ask_goals (
  id          TEXT PRIMARY KEY,
  team_id     INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  account_id  INTEGER NOT NULL,
  title       TEXT NOT NULL,
  question    TEXT NOT NULL,
  want        TEXT NOT NULL,
  metric      TEXT NOT NULL DEFAULT '',
  comparator  TEXT NOT NULL DEFAULT '' CHECK (comparator IN ('', '>=', '<=')),
  target      REAL,
  schedule    TEXT NOT NULL DEFAULT 'manual' CHECK (schedule IN ('manual', 'weekly')),
  source      TEXT NOT NULL DEFAULT '',     -- the artifact it was saved from
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);

-- Numbers the agent reported with report_metric.
CREATE TABLE ask_readings (
  conversation_id TEXT NOT NULL REFERENCES ask_conversations(id) ON DELETE CASCADE,
  goal_id         TEXT NOT NULL DEFAULT '',
  name            TEXT NOT NULL,
  value           REAL NOT NULL,
  unit            TEXT NOT NULL DEFAULT '',
  at              TEXT NOT NULL
);
CREATE INDEX ask_readings_goal ON ask_readings(goal_id, at);

-- A team's Ask settings: the monthly spend cap on its Claude key, in
-- US cents at list price.
CREATE TABLE ask_settings (
  team_id           INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  monthly_cap_cents INTEGER NOT NULL,
  updated_by        INTEGER,
  updated_at        TEXT NOT NULL
);

-- App tools (bundles other than Git hosting, builds and deploys) a team
-- admin let Ask read on one stack. Off unless listed.
CREATE TABLE ask_bundles (
  install_id  TEXT NOT NULL REFERENCES installs(id) ON DELETE CASCADE,
  bundle      TEXT NOT NULL,
  enabled_by  INTEGER,
  enabled_at  TEXT NOT NULL,
  PRIMARY KEY (install_id, bundle)
);
`,
	`
-- Each person's avatar (avatar.go): a style and a colour from fixed lists,
-- checked by the console. Adding a column with a constant default leaves
-- the rows in place, and every existing account gets the default.
ALTER TABLE accounts ADD COLUMN avatar_style TEXT NOT NULL DEFAULT 'initials';
ALTER TABLE accounts ADD COLUMN avatar_colour TEXT NOT NULL DEFAULT 'neutral';
`,
	`
-- Workspaces (installs) and ordered servers belong to a team; every member
-- of the team sees them. From here on installs.account_id and
-- orders.account_id mean "added by" (or "ordered by"): no access is decided
-- by them. The tables are not rebuilt: accounts are never deleted (only
-- turned off), and rebuilding installs, which other tables reference with
-- ON DELETE CASCADE, could wipe their rows. So account_id keeps its
-- constraint, and a future "delete account" must first move its installs.
ALTER TABLE installs ADD COLUMN team_id INTEGER REFERENCES teams(id);
ALTER TABLE orders   ADD COLUMN team_id INTEGER REFERENCES teams(id);
-- An account that owns an install or order but is in no team gets a team of
-- its own, as its admin (the rule invites already use).
INSERT INTO teams (name, created_at)
  SELECT 'pending-team:' || a.id, a.created_at FROM accounts a
  WHERE NOT EXISTS (SELECT 1 FROM memberships m WHERE m.account_id = a.id)
    AND (EXISTS (SELECT 1 FROM installs i WHERE i.account_id = a.id)
      OR EXISTS (SELECT 1 FROM orders o WHERE o.account_id = a.id));
INSERT INTO memberships (team_id, account_id, role, created_at)
  SELECT t.id, CAST(substr(t.name, 14) AS INTEGER), 'admin', t.created_at
  FROM teams t WHERE t.name LIKE 'pending-team:%';
UPDATE teams SET name = (SELECT a.email FROM accounts a WHERE a.id = CAST(substr(teams.name, 14) AS INTEGER))
  WHERE name LIKE 'pending-team:%';
UPDATE installs SET team_id = (SELECT m.team_id FROM memberships m WHERE m.account_id = installs.account_id);
UPDATE orders   SET team_id = (SELECT m.team_id FROM memberships m WHERE m.account_id = orders.account_id);
CREATE INDEX installs_team ON installs(team_id);
CREATE INDEX orders_team ON orders(team_id);
`,
	`
-- A person may upload a photo as their avatar (avatar_photo.go). The console
-- keeps only its own re-drawn 256x256 PNG, never the uploaded file.
-- accounts.avatar_photo is that PNG's version (a hash prefix, used in its
-- address so browsers never show an old one); '' means no photo.
ALTER TABLE accounts ADD COLUMN avatar_photo TEXT NOT NULL DEFAULT '';
CREATE TABLE avatar_photos (
  account_id INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
  png        BLOB NOT NULL,
  created_at TEXT NOT NULL
);
`,
	`
-- Workspace names (names.go): each ordered workspace's slug (named_at: when
-- its first record was made), its DNS records by stored id and domain, and
-- site-admin suspension.
ALTER TABLE orders ADD COLUMN slug TEXT NOT NULL DEFAULT '';
ALTER TABLE orders ADD COLUMN suspended_at INTEGER;
ALTER TABLE orders ADD COLUMN suspend_reason TEXT NOT NULL DEFAULT '';
CREATE TABLE workspace_slugs (slug TEXT PRIMARY KEY, order_id TEXT NOT NULL, released_at INTEGER, named_at INTEGER);
CREATE TABLE dns_records (record_id INTEGER PRIMARY KEY, order_id TEXT NOT NULL, name TEXT NOT NULL, type TEXT NOT NULL, domain TEXT NOT NULL, created_at INTEGER NOT NULL);
CREATE INDEX dns_records_order ON dns_records(order_id);
CREATE INDEX orders_install_row ON orders(install_row);
`,
	`
-- Ask was removed: Hatchyard never calls an AI model itself, people bring
-- their own AI through the gateway. Its tables go, children before parents.
DROP TABLE IF EXISTS ask_feedback;
DROP TABLE IF EXISTS ask_readings;
DROP TABLE IF EXISTS ask_artifacts;
DROP TABLE IF EXISTS ask_events;
DROP TABLE IF EXISTS ask_turns;
DROP TABLE IF EXISTS ask_goals;
DROP TABLE IF EXISTS ask_conversations;
DROP TABLE IF EXISTS ask_settings;
DROP TABLE IF EXISTS ask_bundles;
DROP TABLE IF EXISTS ask_agents;
`,
	`
-- Marketplace: one like per account per entry, and one count per team per
-- entry once its install has stood for a day. The counts carry no account.
CREATE TABLE market_likes (
  account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  kind TEXT NOT NULL CHECK (kind IN ('app','template','tool')),
  name TEXT NOT NULL,
  created_at TEXT NOT NULL,
  PRIMARY KEY (account_id, kind, name)
);
CREATE TABLE market_installs (
  team_id INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  kind TEXT NOT NULL CHECK (kind IN ('app','template','tool')),
  name TEXT NOT NULL,
  counted_at TEXT NOT NULL,
  PRIMARY KEY (team_id, kind, name)
);
CREATE INDEX market_installs_when ON market_installs(counted_at);
ALTER TABLE stack_apps ADD COLUMN recipe TEXT NOT NULL DEFAULT '';
`,
	sectionsMigration(),
	`CREATE TABLE last_install (account_id INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE, install_id TEXT NOT NULL, at TEXT NOT NULL);`,
	`
-- A team's plan (plan.go). It decides how long a new server keeps MCP tool
-- call records: 7 days on standard, 90 on enterprise. No page changes it;
-- the owner sets it here.
ALTER TABLE teams ADD COLUMN plan TEXT NOT NULL DEFAULT 'standard' CHECK (plan IN ('standard', 'enterprise'));
`,
	`
-- The OpenID provider's signing keys (oauth_keys.go, package oidckeys). The
-- private half is sealed under the master key. A pruned key keeps its row
-- with empty key columns (a tombstone), so a stale process cannot write it
-- back. Times are fixed-width UTC text to the microsecond; NULL is unset.
CREATE TABLE oauth_keys (kid TEXT PRIMARY KEY,
  sealed_private BLOB NOT NULL DEFAULT x'',
  public_jwk TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL, activated_at TEXT, retired_at TEXT, unpublish_at TEXT);
`,
	`
-- Apps that sign people in with Hatchyard (oauth_clients.go), added with
-- "hatchyard console client add". Only the SHA-256 of a secret is kept; the
-- old one keeps working until old_secret_until after a new one is made. URI
-- lists are JSON arrays, matched byte for byte.
CREATE TABLE oauth_clients (
  id TEXT PRIMARY KEY, name TEXT NOT NULL, secret_hash TEXT NOT NULL,
  old_secret_hash TEXT, old_secret_until TEXT,
  redirect_uris TEXT NOT NULL, logout_uris TEXT NOT NULL DEFAULT '[]',
  after_signup_uri TEXT NOT NULL DEFAULT '', dev INTEGER NOT NULL DEFAULT 0,
  disabled INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);
`,
	`
-- The Lax sign-in cookie (oauth_sso.go): the SHA-256 of __Host-hy_sso, set
-- with every session and read only to finish an app's sign-in. NULL on a
-- session from before this migration, which no cookie then finds. And the
-- app a session goes back to after Choose a plan, read once.
ALTER TABLE sessions ADD COLUMN sso_hash TEXT;
ALTER TABLE sessions ADD COLUMN return_client TEXT;
CREATE UNIQUE INDEX sessions_sso ON sessions(sso_hash) WHERE sso_hash IS NOT NULL;
`,
	`
-- App sign-ins (oauth_authorize.go, oauth_requests.go). A pending authorize
-- request lives 15 minutes, keyed by the SHA-256 of the browser's
-- __Host-hy_authz cookie. A grant is one sign-in at one client; a code is
-- the SHA-256 of a one-time, 60-second value, bound to its grant, the
-- redirect address, the PKCE challenge and the nonce.
CREATE TABLE oauth_requests (
  id_hash TEXT PRIMARY KEY,
  client_id TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
  redirect_uri TEXT NOT NULL, state TEXT NOT NULL, nonce TEXT NOT NULL DEFAULT '',
  code_challenge TEXT NOT NULL, scope TEXT NOT NULL, prompt TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL, expires_at TEXT NOT NULL);
CREATE TABLE oauth_grants (
  id TEXT PRIMARY KEY,
  client_id TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
  account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  scope TEXT NOT NULL, auth_time TEXT NOT NULL, created_at TEXT NOT NULL,
  last_used_at TEXT NOT NULL, revoked_at TEXT);
CREATE INDEX oauth_grants_account ON oauth_grants(account_id);
CREATE TABLE oauth_codes (
  code_hash TEXT PRIMARY KEY, grant_id TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
  redirect_uri TEXT NOT NULL, code_challenge TEXT NOT NULL, nonce TEXT NOT NULL DEFAULT '',
  expires_at TEXT NOT NULL, used_at TEXT);
`,
	`
-- App tokens (oauth_token.go, oauth_grants.go). Access and refresh tokens
-- are stored only as the SHA-256 of the value, each tied to its grant, so
-- revoking the grant ends them. grace_sealed and grace_until hold the
-- answer to a just-rotated refresh for its 30-second grace window. And a
-- team's short name (shortnames.go), filled in by OpenStore for teams made
-- before it existed.
CREATE TABLE oauth_refresh_tokens (
  token_hash TEXT PRIMARY KEY, grant_id TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
  created_at TEXT NOT NULL, used_at TEXT, replaced_by TEXT,
  grace_sealed BLOB, grace_until TEXT);
CREATE INDEX oauth_refresh_grant ON oauth_refresh_tokens(grant_id);
CREATE TABLE oauth_access_tokens (
  token_hash TEXT PRIMARY KEY, grant_id TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
  account_id INTEGER NOT NULL, scope TEXT NOT NULL, expires_at TEXT NOT NULL);
CREATE INDEX oauth_access_account ON oauth_access_tokens(account_id);
CREATE INDEX oauth_access_grant ON oauth_access_tokens(grant_id);
CREATE INDEX oauth_codes_grant ON oauth_codes(grant_id);
ALTER TABLE teams ADD COLUMN short_name TEXT;
CREATE UNIQUE INDEX teams_short_name ON teams(short_name) WHERE short_name IS NOT NULL;
`,
	`
-- Refresh rotation (oauth_grants.go): the minute sweep finds the grace
-- pairs whose 30 seconds have passed without reading every token.
CREATE INDEX oauth_refresh_grace ON oauth_refresh_tokens(grace_until) WHERE grace_until IS NOT NULL;
`,
	`
-- The person's own name, optional; "" means none (the sign-in name claim
-- then falls back to the email).
ALTER TABLE accounts ADD COLUMN name TEXT NOT NULL DEFAULT '';
`,
	`
-- Forgotten password (reset.go): a mailed link lives one hour and works
-- once; only the SHA-256 of its token is stored, and a newer link for the
-- account replaces it.
CREATE TABLE password_resets (
  token_hash TEXT PRIMARY KEY, account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  created_at TEXT NOT NULL, expires_at TEXT NOT NULL, used_at TEXT);
CREATE INDEX password_resets_account ON password_resets(account_id);
`,
	`
-- The app sign-in prunes (oauth_requests.go, oauth_grants.go) find expired
-- requests (every minute) and expired access tokens, and a client's grants
-- when it is turned off, without reading every row.
CREATE INDEX oauth_requests_expires ON oauth_requests(expires_at);
CREATE INDEX oauth_access_expires ON oauth_access_tokens(expires_at);
CREATE INDEX oauth_grants_client ON oauth_grants(client_id);
`,
	`
-- Email-named teams' short names come from the part before "@" (one time,
-- before any app stored one): rederiveEmailShortNames in shortnames.go,
-- run by migrationSteps.
SELECT 1;
`,
	`
-- hatchyard console import (import.go): each imported company's id and
-- the team it became, so a second import of the same company finds it.
CREATE TABLE company_teams (
  company_id TEXT PRIMARY KEY,
  team_id    INTEGER NOT NULL UNIQUE REFERENCES teams(id) ON DELETE CASCADE,
  created_at TEXT NOT NULL);
`,
	`
-- Billing (billing.go, billing_store.go). Stripe ids only; never a card.
-- One subscription per team; stripe_updated is the subscription's own
-- change time from Stripe, so an older write never replaces a newer one.
-- ended_at is the later of the period end and the first time the console
-- saw canceled. A paid order carries its Checkout session id in paid_ref.
-- Holds record the apps the console stopped, so only those start again.
-- mail_outbox is mail the console sends and retries; console_problems are
-- problems the console raises itself (/admin/health).
CREATE TABLE billing_customers (
  team_id INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  stripe_customer_id TEXT NOT NULL UNIQUE, created_at TEXT NOT NULL);
CREATE TABLE billing_subscriptions (
  team_id INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  stripe_subscription_id TEXT NOT NULL UNIQUE,
  plan TEXT NOT NULL, interval TEXT NOT NULL CHECK (interval IN ('month','year')),
  status TEXT NOT NULL CHECK (status IN ('active','past_due','unpaid','canceled')),
  current_period_end TEXT NOT NULL, cancel_at_period_end INTEGER NOT NULL,
  past_due_since TEXT, stripe_updated INTEGER NOT NULL, updated_at TEXT NOT NULL,
  ended_at TEXT);
CREATE TABLE billing_checkouts (
  id TEXT PRIMARY KEY,
  team_id INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  plan TEXT NOT NULL, interval TEXT NOT NULL,
  stripe_session_id TEXT UNIQUE, state TEXT NOT NULL CHECK (state IN ('open','paid','expired')),
  created_at TEXT NOT NULL);
CREATE INDEX billing_checkouts_team ON billing_checkouts(team_id, state, created_at);
CREATE INDEX billing_checkouts_paid ON billing_checkouts(created_at) WHERE state = 'paid';
CREATE TABLE stripe_events (id TEXT PRIMARY KEY, type TEXT NOT NULL,
  received_at TEXT NOT NULL);
ALTER TABLE orders ADD COLUMN paid_ref TEXT;
ALTER TABLE orders ADD COLUMN create_attempts INTEGER NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX orders_paid_ref ON orders(paid_ref) WHERE paid_ref IS NOT NULL;
CREATE TABLE billing_holds (team_id INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  reason TEXT NOT NULL CHECK (reason IN ('unpaid','ended')), held_at TEXT NOT NULL);
CREATE TABLE billing_held_apps (team_id INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  install_row TEXT NOT NULL REFERENCES installs(id) ON DELETE CASCADE,
  app_id TEXT NOT NULL, stopped_at TEXT NOT NULL,
  PRIMARY KEY (install_row, app_id));
CREATE INDEX billing_held_apps_team ON billing_held_apps(team_id);
CREATE TABLE mail_outbox (id INTEGER PRIMARY KEY, key TEXT NOT NULL UNIQUE,
  to_addr TEXT NOT NULL, subject TEXT NOT NULL, body TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0, last_try_at TEXT, sent_at TEXT, created_at TEXT NOT NULL);
CREATE INDEX mail_outbox_unsent ON mail_outbox(created_at) WHERE sent_at IS NULL;
CREATE TABLE console_problems (key TEXT PRIMARY KEY, kind TEXT NOT NULL,
  team_id INTEGER, detail TEXT NOT NULL, opened_at TEXT NOT NULL, cleared_at TEXT);
`,
	`
-- A contributor's end date is optional now (owner, 2026-12-10). The old
-- rule forced one on every contributor, so those dates were not chosen:
-- clear them. NULL means no end.
UPDATE memberships SET expires_at = NULL WHERE role = 'contributor';
`,
	`
-- Paid orders (orders_paid.go). last_create_outcome is how the last try at
-- creating the droplet ended: 'unknown' from the moment the try is claimed
-- (a crash or a lost answer may still have made one), 'refused' when
-- nothing was made. tag_absent_checks counts the sweeps since the last try
-- that found no droplet with the order's tag. order_tokens keeps every
-- try's registration token, so the server of an earlier try can still
-- register; they are void with the order's own token_hash.
ALTER TABLE orders ADD COLUMN last_create_outcome TEXT NOT NULL DEFAULT '';
ALTER TABLE orders ADD COLUMN tag_absent_checks INTEGER NOT NULL DEFAULT 0;
CREATE TABLE order_tokens (token_hash TEXT PRIMARY KEY,
  order_id TEXT NOT NULL REFERENCES orders(id) ON DELETE CASCADE, expires_at TEXT NOT NULL);
CREATE INDEX order_tokens_order ON order_tokens(order_id);
`,
	`
-- A checkout Stripe completed whose payment is still being confirmed (a
-- bank payment, or a return whose apply failed): pending_since is when the
-- console first saw it. While such a checkout is open, the team is shown
-- Setting up and is offered no new checkout.
ALTER TABLE billing_checkouts ADD COLUMN pending_since TEXT;
`,
	`
-- Domain buying (domains_buy_store.go). One open order per name at a time
-- (domain_orders_open); a name in bought_domains is never ordered again.
-- stack_id is the console's install row id, read back through the team's
-- installs, so it has no foreign key. sealed_contact is the WHOIS contact
-- sealed with the order id as additional data, wiped once the order ends.
-- pointed_at is null while the domain's records and app are not all done.
-- mail_identity is room for a later mail identity per domain ('' is none).
CREATE TABLE domain_orders (
  id TEXT PRIMARY KEY,
  team_id INTEGER NOT NULL REFERENCES teams(id),
  account_id INTEGER REFERENCES accounts(id),
  kind TEXT NOT NULL CHECK (kind IN ('buy','renew')),
  domain TEXT NOT NULL, years INTEGER NOT NULL,
  cost_cents INTEGER NOT NULL, price_cents INTEGER NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('noticed','pending_payment','paid','registering','registered',
    'refunding','refunded','payment_failed','expired','price_changed')),
  stack_id TEXT, app_id TEXT,
  stripe_session_id TEXT UNIQUE, payment_intent_id TEXT UNIQUE, paid_at TEXT,
  attempts INTEGER NOT NULL DEFAULT 0, refund_attempts INTEGER NOT NULL DEFAULT 0, next_try_at TEXT,
  sealed_contact BLOB, last_error TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE UNIQUE INDEX domain_orders_open ON domain_orders(domain)
  WHERE state IN ('pending_payment','paid','registering','noticed');
CREATE INDEX domain_orders_state ON domain_orders(state, next_try_at);
CREATE INDEX domain_orders_team ON domain_orders(team_id, updated_at);
CREATE TABLE bought_domains (
  name TEXT PRIMARY KEY,
  team_id INTEGER NOT NULL REFERENCES teams(id),
  order_id TEXT NOT NULL UNIQUE REFERENCES domain_orders(id),
  stack_id TEXT, app_id TEXT, pointed_at TEXT, point_error TEXT,
  expires_at TEXT NOT NULL, auto_renew INTEGER NOT NULL DEFAULT 1,
  own_nameservers INTEGER NOT NULL DEFAULT 0, locked_until TEXT,
  mail_identity TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL);
CREATE INDEX bought_domains_team ON bought_domains(team_id);
`,
	`
-- Feature suggestions (suggest.go): what a signed-in account sent from
-- /suggest. team_id is the sender's team when it had one. Each is also
-- mailed to the site admins through mail_outbox; no page lists them.
CREATE TABLE feature_suggestions (id INTEGER PRIMARY KEY,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  team_id INTEGER REFERENCES teams(id) ON DELETE SET NULL,
  text TEXT NOT NULL, about TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE INDEX feature_suggestions_account ON feature_suggestions(account_id, created_at);
`,
	`
-- Template installs an AI made over MCP (templates.install): the gateway
-- runs them, and the console only shows them, from the apps the overview
-- reads (templates_sync.go). made_by is '' for the console's own, 'ai' for
-- these; the runner never moves an 'ai' row.
ALTER TABLE template_installs ADD COLUMN made_by TEXT NOT NULL DEFAULT '';
`,
	`
-- The data disk of an ordered server (datadisk.go): volume_id, volume_name
-- and volume_gb are its block storage volume at DigitalOcean, '' and 0 when
-- none was recorded. volume_state is '' while it is with the order's server,
-- 'kept' once that server is gone (volume_detached_at says since when; the
-- console never deletes a disk), and 'moved' once a later order of the team
-- took it.
ALTER TABLE orders ADD COLUMN volume_id TEXT NOT NULL DEFAULT '';
ALTER TABLE orders ADD COLUMN volume_name TEXT NOT NULL DEFAULT '';
ALTER TABLE orders ADD COLUMN volume_gb INTEGER NOT NULL DEFAULT 0;
ALTER TABLE orders ADD COLUMN volume_state TEXT NOT NULL DEFAULT '';
ALTER TABLE orders ADD COLUMN volume_detached_at TEXT;
CREATE INDEX orders_kept_volumes ON orders(team_id, volume_state);
`,
	`
-- The "Needs you" queue (needs_store.go): a team's approvals, tasks and
-- questions, which Hatch reads over /api/needs. Nothing is ever deleted:
-- a closed item keeps its row, and needs_events is the append-only record
-- of every create, close, reopen, assign and decide. Member ids are
-- account ids; created_by and closed_by have no foreign key, so an item
-- outlives its people. approvers is a JSON array of account ids. source_ref
-- is '' when the source gave none; a non-empty one is unique per team and
-- source, so a retried create finds the first item.
CREATE TABLE needs_items (
  id TEXT PRIMARY KEY,
  team_id INTEGER NOT NULL REFERENCES teams(id),
  kind TEXT NOT NULL CHECK (kind IN ('approval','task','question')),
  title TEXT NOT NULL, link TEXT NOT NULL DEFAULT '',
  source TEXT NOT NULL, source_ref TEXT NOT NULL DEFAULT '',
  created_by INTEGER NOT NULL, created_by_assistant INTEGER NOT NULL DEFAULT 0,
  assignee INTEGER, approvers TEXT NOT NULL DEFAULT '[]',
  state TEXT NOT NULL CHECK (state IN ('open','done','dismissed','approved','declined')),
  closed_by INTEGER, closed_by_assistant INTEGER NOT NULL DEFAULT 0, closed_at TEXT,
  reason TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL);
CREATE UNIQUE INDEX needs_items_ref ON needs_items(team_id, source, source_ref) WHERE source_ref != '';
CREATE INDEX needs_items_state ON needs_items(team_id, state, created_at);
CREATE INDEX needs_items_closed ON needs_items(team_id, closed_at) WHERE closed_at IS NOT NULL;
CREATE TABLE needs_events (
  id INTEGER PRIMARY KEY,
  item_id TEXT NOT NULL REFERENCES needs_items(id),
  team_id INTEGER NOT NULL,
  action TEXT NOT NULL CHECK (action IN ('create','close','reopen','assign','decide')),
  actor INTEGER NOT NULL, assistant INTEGER NOT NULL DEFAULT 0,
  detail TEXT NOT NULL DEFAULT '', at TEXT NOT NULL);
CREATE INDEX needs_events_item ON needs_events(item_id, id);
CREATE TRIGGER needs_items_kept BEFORE DELETE ON needs_items
  BEGIN SELECT RAISE(ABORT, 'needs items are never deleted'); END;
CREATE TRIGGER needs_events_kept BEFORE DELETE ON needs_events
  BEGIN SELECT RAISE(ABORT, 'needs events are never deleted'); END;
CREATE TRIGGER needs_events_fixed BEFORE UPDATE ON needs_events
  BEGIN SELECT RAISE(ABORT, 'needs events are never changed'); END;
-- An assistant token (oauth_exchange.go): act is 'assistant' on a token
-- made by token exchange, '' on every other; parent_hash is the access
-- token it was exchanged from, which must still be good for it to work.
ALTER TABLE oauth_access_tokens ADD COLUMN act TEXT NOT NULL DEFAULT '';
ALTER TABLE oauth_access_tokens ADD COLUMN parent_hash TEXT;
CREATE INDEX oauth_access_parent ON oauth_access_tokens(parent_hash) WHERE parent_hash IS NOT NULL;
`,
	`
-- A new server's recovery key (recoverykey.go): the console makes it for a
-- server with a data disk, keeps it sealed with its master key, and hands
-- it to the server's first-boot script over /api/orders/recovery-key, so
-- it can bring the server back from its kept disk later. NULL when the
-- order has none. recovery_key_fetched_at is when the server last fetched
-- it.
ALTER TABLE orders ADD COLUMN recovery_key BLOB;
ALTER TABLE orders ADD COLUMN recovery_key_fetched_at TEXT;
`,
	`
-- Sign-in for MCP clients (mcp_*.go). oauth_at_keys holds the keys gateway
-- access tokens are signed with, apart from the ID-token keys (same shape
-- as oauth_keys; every kid starts "at-").
CREATE TABLE oauth_at_keys (kid TEXT PRIMARY KEY,
  sealed_private BLOB NOT NULL DEFAULT x'',
  public_jwk TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL, activated_at TEXT, retired_at TEXT, unpublish_at TEXT);
-- A gateway the console signs access tokens for. id is the install_id in
-- its tokens: AUTOINCREMENT, so an id is never given to another gateway.
-- audience is the gateway's own URL, the tokens' aud. issuer_set_at is when
-- the gateway last took the console as its trusted issuer; NULL until it
-- has, and then no token is made for it.
CREATE TABLE mcp_gateways (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  install_row   TEXT NOT NULL UNIQUE REFERENCES installs(id) ON DELETE CASCADE,
  audience      TEXT NOT NULL,
  issuer_set_at TEXT);
-- MCP clients that registered themselves (RFC 7591): public clients, with
-- no secret. redirect_uris is a JSON array. last_used_at is NULL until a
-- member first allowed the client; one never allowed is deleted after a day.
CREATE TABLE mcp_clients (
  id            TEXT PRIMARY KEY,
  name          TEXT NOT NULL,
  redirect_uris TEXT NOT NULL,
  created_at    TEXT NOT NULL,
  last_used_at  TEXT);
-- A pending sign-in of an MCP client, keyed by the SHA-256 of the
-- browser's __Host-hy_mcpz cookie. resource is what the client sent.
CREATE TABLE mcp_requests (
  id_hash        TEXT PRIMARY KEY,
  client_id      TEXT NOT NULL REFERENCES mcp_clients(id) ON DELETE CASCADE,
  redirect_uri   TEXT NOT NULL,
  state          TEXT NOT NULL,
  code_challenge TEXT NOT NULL,
  resource       TEXT NOT NULL,
  scope          TEXT NOT NULL,
  created_at     TEXT NOT NULL,
  expires_at     TEXT NOT NULL);
-- A member's approval of one MCP client for one gateway. role and team_id
-- are the membership's when it was given: a refresh after either changes is
-- refused and ends the grant. scope is the gateway grants given.
CREATE TABLE mcp_grants (
  id           TEXT PRIMARY KEY,
  client_id    TEXT NOT NULL REFERENCES mcp_clients(id) ON DELETE CASCADE,
  account_id   INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  team_id      INTEGER NOT NULL,
  role         TEXT NOT NULL,
  gateway_id   INTEGER NOT NULL REFERENCES mcp_gateways(id) ON DELETE CASCADE,
  scope        TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  last_used_at TEXT NOT NULL,
  revoked_at   TEXT);
CREATE INDEX mcp_grants_account ON mcp_grants(account_id);
CREATE INDEX mcp_grants_gateway ON mcp_grants(gateway_id);
-- One-time codes, by hash, bound to the redirect address, the PKCE
-- challenge and the resource.
CREATE TABLE mcp_codes (
  code_hash      TEXT PRIMARY KEY,
  grant_id       TEXT NOT NULL REFERENCES mcp_grants(id) ON DELETE CASCADE,
  redirect_uri   TEXT NOT NULL,
  code_challenge TEXT NOT NULL,
  expires_at     TEXT NOT NULL,
  used_at        TEXT);
-- Refresh tokens, by hash; each is used once and replaced. A spent one
-- keeps its replacement sealed for the race window, so a client that sent
-- the same refresh twice gets the same refresh token back.
CREATE TABLE mcp_refresh_tokens (
  token_hash   TEXT PRIMARY KEY,
  grant_id     TEXT NOT NULL REFERENCES mcp_grants(id) ON DELETE CASCADE,
  created_at   TEXT NOT NULL,
  used_at      TEXT,
  grace_sealed BLOB);
CREATE INDEX mcp_refresh_grant ON mcp_refresh_tokens(grant_id);
`,
	`
-- Stopping and starting a server (stopstart.go). park_request_id is the
-- gateway's id of the park request the console queued to stop the server,
-- '' when none is open; park_requested_at is when it was queued, and
-- park_reported_at when its signed report came in (NULL before: a second
-- report of the same park changes nothing). stopped_at is when the server
-- was removed with its data disk kept, and stopped_version the release it
-- ran then: it is started again only on that release or a newer one.
-- park_delete_pending is 1 once a checked report said the park is safe and
-- before the server is removed: the sweep keeps trying the removal.
-- restarting is 1 while the order is bringing a stopped server back, on
-- the same order row, from its kept disk; restart_started_at is when that
-- start began (a key fetched after it means the new server may have
-- mounted the disk, so it is never removed automatically).
ALTER TABLE orders ADD COLUMN park_request_id TEXT NOT NULL DEFAULT '';
ALTER TABLE orders ADD COLUMN park_requested_at TEXT;
ALTER TABLE orders ADD COLUMN park_reported_at TEXT;
ALTER TABLE orders ADD COLUMN stopped_at TEXT;
ALTER TABLE orders ADD COLUMN stopped_version TEXT NOT NULL DEFAULT '';
ALTER TABLE orders ADD COLUMN restarting INTEGER NOT NULL DEFAULT 0;
ALTER TABLE orders ADD COLUMN park_delete_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE orders ADD COLUMN restart_started_at TEXT;
CREATE INDEX orders_park_request ON orders(park_request_id) WHERE park_request_id != '';
`,
	`
-- Sign-in for AI apps on a workspace the team added by hand
-- (mcp_signin.go): 1 once a team admin turned it on, so the issuer sweep
-- keeps its gateway trusting this console. A server the console ordered
-- has sign-in whatever this says.
ALTER TABLE installs ADD COLUMN mcp_signin INTEGER NOT NULL DEFAULT 0;
`,
	`
-- Check-ins (checkin.go): last_checkin_at is when the server's installer
-- agent last checked in with a good signature, NULL before; it is set on
-- every row of the same gateway. checkin_version is the hatchyard release
-- the agent said it runs.
ALTER TABLE installs ADD COLUMN last_checkin_at TEXT;
ALTER TABLE installs ADD COLUMN checkin_version TEXT NOT NULL DEFAULT '';
`,
	`
-- The operations panel (fleet.go, fleet_metrics.go, viewas.go).
-- server_metrics are the readings servers send with their check-ins, by
-- the install row whose check-in carried them (gatewayCheckin picks a
-- server's row: the one its agent checks in as).
-- res 0 is one raw reading per row (n = 1), kept 48 hours; res 1 is the
-- hour starting at "at" (unix seconds), its values the sums of n readings,
-- kept 30 days. data_n counts the readings that had a data disk, data
-- their sum. rx and tx are bytes; secs the seconds they were counted over.
CREATE TABLE server_metrics (
  install_row TEXT NOT NULL REFERENCES installs(id) ON DELETE CASCADE,
  res        INTEGER NOT NULL,
  at         INTEGER NOT NULL,
  n          INTEGER NOT NULL,
  cpu_n      INTEGER NOT NULL,
  cpu        REAL NOT NULL,
  mem        REAL NOT NULL,
  load1      REAL NOT NULL,
  root_disk  REAL NOT NULL,
  data_n     INTEGER NOT NULL,
  data_disk  REAL NOT NULL,
  rx         INTEGER NOT NULL,
  tx         INTEGER NOT NULL,
  secs       INTEGER NOT NULL,
  PRIMARY KEY (install_row, res, at)
);
-- A site admin viewing a customer's account read only: the session's own
-- account stays the admin's; view_as is the account shown, until
-- view_as_until.
ALTER TABLE sessions ADD COLUMN view_as INTEGER;
ALTER TABLE sessions ADD COLUMN view_as_until TEXT;
-- Every view ends in the audit log: the console ends views itself (with
-- why) before the sessions it deletes; a session deleted any other way
-- with a view still open (a new password, a turned-off account) ends it
-- here.
CREATE TRIGGER sessions_view_ended BEFORE DELETE ON sessions WHEN OLD.view_as IS NOT NULL
BEGIN
  INSERT INTO audit (at, account_id, action, detail)
  VALUES (strftime('%Y-%m-%dT%H:%M:%S', 'now') || '.000000000Z', OLD.account_id, 'view_as_ended',
          'account ' || OLD.view_as || ': the session ended');
END;
-- What Hatchyard support did in a team's account, for the team to see in
-- its activity: kind is "viewed" or "shell"; detail names a workspace by
-- its install row, or is ''.
CREATE TABLE support_access (
  id       INTEGER PRIMARY KEY AUTOINCREMENT,
  team_id  INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  at       TEXT NOT NULL,
  kind     TEXT NOT NULL,
  detail   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX support_access_team ON support_access(team_id, at);
`,
	`
-- Support shells (ops_ssh.go, ops_device.go). ssh_ca is the console's SSH
-- certificate key: its ed25519 seed sealed with the master key, made on
-- first use; public is its authorized_keys line.
CREATE TABLE ssh_ca (
  only       INTEGER PRIMARY KEY CHECK (only = 1),
  sealed     BLOB NOT NULL,
  public     TEXT NOT NULL,
  created_at TEXT NOT NULL
);
-- A command line's device sign-in: hashes of its device code and user
-- code; account_id is the site admin who allowed it, NULL until then.
CREATE TABLE ops_devices (
  device_hash TEXT PRIMARY KEY,
  user_hash   TEXT NOT NULL UNIQUE,
  account_id  INTEGER REFERENCES accounts(id) ON DELETE CASCADE,
  approved_at TEXT,
  -- Where the command line asked from, shown to the admin who approves.
  requester_ip    TEXT NOT NULL,
  requester_agent TEXT NOT NULL,
  created_at  TEXT NOT NULL,
  expires_at  TEXT NOT NULL
);
-- Ops tokens a signed-in command line holds, by hash.
CREATE TABLE ops_tokens (
  token_hash TEXT PRIMARY KEY,
  account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL
);
`,
	testRunsMigration,
	doorMigration,
	appAccountsMigration,
	appPeopleHashMigration,
	teamSettingsMigration,
	sessionConfirmedMigration,
}

// migrationSteps are the migrations, by number (1 is the first), that also
// need Go.
var migrationSteps = map[int]func(*sql.Tx) error{
	34: rederiveEmailShortNames,
}

// OpenStore opens (creating if needed) the database at path and applies
// migrations. One connection with a busy timeout, like the gateway's store.
func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.fillShortNames(); err != nil {
		db.Close()
		return nil, fmt.Errorf("give teams their short names: %w", err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	var exists int
	if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='schema_version'`).Scan(&exists); err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	version := 0
	if exists == 1 {
		if err := s.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil {
			return fmt.Errorf("read schema version: %w", err)
		}
	}
	if version > len(migrations) {
		return fmt.Errorf("the console database is from a newer hatchyard (schema %d, this binary knows %d)", version, len(migrations))
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if step := migrationSteps[i+1]; step != nil {
			if err := step(tx); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %d: %w", i+1, err)
			}
		}
		if _, err := tx.Exec(`UPDATE schema_version SET version = ?`, i+1); err != nil {
			tx.Rollback()
			return fmt.Errorf("record migration %d: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// timeLayout is fixed width in UTC, so stored times also compare as text.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

func ts(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTS(s string) time.Time {
	t, _ := time.Parse(timeLayout, s)
	return t
}

// normalizeEmail is how emails are stored and looked up.
func normalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// --- accounts ---

// Account is one person who can sign in.
type Account struct {
	ID           int64
	Email        string
	PasswordHash string
	Admin        bool
	Disabled     bool
	CreatedAt    time.Time
	LastSignInAt time.Time // zero until the first sign-in
	// AvatarStyle and AvatarColour are the person's avatar (avatar.go).
	AvatarStyle  string
	AvatarColour string
	AvatarPhoto  string // version of the uploaded photo; "" means none
	// Name is what the person calls themselves; "" when not given.
	Name string
	// TeamRole is the role in the account's team for this request; empty
	// when it is in no team or its access has ended. Not stored here.
	TeamRole Role
	// TeamName and TeamID are the account's team's, for this request, set
	// with TeamRole. Not stored here.
	TeamName string
	TeamID   int64
}

// teamJoin is where a new account goes: an existing team with a role (and,
// for a contributor, an end date). nil means a new team of its own, as admin.
type teamJoin struct {
	TeamID  int64
	Role    Role
	Expires time.Time // zero: no end
}

// insertAccount adds an account and its membership. It must run inside a
// transaction, so an account never exists without a team. teamName names a
// new team (join nil); "" names it by the email. A join ignores it.
func insertAccount(tx *sql.Tx, email, passwordHash string, admin bool, at time.Time, join *teamJoin, teamName string) (int64, error) {
	res, err := tx.Exec(`INSERT INTO accounts (email, password_hash, admin, created_at) VALUES (?, ?, ?, ?)`,
		normalizeEmail(email), passwordHash, boolInt(admin), ts(at))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, ErrEmailTaken
		}
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if join == nil {
		if teamName == "" {
			teamName = normalizeEmail(email)
		}
		res, err := tx.Exec(`INSERT INTO teams (name, created_at) VALUES (?, ?)`, teamName, ts(at))
		if err != nil {
			return 0, err
		}
		team, err := res.LastInsertId()
		if err != nil {
			return 0, err
		}
		if err := assignShortName(tx, team, teamName); err != nil {
			return 0, err
		}
		join = &teamJoin{TeamID: team, Role: RoleAdmin}
	}
	var exp any
	if !join.Expires.IsZero() {
		exp = ts(join.Expires)
	}
	if _, err := tx.Exec(`INSERT INTO memberships (team_id, account_id, role, expires_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		join.TeamID, id, string(join.Role), exp, ts(at)); err != nil {
		return 0, err
	}
	return id, nil
}

// CreateAccount adds an account with an already hashed password, in a new
// team of its own as that team's admin.
func (s *Store) CreateAccount(email, passwordHash string, admin bool, at time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	id, err := insertAccount(tx, email, passwordHash, admin, at, nil, "")
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

const accountColumns = `id, email, password_hash, admin, disabled, created_at, last_signin_at, avatar_style, avatar_colour, avatar_photo, name`

type rowScanner interface{ Scan(...any) error }

func scanAccount(row rowScanner) (Account, error) {
	var a Account
	var admin, disabled int
	var created string
	var last sql.NullString
	if err := row.Scan(&a.ID, &a.Email, &a.PasswordHash, &admin, &disabled, &created, &last, &a.AvatarStyle, &a.AvatarColour, &a.AvatarPhoto, &a.Name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Account{}, ErrNotFound
		}
		return Account{}, err
	}
	a.Admin, a.Disabled, a.CreatedAt = admin == 1, disabled == 1, parseTS(created)
	if last.Valid {
		a.LastSignInAt = parseTS(last.String)
	}
	return a, nil
}

// SetName stores the account's own name. The caller checks it with
// cleanPersonName; "" removes it.
func (s *Store) SetName(accountID int64, name string) error {
	res, err := s.db.Exec(`UPDATE accounts SET name = ? WHERE id = ?`, name, accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// SetAvatar stores the account's avatar. The caller checks both values
// against the fixed lists in avatar.go.
func (s *Store) SetAvatar(accountID int64, style, colour string) error {
	res, err := s.db.Exec(`UPDATE accounts SET avatar_style = ?, avatar_colour = ? WHERE id = ?`, style, colour, accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// AccountByEmail finds an account for sign-in.
func (s *Store) AccountByEmail(email string) (Account, error) {
	return scanAccount(s.db.QueryRow(`SELECT `+accountColumns+` FROM accounts WHERE email = ?`, normalizeEmail(email)))
}

// AccountByID loads the signed-in account itself.
func (s *Store) AccountByID(id int64) (Account, error) {
	return scanAccount(s.db.QueryRow(`SELECT `+accountColumns+` FROM accounts WHERE id = ?`, id))
}

// HasAdmin reports whether any admin account exists.
func (s *Store) HasAdmin() (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM accounts WHERE admin = 1`).Scan(&n)
	return n > 0, err
}

// --- first-admin setup ---

// PutSetupToken stores the SHA-256 of a new setup token, replacing any older
// one (which stops working).
func (s *Store) PutSetupToken(hash string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO setup_token (only, hash, created_at) VALUES (1, ?, ?)
		ON CONFLICT(only) DO UPDATE SET hash = excluded.hash, created_at = excluded.created_at`, hash, ts(at))
	return err
}

// SetupTokenHash returns the stored token hash, or ErrNotFound.
func (s *Store) SetupTokenHash() (string, error) {
	var h string
	err := s.db.QueryRow(`SELECT hash FROM setup_token WHERE only = 1`).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return h, err
}

// CompleteSetup burns the setup token and creates the first admin in one
// transaction. The token is checked again inside the transaction, so two
// racing requests cannot both use it. check compares the stored hash with the
// caller's in constant time.
func (s *Store) CompleteSetup(check func(storedHash string) bool, email, passwordHash string, at time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var stored string
	if err := tx.QueryRow(`SELECT hash FROM setup_token WHERE only = 1`).Scan(&stored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrSetupClosed
		}
		return 0, err
	}
	if !check(stored) {
		return 0, ErrSetupClosed
	}
	var admins int
	if err := tx.QueryRow(`SELECT count(*) FROM accounts WHERE admin = 1`).Scan(&admins); err != nil {
		return 0, err
	}
	if admins > 0 {
		return 0, ErrSetupClosed
	}
	if _, err := tx.Exec(`DELETE FROM setup_token`); err != nil {
		return 0, err
	}
	id, err := insertAccount(tx, email, passwordHash, true, at, nil, "")
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// DeleteSetupToken removes any setup token.
func (s *Store) DeleteSetupToken() error {
	_, err := s.db.Exec(`DELETE FROM setup_token`)
	return err
}

// --- sessions ---

// Session is a signed-in browser. Only the hashes of its id and of its
// sign-in cookie are stored.
type Session struct {
	IDHash     string
	AccountID  int64
	CSRF       string
	CreatedAt  time.Time
	LastSeenAt time.Time
	// ConfirmedAt is when the session last proved its password: its
	// sign-in, or Confirm it's you (stepup.go).
	ConfirmedAt time.Time
	// SSOHash is the hash of the Lax __Host-hy_sso cookie; "" on a session
	// from before it existed.
	SSOHash string
	// ReturnClient is the sign-in client this session goes back to after
	// Choose a plan, or "".
	ReturnClient string
	// ViewAs is the account a site admin is viewing read only (viewas.go),
	// 0 when none; ViewAsUntil is when that view ends.
	ViewAs      int64
	ViewAsUntil time.Time
}

// NewSession is what CreateSession stores.
type NewSession struct {
	IDHash, SSOHash, CSRF, ReturnClient string
	AccountID                           int64
	At                                  time.Time
}

// nullIfEmpty stores "" as NULL.
func nullIfEmpty(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// CreateSession stores a new session by the hashes of its id and its
// sign-in cookie.
func (s *Store) CreateSession(ns NewSession) error {
	_, err := s.db.Exec(`INSERT INTO sessions (id_hash, account_id, csrf, created_at, last_seen_at, sso_hash, return_client) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ns.IDHash, ns.AccountID, ns.CSRF, ts(ns.At), ts(ns.At), nullIfEmpty(ns.SSOHash), nullIfEmpty(ns.ReturnClient))
	return err
}

const sessionColumns = `id_hash, account_id, csrf, created_at, last_seen_at, coalesce(sso_hash, ''), coalesce(return_client, ''), coalesce(view_as, 0), coalesce(view_as_until, ''), coalesce(confirmed_at, created_at)`

func scanSession(row *sql.Row) (Session, error) {
	var se Session
	var created, seen, until, confirmed string
	err := row.Scan(&se.IDHash, &se.AccountID, &se.CSRF, &created, &seen, &se.SSOHash, &se.ReturnClient, &se.ViewAs, &until, &confirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, err
	}
	se.CreatedAt, se.LastSeenAt, se.ConfirmedAt = parseTS(created), parseTS(seen), parseTS(confirmed)
	if until != "" {
		se.ViewAsUntil = parseTS(until)
	}
	return se, nil
}

// SessionByHash loads a session by the hash of the cookie value.
func (s *Store) SessionByHash(idHash string) (Session, error) {
	return scanSession(s.db.QueryRow(`SELECT `+sessionColumns+` FROM sessions WHERE id_hash = ?`, idHash))
}

// SessionBySSO loads a session by the hash of its sign-in cookie. "" finds
// nothing, without asking the database.
func (s *Store) SessionBySSO(ssoHash string) (Session, error) {
	if ssoHash == "" {
		return Session{}, ErrNotFound
	}
	return scanSession(s.db.QueryRow(`SELECT `+sessionColumns+` FROM sessions WHERE sso_hash = ?`, ssoHash))
}

// SetReturnClient makes the session remember clientID, the app to send the
// browser back to once billing's Choose a plan is done (planGate). An
// unknown session is no error: nothing is remembered.
func (s *Store) SetReturnClient(idHash, clientID string) error {
	_, err := s.db.Exec(`UPDATE sessions SET return_client = ? WHERE id_hash = ?`, clientID, idHash)
	return err
}

// TakeReturnClient reads and clears the client the session remembered: ""
// when there is none or no such session. The clear only succeeds while the
// value is still the one read, so of two calls at once only one gets it.
// (SQLite's RETURNING reports the row after the change, so it cannot hand
// back the value an UPDATE cleared.)
func (s *Store) TakeReturnClient(idHash string) (string, error) {
	var client sql.NullString
	err := s.db.QueryRow(`SELECT return_client FROM sessions WHERE id_hash = ?`, idHash).Scan(&client)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !client.Valid) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	res, err := s.db.Exec(`UPDATE sessions SET return_client = NULL WHERE id_hash = ? AND return_client = ?`, idHash, client.String)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return "", err
	}
	return client.String, nil
}

// TouchSession records activity on the account's session.
func (s *Store) TouchSession(idHash string, accountID int64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE sessions SET last_seen_at = ? WHERE id_hash = ? AND account_id = ?`, ts(at), idHash, accountID)
	return err
}

// DeleteSession ends one of the account's sessions.
func (s *Store) DeleteSession(idHash string, accountID int64) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE id_hash = ? AND account_id = ?`, idHash, accountID)
	return err
}

// DeleteAccountSessions ends every session of the account.
func (s *Store) DeleteAccountSessions(accountID int64) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE account_id = ?`, accountID)
	return err
}

// CountSessions is the number of the account's sessions.
func (s *Store) CountSessions(accountID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM sessions WHERE account_id = ?`, accountID).Scan(&n)
	return n, err
}

// DeleteExpiredSessions removes sessions idle since before idleBefore or
// created before createdBefore.
func (s *Store) DeleteExpiredSessions(idleBefore, createdBefore time.Time) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE last_seen_at < ? OR created_at < ?`, ts(idleBefore), ts(createdBefore))
	return err
}

// --- audit ---

// Audit records an action. accountID 0 means nobody signed in. detail must
// never hold key material, passwords or tokens.
func (s *Store) Audit(accountID int64, action, detail string, at time.Time) error {
	return auditTo(s.db, accountID, action, detail, at)
}

// execer is a database or a transaction.
type execer interface {
	Exec(string, ...any) (sql.Result, error)
}

// auditTo records an action through ex: the database, or a transaction so
// the line is kept exactly when the change it describes is.
func auditTo(ex execer, accountID int64, action, detail string, at time.Time) error {
	var acct any
	if accountID != 0 {
		acct = accountID
	}
	_, err := ex.Exec(`INSERT INTO audit (at, account_id, action, detail) VALUES (?, ?, ?, ?)`, ts(at), acct, action, detail)
	return err
}
