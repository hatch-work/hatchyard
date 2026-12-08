# Twenty

Twenty is a customer relationship manager (CRM): one shared place for your
team's contacts, companies and sales deals, with notes, tasks, custom
fields, table and board views, and workflows. This recipe installs it with
its own PostgreSQL database and job queue (`valkey`) next to it.

## After install

1. Open the console's page for the app and copy the admin login it shows
   once. Hatchyard made this account and the workspace before the app got
   its address. Twenty closes sign-up once its first workspace exists, so
   nobody else can make one.
2. Sign in at `https://crm.<your domain>`, then change your name, email
   and the workspace name under Settings.
3. Invite your team under Settings > Members. Invites are emailed only if
   you bound an outgoing mail credential and chose `smtp` at install;
   otherwise copy the invite link Twenty shows.

## Good to know

- **Licence: some features are paid.** Twenty is AGPL-3.0, except files
  marked as enterprise, which are under a commercial licence. Single
  sign-on, row-level permissions, audit logs and more than five workspaces
  need a paid key from the Twenty company and are not part of this install.
- **Server and worker in one container.** Upstream runs a background
  worker as a second container. Here it runs beside the server and is
  started again if it stops. It sends emails and runs workflows, imports,
  exports and the timeline; if the log shows "worker stopped" again and
  again, those stop working until it recovers.
- **Mail.** Without it Twenty only writes emails to its log.
- **Telemetry is off** (`TELEMETRY_ENABLED`). Twenty still loads company
  icons and its app marketplace list from its makers' site.
- **Upgrades are never automatic.** Twenty releases several times a week
  and every release can migrate the database; read the notes, and
  Hatchyard takes a backup first.
- **Space.** Attached files live in the app's volume: 5 GB on small,
  20 GB on medium, 50 GB on large.

Why it is not verified yet: it runs as the image's own user (1000), but we
have not run this version on a test workspace yet.

## Tools

**What it offers your AI.** None yet. Your AI sees Twenty only through the
gateway's apps tools (status, logs, upgrade).

**Left out on purpose.** Twenty serves an API description for each
workspace at `/rest/open-api/core`, but only to a caller with an API key,
and making a key needs choosing a role by its label, which the bootstrap
cannot do reliably. A later revision could make the key and offer, in a
read group: find people, companies and opportunities; and in a write group
named `records`: add a note or a task to a record, and create a person.
Never exposed: deleting, merging or bulk-changing records; exports; members,
roles and API keys; connected email and calendar accounts (they hold
tokens to your mailboxes); workflows and logic functions, which run code
on the workspace; and webhooks, which send data out.

**How they are tested.** There are no tools, so there is nothing to test.
The recipe itself is checked by `hatchyard recipe check` and the
shipped-catalog tests in CI.
