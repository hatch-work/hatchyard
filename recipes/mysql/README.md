# MySQL

The MySQL database, from its 8.4 long-term support line. Apps that require
it, such as Ghost, install their own copy; you rarely need it on its own.

- It has no public address. Only the app it was installed with can reach it.
- The app's password is generated at install and passed only to that app.
  The root account gets a random password that nobody keeps.
- Backups take a consistent dump with `mysqldump --single-transaction`, not
  a file copy.
- Patch releases of 8.4 apply on their own; a move to a new line never
  does.
- It is tuned to fit its size: the performance schema and the binary log
  are off, and the buffer pool grows with the size (128 MiB at small, 384
  MiB at medium, 2 GiB at large).

After install: nothing to do.

Why it is not verified yet: it runs as the image's mysql user with a
read-only filesystem, but we have not run this version on a test workspace
yet.

Telemetry: none. Licence: GPL-2.0.

## Tools

**What it offers your AI.** No tools of its own. Your AI sees it only
through the gateway's apps tools (status, logs, upgrade), like any app.

**Left out on purpose.** Any way to run queries. A database holds the app's
data and its users' password hashes and session keys, and a query tool would
read secrets and change data behind the app's back. That is never exposed.

**How they are tested.** There are no tools, so there is nothing to test. The recipe itself is checked by `hatchyard recipe check` and the shipped-catalog tests in CI.
