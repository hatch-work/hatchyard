# Catalog updates: the update bot

This page is for maintainers and recipe authors: how Hatchyard notices new
upstream releases of the apps and tools it ships, and how to review the pull
requests the bot opens. The design is section 6.1 of the
[catalog spec](specs/2026-12-08-hatchyard-catalog.md).

## How it works

Every recipe, template and building block can carry an `update:` block that says where
its upstream project publishes releases. Once a week the `catalog-bump`
workflow (`.github/workflows/catalog-bump.yml`) runs `hatchyard catalog bump`,
which for each entry:

1. Lists the upstream releases whose tag matches `tag`, leaving out
   pre-releases and drafts.
2. Takes the newest one that has been out for at least 7 days, measured
   from the date upstream gives it (GitHub's publish time, or the image's
   build date for `registry-tags`). A release whose publishing was hijacked
   is usually caught and pulled within hours to days, so a brand-new release
   waits. A newer release that is still waiting does not hide an older one
   that has waited long enough: the bot proposes the older one.
   **Security fixes wait 2 days.** When the entry's pinned image has CRITICAL
   or HIGH findings in its last scan (`listing.scan`, the test the catalog's
   `security_fix` uses), moving off it is a security fix, and the wait is 2
   days. It is never zero: a hijacked release can claim to fix a hole too.
   When the bot moves such an entry it takes the old scan out of
   `listing.scan`; CI scans the new image on the pull request.
3. Asks the image's registry for the digest of the new tag. It talks only to
   well-known public registries, over https, to public addresses, with size
   and time limits.
4. Writes the new tag and digest, the new `version` and `revision: 1`. For a
   building block it also moves the Helm chart when `chart` is set, and rewrites
   `bundles/index.yaml`. For a template it moves the starter's base image and
   raises `revision`; the template's own `version` stays.

The workflow then opens one pull request per entry, on a branch named
`catalog-bump/<name>-<version>`, and starts CI on it (and the live test, for a
building block). It opens no second pull request for an entry while one is open. It
never merges anything.

