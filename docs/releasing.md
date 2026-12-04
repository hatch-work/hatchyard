# Releasing Hatchyard

This page is for maintainers: how to cut a release, and how anyone can check one.

## Cut a release

1. Make sure `main` is what you want to ship and its checks are green.
2. Tag it with the version, `vX.Y.Z`, and push the tag:

   ```sh
   git checkout main
   git pull
   git tag v0.1.0
   git push origin v0.1.0
   ```

Pushing a tag that starts with `v` starts the release workflow
(`.github/workflows/release.yml`). Nothing else is needed.

Tags are never reused. If the image tag already exists the workflow stops
before pushing anything; cut a new version instead.

Before tagging, you can run the live test by hand on a Linux machine with
docker and k3d. It builds the gateway from your checkout, installs it and Gitea
on a throwaway k3d cluster, makes one MCP call, then deletes the cluster:
`go test -tags live -timeout 40m ./internal/livetest/ -v`. The same test runs
weekly in `.github/workflows/live.yml`, and you can start it from the Actions tab.

## What the workflow publishes

1. It builds, vets and tests the code, checks formatting and that the shell
   scripts parse. If any of that fails, nothing is published.
2. It builds the gateway image for amd64 and arm64, pushes it to
   `ghcr.io/hatch-work/hatchyard:vX.Y.Z`, and signs the image digest with cosign
   (keyless, through GitHub's identity).
3. It builds the `hatchyard` program for Linux amd64 and arm64. Each binary has
   its version and the gateway image, by digest, built in. That is how
   `hatchyard up` knows which gateway to install.
4. It writes `SHA256SUMS`, signs it (`SHA256SUMS.sigstore.json`), and creates a
   GitHub release with the two binaries, `SHA256SUMS` and the signature. The
   release notes carry the two file checks (`sha256sum` and `cosign verify-blob`). The image check is in this page and in [Install](install.md).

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

To check the gateway image, take its digest from the release (the binary has it
built in, and `hatchyard up` prints the image it installs):

```sh
cosign verify ghcr.io/hatch-work/hatchyard@<digest> \
  --certificate-identity-regexp '^https://github\.com/hatch-work/hatchyard/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

`<digest>` looks like `sha256:` followed by 64 hex characters.

## The Jenkins image

The Jenkins bundle runs its own image, `ghcr.io/hatch-work/hatchyard-jenkins`,
built from [bundles/jenkins/image](../bundles/jenkins/image). It carries the
scan tools and the pipelines, so it changes when those change, not on every
Hatchyard release.

When you publish a new Jenkins image:

1. Build and push it under a new tag. Tags are not overwritten.
2. Take the image's digest from the push.
3. Put that digest in [bundles/jenkins/values.yaml](../bundles/jenkins/values.yaml)
   next to the tag, so an install pulls exactly the image you tested, the way the
   Gitea bundle already pins its image by digest.
4. Commit that change, then cut a Hatchyard release as above.
