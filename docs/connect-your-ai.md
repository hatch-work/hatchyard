# Connect your AI to Hatchyard

Hatchyard gives your AI one address and one key. Behind them sit every tool you
installed: Gitea, Jenkins, ArgoCD and the rest. The AI sees only the tools its
key allows, and every call it makes is written to the log.

## 1. Make a key for the AI

On the machine that runs Hatchyard:

```sh
hatchyard keys create --name claude --grant gitea:read,write --grant argocd:deploy
```

The key is printed once. Copy it somewhere safe; Hatchyard keeps only a hash of it.

Grants are `<building block>:<scope>`, such as `gitea:read`. Each building
block's page lists its scopes; most define `read` and `write`. A key with no grant for a tool cannot see that
tool, let alone call it.

To give it Gitea only:

```sh
hatchyard keys create --name claude --grant gitea:read,write
```

For Gitea, the scopes mean:

| Scope | What it lets an AI do |
|---|---|
| read | find and read repositories, branches, files, pull requests and issues |
| write | create repositories, files and branches, open and merge pull requests, open and comment on issues |
| admin | create organisations and users, and delete repositories |

Give `admin` only to a key you trust to delete repositories.

If Claude Code runs on the same machine, add `--claude-code` to the command.
Hatchyard hands the key straight to Claude Code, and the key is never shown.
In that case you can skip step 2 for Claude Code.

## 2. Add the gateway to your AI

Your gateway's address is `https://yard.<your domain>/mcp` (the installer prints it).

**Claude Code**

```sh
claude mcp add --transport http hatchyard https://yard.example.com/mcp --header "Authorization: Bearer hy_..."
```

**Claude (claude.ai, Desktop, Mobile)**: Settings, Connectors, Add custom connector.
Name it Hatchyard, paste the address, and under advanced settings put the key
in an `Authorization` header as `Bearer hy_...`.

**Any other MCP client**: it is a Streamable HTTP MCP server. Address as above,
bearer token in the `Authorization` header.

## Connect with sign-in

Your AI can sign in with your Hatchyard account instead of holding a key.
This is always on for a server the console runs (one you ordered there). For
a server your team added to the console by hand, with its gateway address and
operator key, a team admin turns it on first:

1. Open the workspace in the console, then **Workspace settings**.
2. Under **Sign-in for AI apps**, choose **Turn on**. The console tells the
   gateway at once, with the operator key it keeps, to accept sign-in tokens
   from this console for this workspace only, and says whether it worked.

The gateway address must start with `https://`: a token names the one server
it is for, and it must travel encrypted. A server reached only by its IP
address over http cannot have sign-in; give it a domain with
`sudo hatchyard move --domain` first. A gateway too old for sign-in says so,
with the release it runs; upgrade it with **Upgrade server** on the same page
(or, for a release older than v0.3.14, with `sudo hatchyard upgrade` on the
server). When the console cannot reach the gateway at its saved address, it
says that instead: if the server moved to a new domain, a site admin saves the
new address under **Moved to a new address** first. **Turn off** clears the setting on the gateway and
disconnects every app signed in this way; API keys keep working.

Then give your AI the address alone, with no header:

**Claude (claude.ai, Desktop, Mobile)**: Settings, Connectors, Add custom
connector. Name it Hatchyard and paste `https://yard.example.com/mcp`. Leave
the advanced settings empty.

**Claude Code**

```sh
claude mcp add --transport http hatchyard https://yard.example.com/mcp
```

Then run `/mcp` in Claude Code and pick Hatchyard to sign in.

The first time, the AI opens a Hatchyard page in your browser. Sign in, check
the app's name, the address it sends you back to, the workspace and the
server, and the tools it may use, then choose Allow. The app registered
itself, so its name is its own claim: allow it only when you just asked to
connect it.

What it may use depends on your role in the team:

| Role | What the AI gets |
|---|---|
| Admin | every scope of every building block |
| Developer | every scope except `admin` ones |
| Contributor | only `read`, and `propose` where a building block has it; never `templates:deploy` or `apps:admin` |

A pull request a contributor's AI opens in Gitea shows in the team's Needs
you queue for the admins to review, until it is merged or closed in Gitea.

The AI gets an access token that lasts 10 minutes, and renews it on its own
for up to 90 days, or until it goes 30 days unused. The token works on that one server only. To cut it off,
open the workspace's **Connect your AI** page and choose **Disconnect**: it
cannot renew from then on, and its last token stops within 10 minutes.
Leaving the team, or a change of your role, ends it the same way.

A gateway you run yourself and never added to the console has no sign-in:
use a key as in steps 1 and 2.

## 3. Try it

Ask your AI to list its Hatchyard tools, then to do something small: "Create a
repository called hello in Gitea." Then look at the log on the box:

```sh
hatchyard logs --client claude --since 1h
```

Every call is there: when, which tool, whether it was allowed, how long it took.

## What your AI can do

What it can use depends on the key's grants. Ask it to call `hatchyard.installed`
to see the building blocks on this gateway and the tools its own key can call.

When the AI connects, the gateway tells it where things live, as far as its
key's grants show them:

- Code lives in the Gitea organization `yard`.
- Each install deploys through its own ArgoCD project, named
  `app-<install name>`. ArgoCD application names follow the repository:
  `yard-<repo>`, or `yard-<repo>-<component>` when one repository builds more
  than one part.
- ArgoCD answers "permission denied" for an application that does not exist,
  so the AI should find the exact name with `argocd.app_list` first.
- Apps get addresses under your domain.

`hatchyard.where` returns the same facts, with the project of each install
on the server, so the AI never has to guess them:

