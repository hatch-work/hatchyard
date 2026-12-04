# Registry

A private container registry inside the cluster for the images Hatchyard
builds from source (see [docs/builds.md](../../docs/builds.md)), so apps
built from git do not need Gitea. It is
[distribution](https://github.com/distribution/distribution) 3.1.3, pinned by
digest, with its images on a 20 GiB volume.

Install it with `hatchyard add registry`. The engine refuses to build, or to
deploy a built image, until the registry is installed, ready and the node
pulls from it, and says to run that command.

## Not on the internet

There is no Ingress and no host name under your domain. The registry is a
ClusterIP Service, `registry.registry.svc.cluster.local:5000`, and every image
in it is named `registry.registry.svc.cluster.local:5000/<team>/<app>`. Nothing
is published on a NodePort or a host port.

## Who may do what: tokens

The registry runs distribution's token auth (EdDSA only) and holds no
password. It trusts one certificate and accepts a token only when that
certificate's key signed it and the token grants the request. The key comes
from `registry/token-seed`, which the gateway makes on first use and keeps to
itself: `GET`, `PUT` and `DELETE` on `/api/secrets/registry/token-seed` are
refused, and the bundle's template gets only the derived certificate, from
`GET /api/registry/cert`. Rotating the seed is not available yet; it would
invalidate every live token and needs the registry re-rendered with the new
certificate (`hatchyard add registry`).

The token endpoint answers at most 60 requests a minute from one address. It
is served at the gateway's public address, so new pulls need the gateway up
and its Let's Encrypt certificate issued; until then pulls fail with a TLS
error and pods wait in ImagePullBackOff.

A NetworkPolicy in the `registry` namespace admits only pods in
`hatchyard-build` and the bundle's setup job. The node's own pulls come from
the node, which k3s's network policy controller always admits to local pods
(the node's bridge address on a default k3s, 10.42.0.1, is listed too). App
pods never reach the registry; the node pulls their images.

| Who | How it gets a token | What the token allows | Lifetime |
|---|---|---|---|
| A build (kaniko) | the agent asks the gateway's operator API (`POST /api/registry/tokens`) and hands the token to kaniko | push and pull on the build's own `<team>/<app>` | the build's deadline |
| The image scan (trivy) | the same | pull on the build's own `<team>/<app>` | the scan's deadline |
| The node (containerd) | signs in as `pull` with `registry/pull-password` at the gateway's token endpoint, `https://yard.<domain>/registry/token` (the registry's realm) | pull on the repositories it asks for | 10 minutes |

No token grants delete, and delete is off in the registry's settings, so no
build can remove another team's image. A build that reads its own token (a
Dockerfile `RUN` step can) can push only to its own repository, and only until
its deadline. The pull password, which sits on the node and in each app
namespace's pull Secret, can only ever get pull tokens.

## How the node pulls

Pods resolve the Service name through the cluster's DNS, but the node's
container runtime (k3s's containerd) does not, so it cannot pull
`registry.registry.svc.cluster.local:5000/...` by itself. After installing the
bundle, `hatchyard add registry` (as root, on the stack's own machine) writes a
mirror into `/etc/rancher/k3s/registries.yaml`:

```yaml
mirrors:
  registry.registry.svc.cluster.local:5000:
    endpoint: ["http://<the Service's cluster IP>:5000"]
configs:
  "<the Service's cluster IP>:5000":
    auth: { username: pull, password: <registry/pull-password> }
```

and restarts k3s so containerd reads it; running pods keep running, and the
Kubernetes API is away for 10 to 60 seconds. containerd sends that user and
password to the realm, over https, and gets a pull-only token. Other entries
in the file are kept, but its comments and key order are not: the file is
read and written as YAML. k3s copies the credential into its containerd
settings under `/var/lib/rancher/k3s/agent/etc/containerd/`; check that the
file there is readable by root only. Running `hatchyard add registry` again
rewrites the file and restarts k3s only when the cluster IP or the password
changed.

containerd gives a pod's pull credentials only to the registry named in the
image, not to a mirror, which is why the mirror carries the `pull` credential
itself. The engine still lists the `hatchyard-registry` pull Secret on app
pods, so the pod spec is right for any runtime that pulls by the registry's
name.

On a cluster that is not the k3s on this machine, `hatchyard add registry`
changes no node and says what each node's runtime needs instead.

## Single node

Pulls and pushes go over plain HTTP to the Service's cluster IP. On one node
that traffic never leaves the machine. On several nodes it would cross the
pod network unencrypted, with each token in it; the registry needs TLS before
Hatchyard runs builds on more than one node.

## Disk

local-path, the k3s storage the volume uses, does not enforce the 20 GiB: the
images share the node's disk. Before every build the engine checks the file
system under the registry's volume and refuses to build while it is more than
80% full. Nothing deletes images yet; a garbage collection (images no app
records, then distribution's `garbage-collect` while the registry is read-only)
is planned.

## Removing it

`hatchyard remove registry` removes the StatefulSet and Service; the volume
with the images (a claim from the StatefulSet's template) stays until
`--purge`. The mirror in `registries.yaml` is left in place and is harmless
without the registry.
