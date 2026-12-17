# The Hatchyard console

The console is a web page where people sign in and manage their own Hatchyard
installs. From it you can:

- browse the marketplace and install, upgrade or remove tools
- make and revoke keys for your AI
- read the call log and the latest scan results

Each person sees only their own account and installs, never anyone else's.

Someone who is not signed in gets a public homepage at `/` that says what
Hatchyard is, with links to sign in and to how to get an account (accounts
are by invite). Signed in, `/` is the dashboard.

The console is a client of each install's gateway, the same way your AI is. It
never holds cluster credentials and never reaches into a cluster. Changes to a
cluster are made on the box itself, by the **agent**: a small service that only
makes outbound calls to its own gateway.

```
 you (browser) --HTTPS--> console --HTTPS, operator key--> your install's gateway
                                                                  ^
                                            the agent on the box  |  asks for queued work
```

This page is for whoever runs the console: how to host it, set it up and look
after it. If you only want to use a console someone else runs, skip to
[Connect an install](#connect-an-install).

## Run it

The console is the same `hatchyard` program, run as `hatchyard console`. The
easiest way to host it is the container image:

```sh
docker run -p 8080:8080 -v hatchyard-console:/data \
  -e HATCHYARD_CONSOLE_PUBLIC_URL=https://console.example.com \
  -e HATCHYARD_CONSOLE_ADMIN_EMAIL=you@example.com \
  ghcr.io/hatch-work/hatchyard-console:vX.Y.Z
```

On your container host, use the image by its digest from the release notes,
give it a persistent volume at `/data`, and set the variables below. The
console must be reached over https: put it behind your container host's https
proxy (most hosts do this for you) and set `HATCHYARD_CONSOLE_PUBLIC_URL` to
that address.

The container starts as root only long enough to hand the volume to its own
user, then runs as that user (uid 10001). `GET /healthz` answers `ok` when the
console is up; point your host's health check at it.

To build the image yourself: `docker build -f deploy/console/Dockerfile .`

## Settings

These settings are environment variables. [Billing](#billing), mail and
[domain buying](#domain-buying) need none: each turns on when its files are
in the `secrets` folder next to the database, and a variable only overrides
its default file.

| Variable | What it does |
| --- | --- |
| `HATCHYARD_CONSOLE_PUBLIC_URL` | Required. The console's https address, such as `https://console.example.com`. Links use it, and forms are only accepted from it. |
| `HATCHYARD_CONSOLE_LISTEN` | The address to listen on. Default `:8080`. |
| `PORT` | Set by most container hosts. When set, it wins over `HATCHYARD_CONSOLE_LISTEN`. |
| `HATCHYARD_CONSOLE_DB` | The SQLite database file. The image sets `/data/console.db`. |
| `HATCHYARD_CONSOLE_MASTER_KEY_FILE` | The master key file. The image sets `/data/console-master.key`. Made on first start if it is missing (32 random bytes, readable only by the console's user). Never put the key itself in an environment variable. |
| `HATCHYARD_CONSOLE_ADMIN_EMAIL` | The first admin's email. With no admin yet, the console prints a one-time setup token at start (see [First admin](#first-admin)). |
| `HATCHYARD_CONSOLE_TRUST_PROXY` | Set to `1` when the console sits behind your container host's proxy. The console then takes the visitor's address from `X-Forwarded-For` instead of the connection, for the sign-in limits. Leave it unset if nothing stands in front of the console, or anyone could pick their own address. |
| `HATCHYARD_CONSOLE_TRUST_PROXY_HOPS` | How many proxies stand in front of the console, from 1 to 10. Default 1. The visitor's address is the `X-Forwarded-For` entry this many from the right. Your host's proxy must append to that header, not pass on what the visitor sent; check its documentation. |
| `HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS` | Set to `1` only for a console you run yourself on a private network (a LAN), so gateway addresses may be private ones such as 10.x.x.x or 192.168.x.x. Off by default. Loopback, link-local and cloud metadata addresses are refused either way. |

| `HATCHYARD_CONSOLE_DO_TOKEN_FILE` | A file holding a DigitalOcean API token. Setting it turns on [ordering servers](#order-a-server). Never put the token itself in an environment variable. Without it, the order pages say ordering is not set up. |
| `HATCHYARD_CONSOLE_DO_REGION` | The DigitalOcean region ordered servers go to. Default `nyc3`. |
| `HATCHYARD_CONSOLE_DO_SIZE` | Their server size. Default `s-4vcpu-8gb` (shared CPU; the tools and a build need 4 CPUs). On a container host, `HATCHYARD_CONSOLE_DO_TOKEN` may carry the token instead of a file: the start script writes it to a private file on the data volume and drops the variable. |
| `HATCHYARD_CONSOLE_DO_IMAGE` | Their image. Default `ubuntu-24-04-x64`. |
| `HATCHYARD_CONSOLE_DO_MAX_SERVERS` | At most this many ordered servers that are not deleted, all accounts together. Default 10. |
| `HATCHYARD_CONSOLE_DO_MAX_ORDERS_PER_HOUR` | At most this many orders in any hour, all accounts together. Default 10. |
| `HATCHYARD_CONSOLE_DO_FAILED_RETENTION_HOURS` | How long a failed or orphaned server is kept, so its log can be read, before the console deletes it. Default 24. |

### Mail

The console sends password reset links and billing emails. Mail turns on
when it has both a user and a password:

| Variable | What it does |
| --- | --- |
| `HATCHYARD_CONSOLE_SMTP_USER` | The mail server login. Default: the content of `secrets/smtp-user`. |
| `HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE` | A file holding the mail server's password, instead of `secrets/smtp-password`. |
| `HATCHYARD_CONSOLE_SMTP_PASSWORD` | The password itself, for a host that can only pass settings as variables. |
| `HATCHYARD_CONSOLE_SMTP_REGION` | The Amazon SES region. Default `us-east-2`. |
| `HATCHYARD_CONSOLE_SMTP_HOST` | A different mail server, instead of the one from the region. |
| `HATCHYARD_CONSOLE_SMTP_PORT` | Default 587 (STARTTLS); 465 is TLS from the start. |
| `HATCHYARD_CONSOLE_SMTP_FROM` | The sender. Default `noreply@` plus the host of the public address. |

The password comes from the `_FILE` variable, then the password variable,
then `secrets/smtp-password`.

If mail is only partly set up, or a setting is wrong, the console still
starts. Mail stays off, the log shows one warning naming the setting, and
emails wait in the outbox. Two mistakes stop the console: setting both
`HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE` and `HATCHYARD_CONSOLE_SMTP_PASSWORD`,
and a password file that every user on the machine can read.

To check the settings, send one test email:

```sh
hatchyard console mail-test --to you@example.com
```

It uses the same settings as the console and prints
`Sent to you@example.com through <host>:<port>.` If it fails, it says which
setting to check. It never prints the password.

## The volume: back it up, keep it private

The volume at `/data` holds two files that matter:

- `console.db`: accounts, teams, sessions, invites, installs, credentials and
  the audit log
- `console-master.key`: the key that every stored operator key is encrypted
  with

**Together these two files hold every operator key anyone has added to the
console.** An operator key is full control of its gateway. Anyone who gets a
copy of both files can open every one of them.

- Back up the whole volume. The database without the master key is useless:
  the stored operator keys cannot be opened, and everyone has to add their
  installs again.
- Keep backups as private as the console itself. Do not copy the volume to
  shared storage, a ticket or a chat.
- The master key is never printed, logged or put in the image.

## Memory

Each sign-in check uses about 64 MiB of memory for its password hash, and the
console runs up to 4 at once (more wait or are told to try again in a
moment). Give the container at least 512 MiB.

## First admin

Nobody can sign up without an invite, so the first admin is made with a
setup token:

1. Set `HATCHYARD_CONSOLE_ADMIN_EMAIL` to your email and start the console on
   an empty volume.
2. The console prints a line `Console setup token (shown once): ...` to its log
   (stderr). Find it in your container host's logs. It is printed once; only a
   hash of it is kept.
3. Open `https://<your console>/setup`, paste the token and choose a password
   of at least 12 characters. You are signed in as an admin, and the token
   stops working.

If the console restarts before you finish, the old token stops working and a
new one is printed. Once an admin exists, nothing more is printed and `/setup`
answers "Setup is not open".

## Invites

Admins make invite links on the Admin page. A link works once and expires in 7
days. You can lock it to one email address. The link is shown only once, when
you make it, so copy it then and send it to the person yourself. The console
sends no email.

The Admin page also lists every account, and can turn an account off. A
turned-off account is signed out everywhere and cannot sign in.

## Teams

Every account is in one team. An account made by setup or by an Admin page
invite gets a team of its own, with itself as the team's admin. (When the
console is upgraded, every existing account gets a team of its own this way.)

The **Team** page lists the members with their role and when their access
ends. A team admin can invite people into the team, change roles and remove
members there:

| Role | What they can do |
| --- | --- |
| admin | manage the team and its members; add, change and delete team credentials; delete anyone's personal credential |
| developer | add, change and delete their own credentials; see the team's credentials (their names, never their values) |
| contributor | add, change and delete their own credentials only |

- A contributor stays until an admin removes them. An admin may also give an
  end date, from 1 to 90 days on (for example a contractor's last day), when
  inviting them or setting their role; leaving the days blank means no end
  date. Setting the role again changes or clears the end date. Once it ends,
  every page says so and the only thing left to do is sign out.
- A team always keeps at least one admin who is turned on.
- Team invites are listed on the Team page and can be withdrawn there. A team
  has at most 20 open invites. An invite to join as admin works for 48 hours,
  others for 7 days. An invite stops working when the admin who made it leaves
  the team or stops being an admin.
- Team roles never affect the console's own admins: an account that is an
  admin on the Admin page keeps it whatever its team does.
- An account turned off on the Admin page counts as no member of its team:
  its personal credentials stop working until it is turned on again.
- Removing a member signs them out. Their personal credentials are kept,
  sealed, and can no longer be used by anything. The Credentials page tells
  admins about them: delete them, and revoke them at the provider, which
  Hatchyard cannot do for you.

## Credentials

The **Credentials** page holds the keys and passwords your apps need, such as
a GitHub token, an AI provider's API key, a Stripe secret key, a mail
server or an AWS access key. Apps ask for credentials by type, and use the
team's or yours; nobody sets them up per tool.

- A credential is for the whole team (admins only) or just for you.
- Nobody can see a value after it is saved, admins included. The page shows
  whether each field is set and, for fields that are not secret, at most their
  last 4 characters. To change a value, type a new one.
- Deleting a credential asks you to type its name.
- An app gets a credential only once it is bound to that app: a team
  credential by an admin or developer, a personal one by its owner. If an
  admin wants an app to use your personal credential, they ask, and you
  approve. Contributors do not bind, and someone made a contributor loses the
  bindings of their credentials.
- Values are encrypted with the master key, each bound to its team,
  credential, version and field, so a value copied anywhere else does not
  open. Creating, changing, deleting and using a credential is written to the
  audit log, never with its value.

## Connect an install

You need an install of Hatchyard on a box you control (for example a
server at DigitalOcean), set up as in [Install Hatchyard](install.md).

1. Get the gateway address and the operator key. `hatchyard up` printed both.
   The key is also saved on the box, readable only by root:

   ```sh
   sudo cat /etc/hatchyard/operator.key
   ```

2. In the console, choose **Add an install**, give it a name, and paste the
   gateway address (it must be https) and the operator key. The console checks
   that the gateway answers and that the key works before it saves anything.
   The key is stored encrypted and is never shown again.

3. On the box, start the agent, so the console can install tools there:

   ```sh
   sudo hatchyard agent install
   ```

   This sets up `hatchyard-agent` as a system service. It asks your gateway
   for queued work and runs it with the same steps as `hatchyard add`,
   `upgrade` and `remove`. It only connects out to your own gateway.

Until the agent runs, anything you queue in the marketplace waits, and the
request page says "No agent has picked this up yet".

**Upgrading it.** A server the console ordered is kept on the console's own
release by the console, once a [test run](#test-runs) on that release has
passed. A workspace you connected is upgraded only when you
ask: on **Workspace settings**, a team admin sees under **Hatchyard version**
the release it runs and, when it is older than the console's release, an
**Upgrade server** button. It sends one upgrade request to the console's
release (`requested_by` `console:upgrade-button`; see
[Upgrade from the console](install.md#upgrade-from-the-console)); the agent
restarts Hatchyard to upgrade, which takes a few minutes, and puts the old
version back by itself if the upgrade fails. While a request is open the page
says the upgrade is in progress. A gateway older than v0.3.14, or a local
build, cannot take the request: the page gives the steps to run on the server
instead. A console that is not a release build offers no button.

### Servers check in

Every server's agent checks in with the console, so a server moved to a
new domain (`hatchyard move --domain`) is found again on its own, whether
the console ordered it or a team added it by hand.

- **The link.** Right after a workspace is added, and after an ordered
  server registers, the console tells its gateway where to check in
  (`PUT /api/admin/console-link`, with the operator key it keeps; see
  [Check-ins](install.md#check-ins)). Every 10 minutes the link sweep does
  the same for each server that has not checked in for 15 minutes and whose
  gateway answers without the link. A gateway older than the route (404) is
  skipped. A workspace added by hand whose gateway already checks in with
  another console is left alone; an ordered server is always linked to this
  console. When two teams added the same gateway, one link serves both.
- **The check-in.** The agent POSTs to `/api/servers/checkin` every 5
  minutes and as soon as it starts. It needs no session: its signature with
  the server's operator key is the only credential. An unknown workspace
  and a bad signature get the same answer (403). A check-in for another
  gateway is refused too, and one whose time is more than 10 minutes from
  the console's clock is answered 400. A good one records when the server
  last checked in and the release it runs, on every row of that gateway.
- **A new address.** When a check-in names another gateway address than the
  console has, the console does not take it on its word: it must be https
  and a name of its own that starts with `yard.` (never one made from the
  server's IP), and the gateway there must answer with the stored operator
  key and the same install id. Only then does the console use the new
  address, as the move form below would, and the audit log has
  `gateway_address_updated` (`gateway_address_refused` when the check
  failed). At most 6 address changes are tried per workspace in an hour.
- **What people see.** Customers still read only that the workspace is
  setting up while the console cannot reach it. Site admins read, under
  that note and on the Health page's "Servers the console cannot reach",
  when the server last checked in and its release, so a server that is
  alive but out of reach is told apart from one that is down.

The site admins' **This workspace moved** form in a workspace's settings is
now only a fallback, for a server whose agent does not run or that is older
than check-ins.

## Order a server

When the console has a DigitalOcean token (`HATCHYARD_CONSOLE_DO_TOKEN_FILE`)
and workspace names are set up (see [Workspace names](workspace-names.md)),
people can order a server from **Your servers**. Every ordered server gets its
own name, such as `acme.example.com`: the console never orders one that would
only have an address made from its IP. Without workspace names, the order
pages say that new servers can't be ordered yet and that an admin sets up
their addresses; while names are set up but their check is failing, the same
pages say ordering is paused.

The console creates a server in the DigitalOcean account the token belongs
to, and the server sets itself up on first boot:

1. it waits while the console creates its name's DNS records, then installs
   Hatchyard with the console's own copy of `install.sh`, using its name
   (`<slug>.<workspace domain>`) as the domain and the person's email for
   certificates
2. it starts the agent. It installs no building blocks: a server that runs
   only ready-made apps never gets any, and deploying a setup that needs
   them installs them first (see [Templates](#templates))
3. it sends its gateway address and operator key to the console, once, with a
   one-time registration token that expires after 2 hours

The install then appears in the person's list. It takes about 15 minutes. The
status page shows each step, or a plain reason if something failed. What the
server printed is in `/var/log/hatchyard-order.log` on the server, readable
only by root.

The token needs to create, read and delete servers (DigitalOcean calls them
droplets) and create tags. Keep the
token file as private as the master key. The console accepts a server's
registration just for the gateway at the order's own name
(`https://yard.<slug>.<workspace domain>`), and always connects to the IP
address DigitalOcean reports for that order's server, whatever DNS says for
the name. A server ordered before names were required, and still setting up,
may register at the sslip.io name of its IP (`https://yard.<ip>.sslip.io`),
which its first-boot script already uses; no new order is made that way.

Deleting a server (the person types its name to confirm) deletes the server
by its order tag, `hatchyard-order-<order id>`, so the console never deletes a
server it did not make for that order. The install goes from the console too.

Every 5 minutes the console sweeps ordered servers:

- an order not ready 2 hours after it was made is marked failed
- a failed server is kept for `HATCHYARD_CONSOLE_DO_FAILED_RETENTION_HOURS`
  (default 24), so its log can be read, then deleted
- a server in the account with an order tag but no live order behind it (an
  orphan) is deleted after the same time

Admins see every order, and the orphans, at **Admin → All ordered servers**
(`/admin/servers`), and can delete any ordered server there.

Each account can have at most 3 servers that are not deleted, and order at
most 5 times an hour. All accounts together are held to
`HATCHYARD_CONSOLE_DO_MAX_SERVERS` and `HATCHYARD_CONSOLE_DO_MAX_ORDERS_PER_HOUR`.
These counts come from the database, so a restart does not reset them. Orders
stay in the database after their server is deleted, with region, size and
dates, for billing, and an account with orders can be turned off but not
deleted.

## The public marketplace

The marketplace can be browsed without an account. These pages are public:

| Address | What it is |
| --- | --- |
| `/marketplace` | The catalog: every template, app and platform tool, with a search box and filters by kind, category, tag and verified (`?q=`, `?kind=templates\|apps\|tools`, `?category=`, `?tag=`, `?verified=1`) |
| `/marketplace/templates/<name>` | One template: its building blocks, the stack it sets up, what it can access, its setup, and the tools its AI gets |
| `/marketplace/apps/<name>` | One app from a recipe |
| `/marketplace/tools/<name>` | One platform tool, with every AI tool it adds |
| `/marketplace/assets/...` | Listing icons and screenshots |
| `/robots.txt` | Lets search engines read `/` and `/marketplace` only |

Each page is drawn from the shipped manifests and listings alone: nothing
about a team, a stack, an install, a credential or an account, and no
count that comes from customers. Signed out, pages may be cached for five
minutes (`Vary: Cookie`); signed in, the same content is shown inside the
console and never cached.

"Tools your AI gets" lists every tool by the name the AI calls
(`argocd.deploy_and_wait`), its inputs from the tool's schema, the right a
key needs for it (`argocd:deploy`), and an example `tools/call` request.
A template lists the tools of every group it opens and says which rights
its own setup key holds. Tools generated from an OpenAPI document (Gitea's)
are documented from `internal/console/tooldocs/<bundle>.json`, made from
the pinned upstream document; a test fails when it is out of date, and
`HATCHYARD_UPDATE_TOOLDOCS=1 go test ./internal/console -run TestToolDocsMatchOpenAPI`
writes it again.

Import, signed out, goes to sign-in and back to the listing (`next` is
kept only when it is a path on the console). Signed in, Import opens the
install flow on the stack, asking which one when there are several.

## Templates

A template is a whole project: starter code in the stack's Gitea, its own
database or other parts, a build and scan on every change, and a public
address. The marketplace lists them first. Admins and developers install
one from its page: the form asks for a name, the template's settings and
its credentials (picked from the team's vault, like an app's), and says in
plain words what installing does. If the team lacks a required credential,
the form says which and installs nothing. If the workspace lacks building
blocks the template runs on (Gitea, Jenkins, ArgoCD, Argo Rollouts, and the
registry Jenkins needs), the form lists them with roughly how long they take,
and installing puts them in first, one after another, the way the Platform
section installs one. A building block that fails stops the install with
the reason; those already in stay, and Try again carries on. On a server
the console ordered that is too small for a building block, the form says
the size needed and installs nothing.

Installing records the install on the stack, sends its settings and
credentials to the gateway (they never stay in the console), and lists its
steps on the install's page (`/installs/<id>/templates`), which refreshes
while it runs. The console carries the steps out in the background, every
5 seconds, and keeps each step's state in its database, so a restart picks
up where it stopped:

1. The server prepares the install's own namespace with its limits and
   network rules, its ArgoCD project, its parts (a database, for example),
   each component's settings and its address. This is one request in the
   install queue, run by the installer agent, which checks the request
   against the template built into its own binary first.
2. ArgoCD gets one application per built component, in the install's own
   project, which lets it deploy into the install's namespace and nowhere
   else. Each is named the way the build pipeline names a repository's
   application (`<org>-<repo>`, or `<org>-<repo>-<component>`) and marked as
   that repository's.
3. The repository is created in the stack's `yard` organisation (its
   description marks it as this install's, so a retry knows it) and the
   starter code pushed, with a `.hatchyard/pipeline.yaml` saying what to
   build. The push starts the pipeline, as any push does: audit, build,
   scan, deploy. Nothing starts a build by hand.
4. The console follows that commit's `hatchyard/audit` and `hatchyard/build`
   statuses in Gitea, then waits until ArgoCD runs that very commit, healthy.

The tool steps use a client key made for the install alone, with only the
grants its steps need (deleting applications only while removing), sealed in
the console's database. The stack stops accepting it after two hours in any
case; the console revokes it when the install is done or stops, and tries
again every 5 seconds until the stack says it is revoked. A step that runs
longer than 30 minutes, or an install (or remove) that runs longer than two
hours, stops with a plain reason. A step that fails stops the install with
the reason in plain words; **Try again** resumes from that step (a build
step follows the newest commit, so push a fix first). Installs on different
stacks move at the same time; those on one stack take turns. When it is done
the page says where the site is live and what to ask your AI. **Remove**
deletes the ArgoCD applications with what they run and waits until their
pods are gone, then removes the namespace (its data is kept until someone
deletes it, unless you ask to delete it now; the stack keeps a record of the
kept data until then) and forgets the console's record; the page says what
was kept. Nothing deletes the data automatically. The repository always
stays in Gitea, since it is your code. A removed install's name can be used
again only after its data is purged; reusing it for a different app is
refused.

## Your own domain

The console shows a stack by its name and its domain, never by its server's
IP address or an internal id. A site admin can still read the gateway address
and install id under **Technical details** on the stack's overview and
settings, and server ids on **All ordered servers**.

A stack ordered from the console has its own name under the workspace domain.
A stack ordered before that, or one you connected yourself, may still use
sslip.io names made from the server's IP (`yard.<ip>.sslip.io`), so anyone who
sees one can read the IP from it. **Connect your AI** still shows its MCP
address, with a note saying so, and the stack list shows "No domain yet". We
recommend a domain you own.

**A domain for one app.** Open the app, then **Domains and certificates**.
Admins and developers of the team that installed the app can add a domain:

1. Type the name, for example `status.example.org` (lower case; not a
   wildcard, not a name under the stack's own domain, and not one another app
   already has). The console checks it and shows the two DNS records to
   create:
   - an **A record** for the name, with the server's IP address as its value.
     This and the base domain's record are the only places the console shows
     the IP, to admins and developers only, because the record cannot be made
     without it;
   - a **TXT record**, `_hatchyard-verify.<name>`, holding your team's token
     (`hatchyard-verify-...`). It proves the name is yours: pointing a name at
     the server's IP is not enough, since on a shared server other teams use
     the same IP.
2. Create both at your DNS provider and remove any other A or AAAA record for
   that name. A new record usually works within minutes; some providers take
   up to an hour, and an old answer can stay cached for a while.
3. Choose **Check DNS**. The console looks the name up itself. Once every
   address the name has is the server's and the TXT record holds your team's
   token, it adds the domain to the app and deploys the app again, so its new
   Ingress serves the name. If the name points somewhere else, the page says
   so; it shows only public addresses, never a private answer.

The proof is kept for your team and that name. Once the team removes the
domain, adding it back means proving it again. A name under a base domain
your team proved (below) needs no TXT record of its own.

**Certificates are automatic.** Traefik asks Let's Encrypt for a certificate
for every name an app serves, using an HTTP challenge on port 80, so port 80
must stay open to the internet. The page shows "Certificate issued" once
`https://<name>` answers with a valid certificate, and "Waiting for the
certificate" until then; that is usually a few minutes after the deploy.
Every name gets its own certificate (a wildcard certificate would need a DNS
challenge, which Hatchyard does not use). The console checks at most 3 names
each time the page is opened, and each name at most every 10 minutes, so a
name can show "Not checked yet" for a moment.

Let's Encrypt limits how many certificates one server may ask for, and the
whole stack shares one account, so a stack may add at most **10 domains a
day**, and one name may be added or removed at most **3 times a day**. The
page says so plainly when a limit is reached; try again the next day.

Removing a domain from the app deploys it again without that name. Until that
deploy has run, the app still answers at it: the page lists it under **Being
removed**, with **Retry** to queue the deploy again if it failed.

**A base domain for new apps.** In the stack's **Settings**, an admin or
developer can set a base domain, such as `apps.example.org`. The settings show
the two records it needs: a wildcard A record, `*.apps.example.org`, pointing
at the server, and the TXT record `_hatchyard-verify.apps.example.org` with
your team's token. Choose **Check DNS**: the console checks the TXT record and
that a random name under the base domain resolves to the server. Only once
both pass does every app installed after that also answer at
`<app>.apps.example.org` (within the daily limit above). Apps installed before
keep their domains. Changing or clearing the base domain means proving it
again.

The console's DNS check and certificate probe only touch the name being
added. The probe connects to that name on port 443 and refuses any address
that is not public (loopback, private networks, link-local and cloud metadata
addresses), whatever the console's other settings.

Only the console asks for the proof. The gateway checks every domain again
(not the stack's own domain or anything under it, no `hatchyard` name, none
another app has), and the engine refuses a name any other Ingress serves, but
anyone holding the stack's operator key can set an app's domains without a
TXT record. Keep operator keys to the stack's owners.

## Billing

Team admins can pay for hosting from the console. They choose a plan, pay on
Stripe's page, and the console makes their workspace as soon as the payment
goes through. It is off until you set it up, and with it off every billing
page answers "Page not found", there is no **Billing** link, and ordering
works as described in [Order a server](#order-a-server).

**Turn it on.** Billing needs no variables: it turns on when both of these
files are in the `secrets` folder next to the database (`/data/secrets` in
the image), readable only by the console's user (`chmod 600`):

| File | What it holds |
| --- | --- |
| `secrets/stripe-key` | A Stripe secret key (`sk_`) or restricted key (`rk_`). It is read from the file and never printed. |
| `secrets/stripe-webhook-secret` | The webhook's signing secret (`whsec_`). `hatchyard console billing-setup` writes it; you never copy it by hand. |

With neither file, billing is off. With only one, the console does not start,
and says which one is missing. A payment makes a server, so billing also
needs [ordering servers](#order-a-server) and
[workspace names](workspace-names.md): without them the console does not
start, and says what to set.

These variables override the defaults, and most consoles need none of them:

| Variable | What it does |
| --- | --- |
| `HATCHYARD_CONSOLE_STRIPE_KEY_FILE` | A file holding the Stripe key, instead of `secrets/stripe-key`. |
| `HATCHYARD_CONSOLE_STRIPE_KEY` | The Stripe key itself, for a host that can only pass settings as variables. A file is safer: a variable is seen by everything that can read the console's environment. |
| `HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE` | A file holding the webhook signing secret, instead of `secrets/stripe-webhook-secret`. |
| `HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET` | The webhook signing secret itself, instead of a file. |

For each one the console looks, in order, at the `_FILE` variable, then the
variable holding the value, then the default file. Setting both the `_FILE`
variable and the value variable is an error, and the console does not start.

**Test and live.** The key decides the mode: a test key (`sk_test_`,
`rk_test_`) takes only Stripe's test cards, and a live key (`sk_live_`,
`rk_live_`) charges real cards. There is no other switch. With a live key the
log says `Stripe is in live mode: real cards are charged.` at start. Billing
emails go through the console's mail; if mail is not set up, the log says so
at start, and the emails wait in the outbox until it is.

**Set up Stripe with billing-setup.** Run it once before billing is on, and
again after a plan's price changes:

```sh
hatchyard console billing-setup
```

It reads the key the same way the console does (by default from
`secrets/stripe-key`) and the console's address from
`HATCHYARD_CONSOLE_PUBLIC_URL`. It makes, or keeps, a monthly and a yearly
price for each plan, and the webhook endpoint at
`https://console.example.com/api/stripe/webhook`. When it makes the endpoint
it writes the signing secret to `secrets/stripe-webhook-secret` (making the
folder, mode 0700, if needed). Run as root, it gives the folder and the file
to the owner of the console database, so the console can read them. Running
it again makes nothing new, and it never prints the key or the secret. If an
endpoint already exists, it lists any events the endpoint does not send.
If `HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET` is set, it writes no file and
says so: you keep that variable the same as the endpoint's signing secret in
the Stripe dashboard.

It runs in Stripe's test mode: it refuses a live key unless you add `--live`.
Run it with a test key first, and use `--live` only with the owner's OK.

**Set these in the Stripe dashboard.** billing-setup cannot set them:

- For failed subscription payments: when all retries fail, mark the
  subscription as **unpaid** (not canceled). The team then sees Needs your
  input and can update its card, rather than losing its plan.
- Keep retries on for failed payments (Smart Retries, or a retry schedule),
  so a declined renewal is tried again before the plan is marked unpaid.
- Nothing for the customer portal: the console never uses it, so leave it
  off.

**Plans.** Standard is $19 a month or $190 a year; Plus is $49 a month or
$490 a year. A year costs ten months. Customers never see sizes, CPU or
memory. Today each paid team gets its own server, of the size
`HATCHYARD_CONSOLE_DO_SIZE` sets.

**What a team admin sees.** A **Billing** link appears for team admins only.
Developers, contributors and other teams get "Page not found" on every
billing page.

| The team's plan | Status | What the Billing page says |
| --- | --- | --- |
| None yet | | Choose a hosting plan, and how often to pay. Back from Stripe without paying: "Nothing was charged." |
| Paid, payment being confirmed | Setting up | "Your payment is being confirmed. We set up your workspace as soon as it goes through; you can leave this page." |
| Active | Running | "Your plan renews on 12 Jan 2027." with **Change plan**, **Update card** and **Cancel plan**. |
| Cancelled for the end of the period | Running | "Your plan ends on 12 Jan 2027 and is not renewed. Choose Keep my plan to have it renew as usual." with **Keep my plan** and **Update card**. |
| A payment did not go through (Stripe still retrying, or retries over) | Needs your input | "Your last payment didn't go through. Update your card to keep your workspace running." with **Update card**. |
| Ended | Needs your input | "Your plan has ended. Choose a plan to keep your workspace running." |
| Enterprise | | "Your team is on Enterprise. Billing is arranged with us directly." No buttons. |

Members who are not admins see the same status on their workspace, with a
line that asks a team admin to act in Billing. Apps such as Hatch read the same status from
`/api/workspace`, with the workspace's gateway and MCP addresses (see
[Sign-in for MCP clients](#sign-in-for-mcp-clients)).

Everything about the plan is managed on the console's own pages. Stripe's
customer portal is not used, and no Stripe script is loaded: payments and
new cards are entered on Stripe Checkout's page.

- **The card on file** shows as, for example, "Visa ending in 4242".
  **Update card** opens a Stripe Checkout page that saves a card and charges
  nothing. When the admin comes back, or when Stripe's webhook says so,
  that card becomes the default for the team's invoices and for its plan.
  If a payment had not gone through, the console tries it again with the
  new card at once. The console stores nothing about the card.
- **Invoices** lists the team's invoices, newest first, 20 at a time with
  **Load more**: the date, the period it pays for, the amount and its
  status (Paid, Due, Not paid or Cancelled). **View** and **PDF** open
  Stripe's invoice page and its PDF in a new tab.
- **Change plan** shows the plans; choosing one shows the new price and when
  it starts before anything changes. Plans are paid up front: Stripe
  invoices every switch at once. On the same billing interval, a dearer
  plan is charged now for the difference for the rest of the period, and
  starts once that is paid. A cheaper plan starts at once with nothing
  charged; the unused part of the dearer plan becomes credit on the team's
  Stripe account and is credited on the next invoice (and the ones after,
  if any is left). A switch between monthly and yearly starts a new period
  at once and is charged now for the difference, less a credit for the
  unused part of the current plan. If a payment does not go through, the
  plan stays as it was. A switch to the plan the team is on is refused. While a payment has
  not gone through, the team updates its card first.
- **Cancel plan** asks first, then sets the plan to end at the end of its
  period. Nothing more is charged, and the workspace runs until then.
  **Keep my plan** undoes it, and is offered only while the cancel is
  pending.

Stripe's webhook stays the source of truth: after an action, Billing says
"Updating…" until Stripe's event has brought the change. Every change is
recorded in the audit log, without card details.

**Emails.** Each time a plan's payment is declined, every team admin gets
"Your Hatchyard payment didn't go through", with a link to Billing. The
console's admin (`HATCHYARD_CONSOLE_ADMIN_EMAIL`) gets an email when a paid
server still could not be created after 4 tries.

**Refunds are made by hand** in the Stripe dashboard. The console never
refunds a plan and never changes a plan because of a refund.

**Health.** Billing raises these problems on the admin Health page. Each is
sent to Sentry once while it lasts, when the console has a Sentry DSN:

| Problem | What to do |
| --- | --- |
| Paid server not created yet, retrying | The console tries again after 5, 15 and 45 minutes, then every hour. Read the reason; fix ordering (token, limits, region). |
| Paid server slow to set up | A paid server is not ready 2 hours after the payment. Check its order in Admin → All ordered servers. |
| Payment with no server ordered | A paid checkout has had no server ordered for 15 minutes. The console tries again every 5 minutes; read the reason and fix ordering. |
| Second server for one order | Two servers carry one order's tag. Delete the extra one. |
| Team paid twice; refund one in Stripe | A team with a plan paid again (two tabs, say). Cancel the new subscription and refund it in the Stripe dashboard. |
| Payment does not match its checkout | A payment's reference does not match the checkout the console started, so nothing was applied. Check it in the Stripe dashboard. |
| Subscription to a plan this console does not know | A subscription is on a price without the console's lookup key for its plan. Nothing is applied and the team keeps the plan it had; check the price in Stripe. |
| Stripe price does not match the plan | A price's amount differs from the plan's, so checkouts and plan changes on it are refused. Run billing-setup. |
| Stripe sends a different API version | Events are still processed. In the Stripe dashboard, delete the webhook endpoint, then run billing-setup to make it again at the console's version. |
| Plan unpaid; workspace still running | All retries failed. See "Not built yet". |
| Plan ended; workspace still running | The plan was cancelled or ended. See "Not built yet". |
| Email waiting: mail is not set up | Set up mail; the waiting emails are then sent. |
| Some emails could not be sent | An email was given up after 12 tries. |

**Go live.** In this order:

1. Put the key in `secrets/stripe-key`, readable only by the console's user
   (`chmod 600`, owned by that user).
2. Run `hatchyard console billing-setup` with a test key first.
3. In the Stripe dashboard, set failed payments to mark the subscription
   unpaid once all retries fail, with retries on.
4. Restart the console. The log lists billing among the features on.
5. Make a test purchase with one of Stripe's test cards, and check that the
   workspace is made.

For real payments, repeat with the live key and `--live`, with the owner's
OK.

Not built yet: stopping the apps of a workspace whose plan is unpaid or has
ended (planned: 14 days after the payment stopped or the plan ended). Its
data is never deleted automatically: a stopped workspace keeps it, and
choosing a plan again starts the apps. Until the stop is built, such a
workspace keeps running; Health lists it, so you can stop or remove it by
hand. When a plan cancelled
for the end of its period ends, the workspace keeps running and shows Needs
your input.

## Domain buying

Team admins can buy a domain from the console and point it at one of their
apps. The console registers it with the registrar (Name.com), writes its DNS
records and adds it to the app, so there are no records to create by hand.
It is off until you set it up, and with it off every domain page answers
"Page not found".

**Turn it on.** Domain buying needs billing, because customers pay for
domains through Stripe. It needs no variables: it turns on when both of these
files are in the `secrets` folder next to the database (`/data/secrets` in the
image), readable only by the console's user (`chmod 600`):

| File | What it holds |
| --- | --- |
| `secrets/registrar-user` | The registrar's API username. |
| `secrets/registrar-token` | The registrar's API token. It is read from the file and never printed. |

With neither file, domain buying is off. With only one, the console does not
start, and says which one is missing. The console also does not
start if the files are there but [billing](#billing) is not
(`secrets/stripe-key` and `secrets/stripe-webhook-secret`).

Three variables override the defaults, and most consoles need none of them:

| Variable | What it does |
| --- | --- |
| `HATCHYARD_CONSOLE_REGISTRAR_USER` | The registrar's API username, instead of `secrets/registrar-user`. |
| `HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE` | A file holding the registrar's API token, instead of `secrets/registrar-token`. Never put the token itself in a variable. |
| `HATCHYARD_CONSOLE_REGISTRAR_SANDBOX` | `true` (the default) uses the registrar's sandbox, where nothing is really registered and no real money moves. `false` registers real domains. |

**Sandbox and live go together.** The registrar's mode must match Stripe's,
or the console does not start and says why:

| Stripe key | Registrar | |
| --- | --- | --- |
| test (`sk_test_`, `rk_test_`) | sandbox (the default) | Starts. Test cards, nothing registered. |
| live (`sk_live_`, `rk_live_`) | live (`HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=false`) | Starts. Real cards, real domains. |
| live | sandbox | Refused: customers would pay for domains that are never registered. |
| test | live | Refused: real domains would be registered without real payment. |

At start the log says `domain buying is on (registrar sandbox)` or
`domain buying is on (registrar live)`.

Before you switch to the live registrar, buy one domain in Stripe test mode
with the registrar sandbox, and get the owner's OK.

**Stripe.** Domain purchases arrive on the same webhook as billing. The
console also listens for `charge.refunded`. An endpoint made by
`hatchyard console billing-setup` before domain buying existed does not send
it: add `charge.refunded` to that endpoint in the Stripe dashboard.
billing-setup lists any events an existing endpoint is missing.

**What a team admin sees.** A **Domains** link appears for team admins only.
Developers, contributors and other teams get "Page not found" on every
domain page, and another team's domain or order is never shown.

1. Search for a name, for example `example.com`. The console shows up to 10
   names that can be bought, each with its price for one year. A team may
   search 30 times in 10 minutes. Premium names, names under the workspace
   domain and names the registrar does not sell are not offered.
2. Choose a name, how many years to buy it for (1 to 5), fill in the
   contact details the registrar needs, and choose the app it should point
   at (or none for now). The yearly price is what the registrar charges a
   year plus 20% or $5, whichever is more, rounded up to the next dollar
   less one cent: a name that costs $10.99 is sold for $15.99 a year, and
   for $47.97 for three years. Some endings can't be registered for that
   many years; the page then says so and nothing is charged. If the price
   changed since the search, the page shows the new one and nothing is
   charged.
3. Pay on Stripe's page. Back in the console the domain says **Setting up**
   while it is registered and pointed at the app, which usually takes a few
   minutes. It then says **Running**. A domain that points at no app says
   **Needs your input** until an admin chooses one on its page.

Only one team can buy a name at a time, and a team never receives a domain
another team holds.

**Refunds.** If the registrar refuses the name or keeps failing, the console
refunds the payment in full, and the Domains page tells the admin: "We
couldn't register example.com, so we refunded your payment in full." Refund
tries repeat until Stripe takes them. A refund made by hand in the Stripe
dashboard for a domain the console registered does not remove the domain: it
is listed on the admin Health page, so you can decide what to do. The Health
page also lists orders that need you, such as a registration that gave up, a
refund Stripe keeps refusing, or a domain that could not be pointed for an
hour.

If you turn domain buying off while orders are open, nothing new can be
bought, and the console still settles the open orders: a paid order is
refunded in full, refunds already under way are tried again, and an order
caught in the middle of registering is listed on the Health page for you to
check.

**Renewals.** A bought domain renews on its own, one year at a time, about
30 days before it expires. Its page says "Renews on 10 Feb 2027 for
$17.99.", and the buy page shows the yearly renewal price next to the
purchase price. 30 days before the renewal date the team's admins get one
email: "example.com renews on 10 Feb 2027 for $17.99", with how to turn
auto-renew off. The price is quoted again for that email, and the renewal
never charges more than it: if the registrar's price rose since, the
console absorbs the difference (logged, and noted in the audit line); if
it fell, the lower price is charged. The renewal is charged to the team's billing card (the
plan's card, else the default card on Billing), or the card the domain was
bought with if there is none; checkout saves that card and says so.

Before charging, the console reads the domain at the registrar: it must
still be on the account and expire on the date the renewal was made
against. A domain renewed some other way (by hand, say) is recorded as
such and not charged. Then the card is charged, and the domain is renewed
at the registrar only once the payment went through. A renewal is never
made or charged twice: one renewal order per domain at a time, a claim
with a lease on its charge and a claim on its renewal in the database
(safe with two consoles), and the registrar is asked to renew only while
the domain still expires on the order's date. A charge whose answer was
lost, or that Stripe is still processing, is looked up at Stripe (by its
payment intent, else by the order's id in its metadata), never sent again;
while its outcome is unknown the order stays open, nothing new is charged,
and after an hour it is listed on the admin Health page. Renewal orders
waiting for their charge are settled whatever auto-renew and domain buying
are set to: a charge that went through after auto-renew was turned off, or
with domain buying off, is refunded in full. A renewal already paid for
finishes even if auto-renew is then turned off, and the domain's page
says so.

If the registrar refuses a renewal (before the charge, or after it, when
the payment is refunded in full and the page and email say "You were
charged and refunded"), the console stops trying on its own,
keeps the Health problem open, and emails the team's admins once. Turning
auto-renew off and on again starts the tries again. A renewal price that
moved between the quote and the renewal is refunded and quoted again.

A declined card is tried again at most once a day, and at most 8 times.
After the 8th decline, or at once after a hard decline (a lost, stolen,
expired or closed card, a card that is not supported, "do not honor",
fraud, and similar), that card is not charged again until the team's card
changes. A card Stripe no longer has is treated the same way, and the
page asks for a new payment method. Any other failure (the registrar or Stripe not answering) is
tried again an hour later, then after 2, 4, 8 and then every 12 hours,
until 30 days after the expiry date. While it fails:

- the domain's page says why, for example "Expires on 12 Mar 2027 —
  renewal failed, update your payment method", with a link to Billing;
- the team's admins get an email at 30, 14, 7 and 1 days before expiry,
  once each (a declined payment or a refusal at once, a failure on our
  side after two tries);
- the admin Health page lists it until it renews.

A team admin can turn **auto-renew** off on the domain's page. The console
then never renews or charges for it, and the team's admins get an email at
30, 14, 7 and 1 days before it expires instead. Turning it back on renews it
at the next sweep when it is within 30 days of expiry (after a declined
card, once the day's wait is over).

**Expired domains.** A domain that passes its expiry date without renewing
gets one email to the team's admins that day. Once it will not be renewed
(auto-renew is off, or 30 days have passed since it expired) it shows as
**Expired** on its page and in the Domains list, and the console stops
trying to renew it. Its row is kept, and its DNS records and its app's
routes are left as they are. While it is still within the 30 days, turning
auto-renew back on renews it.

Not built yet: editing a domain's DNS records or name servers, and
transfers.

## Finish setup

An app whose first admin is made in its own web page (Uptime Kuma) stays
private after install. On its page, the person who installed it or a team
admin chooses **Finish setup**: the stack's gateway opens the app's own
setup page for them alone, for at most 30 minutes, at
`https://hatchyard-setup.<domain>/`. They make the admin there, come back
and choose publish, which ends the session and gives the app its address.
Publish asks the app first whether its admin exists, and refuses while it
does not: the app stays private until then.

A stack opens one setup page at a time; opening another ends the one
before, and the app page says which app's setup page is open. Entering
clears the setup host's storage and cache and expires the cookies an
earlier setup left there, and only cookies the app set during its session
are sent to it.

One limit remains: a tab of an earlier setup page left open keeps running
on the same origin, and once a new setup page is opened its requests carry
the new session's cookie too. Close a setup tab when you are done with it.
A host per session (`hatchyard-setup-<id>.<domain>`) would remove this, but
needs a certificate per host; that is later work.

## Sleeping apps

To keep a server's memory for the apps people use, an app nobody visits
for its sleep time (30 minutes for most apps) is stopped, and the next
visit starts it again: the visitor sees "Starting <app>…" for a few
seconds to a minute, and the page opens the app by itself. Nothing has to
be pressed, so the console has no button for it. The gateway reports the
app as **sleeping** while it is stopped, with its sleep time and where it
comes from (its recipe, or always on); the console shows them read-only.

Some apps are always on: websites (category website, cms or web-app),
apps that work with nobody on their page (they say `sleep: never` in their
recipe, see [writing-a-recipe.md](writing-a-recipe.md)), apps built from
source, databases, and apps another app of the stack calls. A shared
database never sleeps; an app's own database sleeps with its app.

What counts as a visit: any request to the app's addresses except `HEAD`
and `OPTIONS`. The server's own health checks do not count. An outside
uptime monitor that sends `GET` does count, and keeps the app awake.

Sleeping is on for servers with a domain; on a server reached by its IP
address apps are not served, so nothing sleeps.

## Test runs

This section is for the people who run Hatchyard. A test run makes a
throwaway server the way a team's server is made, installs every app in the
catalog on it one at a time, checks each one answers, and deletes the
server. It tells you which apps or which part of server setup broke with a
release, before a customer finds it. It is never a gate: CI, releases and
deploys do not wait for it.

**When a run starts.** Only when [ordering servers](#order-a-server) is set
up, since a run uses the same DigitalOcean token:

- every night at the quiet hour (04:00 UTC by default);
- once, within a minute, when the console runs a release or a catalog
  (the recipes it was built with) that no run has tested yet;
- when a site admin presses **Run now** on **Test runs**.

At most one run goes at a time. At most two runs a day start on their own,
and three more with Run now (both counted over the last 24 hours).

**What a run does.**

1. Makes one server with a 10 GB data disk, on the console's release, with
   the same first-boot script, name and recovery key steps as an ordered
   server. The server and its disk carry their own tag and name,
   `hatchyard-testrun-<run id>`: a run never touches anything else, and an
   ordered server's tag is never used.
2. Waits for it to register (at most 45 minutes), recording when it was
   made, first booted, registered, and when its gateway answered healthy.
3. For every recipe: creates the app with its defaults (secret settings,
   such as an admin password, are made up for the run and sent as
   credentials, never stored), installs it (the apps it requires come with
   it), waits up to 12 minutes for Running, then asks its address over
   HTTPS until it answers below 500 (up to 4 minutes). It records the time
   to Running, the address's status, memory and CPU, and for an app that
   failed the last 20 lines of its log, with anything that looks like a
   password, key, token or address with a user in it hidden. Then it
   removes the app with its data. Databases that other apps require are
   tested through those apps, and apps that need a credential the run does
   not have are skipped.
4. Checks from the console that ports 6443 and 10250 do not answer, and
   that the server's agent checked in.
5. Deletes the server, its disk and its DNS names.

A run is stopped and its server deleted at 2 hours whatever it is doing.
If the console restarts in the middle, the run is marked interrupted and
its server deleted; every minute the console also deletes any server or
detached disk with the test run tag that belongs to no run going.

A test server is not a workspace: it has no install, order or bill, and no
customer page, fleet list, server check or upgrade sweep sees it.

**Results.** Site admins see **Test runs** in the admin menu: every run,
newest first, with why it ran, the release, its result, the app counts,
how long it took and its estimated cost. A run's page shows the setup
timings, the server checks and every app's result: Passed, Install failed,
Stopped running, Address failed, Timed out or Skipped. When an app that
passed the run before fails, or a run's server does not set up, a problem
opens on **Health**; it closes when the next run passes.

**Upgrades wait for a passed run.** While test runs are on, the console's
upgrade sweep does not move ordered servers to a new release until a run on
that release has passed; then it upgrades them one at a time as before. The
Test runs page says which it is. With test runs off, upgrades go as soon as
the console runs the release.

**Settings.**

| Variable | Default | What it does |
| --- | --- | --- |
| `HATCHYARD_CONSOLE_TESTRUNS` | `on` | `off` starts no new run. A run already going still has its server deleted. |
| `HATCHYARD_CONSOLE_TESTRUN_HOUR` | `4` | The UTC hour of the nightly run, 0 to 23. |
| `HATCHYARD_CONSOLE_TESTRUN_SIZE` | `s-4vcpu-8gb` | The test server's size. |

**Cost.** A run takes about one to two hours on an `s-4vcpu-8gb` server
(about $0.07 an hour with its disk), so about $0.15 a run and $5 to $10 a
month at two runs a day. The page's estimate rounds each run up to whole
hours.

**Not yet: the upgrade variant.** A second kind of run is planned that makes
the server on the previous release, installs a few apps, upgrades the
server to the console's release the way the **Upgrade server** button
does, and checks the apps still run and their data is still there. It
would run once per new release, not nightly, and share the limits above.

## Server problems (operators only)

This section is for the people who run Hatchyard. Nothing here is shown to
customers: they only ever see their apps running, starting or asleep.

Each gateway runs a health check every minute and keeps a list of the
problems that last on its server:

| Kind | What the gateway sees | What it tries first |
| --- | --- | --- |
| `app_failed` | An app is failed. | Asks the agent to apply the app again. |
| `app_not_ready` | An app runs, but a workload is not ready (crash-looping, say) for 5 minutes. | Asks the agent to apply the app again. |
| `wake_timeout` | A sleeping app did not start again within 10 minutes of a visit. | Starts it again, once. |
| `backup_failed` | A backup item failed twice in a row. | After the first failure, asks for one more backup of the item. |
| `node_memory`, `node_disk` | A node reports MemoryPressure or DiskPressure (the kubelet's own limits, about 90% used). | Nothing. |
| `node_not_ready` | A node is not Ready. | Nothing. |
| `data_not_ready` | A shared database instance in `hatchyard-data` is not ready. | Nothing. |
| `data_connections` | A shared PostgreSQL or MySQL uses more than 80% of its `max_connections`. It clears once under 70%. The agent counts the connections every minute (the gateway may only read the cluster) and sends counts and login names only; the detail names the busiest apps. If the agent's count is more than 5 minutes old, the problem neither starts nor clears. | Nothing. |
| `data_disk_missing` | The server was set up with a data disk ([install.md](install.md#a-data-disk)), and the disk is not mounted, lost Hatchyard's marker, or no longer holds k3s's storage. The agent looks every minute; a look more than 5 minutes old neither starts nor clears it. | Nothing: k3s is held stopped rather than write to the root disk. |
| `data_disk_full` | The data disk is over 85% full. It clears once under 80%. | Nothing. Grow the disk, then run `sudo hatchyard grow-data`. |
| `build_platform` | A build failed for a reason of the platform: its Job could not be started, it ran too long, its pod was evicted, or the hand-over to ArgoCD gave up. It lasts until a build of the same repository works, or a day. | Nothing. |
| `image_cleanup` | The registry's daily image cleanup failed 3 times in a row, so old app images stay and its disk keeps filling. No app is affected. | Nothing. The detail says what to do (renew the registry's settings with `hatchyard add registry`, and restart it at a quiet time). |

"Apply again" is an upgrade request to the revision the app runs, queued
under the key name `hatchyard-health`: at most once an hour for each app,
once for each problem, and never while a person's own install, upgrade or
remove for the app waits or runs. What the gateway tried is written in the
problem's detail.

Left out, because they reach the customer elsewhere: their own build
failing (their Dockerfile, their tests), a scan their policy blocks, their
DNS or their own domain. Apps built from source (template installs) are
left out too: whether they run is their code's.

A problem that is still there 15 minutes after it was first seen is sent
to Sentry once, when the gateway has a Sentry DSN, tagged with the install
id, app id, recipe and kind and nothing else. It clears when the gateway
no longer sees it. Set `HATCHYARD_PROBLEM_AFTER` (such as `30m`) on the
gateway to change the 15 minutes. The list is kept in memory, so a
restart of the gateway starts it afresh.

`GET /api/health/problems` (operator key; observer and agent keys are
refused) returns the open problems, oldest first, then those cleared in
the last day:

```json
[
  {
    "id": "p-3f2a1b0c9d8e-1796810400",
    "kind": "app_failed",
    "install": "4bdc91a27e60720c6f73f6882e821976",
    "app": "812833834b85aa43f6db27bd6c55fe74",
    "recipe": "open-webui",
    "since": "2026-12-09T10:00:00Z",
    "detail": "chat is failed. The gateway asked the agent to apply it again at 2026-12-09 10:00 UTC (request 2b97c62f780e241646208c23d66e07f0).",
    "cleared_at": null
  }
]
```

`id` stays the same while the problem lasts; a problem that clears and
comes back has a new one. `install` is the gateway's install id, `app` and
`recipe` are empty when the problem is not about one app, and `cleared_at`
is null while the problem lasts. The gateway client's `Problems` method
reads it.

### Recent log lines and request IDs

Every request to the gateway has a request ID: 16 lower-case hex
characters. A caller may send its own in `X-Request-ID`; anything that is
not exactly that shape is ignored and a new one is made. The gateway sends
the ID back in `X-Request-ID`, and every line it logs for the request
carries it as `request_id`. Work the request starts keeps the same ID: an
install request (the agent logs it and sends it back on its reports), a
build, and the calls the gateway makes to Gitea, ArgoCD, Jenkins and the
other tools. To follow one click from the console to the box, search the
gateway's and the agent's logs for its `request_id`.

Each failed deploy, upgrade, remove, build, scan, hand-over, backup, sleep,
wake or tool call is one line at Error with what it was about, as far as
it applies: `kind`, `app` (the app's id), `app_name`, `recipe`, `install`
(the gateway's install id), `request_id` and `err`. A panic in a request
or a background worker is one Error line with `kind` `panic` and the stack;
the gateway answers 500 or starts the worker again, and keeps running.

`GET /api/logs/recent` (operator key; observer and agent keys are refused)
returns the gateway's last Error lines, newest first, from memory: the last
1000 Warn and Error lines are kept, so a restart starts afresh. Add
`level=warn` for the warnings too, and `limit` (1 to 500, default 100) for
fewer or more:

```json
[
  {
    "time": "2026-12-09T10:00:00Z",
    "level": "error",
    "msg": "an install request failed",
    "request_id": "0123456789abcdef",
    "app": "812833834b85aa43f6db27bd6c55fe74",
    "recipe": "open-webui@0.6.5",
    "kind": "deploy",
    "err": "chat did not become ready within 10m0s",
    "attrs": {"app_name": "chat", "install": "4bdc91a27e60720c6f73f6882e821976", "install_request": "2b97c62f780e241646208c23d66e07f0"}
  }
]
```

Secrets are hidden the same way as in the log itself, and email and IP
addresses are hidden too. The fields that do not apply to a line are
empty; `attrs` holds the line's other fields, as text. The gateway
client's `RecentLogs` method reads it.

## The Needs you queue (API for apps)

Each team has one queue of things that need a person: approvals, tasks and
questions. The console owns it; apps such as Hatch read and change it at
`/api/needs`, beside `/api/workspace`. Nothing in it is ever deleted: a
closed item stays, and every create, close, reopen, assign and decide is
recorded with who did it and whether the assistant did.

**Sign-in.** A person's access token needs the scope `hatchyard:needs`
(ask for it with the other scopes at sign-in). For an app's assistant, the
app exchanges the person's token for a short assistant token (RFC 8693) and
gives only that to the assistant:

```sh
curl -u hatch:$CLIENT_SECRET https://console.example.com/api/oauth/token \
  -d grant_type=urn:ietf:params:oauth:grant-type:token-exchange \
  -d subject_token=$PERSON_TOKEN \
  -d subject_token_type=urn:ietf:params:oauth:token-type:access_token \
  -d scope=hatchyard:needs.assist
```

```json
{"access_token":"hya_…","issued_token_type":"urn:ietf:params:oauth:token-type:access_token",
 "token_type":"Bearer","expires_in":600,"scope":"hatchyard:needs.assist"}
```

The client must be the one the person's token was issued to. The assistant
token is for the same person and team, lasts at most 10 minutes (never past
the person's token, membership or sign-in), has no refresh token, works only
on `/api/needs`, and cannot be exchanged again. Revoking the person's token
ends it too.

**Calls.** Every answer is JSON and never cached. Errors are
`{"error":"code","message":"plain words"}`. Each token may make 120 calls a
minute.

| Call | What it does |
| --- | --- |
| `GET /api/needs?scope=team` | Open items, oldest first. `scope=me` gives the items assigned to you or waiting for your decision. Sends an `ETag`; send it back in `If-None-Match` to get 304 when nothing changed. |
| `POST /api/needs` | Add an item: `{"kind":"task","title":"Fix the footer","link":"/chat/12","assignee":"12"}`. 201 with the new item. With a `source_ref` it is idempotent: a repeat gets 200 and the first item. |
| `GET /api/needs/{id}` | One item, open or closed. An app reads an approval's decision here before it acts. |
| `POST /api/needs/{id}/done`, `/dismiss` | Close a task or question, with an optional `{"reason":"…"}`. |
| `POST /api/needs/{id}/reopen` | Open a closed task or question again. |
| `POST /api/needs/{id}/assign` | `{"assignee":"12"}`, or `""` for anyone on the team. |
| `POST /api/needs/{id}/decide` | `{"decision":"approve"}` or `"decline"`, on an open approval. A change's approval (`source_ref` `change:<workspace>:<n>`) needs `"reason"` to decline: its requester reads it. Other approvals take no reason. Deciding a change also needs a recent sign-in: if the sign-in behind the token is more than 15 minutes old, the answer is 403 `step_up_needed` with `"link"`, the change's page in the console. Send the person to that link, or sign them in again with `prompt=login` and retry with the new token. |
| `GET /api/needs/closed?days=7` | Items closed in the last 1 to 90 days, the last closed first. |

An item looks like this (member ids are the `sub` of the sign-in; times are
UTC):

```json
{"id":"5f0c2a9e41d7b3c8a6e2f019","kind":"approval","title":"Publish change 12",
 "link":"https://hatch.example.com/previews/12","source":"hatch","source_ref":"change-12",
 "created_by":"12","created_by_assistant":false,"assignee":null,"approvers":["12"],
 "state":"open","closed_by":null,"closed_by_assistant":false,"closed_at":null,
 "reason":"","created_at":"2026-12-11T10:00:00Z"}
```

**Rules.** The console checks every one, on the token's team only; an item of
another team is 404.

- `source` is the client the token was issued to, never taken from the
  request. Only a registered source (today `hatch`) may add approvals and
  questions, or set `source_ref` and `approvers`. Approvers must be members
  of the team.
- A title is one line of plain text, at most 120 characters. A link is an
  `https` address or a path starting with `/`.
- A person may add tasks, close any task or question, reopen and assign.
- The assistant may add tasks and questions, at most 5 open at once per
  team (409 `assistant_limit`). It closes only items it added, and must give
  a reason (400 `reason_required`). It never assigns, reopens or decides
  (403 `assistant_cannot_decide`), never asks for an approval, and never
  sets `source_ref`. A `source_ref` already used by an item of another kind
  is 409 `source_ref_taken`. Assistant tokens share the call limit of the
  person's token they came from.
- Only an approver decides an approval, and only while it is open. An
  approval is never marked done; only the app that asked for it withdraws
  it, with `dismiss` and a reason.
- When a member asks to use someone's personal credential for an app, the
  console adds an approval for the owner (`source` `hatchyard`, linking to
  Credentials). Deciding it in the queue approves or declines the request,
  and approving or declining on the Credentials page closes the item. When
  the request goes some other way (the app is removed, say), the item is
  closed the next time it is read.
- When a caller that may only propose changes (`gitea:propose`, as a
  contributor's AI has) opens a pull request through a server's gateway,
  the console adds an approval for the team's admins within about 2
  minutes: "Review pull request team/site#3", `source` `hatchyard`,
  `source_ref` `gitea-pr:team/site#3`, linking to the pull request in Gitea
  (no link when Gitea's address is made from the server's IP). It is
  reviewed in Gitea, not decided in the queue (409 `cannot_decide`): merged,
  the item closes as approved; closed without merging, it is dismissed. The
  console reads each server's list (`GET /api/admin/gitea-proposals`, see
  [install.md](install.md#proposed-pull-requests)) every 2 minutes with the
  operator key it keeps; a server older than the list is skipped.

## Sign-in for MCP clients

MCP clients (Claude, Claude Code, any client that follows the MCP
authorization spec) sign in to a hosted server's gateway through the console
instead of holding an `hy_` key. The console is the authorization server;
each hosted gateway is a protected resource that trusts it.

**How a hosted server learns to trust the console.** When an ordered server
registers, and every 10 minutes after, the console sets the gateway's trusted
issuer with the server's operator key (`PUT /api/admin/trusted-issuer`): this
console's address as issuer, its token key set at
`/api/oauth/gateway-jwks`, the gateway's own address as audience, a numeric
install id, the key id prefix `at-` and the type `at+jwt`. It sends the
policy only when it differs, so the sweep changes nothing on a server that is
already right. Servers connected by hand (self-hosted) are told only once a
team admin turns sign-in on in the workspace's settings; until then they keep
working with keys. When such a gateway answers the setting with 404, the
console asks it which release it runs (`GET /api/install`): a gateway that
answers is too old, and the page names its release and the way to upgrade
it; one that does not is said to be unreachable at its saved address, as
after a move to a new domain.

**The flow** (RFC 9728, 8414, 7591, 8707, PKCE S256):

1. The client calls `https://yard.example.com/mcp` with no token and gets
   `401` with `WWW-Authenticate: Bearer realm="hatchyard",
   resource_metadata="https://yard.example.com/.well-known/oauth-protected-resource"`.
2. That document names the console:
   `{"resource":"https://yard.example.com","authorization_servers":["https://console.example.com"],"bearer_methods_supported":["header"],"scopes_supported":["hatchyard:gateway"]}`.
3. `GET /.well-known/oauth-authorization-server` on the console gives the
   endpoints.
4. The client registers itself: `POST /api/oauth/register` with JSON
   `{"client_name":"Claude","redirect_uris":["https://claude.example.com/callback"]}`.
   The answer (201) has a `client_id` starting `dyn-` and
   `"token_endpoint_auth_method":"none"`: public clients only, no secret.
   Redirect addresses must be `https`, or `http` on `127.0.0.1`, `[::1]` or
   `localhost` (any port matches, RFC 8252); no fragments, at most 8.
   Registration is limited to 120 an hour per address (per /64 for IPv6). A
   client nobody allowed is removed after 30 days, or sooner when 20,000 such
   clients wait (the oldest go first). A client the console removed must
   register again: the authorize page tells the person to remove and re-add
   the connector.
5. The browser goes to `/oauth/authorize` with `response_type=code`,
   `client_id`, `redirect_uri`, `state`, `code_challenge` (S256),
   `resource=https://yard.example.com/mcp` and an optional `scope`
   (`hatchyard:gateway`, or a list such as `gitea:read apps:read`). The
   resource must be a gateway of a hosted server in the member's team.
6. The member signs in and allows the app on the consent page. The code goes
   back to the redirect address with `state` and `iss`.
7. `POST /api/oauth/token` with `grant_type=authorization_code`, `client_id`,
   `code`, `redirect_uri`, `code_verifier` and `resource`:

```json
{"access_token":"eyJ…","token_type":"Bearer","expires_in":600,
 "refresh_token":"hyr_…","scope":"apps:read gitea:read gitea:propose"}
```

The access token is a JWT (`typ` `at+jwt`, ES256, key id `at-…`) with `aud`
the gateway's address, numeric `team_id` and `install_id`, `sub` the member
and `scope` the grants. It lasts 10 minutes. `grant_type=refresh_token`
(with `client_id`, `refresh_token`, and optionally `resource` and a narrower
`scope`) gives a new pair; each refresh token works once. `POST
/api/oauth/revoke` with `client_id` and a refresh token as `token` ends the
grant.

**Rules.** Grants are the member's role's (see Connect your AI) met with what
the client asked for. A code works once, for one minute, and only with the
same client, redirect address and verifier, and the same resource when the
token request names one (another is `invalid_target`); a second use ends
the grant. A refresh token sent twice within 30 seconds (two requests at
once) gets the same new refresh token both times; sent again later, it ends
the grant. A grant not used for 30 days ends, and none lasts more than 90.
While a moved server is being told its new address (up to 10 minutes),
the token endpoint answers 503 `temporarily_unavailable` and the grant is
kept. Errors found before the person has acted (an unknown resource, a
scope the role does not allow) show a page with a link back to the app,
never an automatic redirect. Disconnecting the app, leaving the team or a role change stops the
refresh token at once; the last access token ends within 10 minutes. The
audit log has every registration, consent, code, token and revocation, by id,
never the token.

**Hatch.** Hatch exchanges a person's token for a gateway token, with no
browser step. Registered apps sign people in without a consent page, so
only the apps listed in the code (today `hatch`) may ask for the scope
`hatchyard:gateway` or make this exchange; any other gets `invalid_scope`
at sign-in and `unauthorized_client` here. The person's token needs the
scope `hatchyard:gateway` (ask for it at sign-in):

```sh
curl -u hatch:$CLIENT_SECRET https://console.example.com/api/oauth/token \
  -d grant_type=urn:ietf:params:oauth:grant-type:token-exchange \
  -d subject_token=$PERSON_TOKEN \
  -d subject_token_type=urn:ietf:params:oauth:token-type:access_token \
  -d resource=https://yard.example.com \
  -d scope="gitea:read apps:read"
```

```json
{"access_token":"eyJ…","issued_token_type":"urn:ietf:params:oauth:token-type:access_token",
 "token_type":"Bearer","expires_in":600,"scope":"apps:read gitea:read"}
```

`scope` is optional: without it the token has everything the person's role
allows on that server. There is no refresh token: exchange again. The token
never outlives the person's token, membership or sign-in. A resource that is
not a hosted gateway of the person's team is `invalid_target`; a person's
token without `hatchyard:gateway` is `invalid_scope`.

Hatch finds the address to send as `resource` in `GET /api/workspace` (a
token with `hatchyard:team`), under `workspace`:

```json
{"workspace":{"status":"Running","line":"Your workspace is running.",
 "gateway_url":"https://yard.example.com","mcp_url":"https://yard.example.com/mcp"}}
```

`gateway_url` is exactly the value the exchange takes as `resource`: pass
it unchanged. `mcp_url` is that gateway's MCP endpoint, the address the
console's Connect your AI page shows. Every member sees both. Both are left
out while the team has no server, and while its server's gateway does not
take sign-in tokens yet (just ordered, or a hand-added server whose team
admin has not turned sign-in on). An address made from a server's IP is
never given: the fields are left out instead.

## Private apps: who can open an app

An app's page has a **Who can reach it** card. A team admin chooses:

- **Anyone**, or **Team members only**: people sign in with their Hatchyard
  account first, and only members of the server's team get in.
- **Only these networks**, a checkbox that goes with either choice.
- Under Team members only: **Everyone on the team**, or **Only these
  people**, a list of the team's members to tick. Team admins can always
  open every app, so they are shown ticked; with nobody ticked, only the
  team's admins can open it.

Someone who leaves the team comes off every app's list of people on the
team's servers (retried until each server takes it), so an invite back
gives them nothing they had before.

Team members only needs sign-in on the server. A server you ordered has it
from the start. For a server you added by hand, a team admin turns
**Sign-in for AI apps** on in the server's settings first; until then the
card says so and links there. A server without a domain, or one too old to
know the choice, does not show it.

### Personal sign-in and roles inside an app

Some apps let each member sign in as themselves instead of sharing one
admin login. When an app can, its **Who can reach it** card shows
**Personal sign-in** and **Roles in <app>**.

- **Turning it on or off.** A team admin clicks **Turn on personal
  sign-in** (or **Turn off personal sign-in**). The app restarts for about
  a minute, so the page says so and asks again before anything is sent.
  Nothing turns it on by itself. The card then reads *Turning on…*, *On*,
  *Turning off…* or *Off*, and the page refreshes itself until the change
  is done. If it did not work, the card shows what happened as *Needs your
  input*, with **Try again**, which sends the same change again (or
  **Turn off** when the app says to turn it off and on again, and both
  buttons when the console cannot tell which way the change went). Other
  members see the state but no button.
- **Roles.** Each team member has a role inside the app: **Admin**,
  **Developer** or **Reader**. By default it is their team role, shown as
  *Team role (Admin)*, for example; a contributor's team role counts as
  Reader. A team admin can give anyone a different role for this app and
  click **Save roles**. Only the rows changed are saved, and the app does
  not restart: a new role applies the next time that person signs in to
  the app. Other members see the roles but cannot change them.
- **Open.** While personal sign-in is on, the app page's **Open** button
  takes you to the app's own sign-in, so you land inside the app as
  yourself. The console only follows an address on the app's own domain;
  otherwise Open goes to the app as before.
- **Emergency admin login.** The admin login Hatchyard made stays, as a
  way in when personal sign-in does not work. While personal sign-in is
  on, the app page calls it **Emergency admin login** and shows it to team
  admins only. While it is off, nothing changes.

**Gitea and Jenkins** have no app page, so the workspace's **Settings**
page has a section for each one that can do it, with the same parts:
the sign-in state and button, and each member's role. Everyone on the team
may sign in to them. Their **Open** links go to their own sign-in while it
is on. A server whose Hatchyard is older than this shows none of it.

### Request access

Someone on the team who is not on an app's list sees "You don't have
access" with a **Request access** link. It opens
`/access/request?install=<n>&app=<name>` on the console. Signed in, they
can say why (up to 500 characters) and send it. One request per person per
app is open at a time. Someone who is not on the server's team is asked to
get an invite from a team admin; the page shows nothing else about the
server.

The request goes to the team admins' **Needs your input**, and the admins
get one email for the requests of each five minutes. A team admin opens
the request and chooses **Approve** (for good, for 7 days or for 30 days)
or **Deny**, with an optional note. The person gets an email either way.
When access given for a time ends, the console takes the person off the
app's list within a minute and records "Access ended". Someone already on
the list for good keeps their place: an approval for a time does not end
it, and ticking someone on the card makes their access last. The card shows the
last 90 days of requests under **Access history**.

### How the server checks people (for operators)

Each server with sign-in gets its own app client at the console, named
`gw-<n>`, with a secret only that server and the console know. The
console sends it to the server with the sign-in settings and makes a new
secret when the server's operator key changes; the previous secret works
for 24 hours after. Turning sign-in off for a server stops its client and
signs out its people.

The client may only ask for `openid email hatchyard:team`, and only signs
in members of its own team; a member already signed in to the console is
not asked again. Its sign-in addresses are only the server's own app
addresses (`https://<app host>/.hatchyard/door/callback`): an app under the
server's domain, under the team's verified base domain, or on a domain the
team verified. The server reports them, and its team list is read, with
the client's secret (HTTP Basic), at most 60 calls a minute:

```sh
curl -u gw-12:$DOOR_SECRET 'https://console.example.com/api/door/members?install=12'
curl -u gw-12:$DOOR_SECRET -X PUT -H 'Content-Type: application/json' \
  -d '{"hosts":["crm.example.com"]}' 'https://console.example.com/api/door/hosts?install=12'
```

`hosts` answers the hosts it took and those it `refused`. When a team
removes a verified domain or changes a base domain, or a server moves to a
new domain, the addresses that no longer pass are dropped at once.

## Limits

- Sign-in: after 5 failed sign-ins for one email, or 20 from one address,
  within 15 minutes, more tries are refused with "try again later" until the
  window passes. A correct password does not clear the count early.
- Each account can try to add at most 10 installs and make at most 20 keys
  in any hour.
- The limits are kept in memory, so they reset when the console restarts.

The email limit has a trade-off: anyone who knows a person's email can fail
five sign-ins on purpose and make that person wait up to 15 minutes. It
protects passwords from guessing, at the cost of that delay.

## Trust

- The console holds the most sensitive data in a hosted setup: operator keys
  for many installs. They are encrypted at rest under the master key, and no
  page or request ever returns one.
- Whoever runs the console, and anyone with its volume (database and master
  key), can use every stored operator key. Only add an install to a console
  whose operator you trust with full control of that gateway.
- Sessions are random ids kept only as hashes, in cookies that are
  `HttpOnly; Secure; SameSite=Strict`. Sessions end after 12 hours idle and 7
  days at most. Every form has a CSRF token. Pages run no script and have a
  strict Content-Security-Policy. The Referrer-Policy is `same-origin`, so an invite link is sent only to the console itself.
- Every action is written to an audit log in the console's database: who, what
  and when, never keys or passwords.
- The agent widens nothing: it does what `hatchyard` on the box could already
  do, and only for the gateway it belongs to. It refuses work meant for another
  install, tools that are not in its own catalog, and settings the tool does
  not declare.
- Removing an install from the console deletes its stored key. It does not
  change the gateway: the operator key itself keeps working for anyone who
  still has it.
