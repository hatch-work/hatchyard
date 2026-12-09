# The demo

A script you can follow, and record. It takes a bare server to a site that an
AI created, built, scanned and deployed, with every call in the log. It runs
about ten minutes once the box is up.

## Before you start

- A fresh Ubuntu 22.04 or 24.04 server with 4 CPUs, 8 GB of memory and 25 GB
  of free disk, ports 80 and 443 open. Any host works.
- A name: your own domain with the DNS records from [Install](install.md), or
  no domain, using `<ip>.sslip.io`. The sample site in step 7 is served at
  `site.example.com`, so add one more record for `site.<your domain>` pointing
  at the box. A wildcard record (`*.<your domain>`) or sslip.io already covers it. The steps below use `example.com`; swap in
  yours.
- Claude Code on your own computer (or any MCP client).
- The [sample site](../demo/site/README.md), in `demo/site/` of this repository.

## 1. Install on a fresh box

```sh
curl -fsSL https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh | sh -s -- --domain example.com --email you@example.com
```

For an exact version, see [Install](install.md#get-the-program).
Keep the operator key it prints off screen (see the recording checklist).
Then, as root, set the address the next commands need:

```sh
sudo -i
export HATCHYARD_GATEWAY=https://yard.example.com
```

## 2. Add the tools

```sh
hatchyard add gitea
hatchyard add registry
hatchyard add rollouts
hatchyard add argocd
hatchyard demo
hatchyard status
```

`status` should show all four healthy. There is no build server to add: the
gateway's own build queue builds each push (see [Builds](builds.md#the-build-queue-your-own-repositories)). `hatchyard demo` gets the stack ready
for the sample site: the namespace `site`, the ArgoCD project `yard-site` (the
repository `yard/site` into `site`, and only Deployments, Rollouts, Services,
ConfigMaps and PersistentVolumeClaims) and the address `site.example.com`,
which Hatchyard serves itself. The sample has no Ingress of its own, so a push
cannot claim another address. A stack that is never used for the demo has no
such project. On a stack that ran the demo before, `hatchyard upgrade argocd`
moves the application to `yard-site` and serves the address; then delete
`deploy/ingress.yaml` (and its line in `deploy/kustomization.yaml`) from
`yard/site`.

## 3. Make a client key

```sh
hatchyard keys create --name claude \
  --grant gitea:read,write --grant builds:read,build --grant argocd:read,deploy
```

Copy the key; it is shown once.

## 4. Connect Claude Code

Follow [Connect your AI](connect-your-ai.md). In short:

```sh
claude mcp add --transport http hatchyard https://yard.example.com/mcp --header "Authorization: Bearer hy_..."
```

Ask Claude to list its Hatchyard tools. You should see the `gitea.`, `builds.`
and `argocd.` tools your key allows.

## 5. Give the prompts, in order

Copy the sample site into a folder the AI can read (see the
[sample's README](../demo/site/README.md)). Then:

1. "Create a repository called `site` in the `yard` organisation on Gitea."
   Tool: `gitea.create_org_repo`. Check with "Search Gitea for a repository
   called site" (`gitea.repo_search`).
2. "Create an ArgoCD application called `yard-site` for that repository, path
   `deploy`, namespace `site`, project `yard-site`, with source_repo `yard/site`." The name is always
   `<org>-<repo>` and `source_repo` marks the application as that repository's: the
   pipeline refuses any application that is not. The `yard-site` project, from
   `hatchyard demo`, allows only this repository into `site`; the default
   project allows nothing. Tool: `argocd.app_create` (automatic sync is on;
   the repository is still empty). The application must exist before the first
   build, because the build's deploy step updates it. Check with `argocd.app_get`.
3. "Push the files of this folder to that repository." The AI uses
   `gitea.repo_create_file` for each file. For the first few minutes the
   application shows an image pull error. That is expected: the manifests name
   an image that no build has made yet. It goes away in step 4.
4. "Is it building?" Nothing to start: the push in step 3 already did. The
   gateway's build queue builds the image from the repository's Dockerfile in
   a short-lived Job, pushes it to the cluster's registry as
   `registry.registry.svc.cluster.local:5000/yard/site:<commit>` (with a token that
   only allows that one image) and scans it. When the policy allows, it sets
   that image on the ArgoCD application and syncs it. Follow it with
   `builds.list` and `builds.wait` (`builds.start` rebuilds a commit by hand).
   A repository can opt out or build from a subfolder with
   `.hatchyard/pipeline.yaml` (see [Builds](builds.md#the-build-queue-your-own-repositories)).
5. "What did the scan find?" `builds.log` for the build: the scan is its
   last part. If the policy blocks the image, the AI explains why and nothing
   is deployed (the pull error stays).
6. "Is the application healthy?" `argocd.app_get` until it shows Healthy; the
   pull error is gone.
7. Open `https://site.example.com` in a browser. The page answers over HTTPS.

Every deploy of the sample is blue/green: the new version starts beside the
old one, traffic switches once it is ready, and the old version stays for 10
minutes. "Roll back to the previous version" (`argocd.app_history`, then
`argocd.app_rollback`) returns to it at once; `argocd.app_abort` stops a rollout in progress.

## 6. Check the log

On the box:

```sh
hatchyard logs --client claude --since 1h
```

Every step above is a line: when, which tool, allowed or not, how long. The
scan results the pipeline sent appear as `scans.report`. Finish by revoking the
key to show the AI loses access at once: `hatchyard keys revoke claude`.

## Optional: see the policy block

The demo site uses a base image that scans clean, so the default policy lets it
through. To see the policy stop a build, push a commit that goes back to an old,
known-vulnerable base. In `demo/site/Dockerfile` of the `site` repository,
change the `FROM` line to:

```
FROM nginx:1.21.0@sha256:47ae43cdfc7064d28800bc42e79a429540c7c80168e8c8952778c0d5af1c09db
```

(On 2026-12-04 this image had 27 critical and 138 high findings.) Push it and
follow it with `builds.wait`: the build ends failed with "not deployed: the
image scan found what the policy blocks", and nothing new reaches the
cluster. `builds.log` shows the findings. Then revert the commit
(`git revert HEAD && git push`) and the next build deploys again.

## 7. Recording checklist

- Terminal: 100 columns by 30 rows, a large font, dark theme; browser at the
  same width.
- Hide secrets: the operator key and the client key are shown once. Turn off
  recording, or paste them from a file, at the moments they print. Never leave
  a real key in a take; make a new key and revoke the old one if one slips.
- Use a throwaway box and delete it afterwards.
- Take 1: steps 1 and 2 (install and add). Cut the waiting; keep the start of
  each and the final "ready" lines.
- Take 2: steps 3 and 4 (key and connect). Blur or skip the key.
- Take 3: steps 1 to 6 in one go. Cut the build wait down to a few seconds, but
  keep the scan answer in full.
- Take 4: step 7, the browser showing the site, then `hatchyard logs`.
