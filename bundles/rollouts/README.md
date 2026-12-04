# Rollouts

Argo Rollouts, the controller that makes every deploy blue/green. It has no web
page and no tools of its own: it is installed first because the `argocd`
bundle needs it, and an application's `deploy/` folder uses a `Rollout` in
place of a `Deployment` (see `demo/site/deploy/rollout.yaml`).

The chart (`argo-rollouts` 2.43.12, controller v1.10.2 pinned by digest)
installs its CRDs and the cluster-wide role the controller needs through Helm,
the same way the other charts do; the bundle manifest holds no cluster-wide
objects. It is a separate bundle because a bundle installs one chart, and this
is smaller than letting a manifest name several. Its install check is Helm
waiting for the controller to be ready (the manifest has no `health` address).
