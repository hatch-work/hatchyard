# Website

A one-page website that is yours to change, by hand or by asking your AI.

What you get:

- the code in your Gitea, repository `yard/site` (the starter: `index.html`,
  its tab icon `favicon.svg`, and a `Dockerfile` on a Chainguard nginx base
  that scans clean). Every file you add, such as `style.css` or `images/`,
  goes on the site; `.dockerignore` keeps the build and deploy files off it;
- a build and scan in Jenkins for every change;
- blue/green releases with ArgoCD and Argo Rollouts: the new version starts
  next to the old one and takes over only when it answers;
- `https://www.<your domain>` with a certificate from Let's Encrypt.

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
- without one, the template's nginx `Dockerfile` and `.dockerignore` are
  added, so the repository is served as a static site as it is;
- `deploy/` and `.hatchyard/pipeline.yaml`, when they are not there.

The site is built and released from the branch `main`, as a new one is,
and `main` becomes the copy's default branch. When the chosen branch has
another name, `main` is made from it; when the repository has a `main` of
its own as well, the install stops and says what to do. Every push to
`main` after that, and every change made with `sites.publish`, is built,
scanned and released the same way; a push to another branch, such as the
repository's old default branch, is not.

The template's `Dockerfile` copies the site out of a first stage that
removes `.git`, `.dockerignore`, `.hatchyard`, `Dockerfile` and `deploy`,
so those are never on the web, even when your own `.dockerignore` lets
them in.

Known limit: there is no size limit on the repository yet. A large one
takes long to copy; the copy stops after 15 minutes.

Ask your AI: "Change the homepage headline to the name of my business and
deploy it." It edits `index.html` in Gitea, waits for the build and scan,
and deploys; if something looks wrong, "roll back the last deploy".