```json
{
  "gitea_orgs": ["yard"],
  "argocd_project": "app-<install name>",
  "argocd_projects": ["app-blog", "app-shop"],
  "argocd_app_names": "yard-<repo>, or yard-<repo>-<component> when one repository builds more than one part",
  "apps_domain": "example.com",
  "notes": ["Code lives in the Gitea organization yard. ..."]
}
```

Any key with a grant may call it, and it shows only what that key's grants
already show: the organization to a key with a Gitea grant, the projects and
application names to a key with an ArgoCD grant, and the domain to a key with
an ArgoCD, apps or templates grant. A server without a domain shows none.

- **Gitea, read:** find repositories and branches; list a repository's root, read a
  file as raw text, or walk the whole tree; read commits and a branch's head
  commit; see forks; read pull requests, their changed files and reviews; read
  issues; read the combined CI status of a commit.
- **Gitea, write:** create repositories, files and branches; commit many files in
  one commit, including deletions; delete a file; fork a repository; open, edit
  and merge pull requests; comment on or request changes in a pull request (an AI
  cannot approve one; a person does that); create issues and comments.
- **Builds (Jenkins):** list jobs and runs, read a run and its console log,
  start a build for a commit (it returns a `queue_id`), and wait for that build
  with `build_wait`, which returns the result, the build number and the last 50
  log lines. It waits 50 seconds by default (at most 300); if it says the state is
  `running`, the AI calls it again with the same id.
- **Deploys (ArgoCD):** list and read applications, create them (in a project that allows their namespace) and sync them, and
  `deploy_and_wait`, which syncs an application that exists and waits (50 seconds by default, at most 600; call it
  again if it says `in progress`) until the app is healthy and returns its
  public URLs. Deploys are blue/green: the new version starts beside the old
  one and takes traffic only once it is ready, and the old one stays 30 seconds.
  `app_promote` switches now, `app_abort` stops a rollout in progress.
  `app_history` lists past deployments; `app_rollback` redeploys one and
  turns auto-sync off, because ArgoCD refuses a rollback while it is on;
  `app_autosync` turns it back on.
- **Cluster:** list namespaces and workloads, read a pod's log, restart a
  deployment, and `kube.ingress_hosts` for the public URLs in a namespace.
- **Apps** (`apps:read`, `apps:deploy`, `apps:admin`): `apps.list` and
  `apps.get` show the apps and their state. With `apps:deploy` the AI may also
  `apps.install` an app, and `apps.restart`, `apps.stop` and `apps.start` one by
  its name (`{"name": "crm"}`): a restart replaces its pods and it keeps running;
  a stopped app uses no CPU or memory and stays stopped until it is started; a
  stop is refused while other running apps use the app, and names them. An app
  that waits for its setup may be stopped too; its start brings it back to its
  setup. A recipe's secret settings (such as an admin password) go in the
  `secrets` of `apps.install`, or one at a time with `apps.set_secret`
  (`{"app": "news", "name": "admin_password", "value": "..."}`): they are
  stored sealed, never shown again and never written to the audit log, and an
  installed app is deployed again to take the new value. `apps.list` leaves
  out an app removed with its data, and shows the day a kept app's data is
  deleted. `apps:admin` adds `apps.remove`. The AI never sees a credential's
  value, and never binds one from the team's vault: a person does that in the
  console.
- **When an app's address was not answering** (`apps.incidents`, any key
  with `apps:read`): Hatchyard checks the public address of each running app
  every minute, the way a visitor reaches it. Three failed checks in a row
  open an incident; two good ones end it. `{"app": "crm"}` lists one app's
  incidents and `{}` every app's, newest first; `"open_only": true` keeps
  only the ones still open (the address is not answering now). Each says
  when it started and, once it is over, when it ended (`ended_at`), why
  (`cause`: `not_found`, `server_error`, `client_error`, `timeout`, `tls`,
  `dns`, `refused`, or `no_deploy` when nothing is deployed for the app), a
  sentence saying what was seen (`detail`), the last HTTP status and how many
  checks failed. `apps.list` and `apps.get` carry the app's current
  `health`, the same object the console reads: `state` is `up`,
  `not_answering` or `unknown`, with `checked_at`, `status`, `ms`, `since`,
  `cause` when not answering, and `unknown_until` while a new or changed app
  settles:

  ```json
  {"incidents": [{"id": 7, "app": {"name": "crm", "url": "https://crm.example.com"},
    "started_at": "2026-12-13T09:02:00Z", "ended_at": "2026-12-13T09:09:00Z",
    "cause": "not_found", "detail": "The address answered 404: the app is not serving it.",
    "last_status": 404, "checks_failed": 7}]}
  ```

  A private app's sign-in page counts as answering. Apps that sleep, are
  stopped or are being set up are not checked, and a check never wakes an
  app. The checks are `HEAD` requests and never count in an app's traffic.
  For five minutes after an app changes, no incident opens. The checks
  only look: they never restart or change an app. Ended incidents are kept
  90 days.
