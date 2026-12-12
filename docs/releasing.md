# Releasing Hatchyard

This page is for maintainers: how to cut a release, and how anyone can check one.

## Before the first release

Step 0: make the repository and the image packages public. While they are
private, strangers get a 404 on `install.sh`, on the release files and on the
images, and `hatchyard up` cannot pull the gateway.

1. Make the repository public. On GitHub, open the repository, then Settings,
   scroll to the Danger Zone at the bottom, and choose "Change visibility".
2. Make the image packages public. A package exists only after its first
   workflow run, so do this once after the first `release` run and the first
   `jenkins-image` run. On GitHub, open your organisation's Packages tab, open
   `hatchyard`, then Package settings, scroll to the Danger Zone, and choose
   "Change visibility" then Public. Do the same for `hatchyard-console` and
   `hatchyard-jenkins`.
3. Check from a machine that is not signed in to GitHub:
   `curl -fsSIL https://github.com/hatch-work/hatchyard/releases/latest/download/SHA256SUMS`,
   `curl -fsSIL https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh`
   and `docker pull ghcr.io/hatch-work/hatchyard:vX.Y.Z`.

## Cut a release

1. Make sure `main` is what you want to ship and its checks are green.
2. Refresh Sigstore's trusted root, which hatchyard uses to check a release's
   signature when the console upgrades a server: run
   `go generate ./internal/release` (it fetches the root through Sigstore's
   TUF repository and writes `internal/release/trusted_root.json`), then
   commit the file if it changed. An old root still checks releases signed
   while its keys were current, but not ones signed after Sigstore rotates
   them.
