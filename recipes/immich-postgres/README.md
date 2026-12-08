# PostgreSQL for Immich

The PostgreSQL 14 image that the Immich project publishes for itself, with
the VectorChord and pgvecto.rs extensions Immich uses for smart search and
face matching. Immich installs it for you; you do not need to install it on
its own.

- It has no public address. Only the app it was installed with can reach it.
- The password is generated at install and passed only to that app.
- Backups take a consistent dump with `pg_dump`, not a file copy.
- Upgrades are never automatic: a new PostgreSQL or extension version needs
  Immich's own upgrade steps, and a backup first.

After install: nothing to do.

Why it is not verified yet: it runs as the image's postgres user, but the
image writes its settings file at start, so its filesystem cannot be
read-only, and we have not run this version on a test workspace yet.

Telemetry: none.

## Tools

**What it offers your AI.** No tools of its own. Your AI sees it only
through the gateway's apps tools (status, logs, upgrade), like any app.

**Left out on purpose.** Any way to run queries. A database holds the app's
data and its users' password hashes and session keys, and a query tool would
read secrets and change data behind the app's back. That is never exposed.

**How they are tested.** There are no tools, so there is nothing to test. The recipe itself is checked by `hatchyard recipe check` and the shipped-catalog tests in CI.
