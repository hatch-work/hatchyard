# AnythingLLM

AnythingLLM is a private AI workspace: you add documents, notes and web
pages to a workspace, and chat with an AI model that answers from them. It
has agents, per-workspace document sets and multiple users. Documents,
their vectors and the chats stay in the app's own volume; only the
questions and the passages they need go to the AI model you choose.

## After install

1. Open the console's page for the app and copy the admin login it shows
   once. Hatchyard switched AnythingLLM to multi-user mode with this admin
   before the app got its address; until then it was open to anyone who
   reached it.
2. Sign in at `https://anythingllm.<your domain>`.
3. Choose your AI model under Settings > AI Providers > LLM, and enter
   that provider's key there, unless you bound a key at install. Any
   provider AnythingLLM supports works; the key is saved, encrypted, in the
   app's volume.
4. Make a workspace, upload a few documents and ask about them. Add other
   people under Settings > Users.

## Good to know

- **Your model keys are yours.** Bind a key at install, or type one into
  the app's settings. A key bound at install wins over one typed in the
  app, after the next restart.
- **Embeddings run locally.** By default AnythingLLM turns documents into
  vectors with a small model it downloads into the volume on first use, so
  your documents are not sent anywhere for that. This is why small has
  2 GB of memory.
- **Reading websites may not work.** Adding a web page by its link uses a
  headless browser that wants a Linux capability Hatchyard never grants
  (`SYS_ADMIN`). Uploading files and pasting text work; save a page as a
  file if its link fails.
- **Backups.** The app keeps its data in a SQLite file in its volume,
  which the backup copies while the app runs. Take a backup at a quiet
  moment before upgrading.
- **Telemetry is off** (`DISABLE_TELEMETRY`).

Why it is not verified yet: it runs as the image's own user (1000), but we
have not run this version on a test workspace yet.

Licence: MIT.

## Tools

**What it offers your AI.** None yet. Your AI sees AnythingLLM only
through the gateway's apps tools (status, logs, upgrade). The bootstrap
already makes an API key, which the gateway keeps for a later revision.

**Left out on purpose.** AnythingLLM describes its API only inside its
docs page (`/api/docs`), without operation names, so there is no
description to import yet. Good candidates for later, in a read group:
list workspaces, ask a workspace a question; and in a write group named
`documents`: add a text document to a workspace. Never exposed: users and
invites, system settings and `update-env` (they hold model keys), API key
management, and anything that deletes a workspace or its documents.

**How they are tested.** There are no tools, so there is nothing to test.
The recipe itself is checked by `hatchyard recipe check` and the
shipped-catalog tests in CI.
