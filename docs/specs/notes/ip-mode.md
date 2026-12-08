# IP mode: a self-hosted server with no domain

Status: investigated 2026-12-09; the owner chose to build it ("just ip",
ports on the IP, no sslip.io, the self-hoster's own reverse proxy optional
and documented). Step 1 below (the gateway and the setup proxy) is built and
waits for its live run on a real server; steps 2 and 3 are not built. In IP
mode up and upgrade set Traefik's Service to ClusterIP, so ports 80 and 443
are free for the self-hoster's own nginx or Caddy.

## The ask

Owner, 2026-12-09: self-hosters may run Hatchyard on a bare IP address, with
no domain and no sslip.io. "Use IPs instead, it's a self-hosted version; they
will need to do the setup for nginx or something else... We are providing a
free open-source solution; they need to figure out the hosting portion."
Hatchyard serves on the IP; the self-hoster puts their own reverse proxy
(nginx, Caddy...) and TLS in front. Hosted servers keep their domains.

Today `hatchyard up --domain 203.0.113.10` turns the address into
`203.0.113.10.sslip.io` (commit 77f06bb). That stays until IP mode replaces
it: taking it out first would bring back the old failure (up accepts the IP,
then times out waiting for certificates).

## Why this is bigger than it looks

Hatchyard routes everything by host name, and the names are baked in far
past the Ingress objects:

1. **Routing.** The gateway (`yard.`), the setup proxy (`hatchyard-setup.`),
   Gitea, ArgoCD, Jenkins, the demo site and every app (`<app>.`) are Traefik
   Ingress host rules on k3s's Traefik, with Let's Encrypt (ACME) and port 80
   sending everything to https (`internal/ingress`, `internal/bundles/ingress.go`,
   `internal/cluster/gateway.go`, `internal/cluster/argodefault.go`,
   `internal/engine/generate/network.go`, `internal/templates/deploy.go`).
2. **Two kinds of address, not one.** In domain mode one URL works
   everywhere: a browser, the CLI on the server and a pod inside the cluster
   all reach `https://gitea.<domain>`. In IP mode with ports on 127.0.0.1
   (see "Secure by default"), 127.0.0.1 inside a pod is the pod itself. Every
   in-cluster caller needs the Service's in-cluster address instead
   (`http://gitea-http.gitea.svc.cluster.local:3000`), and every browser-facing
   setting needs the outside address. Today these are the same string in:
   - Jenkins values: Gitea, gateway (`/api/scans`, `/api/registry/build-tokens`)
     and ArgoCD URLs (`bundles/jenkins/values.yaml`).
   - ArgoCD's repository credential for Gitea (`bundles/argocd/values.yaml`),
     the demo site's repo URL (`cluster.DemoRepoURL`), and the clone URLs of
     every template's Git repository (`internal/templates/plan.go`, `work.go`).
   - The registry's token realm (`bundles/registry/registry.yaml`), read by
     containerd on the node, and its setup check (`bundles/registry/setup.yaml`).
   - The gateway's own tool calls to ArgoCD and Jenkins (`internal/tools/argocd`,
     `internal/tools/jenkins` take the base URL from the bundle's host).
   - Gitea `ROOT_URL`/`DOMAIN`, ArgoCD `url`, Jenkins `jenkinsUrl` (browser
     facing).
3. **Apps.** Recipes resolve `app.url` / `app.host` to `https://<prefix>.<domain>`
   (`internal/recipes/resolve.go`), apps can have extra domains of their own
   (`internal/gateway/apps.go`), and the engine reports `https://` URLs
   (`internal/engine/deploy.go`, `template.go`, `gateway/model`, `tools/kube`).
   In IP mode each public app port needs a port on the server that never
   changes while the app exists, given out by the gateway (which deploys apps
   from inside the cluster) and freed when the app is deleted.
4. **The setup proxy** is told apart from the operator API by its Host
   header, uses a `__Host-` Secure cookie, and checks the Origin against
   `https://hatchyard-setup.<domain>` (`internal/gateway/setup.go`,
   `mcpserver.go`). Over plain http with no name, all three change.
5. **Up, upgrade, status, add, demo** build `https://yard.<domain>` and the
   per-tool names (`gatewayURL`, `hosts`, `WaitHealthy`, `status` checks).

## Port routing: what k3s offers

Each door (the gateway, the setup proxy, each building block, each app port)
gets its own port on the server, plain http. The ports must listen on
127.0.0.1 by default, apps come and go without restarting anything shared,
and a host firewall must not be the only guard.

