# Writing a recipe

A recipe is one short YAML file that tells Hatchyard how to run one open-source project well: which image, which settings, how much CPU and memory, which credentials it needs and how to know it is healthy. Write it once and anyone can run the project on their own stack in about five minutes, with TLS, blue/green upgrades and their own keys.

You never write Kubernetes YAML, Helm charts or templates. Hatchyard builds every Kubernetes object itself, hardened the same way for every recipe. The design is in [specs/2026-12-04-hatchyard-engine.md](specs/2026-12-04-hatchyard-engine.md), section 2.

## Quick start

1. Make a folder named after the project, with a `recipe.yaml` (and later a `README.md`, and an `icon.svg` and screenshots for its [`listing`](#listing-the-marketplace-page)).
2. Pin the image by digest:

   ```
   docker buildx imagetools inspect docker.io/louislam/uptime-kuma:2.5.13
   ```

   Copy the `Digest:` line into `image: docker.io/louislam/uptime-kuma:2.5.13@sha256:<digest>`.
3. Check it, and see exactly what it would install:

   ```
   hatchyard recipe check ./uptime-kuma
   hatchyard recipe render ./uptime-kuma --name status --domain example.com --size small
   hatchyard recipe render ./open-webui --set enable_signup=true
   ```

   `check` prints each problem as `file:line: rule: message`. `render` prints the Kubernetes objects; generated secrets, credentials and dependency values show as `<placeholders>`.

The recipes Hatchyard ships with are in [`recipes/`](../recipes): `uptime-kuma` (one container with a volume), `open-webui` (an API key and a Postgres dependency) and `postgres` (internal only, exports a connection URL). Others show one pattern each: `immich` (two dependencies, a bootstrap that makes the admin), `umami` (a bootstrap that replaces a well-known first-run password), `paperless-ngx` (a bootstrap that makes an API token for `tools.openapi`), `vaultwarden` (a secret setting the user chooses, an optional credential, no bootstrap), `valkey` and `mysql` (more internal dependencies, with read-only filesystems), `listmonk` and `langflow` (the app makes its admin at first start from a secret setting, so no bootstrap is needed), `twenty` (a GraphQL bootstrap, and a worker process beside the server), `anythingllm` (a bootstrap that closes an app that starts open to everyone). Start from the closest one.

## A complete example

```yaml
recipe: 1                     # format version
name: uptime-kuma             # lower-case, digits, dashes; same as the folder
version: "2.5.13"             # the upstream version
revision: 1                   # bump when you change the recipe at the same version
title: Uptime Kuma
summary: Self-hosted status pages and uptime checks.
headline: Know when your websites go down   # what someone gets, in plain words
search_terms: [uptime monitor] # optional: what people may search for; never shown
use_when: You want to be told when a site or service stops answering, and to show a public status page.
tags: [uptime, status-page, alerts]
category: monitoring          # from the list below
homepage: https://github.com/louislam/uptime-kuma
license: MIT                  # the upstream licence, SPDX
maintainers: [your-github-handle]
source:
  image: docker.io/louislam/uptime-kuma:2.5.13@sha256:d4cc60d8...   # always with a digest
run:
  user: 0                     # uid; 0 runs as root and is shown on the card
  ports:
    - { name: http, port: 3001, public: true }
  volumes:
    - { name: data, path: /app/data, size: "${size.storage}" }
  env:
    UPTIME_KUMA_PORT: "3001"
sizes:
  small:  { cpu: 250m, memory: 256Mi, storage: 1Gi }
  medium: { cpu: 500m, memory: 512Mi, storage: 5Gi }
  large:  { cpu: "1",  memory: 1Gi,   storage: 20Gi }
health:
  http: { port: http, path: / }
  start: 90s
hosts:
  - { port: http, prefix: status }   # status.<the stack's domain>
upgrade:
  strategy: recreate
  auto: patch
  # notes: Take a backup first: this version changes the database format.
tools: none
```

## Field reference

### Identity
| Field | Required | Notes |
|---|---|---|
| `recipe` | yes | Always `1` for now. |
| `name` | yes | DNS label, at most 40 characters, the same as the folder. Not `hatchyard`, `default` or `kube-*`. |
| `version` | yes | The upstream version. Quote it: `"1.0"`. |
| `revision` | yes | 1 or more. Bump it for recipe changes at the same upstream version. |
| `title`, `summary`, `homepage` (https), `license` | yes | Shown on the marketplace card. |
| `headline`, `search_terms`, `use_when`, `tags`, `category` | see below | What people and AIs choose the app by. |
| `maintainers` | no | |

### Words: what people choose the app by
The marketplace is for people who do not know the project yet, so these say what they get, in their words. `hatchyard recipe check` reports a problem with any of them as rule `words` (`category` for the category).

| Field | Required | Rules |
|---|---|---|
| `headline` | for a verified recipe | A plain outcome phrase anyone understands, such as "Your own photo library": at most 60 characters, one line. Cards fall back to `title` without it. |
| `search_terms` | no | Up to 3 words or names people may search for, each at most 40 characters of letters, digits, spaces and `. & + ' -`. Search matches them; no page shows them, so other companies' brand names never appear in the console. Don't put brand names in any text that is shown (headline, summary, use_when, README); the check refuses the names it knows (`listing.Brands`) in the headline, summary and use_when. The one exception is a credential type's title and form, where a person connects their own account on that service (catalog spec, section 2.1). |
| `use_when` | for a verified recipe | One plain sentence on when to pick this app, at most 160 characters. |
| `tags` | no | At most 8, each 1 to 24 lower-case letters, digits and dashes, starting with a letter, each listed once. |
| `category` | no | One of `ai`, `analytics`, `automation`, `backup`, `chat`, `cms`, `database`, `dev-tools`, `documents`, `email`, `files`, `finance`, `media`, `monitoring`, `notes`, `photos`, `project-management`, `search`, `security`, `web-app`, `website`. `platform` is kept for the platform tools. A new category is a one-line change to `internal/listing/words.go`, reviewed like any other. |

### `source`
Exactly one of:
- `image: <registry>/<repo>:<tag>@sha256:<64 hex>`. The tag is for people; the digest is what runs. A tag without a digest is refused, because a tag can change under you.
- `build: { git: https://..., ref: <40-hex commit>, dockerfile: Dockerfile, context: . }`. A commit, never a branch or tag. Hatchyard builds it on the stack, scans it and runs the digest; see [builds.md](builds.md) for what a build may do (`recipe render` uses a stand-in image).

### `run`
| Field | Notes |
|---|---|
| `user` | Required. The uid the program runs as. `0` is allowed but shown as "runs as root" and can't get the verified badge. A non-zero uid also owns the volumes (fsGroup). |
| `command`, `args` | Optional overrides of the image's entrypoint and arguments. They may use `${config...}`, `${size...}` and `${app...}` only, since they are visible in the pod spec. |
| `env` | Plain settings: `KEY: value`. Values may use `${...}` (below). Never put a secret here: use `secrets` or `needs`. |
| `ports` | `{ name, port, public }`. Names are short DNS labels (at most 15 characters). Public ports get an HTTPS hostname. A port below 1024 gets `NET_BIND_SERVICE`, the only capability ever added. |
| `volumes` | `{ name, path, size }`. Persistent, ReadWriteOnce. Names are at most 20 characters. `size` is a quantity (`5Gi`) or `${size.storage}`. A volume forces one replica and, by default, `recreate` upgrades. Today's stacks use the local-path provisioner, which does **not** enforce the size: treat it as what the app should need, not a hard cap. Watching disk use per app is a later engine task. |
| `tmp` | Extra writable empty directories that last as long as the pod. `/tmp` is always there. |
| `readOnlyRoot` | `true` makes the root filesystem read-only; list every other place the program writes in `tmp` or `volumes`. Do this whenever the program allows it. |
| `replicas` | 1 to 10. A volume forces 1. |

Paths must be absolute and clean, not `/`, and not under `/proc`, `/sys` or `/dev`. A volume, tmp dir or credential file may not cover a whole system folder (`/tmp`, `/etc`, `/usr`, `/var`, `/run` and the like); mount a folder below it, such as `/etc/linkding/data`.

### `config`
Settings the user tunes, shown as a form at install. Each one is:

```yaml
config:
  max_upload_mb: { type: int, default: 10, min: 1, max: 200, env: MAX_UPLOAD_MB, describe: "Largest upload in MB." }
  default_model: { type: enum, values: [gpt-4.1-mini, gpt-4.1], default: gpt-4.1-mini }
  enable_signup: { type: bool, default: false }
```

`type` is `string`, `int`, `bool` or `enum` (with `values`). `min`/`max` are for `int` only; `pattern` (a regular expression the whole value must match) and `maxLength` are for `string` only. Give a `pattern` to any string you build a URL or command line from, so a value can't change what it points at (the postgres recipe does this for `user` and `database`). `env` sets a variable directly; or use `${config.<name>}` in `run.env`. A setting without a default must be filled in by the user.

A setting whose value is a secret the user chooses, such as the first admin's password, is marked `secret: true`:

```yaml
config:
  admin_password: { type: string, secret: true, env: ADMIN_PASSWORD, describe: "The first admin's password." }
```

A secret setting is a `string` with no default, and the user must fill it in. Its value never joins the app's settings: the console asks for it in a password field, sends it write-only to the stack with the app's credentials (as `settings.<name>`), and pages only say whether it is set. On the box it goes to the app's Secret, never its ConfigMap, and `${config.<name>}` of it counts as a secret (so it can't be used in `command` or `args`, and a variable built from it goes to the Secret too). A size can't set it. The validator refuses a setting whose name or variable looks like a secret (`password`, `_pass`, `secret`, `token`, `api_key`, `license_key`, `dsn`, `connection_string`, ...) unless it is marked `secret: true`, and the need name `settings` is kept for this. If Hatchyard can make the value itself, use `secrets` instead; if it is a key from a provider, use `needs`.

### `sizes`
Tuning presets. `small` is required; `medium` and `large` are optional. Each has `cpu` and `memory`, optional `storage` (at most 100Gi), optional `ephemeral` (scratch disk for tmp dirs, a writable root and logs; 1Gi, 2Gi and 4Gi by default, at most 8Gi) and optional `config` overrides. CPU and memory times `run.replicas` must stay within 4 CPU and 16Gi per app. The user's own config beats the size, which beats the default. The size's CPU and memory are the limits; the app asks for a tenth of the CPU (at least 10m) and half the memory, about what an app uses when idle, so a small server holds many apps. When the app was measured to use much less, set `reserve` to that use with room to spare (at least 16Mi, at most the size's memory); the server then holds only that much for it, and the size's memory stays its limit. Every tmp dir is capped at the size's `ephemeral`.

### `secrets`
Random values Hatchyard makes once and keeps, such as a session key or a database password: `{ name, length (16-128), env }`. Use them in other values as `${secret.<name>}`.

### `needs`: credentials, by type
```yaml
needs:
  - type: openai.api_key
    as: openai                      # the name used in ${cred.openai.<field>}
    optional: false
    env: { OPENAI_API_KEY: key }    # variable <- field
    # files: { /run/creds/key: key }  # or a read-only file
```
You name the type, never a value. The user binds one of their own (or their team's) credentials at install. Types this release knows: `openai.api_key` (`key`, `org`), `github.token` (`token`, `user`), `smtp` (`host`, `port`, `username`, `password`, `from`). New types are added to the registry by pull request.

### `requires` and `exports`: dependencies
```yaml
requires:
  - recipe: postgres
    as: db
    version: ">=16 <18"
    size: inherit
    env: { DATABASE_URL: "${dep.db.url}" }
```
A requirement of the plain `postgres` or `mysql` recipe is, by default, a database of the app's own on the server's one shared instance of that engine (PostgreSQL 17, MySQL 8.4), in the namespace `hatchyard-data`. The app gets its own database, its own login with rights on that database only, and its own dump in backups; it reads the same values (`${dep.db.url}`, `host`, `port`, `user`, `password`, `database`) as from an instance of its own, so nothing else in the recipe changes. The login owns its database, so the app may create tables, schemas and trusted extensions (such as `pgcrypto` or `uuid-ossp`), but not other databases or logins. Add `dedicated: true` to the requirement when the app needs more than that, for example when it creates its own databases, as Temporal does:

```yaml
requires:
  - { recipe: postgres, as: db, version: ">=16 <18", dedicated: true }
```

An app whose `version` range the shared instance does not meet gets an instance of its own too, and the console says why. The choice is made when the app is installed and kept: an app installed before shared databases keeps its own instance.

A shared instance is made when the first app needs it. Once it holds no database at all and no app is recorded on it, it is retired a day later: its program and its volume go, and it is made again when an app needs it. A removed app's database is kept until its data is deleted (remove with purge), so an instance holding one is never retired.

Every other requirement, and a dedicated one, is an instance of the app's own, in the app's namespace, installed as the app `<app>-d-<as>`. `as` may not be `preview`, `env`, `v`, `h` or `d`, which Hatchyard uses in the app's own object names (`<app>-preview`, `<app>-env`, `<app>-v-<volume>`, `<app>-h-<port>`). The dependency's recipe says what it offers:

```yaml
exports:
  url: postgres://${config.user}:${secret.password}@${app.name}.${app.namespace}.svc:5432/${config.database}?sslmode=disable
```
An export built from a secret stays secret: the consumer gets it through its Secret, never as a plain setting.

### `health`
One of `http: { port: <port name>, path: /... }`, `tcp: { port: <port name> }` or `exec: [command, args...]`, plus `start` (how long the first start may take, up to 30m, default 60s) and `interval` (default 10s). Hatchyard makes startup, readiness and liveness probes from it, and an upgrade only switches over once the new version is healthy. An `http` check sends the app's own name (`${app.name}`, its Service's name) as the Host header, the same host the first-run setup's requests carry; an app that refuses unknown hosts (Django's `ALLOWED_HOSTS`, for one) must allow `${app.name}` as well as `${app.host}`.

### `hosts`
`{ port: <public port name>, prefix: <label> }` gives a public port the hostname `<prefix>.<stack domain>`. Without one, the first public port gets `<app name>.<domain>`.

Some hosts belong to Hatchyard and no recipe or app may take them: `yard` (the gateway), the platform tools (`gitea`, `jenkins`, `argocd`, `rollouts`, `registry`, `console`), common service names (`www`, `api`, `admin`, `mail`, `auth`, `login`, `sso` and a few more) and anything starting with `hatchyard`. The same goes for recipe names, since an app's name is its default host. At install, Hatchyard also refuses a host another app already serves.

### `sleep`
Optional. How long the app may go without a visit before Hatchyard stops it to free its memory: a time from `5m` to `24h` (such as `30m` or `2h`), or `never`. The next visit starts it again: the visitor sees a short "Starting <app>…" page that opens the app by itself once it is ready, usually within a minute. Nobody has to press anything.

Leave it out and the app sleeps after `30m`, except where Hatchyard keeps it on by itself:

1. an app with no public port (a database, a cache): no visit could ever wake it;
2. `sleep:` in the recipe, when it says something;
3. category `website`, `cms` or `web-app`: websites are always on;
4. an app whose own database or cache (a `requires` it installs for itself, not a shared one) says `never`;
5. otherwise `30m`.

A built-from-source app (a template) never sleeps, and neither does an app another app of the same stack calls inside the server, since that call cannot wake it.

Write `sleep: never` when the app works with nobody on its page: it sends mail or reminders on a schedule, runs jobs or workflows, receives webhooks from other services, checks other sites, collects visits for other sites, or syncs with phones and browser extensions that expect it to answer at once. Say why in a comment on the same line, for example `sleep: never  # sends scheduled newsletters`. `hatchyard recipe check` refuses any other value. Changing `sleep:` is a recipe change, so bump `revision`.

How a visit is counted: Traefik counts every request to the app's addresses, and the gateway reads those counts once a minute. `HEAD` and `OPTIONS` requests do not count, and the server's own health checks never pass Traefik, so neither keeps an app awake. An outside uptime monitor that sends `GET` requests does keep it awake; point it at the app with `HEAD`, or set the app to `never`. A stopped app's data stays on its volumes, and backups, upgrades and removal work as usual: the agent starts a sleeping app before it upgrades it, removes it or dumps its database, and skips the hourly dump of an app nobody used since its last good backup.

### `upgrade`
`strategy: bluegreen | recreate`. The default is `bluegreen` without volumes and `recreate` with one, because two copies writing one volume can corrupt it. Saying `bluegreen` with a volume also needs `sharedVolume: safe`, your promise that the program tolerates two copies on one volume for a few minutes. `auto: none | patch | minor` says which new revisions apply on their own. `notes` (optional, at most 300 characters) says in plain words what to do before upgrading to this revision, such as taking a backup; the console shows an update with notes as "read before you upgrade".

### `update`
Optional: where the update bot watches for upstream releases, so it can open a pull request with the new version and digest. For example `update: { watch: github-releases, repo: louislam/uptime-kuma, tag: '^v?(2\.\d+\.\d+)$' }`; the bot then moves `source.image`. See [Catalog updates](catalog-updates.md) for every field.

### `tools`
`none`, or `openapi: { path: /api/openapi.json, port: http, auth: { header: Authorization, prefix: "Bearer ", from: secret.<name> }, include: [] }` to offer the app's API to AI agents through the Hatchyard gateway. `from` may also be `output.<name>`, a token the app's bootstrap made (below); the gateway keeps it for the app's tools. Recorded now; imported in a later release.

### `bootstrap`: first-run setup
Many apps start with an open setup page: whoever opens it first becomes the admin. Hatchyard never gives such an app a public address before its setup is done. A recipe says how to do that setup, as data:

```yaml
bootstrap:
  port: http                       # a port from run.ports
  generate:                        # values made once and kept
    admin_email: { value: "admin@${app.name}.local" }   # fixed, may use app and config
    admin_password: { length: 24 }                       # random letters and digits, 16 to 128
  steps:                           # at most 10 HTTP requests, in order
    - name: create the admin
      method: POST                 # GET, POST, PUT, PATCH or DELETE
      path: /api/v1/auths/signup
      json: { name: Admin, email: "${boot.admin_email}", password: "${boot.admin_password}" }
      expect: 200                  # a status or a list; 200-299 when left out
      capture: { session: token }  # fields of the JSON answer, by dotted path
    - name: create an API key
      method: POST
      path: /api/v1/auths/api_key
      headers: { Authorization: "Bearer ${boot.session}" }
      capture: { key: api_key }
  on_conflict:                     # runs instead when a step's answer says it was done before
    steps:
      - { method: POST, path: /api/v1/auths/signin, json: { email: "${boot.admin_email}", password: "${boot.admin_password}" }, capture: { session: token } }
      - { method: POST, path: /api/v1/auths/api_key, headers: { Authorization: "Bearer ${boot.session}" }, capture: { key: api_key } }
  outputs:                         # kept sealed in the gateway
    admin_username: ${boot.admin_email}
    admin_password: ${boot.admin_password}
    api_token: ${boot.key}
```

The agent applies the app without its Ingress, waits for health, and sends the steps to a ready pod inside the cluster (over a port-forward stream of the Kubernetes API, or, for a pod in gVisor, which port-forward cannot enter, straight to the pod's address from the server; nothing listens on the box, no pod is started, and headers such as Authorization reach the app as sent). References are replaced in Go, in string values only, so no value changes a request's structure; in a path, values are path-escaped, and query-escaped after the `?`. Steps may use `${boot.<name>}` for a generated value or a capture of an earlier step, and `${config.*}`, `${secret.*}` and `${app.*}`. Only once every output is stored does the app get its Ingress.

Generated values are kept before the first request, so every try uses the same ones. Captures (a session token) are never kept. When a step answers with a status it does not expect, or without the field it captures, the `on_conflict` steps run instead, from the start, with the same generated values: write them so that a retry after any partial success (the admin exists, an old session expired) reaches the same outputs, typically by signing in with the generated password. Every output must be made by both sequences. A captured value is at most 16 KiB; an answer's headers at most 32 KiB in 64 lines, and its body at most 1 MiB.

Outputs with a meaning: `admin_username` with `admin_password` is the admin login, shown once in the console to the person who installed the app and saved in their vault as an `app.login` credential; `api_token` is the token MCP tools use for the app. If a step fails the app stays private, in state `needs-setup`, with the reason; Upgrade tries again.

An app with no way to do its setup over HTTP says `bootstrap: manual`, or, better, a mapping with a check the agent can ask whether the setup is done. The check is a GET whose JSON answer tells:

```yaml
bootstrap:
  manual: true
  port: http
  setup_check:
    path: /api/setup-state
    all:                                       # every condition must hold
      - { field: state, not: [new, database] }
      - { field: admin, equals: "true" }       # or { field: x, not: [a, b] }
```

or, for an app that tells only over socket.io, one question asked there:

```yaml
bootstrap:
  manual: true
  port: http
  setup_check:
    socketio:
      after: info          # wait for this event before asking (optional)
      ask: needSetup       # the event sent; the app answers it
      done: "false"        # the answer, as JSON, that means the setup is done
```

It stays private, in state `needs-setup`. The installer or a team admin chooses Finish setup in the console: the gateway opens the app's own setup page for them alone, for at most 30 minutes, at `https://hatchyard-setup.<domain>/` (the app at the root of its own host, WebSockets included), reaching only the `bootstrap.port` of the app's Service; while the app waits, its NetworkPolicy lets the gateway's pod reach that one port. A stack opens one setup page at a time. Once they made the admin, publish in the console gives it its address and ends the session. Before that the agent asks the app, and refuses unless it says the setup is done.

With `path` and `all`, the agent GETs `path` and every condition must hold: a `not` condition holds when the field's value is none of the list (or the field is missing or null), an `equals` condition only when the field is there with that value. Pick a field that really changes when the admin is made, and list every state the app can be in before: check it against the pinned image, once before and once after making the admin. A field that answers the same both times lets the app be published while anyone who reaches it first can become its admin.

With `socketio`, the agent speaks socket.io over HTTP long-polling (Engine.IO 4) at `path` (default `/socket.io/`): it connects, waits for the event `after` if set, sends `ask` and reads the app's answer. The setup is done only when the answer's first value is exactly `done`; any other answer, no answer, or a page that is not socket.io counts as not done. Uptime Kuma is the example: at 2.5.13 no plain HTTP answer differs before and after its admin exists (its `/api/entry-page` answers `{"type":"entryPage","entryPage":null}` both times), but `needSetup` is answered `true` until then and `false` after. It sends `info` to each new connection just before it listens for `needSetup`, so the check waits for `info`.

A recipe whose app can tell neither way leaves `setup_check` out. Then publish takes the word of the person who did the setup; say so in the recipe, and prefer a check.

An app that ran with an address before automatic setup existed is not set up again: its first upgrade marks it `setup_legacy` and it keeps its address.

Leave `bootstrap` out when the app has no setup page (a database with a generated password, say). Generated values, captures and secrets share one name space, and the names `setup_confirmed` and `setup_legacy` are kept for Hatchyard. Methods are GET, POST, PUT, PATCH and DELETE.

### `login`: how people sign in
Optional. Leave it out and the app keeps one admin login that Hatchyard makes and keeps for the team (`method: shared`). With `method: oidc`, each member of the team gets their own account in the app through "Sign in with Hatchyard", the app's own OpenID Connect sign-in, with rights that follow their role on the app; `method: provisioned` is for apps whose accounts are made through their API.

```yaml
login:
  method: oidc                              # shared (the default) | oidc | provisioned
  scopes: [openid, email, profile, hatchyard:app]
  redirect_paths: [/oauth/oidc/callback]    # the app's own sign-in callback
  role_claim: groups                        # groups | hatchyard_app_role | immich_role
  start_path: /oauth/oidc/login             # where Open sends people while sign-in is on
  env:                                      # added only while personal sign-in is on
    OAUTH_CLIENT_ID: ${login.client_id}
    OAUTH_CLIENT_SECRET: ${login.client_secret}
    OPENID_PROVIDER_URL: ${login.discovery_url}
    OPENID_REDIRECT_URI: ${app.url}/oauth/oidc/callback
  disable:                                  # how the gateway switches a person off
    port: http
    sign_in: { path: /api/v1/auths/signin, user_field: email, pw_field: password, answer_field: token }
    find: { path: /api/v1/users/, query: query, list: users, id: id, email: email }
    calls:
      - { method: POST, path: "/api/v1/users/{id}/update", json: { role: pending } }
      - { method: POST, path: "/api/v1/users/{id}/sessions/revoke" }
```

- `scopes` are what the app asks for: `openid`, `email`, `profile` and `hatchyard:app`, nothing else. When you list them, include `openid`.
- `redirect_paths` are required for `oidc`: one to four paths of the app's own callback, each starting with `/`, at most 200 characters, with no spaces, `..`, `/./`, `?`, `#`, `%` or `\`, and not ending in `/.`. Hatchyard registers each path on each of the app's addresses, and the app may send people back only there. Check the path in the pinned version's source, not its docs.
- `role_claim` is the claim the app reads the person's role from. With `hatchyard:app`, the ID token and userinfo carry `groups` (a one-item list) and `hatchyard_app_role`, both `admin`, `developer` or `reader` (a team's contributors are readers), and `immich_role`, `admin` for an admin and `user` for everyone else.
- `env` is what the app gets while a team admin has personal sign-in on, over `run.env` (a name in both takes the `env` value then). Values may use `${login.client_id}`, `${login.client_secret}`, `${login.issuer}`, `${login.discovery_url}` (the issuer's `/.well-known/openid-configuration`), `${config.*}` and `${app.*}`; `${login.*}` works nowhere else. Every value goes to the app's Secret, never the pod spec. Turning sign-in on or off deploys the app again; it never happens by itself.
- `start_path` is the app's own "sign in with Hatchyard" address, on its first host.
- `disable` says how a person is switched off in the app when they leave the team or come off the app's list. The gateway signs in with the admin login the bootstrap kept (so the bootstrap must output `admin_username` and `admin_password`), finds the account whose email is exactly the person's, then makes each call with `{id}` set to its id. Nothing is ever deleted. No account means nothing to do. A failed switch-off is tried again with a growing wait, for up to 7 days.
- `env`, `start_path` and `disable` are only for `method: oidc`.

Email addresses are never marked verified, so set the app never to link an existing account by email.

### `listing`: the marketplace page
Optional, but every recipe Hatchyard ships and offers has one. It is what people read before they trust your recipe with their server.

`listed: false` (a top-level field; the default is `true`) keeps a recipe out of every list people and AIs browse: the marketplace, its search, the recipe list the MCP tools give, and templates (a template that uses it is refused). Its marketplace page and import answer 404. It still installs by its exact name through the gateway API. An unlisted recipe needs no `listing`. Hatchyard's own `canary` recipe, the console's hourly test page, is one.

```yaml
listing:
  icon: icon.svg                       # SVG, in the recipe's folder
  screenshots: [dashboard.png, monitor.png]   # PNG or WebP, in the folder, at most 4
  publisher: { name: Your Name, url: "https://github.com/you/recipes" }   # who maintains the recipe
  verified: false                      # see below
  source_url: https://github.com/louislam/uptime-kuma
  docs_url: https://github.com/louislam/uptime-kuma/wiki
  license: MIT                         # optional: overrides the top-level license on the page
  icon_credit: { name: "Logo: the X project, CC BY-SA 3.0", url: "https://x.example" }   # when the icon's licence asks for attribution
  # scan: filled in by CI, never by hand
  # scan: { scanner: trivy, date: 2026-12-04, digest: "sha256:<the pinned digest>", critical: 0, high: 0, medium: 3, low: 9 }
```

| Field | Rules |
|---|---|
| `icon` | A plain file name in the recipe's folder, ending in `.svg`, at most 64 KiB. It must pass the icon check: one `<svg>` root in the SVG namespace; only shapes, groups, gradients, clips, masks, text and simple filters; no `<script>`, `<style>`, `<foreignObject>`, `<image>`, `<a>` or animation; no `on*` handlers; `href` and `url()` only to `#ids` in the same file; no DOCTYPE or entities; no editor metadata (Inkscape, Sketch, RDF). Strip editor metadata before you commit. |
| `screenshots` | Up to 4 plain file names in the folder, `.png` or `.webp`, each at most 1 MiB and 4096 px on a side. Take them of the recipe's own pinned image, at 1280x800. |
| `publisher` | Required in a listing. `name` is who maintains the recipe (not the upstream project); `url` is https. |
| `verified` | Shows the Verified badge, but only for recipes shipped inside Hatchyard (and later the signed index): a recipe loaded from anywhere else never gets the badge from its own say-so. A recipe that runs as root or builds from source cannot be verified, and a verified recipe needs a `headline` and `use_when`; `hatchyard recipe check` refuses it otherwise. |
| `source_url`, `docs_url` | https. |
| `scan` | The last image scan, written by CI: `scanner` (`trivy`), `date` (YYYY-MM-DD), `digest` (must be the recipe's pinned digest), and counts by severity. Without it the page says **Not scanned yet**. |

The console serves the icon and screenshots itself from the binary, at `/marketplace/assets/<recipe>/<file>` (its Content-Security-Policy is `default-src 'self'`, so a listing never loads anything from another site). Only the files the listing names are served. Record where each file came from and its licence in an `ASSETS.md` next to them; use a project's official logo only when its licence or trademark policy allows it, and a plain glyph otherwise.

The same `listing:` block is used by building blocks (`bundles/<name>/hatchyard.yaml`: icon, publisher and links; no screenshots or scans) and by stack templates.

From the rest of the recipe, the app's page works out **What it can access**: the credential types it needs, whether it is public and at which host, its network reach, its sizes, what it installs with it, the data it keeps and the AI tools it offers. Its **Security** box shows the pinned image and digest, the scan, the user it runs as and whether its filesystem is read-only. You don't write any of that: it comes from the fields above, so it can't drift from what actually runs.

## References: `${...}`

Values can use only these:

| Reference | Value |
|---|---|
| `${config.<name>}` | A config value. |
| `${secret.<name>}` | A generated secret. |
| `${cred.<as>.<field>}` | A field of a bound credential. |
| `${dep.<as>.<export>}` | An export of a required recipe. |
| `${size.cpu}`, `${size.memory}`, `${size.storage}` | From the chosen size. |
| `${app.name}`, `${app.namespace}`, `${app.host}`, `${app.url}` | The app; `host` and `url` need a public port. |
| `${boot.<name>}` | A bootstrap value; only inside `bootstrap`. |

Write `$${` for a literal `${`. Anything else is an error. There are no functions, conditions or loops; if you need one, ask for a format change. References are replaced as plain text and the result always fills one whole field, so a value can never inject YAML, keys or other objects. A value that reads a secret or credential is stored in the app's Secret, never in a ConfigMap or the pod spec.

## What Hatchyard does for you

Every app gets, without you asking: its own namespace enforcing pod security baseline (and warning at restricted); seccomp `RuntimeDefault`; every capability dropped; no privilege escalation; no service account token; CPU, memory and scratch-disk requests and limits from the size; a NetworkPolicy that lets in only Traefik (to public ports) and pods in the same namespace, and lets out DNS and the internet but not the cluster, private networks, the node's own addresses or the metadata address; a quota for the namespace; TLS certificates from Let's Encrypt; a keyed config hash on the pods, so a changed setting or credential restarts them. A root recipe's objects carry the label `hatchyard.dev/runs-as-root: "true"`.

So the format has no field for privileged mode, host paths, host networking, capabilities, security contexts, namespaces, storage classes, node selectors, Kubernetes kinds or Helm. Writing one gets a plain refusal, as does any `x-` field.

## Checklist before you open a pull request

- [ ] `hatchyard recipe check <dir>` passes.
- [ ] The image is pinned by digest, and the tag next to it matches `version`.
- [ ] `run.user` is the image's own non-root user if it has one. Use `0` only when the upstream image can't run without root, and say why in a comment.
- [ ] `readOnlyRoot: true` if the program allows it, with its write paths in `tmp` or `volumes`.
- [ ] No secret, key or password anywhere in the file: generated values go in `secrets`, the user's keys in `needs`.
- [ ] `small` really runs the program; `medium` and `large` are worth their cost.
- [ ] `health` checks something that fails when the program is broken, and `start` covers a cold first start (migrations, model downloads).
- [ ] You ran it: `hatchyard recipe render` looks right, and the app comes up on a test stack.
- [ ] `listing` has an icon that passes `recipe check`, a publisher, links, and an `ASSETS.md` with each file's source and licence.
- [ ] `headline`, `use_when`, `category` and `tags` help someone who does not know the project; no other company's brand name appears in any shown text.
- [ ] `update:` is filled in, so the update bot can watch for new releases ([Catalog updates](catalog-updates.md)).
- [ ] `README.md` says what the app is, what the user must do after install (first admin account, for example) and anything surprising.

## How recipes are reviewed

Recipes are untrusted input that runs on other people's servers, so every pull request to the recipe registry gets:

1. **Automatic checks** in CI: the validator (the same rules as `recipe check`), an image scan, and a smoke test that installs the recipe on a throwaway k3s stack and waits for it to be healthy.
2. **A human read** of the one file: does the image come from the project's official publisher; does the recipe ask for only the credentials it needs; do the sizes and health check make sense; is running as root justified.
3. **Signing** on merge: the registry index is signed, and every Hatchyard console checks the signature before showing a recipe.

Recipes that run the project's own image, pinned by digest, as a non-root user can earn the **verified** badge (`listing.verified`); the badge shows only for recipes shipped inside Hatchyard or, later, the signed index. Updates go through the same review; bump `revision` for changes at the same upstream version.
