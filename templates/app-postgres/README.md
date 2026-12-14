# App from your Dockerfile, with a database

Your own app, built from the `Dockerfile` in your code and run as one
service at `https://<install name>.<your domain>`, with its own PostgreSQL
database next to it.

Your Dockerfile must start your server. Your server must listen on the
port in the PORT environment variable (8080 unless you EXPOSE another or
set port). Don't put a database inside it: a database in the app's container loses
its data on every release, has no backups, and cannot be seen. This
template's database is kept and backed up.

## What your code needs

The same as the `app` template:

- A `Dockerfile` at the top of your code, named `Dockerfile` with a
  capital D, built as it is. Code that runs on a server and has no Dockerfile is refused: "This is
  an app that runs on a server. Add a Dockerfile that starts it, or ask
  Hatch to write one."
- One server, listening on the port in `PORT`: the `port` input, else the
  first TCP port the Dockerfile EXPOSEs (from 1024 up), else 8080.
- Nothing that needs root: the app's pod runs as user 10001, with no
  extra privileges, and the install's space refuses any pod that would run
  as root. A Dockerfile that switches to `USER root` is refused as advice,
  before the build.

## The database

PostgreSQL runs from the `postgres` building block in the install's own
space and is never reachable from the internet. Your app reads its address
from `DATABASE_URL`, which Hatchyard writes on your server from the
database's own generated password. The password is never in Git, in the
template or in the console. The database is part of your workspace's
backups.

Add your own settings on the app's Environment page in the console, or ask
your AI; a restart loads them. Hatchyard sets `PORT` to the port the app
is served on, `PUBLIC_URL` to its address and `DATABASE_URL`; your own
variables cannot change them.

## Where the code comes from

Install it with your files (uploaded) or with the https address of a
public Git repository (`source_repo`). A repository is copied after the
install starts, so give the `port` input with it.

## Domains

Hatchyard owns the app's public addresses, not `deploy/`: to add a
domain, use the Domains page of the console or ask your AI. Hatchyard
checks the name is free and gets its certificate.
