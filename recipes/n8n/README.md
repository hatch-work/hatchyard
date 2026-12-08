# n8n

n8n is a visual workflow builder: you connect apps and services with nodes,
and a workflow runs on a schedule, on a webhook or by hand. This recipe
installs n8n with its own PostgreSQL database next to it.

## After install

1. Open the console's page for the app and copy the owner login it shows
   once. Hatchyard claimed the owner account before the app got its
   address, so nobody else could.
2. Sign in at `https://flows.<your domain>`, then change the owner's email
   and name under Settings > Personal.
3. Invite other people under Settings > Users (sending invites by email
   needs mail settings; without them n8n shows an invite link to copy).

## Good to know

- **Licence.** n8n uses its own Sustainable Use License: you may run it for
  your own and your company's internal use, but it is not an open-source
  licence. Read it before offering n8n to others as a service.
- **Your workflows' credentials** are encrypted with a key Hatchyard
  generated at install. Backups include it; without it, restored
  credentials cannot be read.
- **Webhooks** are served at `https://flows.<your domain>/webhook/...`.
- **Telemetry and update checks are off** (`N8N_DIAGNOSTICS_ENABLED` and
  `N8N_VERSION_NOTIFICATIONS_ENABLED` are false).
- The generated owner password starts with `Hy7`, because n8n asks for a
  capital letter and a digit.

Why it is not verified yet: it runs as the image's node user, but we have
not run this version on a test workspace yet, and its licence is not open
source.

## Tools

**What it offers your AI.** None yet. Your AI sees n8n only through the
gateway's apps tools (status, logs, upgrade).

**Left out on purpose.** n8n's public API needs an API key that is made
only from a signed-in session, which the bootstrap cannot hold, so there is
no token for the gateway. A later revision could offer, in a read group:
list workflows and their last runs. Never exposed: running, creating or
editing workflows, because a workflow can hold a Code node that runs any
code on the workspace; and anything about credentials, which hold your other
services' keys.

**How they are tested.** There are no tools, so there is nothing to test. The recipe itself is checked by `hatchyard recipe check` and the shipped-catalog tests in CI.