| Option | Binds only 127.0.0.1? | Dynamic? | Verdict |
|---|---|---|---|
| Service type LoadBalancer through k3s's servicelb (klipper-lb) | No. Its svclb pods use hostPort, which is an iptables DNAT on every node address. `loadBalancerSourceRanges` is a firewall rule inside the svclb pod. | Yes | Rejected: the guard is a firewall rule. |
| NodePort | No by default (all node addresses). kube-proxy's `--nodeport-addresses=127.0.0.1/32` is cluster-wide, needs k3s server flags (reinstall), and loopback NodePorts depend on `route_localnet=1` (the CVE-2020-8558 class of bug). Ports only from 30000-32767. | Yes | Rejected. |
| hostPort with `hostIP: 127.0.0.1` on app pods | iptables DNAT again, per pod not per Service (blue/green breaks), and the PodSecurity baseline level forbids hostPort on app namespaces. | Partly | Rejected. |
| Extra Traefik entry points (`127.0.0.1:<port>`) via the HelmChartConfig Hatchyard already writes | Yes, a real socket bind, if Traefik runs with hostNetwork. | No: entry points are static. Each new app edits the HelmChartConfig and restarts Traefik (every site blinks); declaring 1000 spare entry points up front is heavy. | Fine for the fixed doors only; not for apps. |
| **A small port forwarder of our own** (recommended) | Yes: `net.Listen("tcp", "127.0.0.1:<port>")`, a real socket on the loopback address, enforced by the kernel. | Yes: it reads a port table and opens and closes listeners as the table changes. | Recommended. |
| The same forwarder as a host service (systemd, like `hatchyard agent`) | Yes | Yes | Workable, but it lives outside the cluster: separate upgrade path, and it needs a kubeconfig on the host to find Services. Second choice. |

### The recommended forwarder

- Part of the `hatchyard` binary (`hatchyard ports serve`), shipped in the
  gateway image, run as a one-replica Deployment with `hostNetwork: true` in
  a namespace of its own, `hatchyard-ports`.
- hostNetwork needs the namespace's PodSecurity level at `privileged` (baseline
  forbids it), so the pod itself carries everything else: runs as non-root,
  all capabilities dropped (ports above 1024 need none), read-only root file
  system, no privilege escalation, `automountServiceAccountToken: false`, no
  RBAC at all.
- The port table is a ConfigMap (`hatchyard-ports/ports`) mounted as a volume;
  the forwarder polls the file (kubelet refreshes it within about a minute).
  Each line: port, Service address (`<svc>.<ns>.svc.cluster.local:<port>`),
  owner (`gateway`, `bundle/gitea`, `app/<id>/<port name>`).
- It copies bytes both ways (TCP), so WebSockets and anything else pass
  through unchanged; `dnsPolicy: ClusterFirstWithHostNet` lets it resolve
  Service names.
- Bind address: `127.0.0.1` by default, the IP given to up with
  `--listen public`. Never `0.0.0.0`, so a second address on the server (a
  private network, IPv6) is not opened by accident.
- Writers: `up`/`add`/`upgrade` (fixed doors, from the CLI's kubeconfig) and
  the gateway (app ports). The gateway gets a Role in `hatchyard-ports`
  limited to `get`/`update` on that one ConfigMap (`resourceNames`), and
  updates with the resourceVersion so two writers never lose an entry.

Unverified points to check on a real Ubuntu 24.04 server before building on
them: (a) a hostNetwork pod reaches ClusterIP Services and app pods under
k3s's network policy controller (kube-router lets traffic from the local node
through, which is what app NetworkPolicies would rely on in place of the
"from Traefik" rule); (b) kube-proxy on k3s sets `route_localnet=1` and adds
its own DROP rule for 127.0.0.0/8 traffic from other machines; the 127.0.0.1
promise relies on that rule as it does for kubelet's own 127.0.0.1 ports, so
up should check the rule is there.

## Port scheme

| Door | Port |
|---|---|
| Gateway (operator API, MCP) | 8080 |
| Setup proxy (manual app first-run pages) | 8081 |
| Gitea | 8100 |
| ArgoCD | 8101 |
| Jenkins | 8102 |
| Demo site | 8110 |
| Apps, one per public app port | 9000-9999, given out lowest free first, kept while the app exists |

Registry and Rollouts have no door (inside the cluster only). Fixed ports
for future building blocks continue from 8103. Apps' extra domains of their
own are refused in IP mode, with a plain message that the reverse proxy is
where names go.

## Secure by default

Operator keys, MCP bearer tokens and setup cookies cross these ports in clear
text. So:

- Every port listens on 127.0.0.1 unless up was given `--listen public`.
  The self-hoster's reverse proxy on the same server, or an SSH tunnel
  (`ssh -L 8080:127.0.0.1:8080 server`), reaches them.
- With `--listen public`, up and status print every time: "Hatchyard
  listens on <ip> without TLS. Anything sent to it, including your keys, can
  be read by anyone on the network between you and the server. Put a reverse
  proxy with TLS in front, and go back to 127.0.0.1 with: hatchyard upgrade
  --listen local".
- In IP mode up does not touch Traefik's ACME settings, and no Ingress is
  made. Built: up and upgrade set Traefik's Service to ClusterIP, so
  servicelb opens neither 80 nor 443 and the self-hoster's proxy can take them.

## Cookies on one IP

Browsers keep cookies per host name, not per port. On `http://203.0.113.10`
every door shares one cookie jar (and so do tunnelled `localhost` ports):

- App A's login cookie is sent to app B's port. A malicious or compromised
  app can read the sessions of every other app the person uses on that
  server. Hatchyard cannot fix this: apps set their own cookies.
