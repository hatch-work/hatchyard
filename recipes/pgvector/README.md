# PostgreSQL with vector search

The PostgreSQL 17 database with the pgvector extension, which stores
vectors (lists of numbers that describe text or images) and finds the
nearest ones fast. Apps use it for AI features such as "find documents like
this one". It is installed with an app that requires it, in that app's own
space, and is never reachable from the internet.

## Good to know

- **The extension is there but off** until the app turns it on with
  `CREATE EXTENSION vector`. The database user owns the database, which is
  enough for that.
- **Backups** are a consistent `pg_dump`, taken before every upgrade.
- **Upgrades are never automatic.** A new PostgreSQL major version needs a
  dump and restore. The update bot follows pgvector releases for
  PostgreSQL 17 only.
- It runs as the image's postgres user (999) with a read-only filesystem.

Why it is not verified yet: we have not run it on a test workspace yet.

Licence: PostgreSQL (both PostgreSQL and pgvector).

## Tools

**What it offers your AI.** None. A database has no tools of its own; your
AI sees it only through the gateway's apps tools (status, logs).

**Left out on purpose.** Any way to run SQL. It would read and change
everything the app keeps.

**How they are tested.** There are no tools, so there is nothing to test.
The recipe itself is checked by `hatchyard recipe check` and the
shipped-catalog tests in CI.
