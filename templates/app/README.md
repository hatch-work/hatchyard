# App from your Dockerfile

Your own app, built from the `Dockerfile` in your code and run as one
service at `https://<install name>.<your domain>`.

Your Dockerfile must start your server. Your server must listen on the
port in the PORT environment variable (8080 unless you EXPOSE another or
set port). Don't put a database inside it; pick the database option, which is kept
and backed up: install the `app-postgres` template instead.

## What your code needs

- A `Dockerfile` at the top of your code, named `Dockerfile` with a
  capital D (a `dockerfile` is refused, with a request to rename it).
  Hatchyard builds it as it is: it adds no build files of its own and
  never looks at your code's language. Code that runs on a server and has no Dockerfile
  is refused: "This is an app that runs on a server. Add a Dockerfile that
  starts it, or ask Hatch to write one."
- One server. One Dockerfile is one service. A database or another service
  comes from Hatchyard's own building blocks (the `app-postgres` template
  adds PostgreSQL), connected through settings such as `DATABASE_URL`, so
  the console can show how they connect.
- A port from 1024 up. The app is served on the port given in the
  install's `port` input; else on the first TCP port the Dockerfile
  EXPOSEs, such as `EXPOSE 3000`; else on 8080. Hatchyard sets `PORT` to
  that port, so a server that listens on `PORT` just works. A port written
  with a variable (`EXPOSE $PORT`) is not known before the build, so give
  the `port` input then. Hatchyard checks that the port takes a
  connection before it sends visitors to a new release.
- Nothing that needs root. The app always runs as user 10001, with no
  extra privileges: its pod says so (`runAsUser: 10001`, `runAsNonRoot`),
  and the install's space on the server refuses any pod that would run as
  root, whatever the image or your `deploy/` files say. A Dockerfile that
  switches to `USER root` is refused as advice, before the build: an image
  written for root usually fails when it starts as another user. Write
  files under `/tmp`, or in folders your Dockerfile gives to user 10001:
  files the image keeps for root can be read, not changed.

## Where the code comes from

Install it with your files (uploaded) or with the https address of a
public Git repository (`source_repo`). A repository is copied after the
install starts, so give the `port` input with it. There is no starter
code.

## Settings and secrets

Your app reads its settings from its environment. Add your own on the
app's Environment page in the console, or ask your AI; a restart loads
them. Hatchyard sets `PORT` to the port the app is served on and
`PUBLIC_URL` to its address; your own variables cannot change them.

## Domains

Hatchyard owns the app's public addresses, not `deploy/`: to add a
domain, use the Domains page of the console or ask your AI ("add
shop.example.com to this app"). Hatchyard checks the name is free and gets
its certificate. An Ingress committed to `deploy/` is refused.
