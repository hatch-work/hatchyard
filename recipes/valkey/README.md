# Valkey

Valkey is an open-source, in-memory key-value store. Apps
use it as a cache and as a job queue. This recipe is mostly installed for
you, by apps that require it (Immich and Paperless-ngx); each app gets its
own copy, in its own space.

- It has no public address. Only the app it was installed with can reach it.
- A password is generated at install and passed only to that app; you never
  need to type it.
- It keeps a snapshot of its data in its volume, so queued jobs survive a
  restart.

After install: nothing to do.

Why it is not verified yet: it runs as the image's own user with a
read-only filesystem, so it meets the rules, but we have not run this
version on a test workspace yet.

Telemetry: none.

## Tools

**What it offers your AI.** No tools of its own. Your AI sees it only
through the gateway's apps tools (status, logs, upgrade), like any app.

**Left out on purpose.** Any way to run commands. A queue holds the app's jobs
and sessions, and a command tool could read session tokens or run scripts
(`EVAL`) inside it. That is never exposed.

**How they are tested.** There are no tools, so there is nothing to test. The recipe itself is checked by `hatchyard recipe check` and the shipped-catalog tests in CI.
