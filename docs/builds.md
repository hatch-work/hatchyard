# Building apps from source

Most recipes run an image the upstream project publishes. When a project
publishes none, or not the variant you need, a recipe can say where its
source is instead, and Hatchyard builds the image on the stack. This page is
for recipe authors: what to write, what the build may do, and what it may
not.

## Write `source: build`

```yaml
source:
  build:
    git: https://github.com/sissbruecker/linkding.git
    ref: 2f6c0a3e9d1b4c5a6e7f8091a2b3c4d5e6f70812   # a commit, never a branch or tag
    dockerfile: docker/default.Dockerfile           # from the repository root, like docker build -f
    context: .                                      # the build context, from the repository root
```

- `git` is an `https://` URL on port 443 of a public host: no `http://`, no
  `ssh://` or `git@`, no user or password in the URL, no query. Names that only
  mean something inside a network (`localhost`, `*.local`, `*.internal`,
  `*.svc`, `*.cluster.local`, a name without a dot) and addresses in private,
  loopback, link-local or cloud metadata ranges are refused. The host is
  looked up before the build, and refused if any of its addresses is private.
- `ref` is the full 40-character commit id, lowercase. Branches and tags move,
  so they are refused; the bot that proposes upgrades opens a PR with the new
  commit.
- `dockerfile` defaults to `Dockerfile` inside `context`; `context` defaults to
  the repository root. Both are relative paths of letters, digits, `.`, `_`,
  `-` and `/`, and must stay inside the repository.
- The git server must let a client fetch a commit by its id at depth 1. GitHub,
  GitLab, Gitea and Codeberg do.

The engine builds the image once per `ref`, records its digest, and from then
on the app runs that digest. Changing `ref` (a new recipe revision) builds
again.

## What the build does

Before anything runs, the engine checks that the stack's registry is installed
and ready and that the node pulls from it; if not, it stops with "add the
registry first: run hatchyard add registry". It also refuses to build while
the registry's disk is more than 80% full, and when it cannot find the
server's own addresses ("could not find this server's addresses"): it blocks
them for the build, so a build cannot reach the server's own services.

The image is always named exactly
`registry.registry.svc.cluster.local:5000/<team>/<app>:<tag>`, two name parts,
because the build's registry token covers that one repository.

Then each build is two Kubernetes Jobs in the namespace `hatchyard-build`:

1. The build. An init container (alpine/git, pinned by digest) fetches exactly
   that commit at depth 1 and checks that the context and the Dockerfile are
   inside the checkout. Symlinks are checked out as plain files, so no path in
   the repository can point outside it. Git may use https only. Then kaniko
   (pinned by digest) builds the Dockerfile and pushes the image to the stack's
   own registry as `registry.registry.svc.cluster.local:5000/<team>/<app>:<tag>`.
   The pushed digest comes back through the container's termination message.
2. The scan. trivy (pinned by digest) pulls the image by that digest and scans
   it for known vulnerabilities and secrets. The install's policy decides what
   blocks (`scans.block_on` in [policy.md](policy.md)): `critical` (the
   default) blocks on a CRITICAL finding, `high` on HIGH or CRITICAL, `none`
   never blocks and only reports. A blocked image is not deployed, and the
   findings are in the build log. Because the scan pulls by digest from the
   build's own repository, it also proves the digest is the image this build
   pushed.

The only code from the repository that runs is the Dockerfile, inside kaniko.
Nothing runs `make`, scripts, hooks or package managers outside the
Dockerfile's own `RUN` steps.

## Limits

| | |
|---|---|
| Time | 20 minutes by default, 60 at most; the Job's `activeDeadlineSeconds` stops it. The scan has 15 minutes. |
| CPU and memory | kaniko: 2 CPUs and 3 GiB; the clone: 1 CPU and 512 MiB; trivy: 1 CPU and 2 GiB. The namespace's quota allows about two builds at once. |
| Disk | 4 GiB for the checkout; 10 GiB of scratch space for kaniko. The registry is not bounded by its volume's size (local-path does not enforce it); the 80% check above is the bound. |
| Network | DNS, the stack's registry, and the public internet on ports 80 and 443. Every private, loopback, link-local and metadata range is blocked, and so are the node's own public addresses, so a build reaches no other pod, the node's Traefik, the Kubernetes API, the gateway or `169.254.169.254`. |
| Credentials | No service account token. No app secrets and no standing credential: each Job gets a Secret it owns, deleted with it, holding a registry token for its own `<team>/<app>` until its deadline (push and pull for the build, pull for the scan), and the git token if there is one. |

Pod security is `baseline`: the clone and trivy run as a non-root user with
every capability dropped and a read-only root file system. kaniko runs as
root in its own container, never privileged and without privilege
escalation, with every capability dropped except CHOWN, DAC_OVERRIDE, FOWNER,
SETUID and SETGID, which it needs to unpack layers and to run `RUN` steps as
the image's `USER`. Without FSETID, a setgid bit on a file whose group is not
root may be cleared in the built image.

A Dockerfile that needs more (a GPU, a bigger disk, a private network, raw
sockets) is not a recipe Hatchyard can build. Publish an image and use
`source: image`.

## Private repositories

A team can bind a git token to the app, together with the host it was issued
for. The recipe's URL is untrusted, so the token is used only when the URL's
host is that host; otherwise the build is refused. The token goes into the
build's own Secret, which only the clone container mounts (kaniko never sees
it), is sent as HTTP basic auth to the repository's host only (redirects are
not followed when a token is set), and is deleted with the build's Job. A
token that is mounted but cannot be read stops the clone with that message.
It is taken out of the build log, in its plain and base64 forms.

## Where the image goes

The `registry` building block is a container registry inside the cluster with no
public address (see [bundles/registry/README.md](../bundles/registry/README.md)).
App pods pull from it with a per-namespace pull Secret the engine creates;
that credential can only get pull tokens.

## Named risks

- A Dockerfile's `RUN` steps run inside kaniko, which holds the build's
  registry token. A malicious build can read it, but it allows push to its own
  repository only and expires with the build; no token can delete. Apps always
  run a recorded digest, so a tag pushed over does not change what runs.
- A malicious build can push data into its own repository. Every 15 seconds
  while a build or scan runs, the engine checks the registry volume's file
  system and the build namespace's scratch space, and stops the Job when
  either is over 90% full ("the registry's disk is 93% full").
- Known limit, until the shared plan: on k3s the node pulls with one pull
  credential for every repository, and that credential can get a pull token
  for any repository. Any pod spec that names another team's image
  (`registry.registry.svc.cluster.local:5000/<other-team>/<app>@sha256:...`)
  gets it, and an image built from a private repository holds its source.
  On a stack with one team this is harmless; teams sharing a stack need
  per-team pull users first.
- `RUN` steps may download anything from the internet. Review the Dockerfile
  as part of the recipe.
- Builds assume a single node: registry traffic is plain HTTP inside the
  machine. Several nodes need TLS on the registry first.
- Images are never deleted yet; garbage collection is planned.
