# Registry

A private container registry inside the cluster for the images Hatchyard
builds from source (see [docs/builds.md](../../docs/builds.md)), so apps
built from git do not need Gitea. It is
[distribution](https://github.com/distribution/distribution) 3.1.3, pinned by
digest, with its images on a 20 GiB volume.

Install it with `hatchyard add registry`; the engine also installs it the
first time an app needs a build.

## Not on the internet

There is no Ingress and no host name under your domain. The registry is a
ClusterIP Service, `registry.registry.svc.cluster.local:5000`, and every image
in it is named `registry.registry.svc.cluster.local:5000/<team>/<app>`. Nothing
is published on a NodePort or a host port.

## Two users

The install makes two passwords and keeps them in the gateway's store:

| Secret | User | Used by |
|---|---|---|
| `registry/push-password` | `push` | the build namespace `hatchyard-build` only, as kaniko's `config.json` |
| `registry/pull-password` | `pull` | the node's container runtime, and the pull Secret `hatchyard-registry` in each app namespace |

An init container turns them into a bcrypt htpasswd file in memory; the
passwords reach the pod only through the Secret `registry-users`. distribution
gives every htpasswd user the same rights, so the two users are separate to be
revoked separately, not because `pull` cannot push. The registry is reachable
only inside the cluster, and app namespaces block egress to cluster addresses.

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

and restarts k3s so containerd reads it; running pods keep running. Other
entries in the file are kept. The cluster IP is reachable from the node
through kube-proxy and the traffic never leaves the machine, so plain HTTP is
used. Running `hatchyard add registry` again rewrites the file only when the
cluster IP or the password changed.

containerd gives a pod's pull credentials only to the registry named in the
image, not to a mirror, which is why the mirror carries the `pull` credential
itself. The engine still lists the `hatchyard-registry` pull Secret on app
pods, so the pod spec is right for any runtime that pulls by the registry's
name.

On a cluster that is not the k3s on this machine, `hatchyard add registry`
changes no node and says what each node's runtime needs instead.

## Removing it

`hatchyard remove registry` removes the StatefulSet and Service; the volume
with the images (a claim from the StatefulSet's template) stays until
`--purge`. The mirror in `registries.yaml` is left
in place and is harmless without the registry.