3. Make sure the Jenkins image is published and pinned in
   `bundles/jenkins/values.yaml` (see [The Jenkins image](#the-jenkins-image)).
   While the line `# digest: pending` is still in that file, the release
   workflow stops at its first job with "The Jenkins image is not pinned yet",
   and nothing is published.
4. Tag it with the version, `vX.Y.Z`, and push the tag:

   ```sh
   git checkout main
   git pull
   git tag v0.1.0
   git push origin v0.1.0
   ```

Pushing a tag that starts with `v` starts the release workflow
(`.github/workflows/release.yml`). Nothing else is needed to publish it; the
next section says how it reaches production.

## From release to production

A release reaches production only after it has run on staging. Staging is
one console kept for this, apart from production and from customers: it has
its own volume and no mail, billing or error-reporting secrets. There is no
always-on staging server any more: the staging console's
[test runs](console.md#test-runs) make a fresh server on the release, try
every catalog app on it and delete it, and a server for the checks below is
ordered on the staging console for the release and deleted after it. Their
addresses and keys are kept by the maintainers, not in this repository; the
steps below name them by environment variable.

1. **CI is green on the exact commit.** Check the `ci` workflow run for that
   sha, not only for `main`, before you tag.
2. **Tag it** as above.
3. **Wait for the release to be published.** `gh release view vX.Y.Z` lists
   the binaries, `install.sh`, `SHA256SUMS` and its signature.
4. **Deploy the staging console** with the same commit and release: export
   the tag (`git archive vX.Y.Z | tar -x -C <folder>`), set
   `ARG VERSION=vX.Y.Z` in `<folder>/deploy/console/Dockerfile`, and deploy
   that folder to the staging console's service on the container host.
   The console then knows `vX.Y.Z` as its release.
5. **Start a test run** on the staging console: as a site admin, open
   **Test runs** and press **Run now** (the console also starts one by
   itself within a minute of running a release it has not tested). The run
   makes a server the way a customer's is made, on `vX.Y.Z`, installs every
   catalog app on it and deletes it. Wait until it says **Passed**. A run
   whose server did not set up stops the release; an app that failed is
   read on the run's page and either fixed first or known and accepted.
   Then order a server on the staging console for the checks below; it is
   made on `vX.Y.Z` too.
6. **Run the staging check** from the repository, against the server
   ordered in step 5:

   ```sh
   STAGING_CONSOLE_URL=https://<the staging console> \
   STAGING_GATEWAY_URL=https://<the staging gateway> \
   STAGING_OPERATOR_KEY_FILE=<file with its operator key> \
   STAGING_EXPECTED_VERSION=vX.Y.Z \
   sh scripts/staging-check.sh
   ```

   It checks the console's health, its sign-in metadata (OpenID discovery
   with the `hatchyard:needs` scope and token exchange, and the OAuth server
   metadata), that `/api/needs` refuses a caller with no sign-in, the
   gateway's health, its sign-in metadata (which names the staging console),
   that `/api/install` refuses a caller with no key, and, with the key, that
   the server runs `vX.Y.Z`. Every check prints one line; it exits non-zero
   when any fails. Do not go on until it says "Staging passed every check."
7. **The Hatch session runs its bakery MCP check against staging**: an AI
   client signs in through the staging console and does real work on the
   staging server over MCP. Its result is the go or no-go. Delete the ordered server after it.
8. **Deploy production**: the production console with the same export and
   `VERSION`, then the production server upgrade (its **Upgrade server**
   button, or the same upgrade request with its own key). Ordered servers
   follow the production console's release on their own.

If any step fails, production keeps the release it has. Fix the cause on
`main`, and start again from step 1 with a new version; tags are never
reused.

Tags are never reused. If the image tag already exists the workflow stops
before pushing anything; cut a new version instead.

Before tagging, you can run the live test by hand on a Linux machine with
docker and k3d (4 CPUs and 16 GB of memory is what it is sized for). On a
throwaway k3d cluster it builds the gateway from your checkout and installs
it, then the registry, Gitea, Argo Rollouts, ArgoCD and Jenkins. Through the
gateway's MCP endpoint it then does the [demo](demo.md) as an AI would:
creates `yard/site` and its ArgoCD application, pushes the site, follows the
audit, build and scan with `jenkins.build_wait` and the deploy with
`argocd.deploy_and_wait`, and checks the site answers over HTTPS. Last it
upgrades Gitea and checks the stack still answers, then deletes the cluster:
`go test -tags live -timeout 46m ./internal/livetest/ -v`. It takes about 35
minutes. The same test runs every night in `.github/workflows/live.yml`, and
you can start it from the Actions tab. When it fails, the run's page names the
step, and the log shows the reason, then the pods that were not ready with the
end of their logs, and the cluster's latest warning events.

The live test cannot use Let's Encrypt on `127.0.0.1.sslip.io`, so it makes
its own certificate authority and teaches the cluster to trust it: Traefik
serves its certificate, the gateway image, ArgoCD (`argocd-tls-certs-cm`), the
Jenkins controller and the node's container runtime get its CA, and the node
is pointed at the in-cluster registry by the same code `hatchyard add
registry` uses on k3s. None of that is needed on a real install. Backups are
not covered: they need an S3 endpoint over HTTPS that the backup pods trust.

## What the workflow publishes

1. It checks that the `ci` workflow passed on the tagged commit itself (a
   push to `main` or a manual run, waiting up to 45 minutes for one still
   going), and that formatting and the shell scripts are fine. `ci` is where
   the tests, the race detector, staticcheck and govulncheck run; the
   release does not run them again. If `ci` did not run on that commit, or
   any run of it failed, nothing is published.
2. It builds the gateway image for amd64 and arm64, pushes it to
   `ghcr.io/hatch-work/hatchyard:vX.Y.Z`, and signs the image digest with cosign
   (keyless, through GitHub's identity). It does the same for the console
   image, `ghcr.io/hatch-work/hatchyard-console:vX.Y.Z` (see
   [The Hatchyard console](console.md)).
3. It builds the `hatchyard` program for Linux amd64 and arm64. Each binary has
   its version and the gateway image, by digest, built in. That is how
   `hatchyard up` knows which gateway to install.
4. It copies `deploy/install.sh` from the tag, writes `SHA256SUMS` for the two
   binaries and `install.sh`, signs it (`SHA256SUMS.sigstore.json`), and
   creates a GitHub release with the two binaries, `install.sh`, `SHA256SUMS`
   and the signature. So the install line in the docs,
   `https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh`,
   always gives the newest release's script; a tag's raw
   `deploy/install.sh` stays the way to get an exact version. The
   release notes carry the gateway image and the console image, each by digest,
   and the four checks (`sha256sum`, `cosign verify-blob`, and `cosign verify`
   for each of the two images). They are also in this page and in
   [Install](install.md).

## Check a release

In the folder with the downloaded files:

```sh
sha256sum -c SHA256SUMS --ignore-missing

cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/hatch-work/hatchyard/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  SHA256SUMS
```

The first command checks each file against `SHA256SUMS`. The second checks that
`SHA256SUMS` was signed by this repository's release workflow.

To check the gateway image, take its digest from the "Gateway image" line of
the release notes. The binary has the same image built in, so `hatchyard version`
prints it, and `hatchyard up` and `hatchyard upgrade` log it when they run:

```sh
cosign verify ghcr.io/hatch-work/hatchyard@<digest> \
  --certificate-identity-regexp '^https://github\.com/hatch-work/hatchyard/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

To check the console image, take its digest from the "Console image" line of
the release notes:

```sh
cosign verify ghcr.io/hatch-work/hatchyard-console@<digest> \
  --certificate-identity-regexp '^https://github\.com/hatch-work/hatchyard/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Each `<digest>` looks like `sha256:` followed by 64 hex characters.

## Catalog updates

The `catalog-bump` workflow opens a pull request each week for every shipped
recipe and building block with a new upstream release. Review and merge them before a
release; see [Catalog updates](catalog-updates.md) for what to check.

## The Jenkins image

The Jenkins building block runs its own image, `ghcr.io/hatch-work/hatchyard-jenkins`,
built from [bundles/jenkins/image](../bundles/jenkins/image). It carries the
scan tools and the pipelines, so it changes when those change, not on every
Hatchyard release.

When you publish a new Jenkins image (the first one is tag `2.580.3-1`):

1. On GitHub, run the `jenkins-image` workflow (Actions, then "Run workflow")
   with `tag` set to `<jenkins-version>-<n>`, for example `2.580.3-1`. `<n>`
   starts at 1 and goes up by hand when the image changes without a Jenkins
   bump. Tags are never overwritten; the workflow refuses one that exists.
2. Copy the digest from the job summary. It looks like `sha256:` followed by
   64 hex characters.
3. In [bundles/jenkins/values.yaml](../bundles/jenkins/values.yaml), set `tag`
   to `2.580.3-1@sha256:<digest>`. The Jenkins chart has no separate digest
   field; it renders `repository:tag`, so the digest goes in the tag, the way
   the Gitea building block pins its image.
4. Delete the comment line above `tag:` that starts `# digest: pending`. The
   test `TestJenkinsImageMatchesDockerfile` then requires the digest.
5. Raise the `revision` of the jenkins building block in
   [bundles/jenkins/hatchyard.yaml](../bundles/jenkins/hatchyard.yaml) and in
   [bundles/index.yaml](../bundles/index.yaml), commit, then cut a Hatchyard
   release as above.
