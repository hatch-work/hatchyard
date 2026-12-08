# Automation hub

A no-code automation builder, ready to use: pick a trigger (a form answer,
a schedule, a webhook), add steps from hundreds of ready-made connectors,
and the flow runs on its own.

## What it sets up

One app, installed exactly as the app order page installs it:

- **automate** (Activepieces), named `<install name>-automate`, with its
  own database (pgvector) and job queue (Valkey) next to it in its own
  space. Nothing is shared with your other apps.
- Its first-run setup runs before it gets its address: Hatchyard makes the
  owner account, so nobody else can claim it.
- It is in the workspace's encrypted backups, and upgrades are never
  automatic.

No starter code, no Git repository and no build: there is nothing to
deploy but the app itself.

## After install

1. Open the app's page from the install's progress page (or under Apps)
   and copy the owner login it shows once, to you.
2. Sign in at the address on that page (usually
   `https://automate.<your domain>`) and change the owner's email and name
   under your profile.
3. Build your first flow, and invite other people from the platform's
   admin pages.

Read the app's own page in the marketplace for what to know about
Activepieces: which features are paid, how code steps are fenced in, and
how many flows run at once at each size.

## Removing it

Remove the install from its progress page: the app is removed and its
data is kept for a week, as for any app (or deleted at once if you tick
that box). If one app of a stack fails to install, the apps already
installed stay in place; the progress page says which one failed and why,
and Try again carries on from there.

## Tools

**What it offers your AI.** The gateway's apps tools: your AI can list the
app, read its state, addresses and settings, and install it again or remove
it. Activepieces itself offers no tools yet (see its own page for why).

**Left out on purpose.** Creating, editing and running flows, and the
connections that hold your other services' keys: a flow can hold a code
step, so it is not something an AI key should change.
