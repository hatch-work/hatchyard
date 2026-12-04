# Web app with a database

A small Python web app (a guest book) with its own PostgreSQL database.

- The code lives in your Gitea; Jenkins builds and scans every change;
  ArgoCD releases it blue/green at `https://<install name>.<your domain>`.
- PostgreSQL runs next to it from the `postgres` recipe, in the same
  namespace, and is never reachable from the internet.
- The app reads `DATABASE_URL` from the Secret `web-env`, which Hatchyard
  writes on your server from the database's own generated password. The
  password is never in Git, in the template, or in the console.

Hatchyard owns the app's public addresses, not `deploy/`: to add a domain,
use the Domains page of the console or ask your AI ("add shop.example.com
to this app"). Hatchyard checks the name is free and gets its certificate.
An Ingress committed to `deploy/` is refused.

Ask your AI: "Add a name field to the guest book form, store it in the
database and deploy."
