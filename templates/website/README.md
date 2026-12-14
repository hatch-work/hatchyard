# Website

A one-page website that is yours to change, by hand or by asking your AI.

What you get:

- the code in your Gitea, repository `yard/site` (the starter: `index.html`,
  its tab icon `favicon.svg`, and a `Dockerfile` on a Chainguard nginx base
  that scans clean, with `site-build.sh`, which it runs to make the site).
  Every file you add, such as `style.css` or `images/`, goes on the site,
  except the files that are not for the web (below);
- a build and scan in Jenkins for every change;
- blue/green releases with ArgoCD and Argo Rollouts: the new version starts
  next to the old one and takes over only when it answers;
- `https://<install name>.<your domain>` with a certificate from Let's Encrypt
  (for `www` or a domain of your own, add it on the Domains page).

## What is built and served

- Plain HTML, CSS and JavaScript are served as they are.
- A `package.json` with a `build` script makes the site an npm project
  (Vite, React, Astro and the like): the build installs its packages
  (`npm ci` with a `package-lock.json`, else `npm install`), runs
  `npm run build` with Node 22, and serves only the first of `dist`, `build`,
  `out` and `public` the build made. When it made none of them, the build
  fails and says so; the site keeps the version before.
- Never on the web: `package.json` and the lock files (`package-lock.json`,
  `yarn.lock`, `pnpm-lock.yaml`), `node_modules`, `.env` and `.env.*`,
  source maps (`*.map`), `Dockerfile`, `.dockerignore`, `site-build.sh`,
  `README.md`, `deploy/`, `.hatchyard/`, `.git`, and server code
  (`server.js`, `*.py`, `requirements.txt`, `*.go`, `go.mod` and the like).
  `site-build.sh` takes them out even when a repository's own
  `.dockerignore` lets them in.
- This template runs no server. Code that looks like a server app is
  refused when it is uploaded or copied in, because its code would be
  served for anyone to download: no `index.html` (at the top, or in `dist`,
  `build`, `out` or `public`), and a `package.json` with a `start` script
  and no `build` script, a `server.js`, `app.js` or `main.js` next to a
  `package.json` that needs express, fastify, koa or hapi, an `app.py`,
  `main.py` or `requirements.txt`, or a `go.mod`. Such an app needs a
  `Dockerfile` that starts it: install it with the `app` template, which
  builds that Dockerfile and runs your server, or upload only the built
  site. A website with its own `Dockerfile` is built as that file says.
- Hugo and other site generators are not built here: build the site
  yourself and upload the folder it made, or add your own `Dockerfile`.

Hatchyard adds a `deploy/` folder to the repository at install (a Rollout
and its Services). It is yours to edit afterwards.

