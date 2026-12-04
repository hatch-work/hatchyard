# Demo site

A one-page site the demo pushes to Gitea, builds, scans and deploys.

- Push it as repository `site` in organisation `yard`. The build names the
  image `gitea.<your domain>/yard/site` and ArgoCD finds the application by the
  repository name.
- Create the ArgoCD application with path `deploy`.
- The site is served at `site.<your domain>`, so that name must point at the
  box: add a DNS record for it, or use a wildcard record or `sslip.io`, which
  already cover it. Without it the page gets no certificate and no answer.
- Before pushing, replace `example.com` with your domain in `deploy/*.yaml`:

      sed -i 's/example\.com/yourdomain.tld/g' deploy/*.yaml

- The cluster must be able to pull images from Gitea's registry. The Hatchyard
  bundle handles this.
