# Activepieces

Activepieces is a no-code automation builder: you pick a trigger (a new
form answer, a schedule, a webhook) and add steps from hundreds of
ready-made connectors, AI steps and small code steps, and the flow runs on
its own. This recipe installs it with its own database (`pgvector`,
PostgreSQL with vector search) and job queue (`valkey`) next to it.

## After install

1. Open the console's page for the app and copy the owner login it shows
   once. Hatchyard made this account before the app got its address, so
   nobody else could claim it.
2. Sign in at `https://automate.<your domain>` and change the owner's
   email and name under your profile.
3. Invite other people from the platform's admin pages. Without mail
   settings, Activepieces shows an invite link to copy.

## Good to know

- **Licence: some features are paid.** This recipe runs the community
  edition, which is MIT. The same project has enterprise features (more
  than one project, single sign-on, roles, audit logs, API keys, Git sync
  and others) under a commercial licence; they need a paid plan from the
  Activepieces company and are not part of this install.
- **Code steps run in a sandbox without network.** Activepieces runs each
  code step in a V8 isolate (`SANDBOX_CODE_ONLY`), which needs no special
  rights. A code step cannot install npm packages or reach the network;
  connectors can. The other sandbox modes need privileges Hatchyard never
  grants.
- **One flow at a time on small.** The app and its worker share one
  container. Each running flow can use up to 1 GB of memory, so small runs
  one at a time, medium two and large four. Raise or lower it with the
  concurrency setting.
- **Webhooks** are served at `https://automate.<your domain>/api/v1/webhooks/...`.
- **Telemetry starts off** (`AP_TELEMETRY_ENABLED`); the platform owner can
  change it later under the platform's settings. Activepieces still fetches
  its connector list and flow templates from its makers' site.
- **Knowledge base and smart tool search** use the vector extension of its
  database, which Activepieces turns on itself.
- **Upgrades are never automatic.** Releases before 1.0 can change how
  flows behave; read the release notes, and Hatchyard takes a backup first.

Why it is not verified yet: it runs as user 1000, as upstream's own
non-root setup does, but we have not run this version on a test workspace
yet.

## Tools

**What it offers your AI.** None yet. Your AI sees Activepieces only
through the gateway's apps tools (status, logs, upgrade).

**Left out on purpose.** Activepieces publishes its API description at
`/api/v1/docs`, but without operation names, and API keys are a paid
feature: in the community edition the only token is a sign-in session
that expires after 7 days, which the gateway should not keep. With a key,
good candidates would be, in a read group: list flows, list a flow's runs
and read a run; and in a write group named `flows`: turn a flow on or off.
Never exposed: creating or editing flows and running them, because a flow
can hold a code step; connections, which hold your other services' keys;
users and platform settings.

**Running code, by design.** Code steps run code you or your team write,
inside the Activepieces pod. That pod has no Kubernetes credentials (no
service account token) and every Linux capability dropped, and the app's
space has Hatchyard's default network policy: it can reach the internet,
but not your other apps, the workspace's own services, private networks or
the cloud metadata address. So a code step can do what Activepieces itself
can, and no more.

**How they are tested.** There are no tools, so there is nothing to test.
The recipe itself is checked by `hatchyard recipe check` and the
shipped-catalog tests in CI.
