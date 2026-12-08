# Temporal

Temporal is an open-source workflow engine: apps hand it jobs that must run
later, on a schedule or for a long time (send this post at 9:00, retry this
upload for an hour), and it makes sure each one runs, even across restarts.
This recipe is mostly installed for you, by apps that require it (Postiz);
each app gets its own copy, in its own space, with its own PostgreSQL
database next to it.

- It has no public address and no web page. Only the app it was installed
  with can reach it.
- On first start it creates its tables in its PostgreSQL and a namespace
  named `default`, which is where apps run their jobs.
- Finished jobs stay in its history for 72 hours (the `retention` setting),
  then are deleted. The setting applies when the namespace is first made.

After install: nothing to do.

## Sizes

All of Temporal's services run in one process. On a test run it used 60 to
140 MB of memory with one app connected; its PostgreSQL about 140 MB
(its peak was 200 MB of its 256 MB on small).

| Size | CPU | Memory | Its PostgreSQL |
|---|---|---|---|
| small | 0.5 | 512 MB | 0.25 CPU, 256 MB, 2 GB disk |
| medium | 1 | 1 GB | 1 CPU, 1 GB, 10 GB disk |
| large | 2 | 2 GB | 2 CPU, 4 GB, 50 GB disk |

## Good to know

- **An older build, on purpose.** Temporal used to publish an "auto-setup"
  build that creates its own tables on first start; it stopped after
  version 1.29. Newer versions need the tables made by a separate tool
  before the server starts, and a recipe runs one container. So this recipe
  pins 1.29.7, the last such build, which is also what the Postiz project's
  own install uses (1.28). The update bot cannot move it to 1.30 or later;
  that needs a change to the recipe by hand.
- **No search server.** Upstream's example setup adds a separate search
  server for listing and searching jobs. Here that is kept in PostgreSQL,
  which allows at most three text search fields per namespace. The test
  fields the image would add are left out, so apps have room for theirs.
- **No admin web page.** Temporal's own web page is a separate program and
  is not installed.
- **Not verified yet.** It runs as the image's own user (1000), but we have
  not run it on a test workspace yet.

Telemetry: none.

## Tools

**What it offers your AI.** No tools of its own. Your AI sees it only
through the gateway's apps tools (status, logs, upgrade), like any app.

**Left out on purpose.** Temporal's API can start, stop and change any job
of the app that uses it. That is never exposed.