- **Who can reach an app** (`apps.allow_from`): with only a name
  (`{"name": "crm"}`) it says whether anyone can reach the app or only some
  networks, and lists them; any key with `apps:read` may ask. To change it,
  the key must be a team admin's (`apps:admin`): `{"name": "crm", "mode":
  "networks", "allow_from": [{"cidr": "203.0.113.0/24", "label": "Head
  office"}]}` limits the app to those networks, and `{"name": "crm", "mode":
  "anyone"}` opens it again. A single address may be written without a range
  (`198.51.100.7`). A list replaces the one before; `"mode": "networks"`
  without `allow_from` keeps it, and only an empty list clears it. Up to 50
  networks; ranges wider than `/8` (IPv4) or `/16` (IPv6) are refused (choose
  `anyone` instead). "Only these networks" with an empty list means nobody
  can reach the app until a network is added. Every change is in the app's
  history with the list before and after, and the app is deployed again to
  apply it (about a minute). A stopped app must be started first, and a
  server without a domain cannot limit it. A visitor from another network gets a
  `403 Forbidden`, and a sleeping app is not woken for them.
  `{"name": "crm", "mode": "private_network"}` lets people reach the app only
  through the team's private network (its office connectors and VPN
  devices). It is refused until the network is on with at least one
  connector or VPN device, since nobody could reach the app otherwise.
- **Who can open an app** (`apps.access`): with only a name (`{"name":
  "wiki"}`) it says whether anyone with the address can open the app or only
  the team, and which people; any key with `apps:read` may ask. To change it,
  the key must be a team admin's (`apps:admin`): `{"name": "wiki", "access":
  "members"}` asks everyone on the team to sign in with their Hatchyard
  account first, `{"name": "wiki", "member_scope": "listed", "members":
  ["pat@example.com"]}` lets only those people in (team admins always can),
  `{"name": "wiki", "members_add": ["sam@example.com"]}` and
  `{"name": "wiki", "members_remove": ["pat@example.com"]}` change that list
  without replacing it, `{"name": "wiki", "member_scope": "team"}` lets the
  whole team in again, and `{"name": "wiki", "access": "anyone"}` opens it to
  everyone. With `listed` and nobody on the list, only team admins can open
  it. People are named by the email of their account; someone who is not on
  the team is refused. Up to 200 people. Changing who on the team may
  open it applies at once; changing between anyone and the team deploys the
  app again (about a minute). It needs sign-in for the server to be on (the
  console turns it on), a domain, and a started app. Some apps keep a few
  addresses open for things that cannot sign in, such as a status page's
  badges or a form's webhooks.
- **Scans:** read the newest scan of a repository and its findings.
- **Private network** (`network:read`, `network:admin`): `network.status`
  shows whether the team's private network is on, its connectors (connected
  or not, when last seen, their address in the office), the office systems
  apps may reach through them, and the people's VPN devices. It never shows a
  key or a join code. With `network:admin`, which only team admins get,
  `network.remove_connector` (`{"connector": "Head office"}`) cuts that
  office off at once, and `network.name_office_system` (`{"connector": "Head
  office", "target": "10.0.0.5:1433", "name": "Orders database"}`) names an
  office system. Adding a connector, getting a VPN setup and turning the
  network on or off are done by a person in the console, on the Private
  network page: each makes a join code or a key, and those never go through an
  AI chat. `network.add_connector` only says so.
- **Environment** (`env:read`, `env:write`): the variables a website's
  built app reads when it runs. `env.list` (`{"app": "acme"}`) shows their
  names, plain values and which are secret (a secret's value is never
  shown), and `env.versions` the history of saves. With `env:write`,
  `env.set` (`{"app": "acme", "base_version": 3, "set": {"SITE_TITLE":
  {"value": "Acme"}}, "remove": []}`) saves a new version and `env.use`
  saves an earlier one again. A save is on the server at once; the running
  app takes it at its next restart (`apps.restart`), which is never done
  for you, and a save never changes the site's files. A site installed
  before Environment existed may not load the variables yet: the console
  says so, and offers to add the line to its deploy file. This changes
  the app's deploy file; the app restarts once when the change is
  deployed. Unless a team admin allows it in the console, a secret's value
  can't be sent from an AI chat: add the name alone, and paste the value in
  the console under Environment. Contributors have `env:read` only.
- **Gateway:** `hatchyard.installed` lists the installed building blocks and your tools;
  `hatchyard.where` says where things live (see above).
- **Sites** (`sites:publish`): `sites.publish` commits a change to a website,
  builds it and waits until it runs, in one call (see
  [Publishing a website](#publishing-a-website)). `sites.upload`
  (`{"app": "acme", "files": [...]}`, optional `message`) replaces all of a
  website's files with a new upload in one commit (see
  [Uploading a website's files](#uploading-a-websites-files)).
- **Templates** (`templates:read`, `templates:deploy`): `templates.find` helps the
  AI pick a stack template: describe the project ("plain portfolio site") and it
  returns the templates that fit, best first, with when to use each and which of
  their platform tools are installed. Each result also says what it is and what
  it asks for, so a client can draw a gallery and an install form without
  guessing:
  - `kind`: `"template"` (a project with starter code, a build and a deploy,
    installed with `templates.install`) or `"app-stack"` (a few ready-made apps,
    each installed as an app of its own with `apps.install`);
  - `installable`: whether `templates.install` takes it. It is `false` for an
    app stack, and for a template that needs a credential from the team's vault
    (a person installs that one from the console). A building block that is not
    installed yet does not count here: compare `needs_platform` and `installed`;
  - `inputs`: the template's inputs in order, each with `name`, `label` (the
    name in plain words, such as `Site title`), `required` (it has no default,
    so `templates.install` needs it), `secret` (write-only) and `default` (left
    out when there is none, and always for a secret input). An app stack has
    none: `[]`.

  For example:
  `{"name": "web-app-postgres", ..., "kind": "template", "installable": true, "inputs": [{"name": "site_title", "label": "Site title", "required": false, "secret": false, "default": "Guest book"}]}`.
  With `templates:deploy` the AI may also
  `templates.install` one (`{"template": "website", "name": "acme", "inputs": {}}`),
  with the same steps the console runs: the install's own space on the server,
  its ArgoCD applications, and its Git repository with the starter code, whose
  push builds, scans and releases it. The gateway runs those steps itself, as
  the AI's key, so the key needs no Gitea or ArgoCD grants for them; `apps.get`
  shows how far it got. Inputs are write-only. For a site the team already
  has in a public Git repository, the website template takes the inputs
  `source_repo` (its https address, such as `https://github.com/example/site`)
  and, optionally, `source_ref` (the branch; default the repository's default
  branch): the repository is copied into Gitea instead of the starter, and gets
  only the build and deploy files it lacks (see
  [templates/website/README.md](../templates/website/README.md)). Public
  repositories only for now; an address with a user name, password or token,
  or one that is not https to a public host, is refused. For a site the team
  has as files but not in Git, the website template takes `files` instead (a
  top-level argument, not an input; not with `source_repo`): the upload is the
  first commit of the new repository (see
  [Uploading a website's files](#uploading-a-websites-files)). A template that needs a
  credential from the team's vault, or a building block that is not installed,
  is refused with what a person must do first; an app stack is installed app by
  app with `apps.install`. Calling `templates.install` again for an install that
  stopped on a failed step tries again from that step. `apps.remove`
  (`apps:admin`) removes an install an AI made: the ArgoCD applications it made
  go first (no other), then its space. With `purge` its data is deleted at
  once; without, its data is kept until it is removed again with `purge`.
  Nothing deletes kept data on its own, and its built images stay with it;
  with `purge` they are deleted from the registry too. Its repository stays. An install made in the console is removed in
  the console.

After `hatchyard upgrade` of a building block, its new tools appear without a new key.
The cluster tools for URLs need the gateway's cluster role to be re-applied (run
`hatchyard up` again) so it may read Ingresses.

## Publishing a website

`sites.publish` changes a website and puts the new version live in one call.
It works for an install of the website template, and for any template whose
parts are built from one repository. Without it the AI commits with
`gitea.repo_change_files`, finds the build with `builds.list`, waits with
`builds.wait` and checks ArgoCD; `sites.publish` does all four:

1. It finds the install by name, with its repository and main branch. The AI
   gets the name from `apps.list` or `hatchyard.where`.
2. It commits every change as one commit on the main branch. The commit's
   author is the AI's key, or the member a signed-in AI acts for.
3. It finds the build the push started, or starts one if none shows within a
   few seconds.
4. It waits, up to about four minutes, for the build and scan to pass and for
   ArgoCD to run the new commit, Healthy and Synced.

```json
{
  "name": "acme",
  "files": {
    "index.html": "<h1>Acme Bakery</h1>",
    "img/logo.png": {"base64": "iVBORw0KGgo..."}
  },
  "delete": ["old.html"],
  "message": "New headline and logo"
}
```

Text files are plain strings; an image or other binary file is
`{"base64": "..."}`. `delete` and `message` may be left out; without a message
the commit names the files it changes. One call takes at most 100 files and
512 KiB. Paths are relative to the repository: no leading `/`, no `..`, and
nothing under `.git`.

The answer says whether the change is live:

```json
{
  "app": "acme",
  "repo": "yard/site",
  "branch": "main",
  "commit": "<40 hex characters>",
  "build": {"id": 41, "state": "succeeded"},
  "deploy": {"state": "running", "applications": ["yard-site"]},
  "urls": ["https://www.example.com"],
  "done": true,
  "message": "Published: commit 1a2b3c4d is built, scanned and running at https://www.example.com."
}
```

- If it is not done in four minutes, `done` is `false` and the answer has the
  commit and the build's id: the AI follows with `builds.wait` and `apps.get`.
- If the build fails, `build.state` is `failed` and `build.log_tail` holds the
  end of its log, with tokens taken out as in `builds.log`. The site keeps
  running the version before; the AI fixes the files and calls `sites.publish`
  again.

Hatchyard owns the site's public addresses. A file in `deploy/` that holds an
Ingress is refused before anything is committed, and so is any kind ArgoCD
would not deploy for the install (`deploy/` takes Deployments, Rollouts,
Services, ConfigMaps, volume claims and its `kustomization.yaml`). To add a
domain, use the Domains page of the console.

The key needs `sites:publish`, and also `gitea:write` and `builds:build`,
because the tool changes code and starts builds. A team admin's and a
developer's sign-in get all three; a contributor's never gets
`sites:publish`. Each publish is in the call log as the key's, with the
commit and every Gitea, builds and ArgoCD call it made.

## Uploading a website's files

For someone without Git, a website can come from its files. Each file is
`{"path": "img/logo.png", "content": "...", "encoding": "base64"}`: text as it
is (`encoding` `utf-8`, the default), anything else in base64.

- `templates.install` with `files` installs the website template from them.
  The upload is the first commit of the new repository, `yard/site`, with the
  message "Uploaded by" and the key's name (or the member a signed-in AI acts
  for); the history starts there. The build and deploy files the upload lacks
  are added in one commit on top: a `Dockerfile` of the upload's own wins.
  Then it is built, scanned and released like a new site.
- `sites.upload` replaces the files of a website that runs: one commit on
  `main`, in which files the upload does not hold are deleted, except
  Hatchyard's `deploy/` and `.hatchyard/`. When the upload has no
  `Dockerfile` (in any case), the template's `Dockerfile`, `.dockerignore`
  and `site-build.sh` are put back, in place of any earlier custom one. It needs
  the same grants as `sites.publish`, and like `sites.publish` it is refused
  while the site is still being set up. The push builds and deploys it;
  check the build as below.
- `templates.install` with `files` (or with `source_repo`) needs only
  `templates:deploy`, like any other install.

Both answer with `repo`, `commit`, `files` (how many were committed),
`skipped` (each `{path, reason}`) and, for a `.env` file, `env_keys`: the
names of its settings, never their values. `sites.upload` also answers
`build`, the build of the upload's commit (below).

What the website template does with the files:

- A `package.json` with a `build` script makes it an npm project: the build
  installs its packages (`npm ci` with a `package-lock.json`, else
  `npm install`), runs `npm run build`, and serves only the first of `dist`,
  `build`, `out` and `public` the build made. When it made none of them, the
  build fails and says so.
- Anything else is served as it is, without the files that are not for the
  web: `package.json` and the lock files, `node_modules`, `.env` files,
  source maps (`*.map`), the build and deploy files, and server code
  (`server.js`, `*.py`, `*.go`, `go.mod` and the like).
- An upload, or a repository given as `source_repo`, that looks like a
  server app is refused, because its code would be served for anyone to
  download: one without `index.html` (at the top, or in `dist`, `build`,
  `out` or `public`) that has a `package.json` with a `start` script and no
  `build` script, a `server.js`, `app.js` or `main.js` next to a
  `package.json` that needs express, fastify, koa or hapi, an `app.py`,
  `main.py` or `requirements.txt`, or a `go.mod`. Without a `Dockerfile`
  the refusal is the same for every template: "This is an app that runs on
  a server. Add a Dockerfile that starts it, or ask Hatch to write one."
  With one, the website refuses it and points to the `app` template, which
  builds that Dockerfile and runs the server (below). A website with its
  own `Dockerfile` (an `index.html` among its files) is built as that file
  says.

## Apps from your own Dockerfile

An app that runs on a server (a Node, Python or Go server, or anything
else) is installed with the `app` template, or with `app-postgres` when it
keeps its data in a database. Both build the `Dockerfile` at the top of the
team's code, as it is, and run it as one service at
`https://<install name>.<your domain>`, with a build and scan on every push
and blue/green releases. Hatchyard never looks at the code's language and
adds no build files; there is no starter.

Your Dockerfile must start your server. Your server must listen on the port
in the PORT environment variable (8080 unless you EXPOSE another or set
port). Don't put a database inside it; pick the database option, which is
kept and backed up: `app-postgres` adds PostgreSQL from Hatchyard's own building
block, never reachable from the internet, and gives the app its address as
`DATABASE_URL`. A database inside the app's container loses its data on
every release, has no backups, and cannot be seen. One Dockerfile is one
service; anything else it needs comes from Hatchyard's building blocks,
connected through settings the console shows.

- **The code.** `templates.install` with `files`, `upload_id` or
  `source_repo`, as for a website:
  `{"template": "app", "name": "acme", "files": [...]}`. With none of them
  it is refused: "The app template builds your own code: send its files, or
  give source_repo, the https address of its public Git repository." Code
  without a Dockerfile is refused too.
- **The port.** The input `port`, which wins: `"inputs": {"port": "3000"}`;
  else the first TCP port the Dockerfile EXPOSEs (`EXPOSE 3000`; UDP ports
  are skipped; in a multi-stage Dockerfile, the last stage's); else 8080.
  Hatchyard sets the environment variable `PORT` to that port, so a server
  that listens on `process.env.PORT` (or its language's equivalent) just
  works, with or without EXPOSE. It must be from 1024 to 65535, since the
  app never runs as root. A port written with a variable (`EXPOSE $PORT`,
  set by `ARG` or `ENV`) is not known before the build, so it is refused
  unless `port` is given. A repository given as `source_repo` is copied
  after the install starts, so its EXPOSE cannot be read: with it `port` is
  needed. Hatchyard checks that the port takes a connection before a new
  release gets visitors.
- **Never root.** The app's pod runs as user 10001 with no extra
  privileges (`runAsUser`, `runAsNonRoot`), whatever the Dockerfile's
  `USER`, and the install's namespace enforces Kubernetes' restricted pod
  security, so no pod there runs as root, including one from the team's
  own `deploy/` files: a `deploy/` file whose pod lacks a setting is
  refused before anything is committed, naming the setting. A Dockerfile
  that switches to `USER root` (or `USER 0`) is refused as advice, before
  the build. It writes under `/tmp`, or in folders its Dockerfile gives to
  that user.
- **The name.** The file is `Dockerfile`, with a capital D, at the top of
  the code. A `dockerfile` in another case is refused, for every template
  that takes code: "Rename dockerfile to Dockerfile, with a capital D."
- **Settings.** The app reads its settings from its environment. The
  team's own variables go on the app's Environment page in the console or
  through `env.set`; a restart loads them. Hatchyard sets `PORT` and
  `PUBLIC_URL`, and `app-postgres` `DATABASE_URL`, which no variable of the
  team's may take: setting one is refused with "PORT is set by Hatchyard
  for this app, so it can't be set here."
- **A new version.** `sites.upload` replaces the files: the upload must
  hold the Dockerfile, and the server keeps listening on `PORT`, which an
  upload does not change. A push
  to the repository builds it the same way.

`templates.find` lists both with `kind` `"template"`, `installable` `true`,
`own_repo` `true` and their one input:
`{"name": "app", "title": "App from your Dockerfile", ..., "kind": "template", "installable": true, "inputs": [{"name": "port", "label": "Port", "required": false, "secret": false, "default": ""}]}`.

### Checking the build after an upload

A push, an upload or a `sites.publish` builds the site again. A build that
fails changes nothing: the site keeps running the version before. To find
out what became of an upload:

1. Read `build` in `sites.upload`'s answer. It is the build of the upload's
   commit when it started within a few seconds, with `state` `queued`,
   `running`, `succeeded`, `failed` or `cancelled`, or `waiting` when it has
   not started yet. `next` says what to do.
2. Call `apps.get` with the site's name until `build.commit` is the upload's
   commit and `build.state` is `succeeded` or `failed`. A failed build has
   the last 30 lines of its log in `build.log_tail`, with tokens taken out.
   `apps.get` needs only `apps:read`.
3. With `builds:build`, `builds.wait` with `build.id` waits for it instead
   (a negative id is a Jenkins build: Jenkins builds the pushes on most
   servers). With `builds:read`, `builds.log` with the same id gives the
   whole log.
4. Once it succeeded, `apps.get` shows the site running; fix the files and
   upload again when it failed.

- At most 2000 files, 5 MB a file and 25 MB in all. One call must fit in one
  MCP message of 1 MB: under about 700 KB of files as sent (base64 counts as
  sent), send them directly; above that, send them in parts (below). The
  console's upload takes the same 25 MB in one go.
- Paths are relative with `/`: no leading `/`, `..`, drive letter, backslash
  or control character, at most 255 bytes and 20 levels deep, and no two that
  differ only by case or by how an accent is written. Git refuses names that
  end in a dot or a space and Windows short names such as `GIT~1`, so they
  are refused too, and so is one name used for both a file and a folder.
  When the site has a file where the upload has a folder of that name (or
  the other way round), delete the old one with `sites.publish` first.
- Skipped, with reason `archive`: archives (zip, gzip, tar, 7z, rar, bzip2,
  xz), never unpacked; send the files inside. With reason `ignored`: `.git`,
  `node_modules`, `__MACOSX`, `.DS_Store` (the console does not even send
  them). With reason `secret`, never committed: `.env`, `.envrc`, `.env.*`,
  `.env-*`, `.env_*` and `*.env`; `*.pem`, `*.key`, `*.p12`, `*.pfx`,
  `*.ppk`, `*.jks`, `*.keystore`, `*.kdbx`, `*.tfvars`; `id_rsa*`, `id_dsa*`,
  `id_ecdsa*`, `id_ed25519*` (but not `.pub` public keys); `.npmrc`,
  `.netrc`, `.git-credentials`, `.pgpass`, `.htpasswd`, `.pypirc`, `credentials` (as in
  `.aws/credentials`), `credentials.json`, `.docker/config.json`
  and `secrets.json`. Names are matched in any case.
- A file in `deploy/` is checked as `sites.publish` checks it.

### Sending a larger site in parts

1. `sites.upload_begin` opens an upload. With `{"app": "acme"}` it is for
   that site and needs what `sites.upload` needs; without `app` it is for a
   new site and needs what `templates.install` needs (`templates:deploy`).
   It answers `upload_id`, `expires_at` and `max_part_bytes`.
2. `sites.upload_part` with `{"upload_id": "...", "files": [...]}` adds
   files, each part under `max_part_bytes`. Each part is checked at once,
   as `sites.upload` checks its files: a refused part adds nothing. The caps
   count across all parts, and a path sent twice is refused. It answers
   `files_received`, `bytes_received`, `skipped`, `open_files` and
   `expires_at`, for the whole upload so far.

   A file too big for one part goes in pieces, in this part or later ones:
   each piece is `{"path": "...", "content": "...", "offset": N, "more":
   true}`, where `offset` is the bytes of the file sent before it (0 for
   the first piece) and `more` is true on every piece but the last. A piece
   must come at the offset the file has reached, or the part is refused and
   nothing changes. Several files may be open at once; `open_files` lists
   each with `bytes_received`, the next piece's offset. The caps count the
   whole file, and whether it is a secret file or an archive is checked
   once its last piece is in. `sites.upload` and `templates.install` with
   `files` take whole files only.
3. For a site, `sites.upload_finish` with `{"upload_id": "...", "message":
   "..."}` makes the one commit `sites.upload` would make, with the same
   answer. For a new site, give `upload_id` to `templates.install` instead
   of `files`; `upload_id` does not go with `files` or `source_repo`.
   Both are refused while a file is still open, naming it.
4. To start over, `sites.upload_cancel` with `{"upload_id": "..."}` ends the
   upload at once and deletes its files; nothing is committed.

An upload belongs to the key that began it; another key is told there is no
such upload. A key holds at most 2 open at once, the server 4. An upload
ends 30 minutes after its last accepted part (a refused part does not keep
it open), 2 hours after it began whatever comes, or when cancelled. Every
token of one console member shares that member's uploads. Until it is
finished, its files wait in a private folder on the server, never under
their own names, and are deleted when it is finished, when it ends, and
when the gateway restarts.

Changes to one site's files are saved one at a time. If Gitea's answer to
an upload's commit is lost and the site's branch does not show it, the
upload is refused with "Gitea did not confirm the upload": look at the
site's latest commit (`apps.get`'s `build.commit`, or `builds.list`) before
uploading again.

## Changes

Anything that puts new code or new settings live is a change: a publish or
upload of a site, a push, a build started by hand, a saved environment
version, an app installed, set up again, locked down or removed. The tools
that do these open the change for you and answer with where it stands:

```json
{"change": 42, "state": "scheduled", "state_words": "Approved; goes live at Mon 14 Dec 09:00.", "goes_live_at": "2026-12-14T09:00:00Z", "done": false}
```

Tell the two outcomes apart by `done` alone. When the change went live
within the call, the answer has its usual shape with `done: true`, and may
name the change (`"state": "live"`). While it waits, `done` is false and
`change`, `state` and `state_words` are always there. `goes_live_at` (an
RFC 3339 time in UTC) is there only once the change is approved and
scheduled with a time; it is left out, never null, while it waits for
approval or no window is ahead. During a freeze an approved change stays
approved, and `state_words` says it waits for the freeze to end. Nothing
you ask for runs before then: the site keeps the version before, the saved
settings and secret settings wait, the app is not installed yet.

**Who approves.** A change waits for approval by an admin or an approver of
the team (a developer the team marks as one; contributors never approve),
never by the person who asked for it, unless whoever asked acts as
an admin: the server's operator, an admin in the console, or an admin's key
set to act as an admin (on the Keys page). Those are approved at once.

**When it goes live.** An approved change goes live in the team's next change
window (set in the console; outside one it waits), never during a freeze.
A lock-down (who can reach or open an app) goes live at once once approved,
also during a freeze. A removal skips the windows but waits out a freeze.
An admin can put an approved change live at once, outside a window, but not
during a freeze.

**States.** `building` (waits for its build and scan), `waiting_approval`,
`scheduled` (approved; `goes_live_at` says when), `going_live`, `live`; or it
ended: `declined` (with the reason), `failed` (shown as "didn't go live"; the site keeps the version before), `cancelled`, `superseded` (a
newer change of the same kind for the app replaced it), `expired` or
`rolled_back`.

**Tools** (the `changes` building block):

| Tool | What it does |
|---|---|
| `changes.list` | the open changes (or all), with the next window and any freeze |
| `changes.get` | one change with its history |
| `changes.request` | ask for a change yourself, such as a rollback to an earlier live change |
| `changes.approve`, `changes.decline` | for an admin's key that may approve |
| `changes.cancel` | withdraw a change you asked for |

A rollback is a change too: `changes.request` with `kind` rollback and
`rollback_to`, the live change to put back. ArgoCD's own `app_create` and
`app_rollback` are refused to an AI: only a change's release makes or moves
an application, and it pins it to one commit and its images by digest.

When the change queue first starts on a server, it pins every app's ArgoCD
application to the commit it runs then. Nothing restarts. A branch that was
ahead of what ran waits in a code change for approval.

## If the AI should lose access

```sh
hatchyard keys revoke claude
```

The next call with that key is refused. Make a new key when you want it back.

## What the AI never gets

The tool passwords and tokens stay inside the gateway. The AI holds a Hatchyard
key, not a Gitea token, so revoking the key cuts every tool at once and nothing
needs rotating in Gitea, Jenkins or ArgoCD.

## Every call is recorded

The gateway writes one row for every call before it runs, and fills in the
outcome after: a call that cannot be recorded is not made. A row holds:

| Field | What it is |
|---|---|
| `at` | when the call started |
| `key_name` | the key that made it |
| `install_id` | the stack the gateway serves (one gateway, one stack) |
| `tool`, `bundle` | the tool, such as `gitea.repo_get`, and its building block; a request refused before it named a tool has its path here and no building block |
| `allowed` | false when the gateway refused the call itself: no grant, no such tool, a bad or revoked key, over the rate limit |
| `status`, `result` | the exact outcome (`ok`, `refused`, `upstream_error`, `upstream_timeout`, ...) and the same in four words: `ok`, `error`, `denied`, `running` |
| `upstream_status` | the HTTP status the tool's own API failed with, when it failed |
| `duration_ms` | how long the tool took |
| `args_summary` | the arguments, with anything that looks like a secret replaced by `[redacted]`, long text cut, at most 4 KiB |
| `error` | why it failed, with tokens removed, at most 500 characters |
| `trace_id` | matches the gateway's own log lines for the request |

`hatchyard logs` shows them. Two settings in `policy.yaml` decide how long:

- `audit.retain_days` (default 90) is how many days the gateway keeps rows in
  its database. Each hour, the days that are wholly older than that are moved
  to the call archive (below) and deleted from the database.
- `audit.visible_days` (1 to `retain_days`; not set means the same as
  `retain_days`) is how many of those days the gateway shows. Every read
  through the gateway stops there: `GET /api/calls`, the activity API below
  (the list, the numbers for a range, and the daily counts with `days`), and
  `hatchyard logs` and `hatchyard status`. Asking for older rows gives none,
  not an error. The older rows are still kept, up to `retain_days`.

A hosted plan can use both, keeping 90 days on every server and showing the
customer fewer. A server you run yourself shows everything it keeps unless you
set `visible_days`.

Set them with `hatchyard serve --retain-days` and `--visible-days`. On a server
installed with `hatchyard up`, set them with `hatchyard up --retain-days 90
--visible-days 7` at install time, or later with `hatchyard upgrade
--retain-days 90 --visible-days 7`: that saves them in `policy.yaml` and
restarts the gateway. `visible_days` can never be more than `retain_days`;
when a change would make it so, upgrade refuses it and says which number to
change (give both in the same command to lower both). When `retain_days` goes
down, upgrade says so: "Tool call records older than 7 days will be moved to
the call archive, as usage metadata only, and deleted from the database."

A console changes them remotely with a policy request in the install queue
(operator key; the gateway client's `QueueRetainDays`, `QueueVisibleDays`, or
`QueuePolicySettings` for any of the settings at once):

```json
{ "kind": "policy", "action": "set", "set": { "retain_days": "90", "visible_days": "7" }, "requested_by": "console:billing" }
```

`retain_days` and `visible_days` are text holding a whole number from 1 to
3650, and `visible_days` must not be more than the days kept once the request
is done (the `retain_days` in the request, or the server's own). The only
other setting the request may hold is `max_size`, the biggest size an app may
have (see [App sizes](install.md#app-sizes)); nothing else may be in it. The
installer agent does what `hatchyard upgrade` does with the same flags,
keeping the gateway's image: it saves the numbers in `policy.yaml`, all
together, and restarts the gateway. The request stays `running` while the
gateway restarts, and is `done` once it answers again, with a message such as
"Tool call records are now shown for 7 days; older ones are kept but not
shown." When the numbers are already the ones asked for, nothing restarts and
the message is "Already 7 days shown; nothing changed." `GET /api/install`
says the numbers in effect, as `retain_days` and `visible_days` (next to
`max_size`); the gateway client reads them with `Install`.

### The call archive

Rows older than `retain_days` are not simply deleted. Before the gateway
deletes a day's rows, it writes what they say about usage to a compressed file,
one per UTC day, so how the apps are used can be studied later:

```
/var/lib/hatchyard/archive/calls/2026/12/calls-2026-12-01.jsonl.gz
```

That folder is on the gateway's data volume (`hatchyard-data`, the same volume
as its database). Each file is gzip-compressed JSON, one record per line:

```json
{"id":4711,"at":"2026-12-01T09:00:00Z","tool":"gitea.repo_get","bundle":"gitea","key_kind":"member","key_hash":"9f2c…","outcome":"error","status":"upstream_error","upstream_status":502,"duration_ms":40,"request_bytes":31,"response_bytes":120}
```

| Field | What it is |
|---|---|
| `id`, `at` | the record's id and time |
| `tool`, `bundle` | the tool and its building block |
| `key_kind` | the kind of key: `member`, `operator`, `observer`, `agent`, `tool`, `setup`, `none` (refused before it had a key) or `unknown` |
| `key_hash` | HMAC-SHA256 of the key's name, with a secret derived from the gateway's master key: the same key gives the same hash on one server, and the name cannot be read back |
| `outcome`, `status` | `ok`, `error`, `refused` or `running`, and the exact status word, such as `upstream_timeout` or `rate_limited` |
| `upstream_status` | the HTTP status the tool's own API failed with, when it failed |
| `duration_ms` | how long the tool took |
| `request_bytes`, `response_bytes` | how big the arguments and the answer were (0 for calls recorded before they were counted) |

Nothing else is kept: no arguments, no answers, no error text, no trace ids,
no addresses and no key names. The daily counts are kept as before.

A day is archived once it is wholly older than `retain_days`. Its file is
written in full and synced before any row is deleted, so a gateway that stops
part way loses nothing; the next run finishes the day, and a record already in
the file is never written twice. The gateway never deletes the archive. When
the folder holds more than 1 GiB, the operators' health problems
(`GET /api/health/problems`) show an `archive_size` problem; copy the files you
want to keep to other storage and delete them there, or give the volume more
room. If a day cannot be archived (a full disk, say), its rows stay in the
database and an `archive_failed` problem says why. A day's file that cannot be
read is never deleted or overwritten: it is renamed to
`calls-<day>.jsonl.gz.unreadable-<time>`, a new file is written for the day,
and `archive_failed` stays until you move that file away.

The server's backups copy the gateway's database and master key, not the
whole volume, so the archive is not in them; copy it yourself if you need it
kept elsewhere.

### The activity API

For a dashboard, such as the console's. Both routes take an operator key or an
observer key (`--grant observer`, which reads and changes nothing), as
`GET /api/calls` does, and the same filter in the query string, all optional:

| Parameter | Meaning |
|---|---|
| `key` | one key's calls |
| `tool`, `bundle` | one tool, or one building block's tools |
| `result` | `ok`, `error`, `denied` or `running`, or one exact `status` |
| `since`, `until` | a time range, such as `2026-12-01T00:00:00Z`; `since` is included, `until` is not |
| `keys` | any of several keys, comma-separated, such as `claude,cursor` |
| `exclude=internal` | leave out the gateway's and console's own keys, so only members' calls count: operator and observer keys, the box's agent key, keys made for installed building blocks, the console's short-lived keys for setting up an app from a template, and requests refused before they had a key |

**`GET /api/calls/page`** lists the rows newest first, `limit` at a time (1 to
1000, default 100). To read on, send the answer's `next` back as `before` with
the same filter; the last page has no `next`.

```json
{ "install_id": "…", "next": "…",
  "calls": [ { "at": "…", "key_name": "claude", "tool": "gitea.repo_get", "bundle": "gitea", "result": "ok", "allowed": true, "status": "ok",
               "duration_ms": 41, "args_summary": "{\"owner\":\"yard\",\"repo\":\"site\"}", "trace_id": "…", "install_id": "…" } ] }
```

**`GET /api/calls/stats`** adds the rows up: for the whole range, for each tool,
and for each tool on each day (UTC). The range defaults to the last 7 days and
covers at most 366. Each set of numbers has `calls`, `ok`, `errors`, `denied`,
`running`, `error_rate` (errors over the calls that reached the tool) and
`p50_ms` and `p95_ms` (the median and 95th percentile duration of those calls).
`retain_days` says how far back the numbers can reach: the days the gateway
shows (`audit.visible_days`, the same as `audit.retain_days` unless set lower).
Rows older than that are left out, whatever `since` asks for.

```json
{ "install_id": "…", "since": "…", "until": "…", "retain_days": 90,
  "totals": { "calls": 120, "ok": 110, "errors": 4, "denied": 6, "running": 0, "error_rate": 0.035, "p50_ms": 38, "p95_ms": 900 },
  "tools": [ { "tool": "gitea.repo_get", "bundle": "gitea", "calls": 40, "ok": 40, "errors": 0, "denied": 0, "running": 0, "error_rate": 0, "p50_ms": 30, "p95_ms": 80 } ],
  "days":  [ { "day": "2026-12-07", "tool": "gitea.repo_get", "bundle": "gitea", "calls": 12, "ok": 12, "errors": 0, "denied": 0, "running": 0, "error_rate": 0, "p50_ms": 29, "p95_ms": 75 } ] }
```

Two more parameters are for the numbers only:

- `group=key` adds `keys` (each key's numbers, with its `kind`: `member`,
  `operator`, `observer`, `agent`, `tool`, `setup`, or empty for no key) and
  `key_days` (each key's numbers on each day, all tools together).
- `days`, 1 to 30, reads the last that many UTC days, today included, from
  the gateway's daily counts instead of the rows, and answers `"daily": true`.
  Each hour the gateway counts every finished day (15 minutes after it ends)
  per key and tool, and keeps those counts 30 days; the rows themselves are
  kept as long as before. Days older than the days shown are left out, and
  the day the limit falls in is counted from its rows after it. The daily counts have
  no durations, so `p50_ms` and `p95_ms` are 0. `days` cannot be combined
  with `since`, `until` or `result`.

A bad parameter is answered 400 with the reason. In Go, the gateway client
(`internal/gateway/client`) has both, `CallPage` and `CallStats`, each taking a
`gateway.CallFilter`.