**Same tag, new digest.** When there is no new release but the pinned tag now
points at another digest, upstream rebuilt the image, or someone replaced it.
The bot changes nothing for that entry, says "POSSIBLE IMAGE SWAP" in its
summary and fails the run, so a person looks. Check where the new image came
from (the project's own release notes or build logs) before pinning it by
hand, with a new `revision`.

You can run the bot yourself, from the repository's top folder:

```sh
go run ./cmd/hatchyard catalog bump --dry-run
```

| Flag | What it does |
|---|---|
| `--dry-run` | Look everything up and print what would change, but write nothing. |
| `--cooling-off 168h` | How long a release must have been out (default 7 days). `0` takes the newest; use it to bump early by hand. |
| `--security-cooling-off 48h` | The shorter wait for a security fix (default 2 days). It cannot be 0. |
| `--only <name>` | Check only that entry. Repeat for more. |
| `--dir <folder>` | The folder that holds `recipes/`, `templates/` and `bundles/`. Default: the current folder. |
| `--json` | Print the results as JSON, for scripts. |

It exits with 1 when an entry could not be checked or may have had its image
swapped, and 0 otherwise. Set `GITHUB_TOKEN` to any token to raise GitHub's
rate limit; it needs no rights and is sent only to `api.github.com`.

## The update block

```yaml
update:
  watch: github-releases        # or registry-tags
  repo: louislam/uptime-kuma    # the GitHub project, for github-releases
  tag: '^v?(2\.\d+\.\d+)$'      # release tags to follow; the first group is the version
  image_tag: '{version}'        # how a version maps to an image tag (the default)
  images:                       # the pinned images to move
    - file: values.yaml         # where it is pinned, inside the entry's folder
      image: docker.io/gitea/gitea
      tag: '{version}'          # as written in the file (default: image_tag)
      digest_tag: '{version}-rootless'  # whose digest is pinned, when it differs
  chart:                        # bundles installed with Helm only
    app_version: 'v{version}'   # the chart's appVersion for a version
```

- `watch: registry-tags` reads the tags of the first image instead of GitHub
  releases. It uses the image's build date (the OCI `created` annotation) for
  the cooling-off. A registry that gives no date stops the bump, with a
  message; bump by hand or run with `--cooling-off 0`.
- `tag` must match a whole tag, from `^` to `$`. Narrow it to the line you
  support, such as `^(17\.\d+)$` for PostgreSQL 17, when a new major version
  needs work by hand.
- A recipe that leaves out `images` moves its own `source.image`.
- The bot finds an image written whole (`name:tag@sha256:...`, as in a recipe,
  a manifest or a Dockerfile's `FROM`), or a Helm values file's
  `repository:`, `tag:` and `digest:` lines. The file must pin the tag that
  the entry's current `version` makes, or the bot stops and says so.

## Reviewing a bump pull request

The pull request shows the old and new version, the release date and link,
how many days the release has been out, the cooling-off that applied (and
whether it counted as a security fix), each image's old and new digest, and
the files that changed. Before you
merge:

1. **Read the release notes.** Follow the link. Look for breaking changes,
   database migrations, removed settings and security fixes. A major
   version, or anything people must do by hand, is not a plain bump.
2. **Check the scan.** Scan the new image for known vulnerabilities, for
   example `trivy image --severity CRITICAL,HIGH <image>@<digest>`, and check
   the digest belongs to the project's own publisher. Do not merge a bump
   that adds critical findings without a reason written in the pull request.
3. **Check smoke.** CI must be green. For a building block, the live test the bot
   started on the branch installs the whole stack and must pass. For an app,
   install it on a test stack (`hatchyard app install <name>`) if the release
   notes mention anything that could break starting it.
4. **Check the upgrade notes.** If people must do something before upgrading
   (a backup, a setting to change), write it in `upgrade.notes`, at most 300
   characters. The summary lists comments that still name the old version;
   update them.

Some entries need one more step:

- **Jenkins.** The bot moves the base image in `bundles/jenkins/image/Dockerfile`.
  Publish our Jenkins image and pin it in `values.yaml` as described in
  [Releasing: The Jenkins image](releasing.md#the-jenkins-image); CI fails
  until you do.
- **ArgoCD and Argo Rollouts.** The chart moves with the release. Read the
  chart's own changes too: a new major chart version can rename values.

Shipped entries reach people with the next Hatchyard release.

## Withdrawing a shipped revision

When a revision that already shipped must not run any more (its upstream
release was compromised, say), withdraw it. The design is section 2.8 of the
catalog spec.

1. Ship the fix first: a new revision (or version) that no longer runs the
   bad release. Only an older revision can be withdrawn, so the people on it
   always have an upgrade to take.
2. Add the bad revision to `withdrawn.yaml` next to the manifest
   (`recipes/<name>/withdrawn.yaml` or `bundles/<name>/withdrawn.yaml`):

   ```yaml
   withdrawn:
     - version: 2.5.12
       revision: 1
       date: 2026-12-08
       reason: The upstream release was compromised.
       action: Upgrade now, then rotate the keys this app could read.
   ```

   `reason` says why, and `action` what people must do besides upgrading,
   both in plain words, at most 300 characters.
3. If the bad revision is of a recipe other recipes require (such as
   `postgres`), withdraw the revisions of those recipes that shipped it too:
   an installed app knows only its own recipe's revision.

Do not write the mark into `recipe.yaml` or `hatchyard.yaml`. An install
records the digest of its manifest (for an app, with the manifests of the
recipes it requires), and changing one without a new revision makes every
install of it look tampered with. `withdrawn.yaml` is in no digest.

People see the mark once they run a Hatchyard release that carries it:
`hatchyard app list` and `hatchyard upgrade` print a warning with the reason,
what to do and the upgrade to run, and the gateway's app records carry it for
the console.
