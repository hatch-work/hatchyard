# Demo site

A one-page site the demo pushes to Gitea, builds, scans and deploys.

- Push it as repository `site` in organisation `yard`. The build names the
  image `registry.registry.svc.cluster.local:5000/yard/site` and deploys it to the
  ArgoCD application `yard-site` (`<org>-<repo>`).
- Create the ArgoCD application named `yard-site` with path `deploy`, namespace `site`, project `yard-site` and `source_repo` `yard/site`: the pipeline only touches an application marked with exactly its own repository, and the `yard-site` project (made by `hatchyard demo`) lets it deploy into `site` and nowhere else.
- Run `hatchyard demo` on the box first. It makes the namespace `site`, the
  ArgoCD project `yard-site` and the address `site.<your domain>`, which
  Hatchyard serves from the Service `site`. The repository has no Ingress: the
  project takes only Deployments, Rollouts, Services, ConfigMaps and
  PersistentVolumeClaims, so no push can claim another address.
- The name `site.<your domain>` must point at the box: add a DNS record for
  it, or use a wildcard record or `sslip.io`, which already cover it. Without
  it the page gets no certificate and no answer.
- A stack that ran the demo before this change keeps working: `hatchyard
  upgrade argocd` moves the application to `yard-site` and serves the address.
  Then delete `deploy/ingress.yaml` from `yard/site`, and its line in
  `deploy/kustomization.yaml`, or the next sync fails on it.
- The cluster must be able to pull images from the in-cluster registry. The Hatchyard
  bundle handles this.

## Base image

`cgr.dev/chainguard/nginx`, pinned by digest in the `Dockerfile`:
`sha256:4d55e189f7a719394e102b83d5037f95461d13b90eddb46a7a9e16653d10b4dc`.
It has no shell and no package manager, runs as user 65532 and listens on
8080. It was chosen because it scans clean: the previous base,
`nginxinc/nginx-unprivileged:stable-alpine`, had 5 critical and 28 high
findings, which stops the demo at "Not deployed" under the default policy.

Scan result: `trivy image --severity HIGH,CRITICAL` found 0 critical and 0
high on 2026-12-04.

New findings appear over time, so rescan before a recording. To move to a newer
build, pull `cgr.dev/chainguard/nginx:latest`, scan it, and put its new digest
in the `Dockerfile`.

The pods mount three empty folders because the root filesystem is
read-only: `/var/lib/nginx/tmp`, `/var/log/nginx` and `/run`.

`deploy/rollout.yaml` is an Argo Rollouts `Rollout` set to blue/green (install
the `rollouts` bundle first): each new image starts beside the live one, goes
live when its readiness probe passes, and the old one stays 30 seconds so
requests in flight can finish.