Hatchyard owns the app's public addresses, not `deploy/`: to add a domain,
use the Domains page of the console or ask your AI ("add shop.example.com
to this app"). Hatchyard checks the name is free and gets its certificate.
An Ingress committed to `deploy/` is refused.

## Use the website you already have

If your site is already in a public Git repository, your AI can install
this template from it instead of the starter: `templates.install` with the
inputs `source_repo` (the repository's https address, such as
`https://github.com/example/site`) and, if you like, `source_ref` (the
branch; by default the repository's default branch). Public repositories
only for now: no token is asked for, and an address with a user name or
password in it is refused.

Hatchyard copies the repository into your Gitea as `yard/site`, a plain
copy you can push to, not a mirror. Then it adds, in one commit, only the
files it needs and the repository lacks, and never overwrites one of yours:

- with a `Dockerfile` of your own at the top of the repository, that is
  what is built, and no build files are added;
- without one, the template's nginx `Dockerfile`, `.dockerignore` and
  `site-build.sh` are added, so the repository is built and served as above;
- `deploy/` and `.hatchyard/pipeline.yaml`, when they are not there.

The site is built and released from the branch `main`, as a new one is,
and `main` becomes the copy's default branch. When the chosen branch has
another name, `main` is made from it; when the repository has a `main` of
its own as well, the install stops and says what to do. Every push to
`main` after that, and every change made with `sites.publish`, is built,
scanned and released the same way; a push to another branch, such as the
repository's old default branch, is not.

The template's `Dockerfile` copies the site out of a first stage in which
`site-build.sh` builds it and takes out the files that are not for the web
(above), so those are never on the web, even when your own `.dockerignore`
lets them in.

Known limit: there is no size limit on the repository yet. A large one
takes long to copy; the copy stops after 15 minutes.

## Upload your website's files

No Git? Upload the site's files instead: pick the folder in the console, or
ask your AI to send them (`templates.install` with `files`). Hatchyard makes
`yard/site` in your Gitea, and your upload is its first commit, named after
you ("Uploaded by ..."). The site's history starts there. Then, in one
commit on top, it adds only what the upload lacks, as for a copied
repository: your own `Dockerfile` wins; without one the template's nginx
`Dockerfile`, `.dockerignore` and `site-build.sh` are added, plus `deploy/` and
`.hatchyard/pipeline.yaml`. It is built, scanned and released at the usual
https address, like a new site. `files` cannot be combined with
`source_repo`.

What to send: the site's files with their paths, such as `index.html` and
`img/logo.png`. When you pick a folder, its name is taken off the paths, so
`mysite/index.html` becomes `index.html`.

- At most 2000 files, 5 MB a file and 25 MB in all. One call from an AI must
  fit in one MCP message of 1 MB: under about 700 KB of files your AI sends
  them at once; above that it sends them in parts (`sites.upload_begin`,
  `sites.upload_part`, then `sites.upload_finish` or `templates.install` with
  the `upload_id`). The console takes the whole 25 MB at once.
- Paths are relative, with `/` between folders: no leading `/`, no `..`, no
  drive letter or backslash, at most 255 bytes and 20 levels deep. Two
  paths that differ only by upper and lower case, or by how an accent is
  written, are refused. So are names that end in a dot or a space, Windows
  short names such as `GIT~1`, and one name used for both a file and a
  folder, because Git refuses them.
- Archives (`.zip`, `.tar.gz`, `.7z` and the like) are never unpacked:
  upload the files inside them. They are listed as skipped.
- `.git`, `node_modules`, `__MACOSX` and `.DS_Store` are left out; the
  console does not even send them.
- Secret files are never committed (names in any case): `.env`, `.envrc`,
  `.env.*`, `.env-*`, `.env_*` and `*.env`; `*.pem`, `*.key`, `*.p12`,
  `*.pfx`, `*.ppk`, `*.jks`, `*.keystore`, `*.kdbx` and `*.tfvars`; `id_rsa*`,
  `id_dsa*`, `id_ecdsa*` and `id_ed25519*`, but not their `.pub` public
  keys; `.npmrc`, `.netrc`, `.git-credentials`, `.pgpass`, `.htpasswd`, `.pypirc`,
  `credentials` (as in `.aws/credentials`), `.docker/config.json`,
  `credentials.json` and `secrets.json`. For a `.env` file the answer lists
  the names of its settings, never the values, so you can set them as
  secrets.

A later upload replaces the site's files: one new commit on `main` in
which files the upload does not hold are deleted. Hatchyard's own `deploy/`
and `.hatchyard/` stay. When the upload has no `Dockerfile` of its own, the
template's `Dockerfile`, `.dockerignore` and `site-build.sh` are put back,
in place of any earlier custom one. Uploads wait until the site has
finished being set up. When the site has a file where the upload has a
folder of the same name, or the other way round, delete the old one first.
Your AI does this with `sites.upload`; to change a few files it uses
`sites.publish`.

Every upload and push is built again. A build that fails leaves the site
on the version before. Your AI sees the build in `sites.upload`'s answer
and in `apps.get` (`build`: its state and, when it failed, the end of its
log), and tells you what to fix.

Ask your AI: "Change the homepage headline to the name of my business and
deploy it." It edits `index.html` in Gitea, waits for the build and scan,
and deploys; if something looks wrong, "roll back the last deploy".