- The setup proxy's session cookie is sent to every app's port too. An app
  that captures it could drive another app's first-admin page while the
  session lasts (at most 30 minutes).
- Local storage, IndexedDB and service workers are per origin (port
  included), so they stay apart.

The fix is the one the owner named: the self-hoster's reverse proxy gives
each door a name of its own (`gitea.example.com`, `app1.example.com`), which
also gives each its own cookie jar. The docs say so plainly. Cheap
mitigations Hatchyard should make anyway in IP mode:

- The setup proxy gets its own listener in the gateway (port 8081) instead of
  a Host-header check, since there is no name to check.
- Setup cookie: named `hatchyard-setup` (no `__Host-` prefix, which requires
  Secure), not Secure over http, still HttpOnly, SameSite=Strict, Path=/.
- Setup cookie bound to the client address that entered the session; a
  replay from an app's server comes from another address and is refused.
- Origin check: the Origin must be `http://` or `https://` plus the request's
  own Host header. This works on the bare port and behind a reverse proxy
  with a name, and still refuses another app's port.
- Responses keep `Cache-Control: no-store`; app cookies still lose their
  Domain attribute.

Open for step 3 (from the security review of step 1): browsers send no
`Sec-Fetch-*` headers to a plain-http IP (they are sent only to secure
origins), so the setup proxy's cross-site checks lean on Origin alone, and a
GET carries no Origin. Once other apps' ports share the IP, a page on one
app's port can make the browser send GETs, with the setup cookie, to the
setup port. Decide before step 3 opens app ports: for example refuse a GET
that is not a top-level navigation by other means, or require https (the
self-hoster's reverse proxy) for setup when apps share the IP.

## The outside address of each door

Once a self-hoster puts nginx in front with names, Gitea's `ROOT_URL`,
ArgoCD's `url`, Jenkins' `jenkinsUrl`, the setup link and app URLs must show
those names, not `http://<ip>:<port>`. IP mode therefore needs a place to
record each door's outside address, defaulting to `http://<ip>:<port>`, for
example `hatchyard door set gitea https://gitea.example.com`, stored in the
install config (`hatchyard.yaml`) for blocks and with the app for apps.
Without it, IP mode only works for people who browse to the bare IP.

## Install config

`hatchyard.yaml` gains:

```yaml
mode: ip            # "domain" when empty, for configs written before
ip: 192.0.2.10
listen: local       # or public
doors:              # outside addresses set by the self-hoster
  gitea: https://gitea.example.com
```

`domain` stays empty in IP mode; every reader of `cfg.Domain` must check
the mode first. `upgrade`, `add`, `status` and the gateway (through a new
`HATCHYARD_IP` / `HATCHYARD_LISTEN` setting) follow it.

## Size

| Work | Days |
|---|---|
| Forwarder, its manifests, port table, tests | 1.5 |
| Config, up (`--ip`, `--listen`), upgrade, status, the sslip rewrite removed | 1 |
| Gateway: second listener, setup proxy cookie/Origin/address binding, links | 1 |
| Building blocks: two kinds of URL in values, doors instead of Ingress | 1 |
| Apps: port allotment in the gateway, recipes, engine, NetworkPolicy from the node | 1.5 |
| Templates and the demo site: in-cluster clone URLs, ArgoCD repo URL | 1 |
| Gateway tools (ArgoCD, Jenkins) on in-cluster URLs | 0.5 |
| Door outside addresses (`hatchyard door set`) | 0.5 |
| Docs (install, design spec, nginx example) | 0.5 |
| A live run on a fresh Ubuntu 24.04 server in IP mode, both listen modes | 1 |

About 9 days, and most of it cannot be checked without a real k3s server.

## Recommendation

Build it in three steps, each one useful and safe on its own:

1. **Gateway only (2-3 days).** Forwarder, config, `up --ip` / `--listen`,
   upgrade, status, the gateway and setup proxy on 8080/8081 with the cookie
   changes above, docs with the nginx example. `add` and app deploys refuse
   in IP mode with a plain message ("building blocks and apps need a domain
   for now; see docs/install.md"). The sslip rewrite goes away here, and
   `--domain <bare ip>` means `--ip`.
2. **Building blocks (2-3 days).** Doors for Gitea, ArgoCD and Jenkins, the
   in-cluster/outside URL split in their values, the demo site, the gateway
   tools, `hatchyard door set`.
3. **Apps and templates (2-3 days).** Port allotment, recipes, engine,
   templates' clone URLs, NetworkPolicy from the node.

Each step ends with a live run on a real server. The live test
(`internal/livetest`, domain mode with 127.0.0.1.sslip.io) stays as it is;
IP mode gets a live test of its own in step 1.

Questions for the owner:

- Is `--listen public` wanted at all, or is 127.0.0.1 plus "use a reverse
  proxy or an SSH tunnel" enough? Leaving it out removes the clear-text risk
  entirely.
- Should step 1 ship alone (gateway and MCP on an IP, no tools yet), or wait
  for step 2?
