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

Ask your AI: "Change the homepage headline to the name of my business and
deploy it." It edits `index.html` in Gitea, waits for the build and scan,
and deploys; if something looks wrong, "roll back the last deploy".
