# Install Hatchyard

This guide takes you from an empty Linux box to a running gateway. It is
often a few minutes; DNS changes can take longer. No building block (Gitea,
Jenkins, ArgoCD and the rest) is installed with it: each is installed when a
setup that needs it is deployed, or when you add it yourself
([Add the tools](#add-the-tools)).

## What you need

- A fresh Ubuntu 22.04 or 24.04 server with a public IP address, and root (or
  `sudo`). Any host works. On another system `up` stops, because Hatchyard is
  not tested there; `--allow-untested-os` lets it go on anyway.
- A server big enough for what you will run:

  | You run | CPUs | Memory | Free disk |
  |---|---|---|---|
  | The gateway and apps, no building blocks (the minimum) | 2 | 4 GB | 10 GB |
  | Every building block (Gitea, Jenkins, Argo CD), with builds | 4 | 8 GB | 25 GB or more |

  A server that runs only ready-made apps, such as the Marketing kit,
  Ad studio, Automation hub and Private AI workspace setups, needs no
  building blocks, so the first size is enough. A setup that builds your
  own code, such as Website with a build or Web app with a database, needs
  them, and the second size.

  These come from our own server with every building block installed and
  idle: k3s and Linux take about 1.9 GB, Jenkins about 605 MB (1 to 2 GB
  while it builds), Argo CD about 350 MB, Traefik 148 MB, Gitea 90 MB, Argo
  Rollouts 90 MB, the gateway 76 MB and the registry 43 MB. That is about
  3.5 GB in use. A build also uses up to 14 GB of disk while it runs.

  `up` checks the server before it installs anything. It stops when there is
  less than 2 GB of memory or 10 GB free on `/var/lib`, and warns when the
  server is under the sizes above.
- Ports 80 and 443 open to the internet, and nothing else on the server
  listening on them (`up` checks; stop any web server first). Port 80 is
  needed to get certificates, and it redirects to HTTPS afterwards. The
  Kubernetes ports (6443 for the API, 10250 for the kubelet and the others)
  must not answer other machines: when Hatchyard installs k3s, `up` closes
  them on the server itself, so this holds with or without a firewall at your
  server provider (see [Firewall](#firewall)). In IP mode (no domain) 80 and
  443 are left to your own web server instead, and `up` checks that 8080 and
  8081 are free.
- A name for the box. Either:
  - **A domain you control.** This guide uses `example.com`; use yours. Point
    these records at the box's public IP address: `yard.example.com` (the
    gateway), and one for each tool you plan to add (`gitea.example.com`,
    `jenkins.example.com`, `argocd.example.com`), or one wildcard record,
    `*.example.com`, which covers all of them. If you will run the [demo](demo.md),
    its sample site needs `site.example.com` too; a wildcard covers it. Make the records first; the
    certificates can only be issued once the names point at the box.
  - **No domain at all.** Pass the box's IP address, `--ip 203.0.113.10`.
    Hatchyard then answers on ports of the server, with no names and no
    certificates; putting a reverse proxy with TLS in front is up to you.
    See [IP address only](#ip-address-only). For now IP mode runs the gateway
    and the MCP address only: building blocks, apps and templates still need
    a domain.
- Kubernetes 1.30 or newer (k3s installed by Hatchyard already is). This only
  matters with `--kubeconfig` and a cluster of your own: Jenkins limits what
  its build pipeline may do outside its namespace with a
  ValidatingAdmissionPolicy, which older clusters do not have, and
  `hatchyard add jenkins` stops there with
  `jenkins needs Kubernetes 1.30 or newer (it uses a ValidatingAdmissionPolicy); this cluster does not have it.`

Installing Kubernetes needs Linux. On another system, `up` stops with:
`Installing Kubernetes needs Linux. On this machine, pass --kubeconfig for an existing cluster.`

## Get the program

One line, on the box. It takes the install script from the newest release on
GitHub, where it is published with the program, listed in `SHA256SUMS` and
covered by its signature (see [Check a release](#check-a-release)). The script
downloads the newest release, checks it, installs `hatchyard`, and, because of
the arguments after `--`, runs `hatchyard up` for you (as root, through
`sudo`):

```sh
curl -fsSL https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh | sh -s -- --domain example.com --email you@example.com
```

To read the script before you run it, download it first:

```sh
curl -fsSLO https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh
less install.sh
sh install.sh --domain example.com --email you@example.com
```

For an exact version, take the script from that release's tag and set
`HATCHYARD_VERSION` to the same tag, so the script and the program match:

```sh
curl -fsSL https://raw.githubusercontent.com/hatch-work/hatchyard/v0.1.0/deploy/install.sh | HATCHYARD_VERSION=v0.1.0 sh -s -- --domain example.com --email you@example.com
```

`v0.1.0` is an example; any tag from the
[release page](https://github.com/hatch-work/hatchyard/releases) works.

With no arguments, the script only installs the program and prints what to run
next. Settings, as environment variables:

| Variable | Meaning |
|---|---|
| `HATCHYARD_VERSION` | Install this release (for example `v0.1.0`) instead of the latest. |
| `HATCHYARD_DOWNLOAD_URL` | Take the files from this address instead of GitHub: a mirror, or a box with no internet. It must be https. |
| `HATCHYARD_BIN_DIR` | Put the `hatchyard` command here instead of `/usr/local/bin`. |
| `HATCHYARD_LIB_DIR` | Keep the program here instead of `/usr/local/lib/hatchyard` (by default `lib/hatchyard` next to the bin folder). |

The program goes in its own folder, `/usr/local/lib/hatchyard/hatchyard`,
which only root may change, and `/usr/local/bin/hatchyard` is a link to it.
The installer agent may replace the program in that folder when the console
upgrades the server ([Upgrade from the console](#upgrade-from-the-console)),
and may write no other program folder.

If the download says there is no release yet, build from source (below).

## Check a release

The installer checks the download against `SHA256SUMS`. If `cosign` is
installed it also checks the signature on that file. You can do both by hand,
for the binary and for `install.sh`, which is listed in `SHA256SUMS` too.
Download `SHA256SUMS`, `SHA256SUMS.sigstore.json` and the files you want to
check from the [release page](https://github.com/hatch-work/hatchyard/releases),
then in that folder:

```sh
sha256sum -c SHA256SUMS --ignore-missing

cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/hatch-work/hatchyard/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  SHA256SUMS
```

The first command checks each file against `SHA256SUMS`. The second checks that
`SHA256SUMS` was signed by this repository's release workflow. The gateway
image is signed too. To check it, take its digest from the release notes (the
"Gateway image" line), or from the program you downloaded: `hatchyard version`
prints the image it has built in, and `hatchyard up` prints the same
"Gateway image" line when it runs:

```sh
cosign verify ghcr.io/hatch-work/hatchyard@<digest>   --certificate-identity-regexp '^https://github\.com/hatch-work/hatchyard/\.github/workflows/release\.yml@refs/tags/v'   --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

More in [Releasing](releasing.md).

## Build from source

You need Go 1.27 or newer.

```sh
git clone https://github.com/hatch-work/hatchyard
cd hatchyard
go build -o hatchyard ./cmd/hatchyard
sudo install hatchyard /usr/local/bin/
```

**Important:** a build from source is a development build. It does not know
which gateway image to install, so `up` stops with "This is a development build
of hatchyard, so it does not know which gateway image to install. Name one with
--gateway-image". Name a gateway image you built or took from a release, for
example `--gateway-image ghcr.io/hatch-work/hatchyard@sha256:...`.

## Install the gateway

Run this on the box:

```sh
sudo hatchyard up --domain example.com --email you@example.com
```

When Hatchyard installs k3s, your email is used for Let's Encrypt certificates
and for scan alerts. With `--kubeconfig` it only goes into the default policy's
notify list.

Use an address you receive mail at. Let's Encrypt refuses addresses at
example.com, example.net and example.org, under the reserved names `.example`,
`.test`, `.invalid`, `.localhost` and `.local`, and at `localhost`, so `up`
refuses them too, before it installs anything.

What happens:

1. Hatchyard installs Kubernetes (k3s) if the box does not have it, and
   closes its ports to other machines ([Firewall](#firewall)).
2. It sets up HTTPS certificates in Traefik.
3. It installs the gateway.
4. It prints the gateway address and your **operator key**, then waits up to
   10 minutes for the gateway to answer.

The output starts like this:

```
Gateway: https://yard.example.com
Operator key: hy_...

This key is shown once. It is also saved, readable only by root, at /etc/hatchyard/operator.key.
```

The key is shown once. A copy is saved at `/etc/hatchyard/operator.key`, and
only root can read it. Keep your own copy somewhere safe too.

The key file is readable only by root, so run the later commands as root: type
`sudo -i`, then the commands. Run the exports below in that root shell: `sudo`
on its own drops them unless you run `sudo -E`.

It then prints the lines to run in your shell before the other `hatchyard`
commands. With the default folder, `/etc/hatchyard`, there is one:

```sh
export HATCHYARD_GATEWAY=https://yard.example.com
```

`add`, `remove`, `status` and `upgrade` find everything in `/etc/hatchyard` and
need no exports. `keys` and `logs` read the key from
`/etc/hatchyard/operator.key` too, but they do not read the install's settings,
so they need the gateway's address from `HATCHYARD_GATEWAY` (or `--gateway`).

If you chose another folder with `--config-dir`, two more lines are printed,
so every command finds that folder and the key in it:

```sh
export HATCHYARD_CONFIG_DIR=/srv/hatchyard
export HATCHYARD_OPERATOR_KEY_FILE=/srv/hatchyard/operator.key
export HATCHYARD_GATEWAY=https://yard.example.com
```

If you run `up` again after it worked, it says Hatchyard is already installed
and changes nothing.

To keep every app's data on a separate, attached disk, add `--data-disk auto`:
see [A data disk](#a-data-disk).

### Use a cluster you already have

If you already run Kubernetes, point Hatchyard at it. It will not install k3s:

```sh
hatchyard up --domain example.com --email you@example.com --kubeconfig /path/to/kubeconfig
```

If your cluster does not use Traefik, add `--ingress-class <name>`. The
default is `traefik`.

With your own cluster, Hatchyard does not set up certificates. The cluster
must run Traefik (or the ingress class you name) with a Let's Encrypt
certificate resolver called exactly `letsencrypt`, because the gateway and each
tool ask for that resolver by name. Without it, the addresses get no
certificates and `up` ends with "does not answer".

## IP address only

A server with no domain runs in **IP mode**. Hatchyard gives you the
software; how the server is reached (a reverse proxy, TLS, a firewall) is
yours to set up. You may already run nginx or Caddy; the examples below fit
next to it.

```sh
sudo hatchyard up --ip 203.0.113.10
```

`--domain 203.0.113.10` means the same and says so. `--email` is optional in
IP mode: no certificates are issued, so it only goes into the scan alerts.
IP mode runs on the server's own k3s; it does not take `--kubeconfig`.

What is different from a domain:

- No names, no certificates, no redirect to https. Ports 80 and 443 are
  left to you: `up` and `upgrade` keep k3s's Traefik inside the cluster
  (its Service becomes a ClusterIP, so k3s stops opening 80 and 443 for it),
  and the check before installing asks for 8080 and 8081 to be free, not
  80 and 443. Your own nginx or Caddy can hold them, before or after the
  install. On a first install k3s opens 80 and 443 for Traefik for the
  minute or two before `up` moves it, so a web server already running may
  miss requests then. Keep no
  `traefik-config.yaml` under `/var/lib/rancher/k3s/server/manifests`: k3s
  would put Traefik back on 80 and 443.
- Each door is a port on the server, plain http:

  | Door | Port |
  |---|---|
  | Gateway: the operator API and the MCP address (`/mcp`) | 8080 |
  | Setup pages of apps you finish setting up by hand | 8081 |

  Ports for building blocks (8100 and up) and apps (9000 to 9999) come in a
  later version. Until then `hatchyard add`, the demo, and deploying apps or
  templates stop with "not yet in IP mode; it is coming next".

- A small port forwarder, `hatchyard ports serve`, opens these ports. It runs
  in the namespace `hatchyard-ports` on the server's own network, as a
  non-root user with no capabilities, a read-only file system and no access
  to Kubernetes. Its port table is the ConfigMap `hatchyard-ports/ports`.

### The ports answer only on the server itself

By default every port listens on `127.0.0.1`, so nothing off the server can
reach it. Before installing, `up` checks that this holds: Kubernetes lets
traffic for `127.0.0.0/8` into the server (`route_localnet`), and kube-proxy
adds a firewall rule that drops it again when it comes from another machine.
If that rule is missing, `up` stops, installs nothing and says how to add it.

From your own computer, reach the ports through SSH:

```sh
ssh -L 8080:127.0.0.1:8080 -L 8081:127.0.0.1:8081 you@203.0.113.10
```

While that runs, the gateway is at `http://127.0.0.1:8080` on your computer.
Point your MCP client at `http://127.0.0.1:8080/mcp`.

To let others in, put a reverse proxy with TLS on the server in front of the
ports. Give each door its own name: the gateway at `yard.example.com`, setup
pages at `setup.example.com`.

**nginx**, with certificates from certbot (`sudo certbot certonly --nginx
-d yard.example.com -d setup.example.com` gets one for both names; it needs
port 80, which IP mode leaves free). As `/etc/nginx/conf.d/hatchyard.conf`:

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

# http: only a redirect to https.
server {
    listen 80;
    listen [::]:80;
    server_name yard.example.com setup.example.com;
    return 301 https://$host$request_uri;
}

server {
    listen 443 ssl;
    listen [::]:443 ssl;
    server_name yard.example.com;
    ssl_certificate     /etc/letsencrypt/live/yard.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/yard.example.com/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_buffering off;          # MCP answers stream
        proxy_read_timeout 1h;
    }
}

server {
    listen 443 ssl;
    listen [::]:443 ssl;
    server_name setup.example.com;
    # certbot's one certificate for both names is filed under the first.
    ssl_certificate     /etc/letsencrypt/live/yard.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/yard.example.com/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:8081;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
    }
}
```

Check it and load it with `sudo nginx -t && sudo systemctl reload nginx`.

**Caddy**, which gets the certificates itself on ports 80 and 443 and
redirects http to https (`/etc/caddy/Caddyfile`, then `sudo systemctl
reload caddy`):

```
yard.example.com {
    reverse_proxy 127.0.0.1:8080 {
        flush_interval -1
    }
}

setup.example.com {
    reverse_proxy 127.0.0.1:8081
}
```

Both pass on the browser's address (`X-Forwarded-For`) and that it used
https (`X-Forwarded-Proto`). Hatchyard believes those headers only from a
program on the server itself, so keep the proxy on the same server. Point the
names at the server in DNS, and keep ports 8080 and 8081 closed to the
internet: they listen on `127.0.0.1` anyway.

Setup links the gateway hands out still start with `http://127.0.0.1:8081`.
Behind a reverse proxy, open them with your setup name instead
(`https://setup.example.com/...`, same path). Setting each door's outside
address is coming with building blocks in IP mode.

### Listening on the IP address itself

```sh
sudo hatchyard up --ip 203.0.113.10 --listen public
```

The ports then listen on `203.0.113.10` (never on every address, so a second
network on the server is not opened by accident). There is no TLS: anything
sent, including your operator and client keys, MCP tokens and setup pages, can
be read by anyone on the network between you and the server. `up` and every
`hatchyard status` say so. Use it only on a network you trust, or with your
own TLS in front, and go back with:

```sh
sudo hatchyard upgrade --listen local
```

### One cookie jar for every port

A browser keeps cookies per host name, not per port. On `http://203.0.113.10`
(and on `127.0.0.1` through a tunnel) every door shares one cookie jar, so an
app's login cookie is also sent to every other port of the server, and a
setup page's session cookie too. A bad app could use what it is sent.
Hatchyard ties a setup session to the address of the browser that opened it,
so a copied setup cookie does not work from anywhere else, but it cannot do
the same for the apps' own cookies. The fix is the reverse proxy above: a name
for each door gives each its own cookie jar.

## Add the tools

`up` installs no building blocks. Deploying a setup from the console
installs the ones it needs first, so you only need these commands to add one
yourself. Add Gitea first:

```sh
hatchyard add gitea
```

When it finishes it prints:

```
gitea is ready at https://gitea.example.com
Give an AI access with: hatchyard keys create --name claude --grant gitea:read,write
```

Then add the others. Some tools need others first:

| Tool | Needs |
|---|---|
| `gitea` | nothing |
| `registry` | nothing |
| `rollouts` | nothing |
| `argocd` | `gitea` and `rollouts` |
| `jenkins` | `gitea`, `argocd` and `registry` |

So the order is:

```sh
hatchyard add gitea
hatchyard add registry
hatchyard add rollouts
hatchyard add argocd
hatchyard add jenkins
```

You do not have to add them all. Add only what you want.

## Check on things

```sh
hatchyard status
```

It lists each installed tool with its version, address and health, then the
gateway, then the last few calls your AI made. It exits with an error if
something does not answer. Run as root on a server where Hatchyard installed
k3s, it also says when the [firewall](#firewall) is not in place.

## Firewall

k3s listens on every address of the server, the public one too. On a server
where Hatchyard installs k3s, `hatchyard up` (and `hatchyard upgrade`, for a
server set up before) closes these ports to other machines, on the server
itself, so it does not depend on a firewall at your server provider:

| Port | What answers there |
|---|---|
| 6443 | The Kubernetes API (and k3s's join port) |
| 10250 | The kubelet |
| 2379, 2380, 2381 | etcd, when k3s uses it |
| 5001 | k3s's embedded image registry, when it is on |
| 6444, 10010, 10248, 10249, 10256, 10257, 10258, 10259 | k3s's other inner ports (most answer on 127.0.0.1 only; closed anyway) |
| 8472/udp | The pod network between machines (flannel's VXLAN) |

If k3s's settings move the API to another port (`https-listen-port`), that
port is closed too.

Still let through to those ports:

- the server itself, on any of its addresses (`kubectl` on the server, and
  apps that run on the host network);
- the apps: the pod network and the service network, read from k3s's
  settings (`cluster-cidr` and `service-cidr` in
  `/etc/rancher/k3s/config.yaml` or `k3s.service`), or k3s's defaults,
  `10.42.0.0/16` and `10.43.0.0/16`. Apps reach the Kubernetes API through
  its service address, and that traffic comes from the pod network. These
  two ranges are let through for TCP only, so a packet that only pretends to
  come from them cannot reach the pod network over 8472/udp;
- the addresses in `firewallAllow` (below).

Nothing else is touched: ports 80 and 443, SSH, and IP mode's 8080 and
8081 stay as they were.

The rules are a chain of Hatchyard's own, `HATCHYARD-INPUT`, that `INPUT`
jumps to. It only drops or lets traffic go on to the rest of the firewall; it
never accepts anything, so it does not open a port that another rule closes.
`up` writes the rules to `/etc/hatchyard/firewall-v4.rules` (and
`firewall-v6.rules` when the server has IPv6), and a systemd service,
`hatchyard-firewall.service`, loads them with `iptables-restore --noflush`
when the server starts, before k3s. A timer, `hatchyard-firewall.timer`, loads
them again every minute, so they come back if something clears the firewall.
Both files and both units are rewritten by `hatchyard up` and
`hatchyard upgrade`: change `hatchyard.yaml`, not them.

### The cloud metadata service

A cloud server reads its own settings from the cloud's metadata service at
`169.254.169.254`, among them the script it ran at first boot (for a server
ordered from the console, that script holds a registration token). The server
reaches that address through its network, and so would every app. The same
rules files keep the apps away from it, with two more chains in the `mangle`
table, each jumped to first:

- `HATCHYARD-METADATA`, from `PREROUTING`, drops traffic from the pod network
  and the service network to `169.254.169.254` as it comes in. It sees the
  address a packet was sent to, before anything rewrites it or decides where
  it goes, so it also covers a metadata service that answers on the server
  itself.
- `HATCHYARD-METADATA-FWD`, from `FORWARD`, drops everything the server
  passes on to `169.254.169.254`, whatever address it comes from. It sees
  the final address, after any rewrite, so a packet sent to another address
  and rewritten to the metadata one is dropped too, and so is one from an app
  that forges its source address.

The IPv6 address some clouds use, `fd00:ec2::254`, gets the same rules (the
first one only on a cluster with IPv6 pod addresses).

The server itself still reaches the service: the `hatchyard` programs, the
installer agent and cloud-init make their own traffic, which neither chain
sees. Apps are not allowed on the host network, so they cannot take that way.

Hatchyard does not use the `filter` table's `FORWARD` chain for this: the
network policy rules k3s keeps at its top accept traffic a `NetworkPolicy`
allows, and a drop placed after them would be skipped. The `mangle` table
runs before it, whatever it accepts.

To look at the rules:

```sh
sudo iptables -L HATCHYARD-INPUT -n -v
sudo iptables -t mangle -L HATCHYARD-METADATA -n -v
sudo iptables -t mangle -L HATCHYARD-METADATA-FWD -n -v
```

When an upgrade is run by the installer agent (an upgrade from the console),
the agent may not write `/etc/systemd`: it loads the rules at once, and, on a
server that does not have the service yet (or has one from a release before
the metadata chains), says to run `sudo hatchyard upgrade` once on the server
so they stay in place after a restart. `hatchyard status` says so too, and
says when any of the chains is missing.

### Let a machine in

To use `kubectl` from your own computer, you do not need to open anything:
go through SSH, and the API sees the connection come from the server itself.

```sh
ssh -L 6443:127.0.0.1:6443 root@yard.example.com
```

Then point your kubeconfig's `server:` at `https://127.0.0.1:6443`.

If a machine really needs these ports, such as a monitoring server that reads
the kubelet, name it in `firewallAllow` in `/etc/hatchyard/hatchyard.yaml`,
then run `sudo hatchyard upgrade`:

```yaml
firewallAllow:
  - 192.0.2.7          # one machine
  - 198.51.100.0/28    # a small range
```

Each entry is an address or a range. A range wider than `/16` (IPv4) or `/48`
(IPv6) is refused: that would open the ports to a large part of the internet.
The Kubernetes API still asks for credentials; the entry only lets the
machine reach it. Opening the ports to every address is not offered.

The other machines of a cluster of several (not offered yet) will go in the
same list.

## Upgrade

```sh
hatchyard upgrade
```

With no name, this updates the gateway. On a machine where `hatchyard up`
installed Kubernetes (k3s), it puts the [firewall](#firewall) in place (a
server set up before it existed gets it here) and refreshes the HTTPS settings in Traefik, so a
newer version can bring in setting changes. Once the gateway answers, it then
upgrades each installed building block (tool) whose version in this
hatchyard is newer than the one it runs: one at a time, a block after the
blocks it needs, each with the same steps as `hatchyard upgrade <name>`
(a snapshot first, then the new version with its saved settings). This is
how a fix that lives in a building block (a new Jenkins image, new Gitea
token scopes) reaches a server. A block that fails keeps its old version
and is named with the reason; it does not undo the upgrade of Hatchyard
itself or stop the other blocks, and the command still succeeds. Run
`hatchyard upgrade <name>` for it once the cause is fixed. Running
`hatchyard upgrade` again upgrades only what is still behind. What the last
run did to each block is kept in `upgrade-blocks.json` in the config folder.
A block on a withdrawn version with nothing newer is warned about.

To move to a new Hatchyard version, put the new `hatchyard` program in place of
the old one (`/usr/local/lib/hatchyard/hatchyard`; running `install.sh` again
does that), then run `sudo hatchyard upgrade`. When the installer agent runs as a service
(`hatchyard agent install`) and still runs the old program, the upgrade
restarts it, so it runs the new one, and says so. If the agent is in the middle
of an install, the upgrade waits up to 10 minutes for it to finish; if it is
still busy then, the agent is left alone and the upgrade tells you to run
`sudo systemctl restart hatchyard-agent` later. On a machine without systemd,
or where you run `hatchyard agent` yourself, stop the agent and start it again.

### The private network

The private network lets a team's connector (inside their office) and their
people's VPN devices reach apps that have no public way in. A new server
gets it when `hatchyard up` installs it. A server set up before it existed
gets it only when you ask, because adding it restarts Traefik once, and every
app is unreachable for a few seconds while that happens. Pick a quiet time,
then run:

```sh
sudo hatchyard upgrade --private-network
```

After that, every `hatchyard upgrade` keeps it up to date without restarting
Traefik again. Connectors and VPN devices reach the server on UDP port 51830,
or over HTTPS at `connect.<your domain>` where UDP is blocked. Hatchyard's own
firewall leaves UDP 51830 open; if your cloud provider puts a firewall in
front of the server, allow UDP 51830 there too.

The server side runs as the `hatchyard-tunnel` pod in `kube-system`, and a
NetworkPolicy holds it both ways. In: WireGuard on UDP 51830 from anywhere,
the HTTPS fallback from Traefik only, and its status port from the gateway
only. Out: Traefik's tunnel entry point, the gateway (where it reads the
team's devices every 10 seconds), DNS, and UDP to devices, all outside the
pod network except the first two. It opens no other connection: nothing to
the internet over TCP, the node, the Kubernetes API or other pods. DNS goes
to the server's own resolver (the one in `/etc/resolv.conf`), never the
cluster's.

If the gateway cannot be read, the tunnel keeps the devices it has, so a
gateway restart cuts no one off. After a week without a good read it stops
accepting people's VPN devices, as the gateway would once its member list
is a week old; connectors keep working.

### Upgrade from the console

A console moves a server to another Hatchyard release with an upgrade request
in the install queue (operator key; the console uses
`client.QueueUpgrade`):

```json
{ "kind": "upgrade", "action": "run", "version": "v0.3.13", "requested_by": "console:upgrade" }
```

The gateway takes a release name (`v` and three whole numbers) that is not
older than the release it runs (`version` in `GET /api/install`); the same
release is allowed, to run the upgrade again. A gateway that runs a local
build (`dev`) takes none, and only one upgrade request may be open at a time.

The installer agent then does what you would do by hand:

1. Downloads `SHA256SUMS` and its signature, `SHA256SUMS.sigstore.json`, from
   the release on GitHub, and checks the signature without going online: it
   must be a Sigstore signature from this repository's release workflow for
   that tag (`.github/workflows/release.yml@refs/tags/<version>`, issuer
   `https://token.actions.githubusercontent.com`), checked against Sigstore's
   trusted root built into hatchyard. A missing or wrong signature stops here.
2. Downloads `hatchyard_<version>_linux_<arch>` and checks it against its line
   in `SHA256SUMS`, then runs its `version`, which must print
   `hatchyard <version>`.
3. Keeps the program it runs as `hatchyard-previous` next to it
   (`/usr/local/lib/hatchyard/hatchyard-previous`), and puts the new one in its
   place in one step. It only does this in a folder that root owns and no one
   else may change.
4. Runs the new program's `hatchyard upgrade`, with no settings flags: the
   saved settings (cookie zone, policy, certificates) carry over. That
   upgrade also upgrades each building block that this release ships newer
   (see above); a block that fails does not fail the request.
5. Reports the request done, then starts the new program. As a service it
   stops, and systemd starts it again; run by hand, it replaces itself with
   the new program.

The finished request carries what happened to each building block that had
a newer version, in `blocks` (`GET /api/installs`), and its message names
the blocks upgraded and the ones that were not:

```json
"blocks": [
  { "bundle": "gitea", "from": "1.22.6 revision 5", "to": "1.22.6 revision 6", "state": "upgraded" },
  { "bundle": "jenkins", "from": "2.580.3 revision 5", "to": "2.580.3 revision 6", "state": "failed",
    "message": "... It keeps running 2.580.3 revision 5. Fix the cause, then run: hatchyard upgrade jenkins" }
]
```

`blocks` is left out when no block was newer. An agent from before this
release that runs the upgrade reports only the message; the blocks are
still upgraded.

A request for the release the server already runs downloads and replaces
nothing: it only runs `hatchyard upgrade` again, and `hatchyard-previous` stays
as it was.

When the signature, the checksum or the printed version does not match,
nothing is replaced. When `hatchyard upgrade` fails, the old program is put
back and the request fails with the reason and the end of the output; the
gateway may have been partly upgraded. Fix the cause, then send the upgrade
again.

If the new program does not start, the old one comes back on its own. Before
it stops, the agent writes `upgrade-check.json` in its config folder. Before
each start, the service runs `hatchyard-previous agent check-upgrade`, which
counts the starts in that file. The new agent removes the file once it has
reached the gateway. If it has not by the third start, the check puts
`hatchyard-previous` back in place of the program, and the agent starts with
the release that worked; `journalctl -u hatchyard-agent` says so and why.
This protects upgrades from this release on: an older `hatchyard-previous`
does not have the check, and the start goes on without it.

After such a rollback there is no `hatchyard-previous` any more: it was
renamed back into place as the program. The next upgrade keeps the program it
runs as a new `hatchyard-previous`. Until then the check before each start
has no program to run, and the agent still starts: the unit's line is
`ExecStartPre=-...`, and the `-` tells systemd to go on when that command is
missing or fails.

When an upgrade request is for the release the server already runs, the
`hatchyard upgrade` it runs says the agent keeps running; only after the
program was replaced does it say the agent restarts itself into the new
release.

A server set up by an older hatchyard keeps the program in `/usr/local/bin`,
which the agent's service may not write, so an upgrade request fails and
says so. Run `sudo hatchyard upgrade` by hand once, with this release or a
later one: it moves the program to `/usr/local/lib/hatchyard/hatchyard`,
links `/usr/local/bin/hatchyard` to it, and rewrites the agent's unit
(`/etc/systemd/system/hatchyard-agent.service`) to what this hatchyard writes
for the real program, then reloads systemd, restarts the agent and prints
`Updated the installer agent's service settings in ...`. Only a hand-run
`sudo hatchyard upgrade` or `sudo hatchyard agent install` changes the unit:
an upgrade from the console cannot, because the agent's service may not
write `/etc`. A unit that was edited by hand is left alone, with the command
to run instead (`sudo hatchyard agent install`).

To upgrade a tool:

```sh
hatchyard upgrade gitea
```

If the tool is already current, it says so and does nothing. A tool is
upgraded with the `--set` values you gave `hatchyard add`; Hatchyard keeps
them, and each later `add` with `--set` changes only the keys it names.

An upgrade keeps the tokens a tool made when it was installed (for Gitea: the
tokens ArgoCD and Jenkins use), so the tools that use them keep working. Only a
token Hatchyard does not hold yet is made.

To replace a tool's tokens, for example after one leaked, or when they stopped
working because Gitea's data was reset or a token was deleted in Gitea:

```sh
hatchyard upgrade gitea --rotate
```

This makes every token of the tool again and revokes the old ones. Then it
re-applies each installed tool that uses them (for Gitea: ArgoCD, then
Jenkins), restarts its pods so they read the new tokens, waits until it
answers, and prints which ones it refreshed:
`Refreshed: argocd, jenkins (restarted)`. If the tool itself fails after its
new tokens were stored (for example it does not answer yet), the others are
still refreshed, and the message says what to run for the tool. If it fails
before that, nothing was rotated and nothing else is touched. If refreshing
one of the others fails, it stops and names each tool still using the old
tokens, with the command to run for it once the problem is fixed.

A tool without tokens says so and nothing changes. `--rotate` needs a tool
name; it is not for the gateway. ArgoCD's tokens cannot be replaced this way:
its setup signs in with the first admin password, which is deleted once ArgoCD
is installed, so `hatchyard upgrade argocd --rotate` says so and changes
nothing.

## A data disk

Every app's data on a server (the databases, Gitea's repositories, uploads,
the registry's images, the gateway's own database) is a folder under k3s's
storage, `/var/lib/rancher/k3s/storage`. By default that is on the server's
root disk. You can keep it on a separate, attached block disk instead (a
cloud provider's volume, or a second disk in your own machine). Then:

- The data outlives the server: if the server is lost or replaced, the disk
  and everything on it stay (see [When the server is replaced](#when-the-server-is-replaced)).
- The disk can grow while the apps run.
- A full data disk does not fill the root disk, and the other way round.

A server without a data disk works exactly as before. Nothing here needs
anything outside the server: it is plain Linux block storage, ext4 and
`/etc/fstab`.

### Set up a new server with a data disk

Attach an empty disk to the server, then pass `--data-disk` to `up`:

```sh
sudo hatchyard up --domain example.com --email you@example.com --data-disk auto
```

`auto` takes the one extra disk that is empty: no partitions, nothing on it,
not mounted, and named under `/dev/disk/by-id`. You can name the disk
instead, by its stable name or its device:

```sh
sudo hatchyard up --domain example.com --email you@example.com \
  --data-disk /dev/disk/by-id/scsi-0Example_Volume_data-1
```

Before it installs k3s, `up`:

1. formats the disk as ext4 with the label `hatchyard-data`;
2. mounts it at `/var/lib/hatchyard/data`, and adds it to `/etc/fstab` by its
   file system's UUID, with `nofail` (a copy of the fstab from before is kept
   as `/etc/fstab.before-hatchyard`);
3. writes a marker file, `/var/lib/hatchyard/data/.hatchyard-data`;
4. binds the disk's folder `/var/lib/hatchyard/data/storage` onto k3s's
   storage folder, `/var/lib/rancher/k3s/storage` (also in `/etc/fstab`);
5. makes k3s wait for the disk: a systemd drop-in,
   `/etc/systemd/system/k3s.service.d/hatchyard-data.conf`, makes k3s wait
   for both mounts and check, before it starts, that the disk is mounted,
   carries the marker and holds k3s's storage.

The disk is saved in `/etc/hatchyard/hatchyard.yaml` (`dataDisk`), so later
upgrades know it.

Hatchyard never formats a disk that holds anything. It refuses, and says
why, when:

- the disk has partitions, a partition table, or a file system that is not
  Hatchyard's own (a disk labelled `hatchyard-data` is mounted as it is, never
  formatted again);
- the disk holds the root file system, or is a partition of the root disk;
- the disk is mounted somewhere else, or is read-only;
- with `auto`, there is more than one empty disk: it names them, and you pick
  one with `--data-disk /dev/disk/by-id/<name>`;
- something in `/etc/fstab` already mounts something at
  `/var/lib/hatchyard/data` or `/var/lib/rancher/k3s/storage`;
- the disk is labelled `hatchyard-data` but holds files Hatchyard did not
  put there: anything at its root but `lost+found`, the `storage` folder and
  the marker. `up` and `upgrade` take a labelled disk with data only when it
  carries the marker of its own file system (a disk another Hatchyard server
  set up, see [When the server is replaced](#when-the-server-is-replaced));
- for `move-data`, the disk is labelled `hatchyard-data` and holds anything
  but `lost+found`, an empty `storage` folder and its own marker (another
  server's app data, for example), unless it is the disk this move already
  copied to: the copy would delete it or mix with it.

Hatchyard looks at a labelled disk right after it mounts it, before it
writes anything to it. When it refuses the disk, it unmounts it again and
leaves it exactly as it was.

To use a disk that holds something you do not need, erase it yourself first
(`wipefs -a /dev/sdb`, with the right device), then run `up` again.

### When the disk is missing

`nofail` lets the server boot without the disk, so you can still log in. k3s
then does not start: the drop-in holds it until the disk is mounted with its
marker and the storage folder is bound to it. The empty folders under the
mounts are also made read-only (`chattr +i`), so nothing writes app data to
the root disk by mistake. `hatchyard status` says what is wrong, in its first
line. Attach the disk: k3s keeps trying every few seconds, and each try
mounts the disk and binds the storage folder first, so it starts by itself
once the disk is there. To try at once:

```sh
sudo systemctl restart k3s
```

Do not mount the storage folder by hand while it may still be bound. A
second bind on top of the first one is dangerous: `umount` and Hatchyard's
own steps take off only the top one, and k3s's clean-up scripts may unmount
a mount there and then delete the folder under it, which with two stacked
is the data disk's storage. `move-data` refuses to go on while more than one
mount is stacked at `/var/lib/rancher/k3s/storage` or
`/var/lib/hatchyard/data`.

`hatchyard upgrade` also checks that the empty folders under the two mounts
are still read-only, and marks them again when they are not.

While the gateway runs, the installer agent checks the disk every minute.
The operators' health list (`GET /api/health/problems`, and the console's
server health page) shows `data_disk_missing` when the disk is not mounted,
lost its marker, or no longer holds k3s's storage, and `data_disk_full` when
it is over 85% full (it clears under 80%). Customers never see either.

### Move an existing server's data to a disk

A server set up without a data disk moves its data with `move-data`. The
apps stop while their data is copied, so do it at a quiet time:

```sh
sudo hatchyard move-data --data-disk auto
```

It goes step by step, and says what it does:

1. Checks first, before it changes anything: the disk must be bigger than the
   data plus 20%; `rsync` must be installed; backups must be set up (see
   below); the cluster must be one machine.
2. Formats the disk (when it is empty) and mounts it.
3. Takes a backup of everything (`hatchyard backup now`). Without backups set
   up it stops here unless you add `--skip-backup`; the data from before the
   move stays on the root disk either way.
4. Stops every app gently (`kubectl drain`, each app gets its usual time to
   shut down), then k3s and its containers (`k3s-killall.sh`, also when k3s
   was already stopped: stopping k3s alone leaves the containers running).
5. Copies the storage folder to the disk with `rsync -aHAX --numeric-ids`
   (owners, permissions, hard links, ACLs and extended attributes kept).
6. Checks the copy: the same number of files, folders and links, and the same
   bytes, on both disks; then `rsync --checksum --dry-run` compares every
   file's content, owner, permissions, links, ACLs and extended attributes
   and must find nothing to change. A copy that does not match stops the
   move, and the data stays where it was.
7. Switches: writes the k3s drop-in (k3s now waits for the disk), renames the
   old folder to `/var/lib/rancher/k3s/storage.before-data-disk` (kept as it
   is, not touched), makes the empty storage folder again and marks it
   read-only, writes `/etc/fstab`, and binds the disk's folder in its place.
   The path every volume uses does not change, so no app's settings change.
8. Starts k3s, lets the apps run again, and waits until every one runs.
9. Makes the server's recovery key when it has none, and shows it once (keep
   a copy somewhere other than the server), then writes the setup record to
   the disk (see [The setup record and the recovery key](#the-setup-record-and-the-recovery-key)).

At the end it prints the command that undoes the move. A lost connection
does not stop it: `move-data` carries on to the end without the session
(run it in `tmux` or `screen` to see how it ends; `hatchyard status` says
when a move has not finished). Ctrl-C stops it, and stops the copy with it.
If it is cut off (Ctrl-C, a reboot), run the same command again: it looks
at what is done and picks up from there. A second run after it finished
says there is nothing to move, and starts k3s if it is stopped; it also
makes the recovery key and writes the setup record when they are missing
(a server moved by an older Hatchyard has neither).

How long the apps stop: about two minutes to stop and start them, plus the
copy. A cloud block disk copies roughly 100 MiB a second, so about 10 seconds
for each GiB of data; many small files (Git repositories) go slower. `move-data`
says its estimate before it starts, and how fast the copy went at the end.

Once you are sure you will not undo the move, free the root disk:

```sh
sudo rm -rf /var/lib/rancher/k3s/storage.before-data-disk
```

### Undo a move

```sh
sudo hatchyard move-data --undo
```

This stops the apps, puts `/var/lib/rancher/k3s/storage.before-data-disk`
back in its place, takes the disk out of `/etc/fstab` and removes the k3s
drop-in, unmounts the disk (its contents are left as they are), and starts
the apps again. Anything the apps wrote after the move is only on the disk.
It works as long as the old folder is still there.

A move cut off before the switch (while it copied, for example) left the
data where it was, but the apps stopped. `--undo` then takes out the k3s
drop-in if it was written, unmounts the disk, starts k3s and lets the apps
run again. What was copied stays on the disk, and a later `move-data` to
the same disk copies over it.

### Remove k3s from a server with a data disk

Hatchyard has no command that removes k3s. If you remove it yourself, unmount
the data disk first (`sudo hatchyard park` stops everything and unmounts it): k3s's own uninstall script
(`/usr/local/bin/k3s-uninstall.sh`) deletes every volume's folder under
`/var/lib/rancher/k3s/storage`, and with a data disk that folder is the
disk, so it would delete all the apps' data on it.

```sh
sudo systemctl stop k3s
sudo /usr/local/bin/k3s-killall.sh
sudo umount /var/lib/rancher/k3s/storage
sudo umount /var/lib/hatchyard/data
mountpoint /var/lib/rancher/k3s/storage   # must say: is not a mountpoint
sudo chattr -i /var/lib/rancher/k3s/storage /var/lib/hatchyard/data
sudo /usr/local/bin/k3s-uninstall.sh
```

Then take Hatchyard's lines out of `/etc/fstab` (each comes after a
`# hatchyard data disk` comment), so the next boot does not bind the disk
there again.

### Grow the disk

Make the disk bigger at your provider (most resize a volume while it is
attached), then:

```sh
sudo hatchyard grow-data
```

It grows the file system to fill the disk with `resize2fs`, while the apps
run. `hatchyard upgrade` does the same each time it runs, and also checks
that the disk is still set up as it should be (the mount, `/etc/fstab`, the
drop-in), and puts back what drifted. A server with a data disk can also take
`hatchyard upgrade --data-disk <path>` to name the disk by another of its
names; a server without one is pointed at `move-data`.

### The setup record and the recovery key

A server with a data disk keeps a setup record on it,
`/var/lib/hatchyard/data/setup/record`: everything needed to bring the
server back on another machine with only the disk. It holds k3s's datastore
(every app, building block, setting and Kubernetes Secret, with each volume
still tied to its folder on the disk), k3s's token, certificates and
settings, the node's name and password, and Hatchyard's own config folder
(`hatchyard.yaml`, `policy.yaml`, the operator and agent keys). The
gateway's database is on the disk already, in its volume.

The record is sealed (AES-256-GCM) with the server's recovery key, which is
not on the disk: someone with only the disk cannot read the Secrets and keys
in it. `up` makes the key when it sets the disk up, and `move-data` when it
moves the data to one; each shows it once and saves it, readable only by
root, at `/etc/hatchyard/recovery.key`, so the record can be written again
without asking. Keep a copy somewhere other than the server: without it,
the record cannot be opened. (A server that had a data disk before the
setup record existed gets its key, shown once, at its next `hatchyard
upgrade`.) To use a key you already have instead of a new one, give it at
install with `--recovery-key-file <file>`.

`hatchyard status` says, in a line that starts with `Recovery:`, when a
server with a data disk has no recovery key or no setup record yet, so it
could not be brought back from its disk; `sudo hatchyard upgrade` makes
the key (shown once) and writes the record.

The record is written again after `up`, `move-data` and `upgrade`, by the
agent after each request it runs and every hour, and by `park`. A server lost without a
park therefore comes back with its apps and settings as they were at most an
hour before; the apps' data on the disk is as it was when the server went
away.

The apps' data itself, in the volumes' folders, is not encrypted by the
record: anyone who can attach the disk can read it.

### Park a server and keep its disk

To stop paying for a server while keeping everything on it:

```sh
sudo hatchyard park
```

It stops the installer agent's service (on a server that runs one), then
every app gently (as a drain does) and k3s, writes the setup record with
k3s stopped, flushes the disk and unmounts it. Nothing is deleted. When it says so, it is safe to delete the
server at your provider and keep the disk. Running `park` again on a parked
server says it is parked and does nothing. When the disk is unmounted for
another reason (it did not mount at boot), `park` says not to delete the
server, since nothing shows its setup record is up to date. A server of
more than one machine cannot be parked. If an installer agent runs in a
terminal rather than as the service, stop it before `park`.

To start it again on the same server:

```sh
sudo hatchyard up --data-disk auto
```

On a server that already runs, it says there is nothing to start.

### Park from the console

A console with no shell on the server parks it with a park request in the
install queue (the console uses `client.QueuePark`). The installer agent
then runs the same steps as `sudo hatchyard park`, except that it does not
stop its own service until the end, and it never makes a recovery key (it
would show in the request's message): the server must have one already.
The agent's service runs in a sandbox with a mount namespace of its own,
where an unmount would not unmount the disk on the server, so it runs the
park outside it, in a transient unit (`systemd-run`, unit
`hatchyard-park`, running `hatchyard agent park-run`; its lines are in
`journalctl -u hatchyard-park`), and reads that run's outcome from
`park-result.json` in the config folder. Only that file's word that this
run unmounted the disk counts as parked.

Park stops k3s, and with it the gateway, and unmounts the disk that holds
the gateway's database. So the outcome cannot be read from the gateway
afterwards. Instead the request names a report address, and the agent, which
runs on the server itself and outlives k3s, sends the outcome there when the
run ends, signed with the server's own operator key.

**Request**

Only the server's own operator key may send it: the key named `operator`,
the one in `/etc/hatchyard/operator.key`, which the console gets when the
server registers. The report is signed with that key.

```
POST /api/installs
Authorization: Bearer <the server's operator key>

{ "kind": "park", "action": "run",
  "report_url": "https://console.example.com/api/servers/park-report",
  "requested_by": "console:park" }
```

`report_url` is required: `https://`, a domain name (not an IP address or
`localhost`), no user or password, no `#fragment`, at most 2048 characters.
Nothing else may be in the body. The address is shown in full by `GET
/api/installs`, which observer keys may read, so it must not carry a
secret: the signature is what proves a report. The agent sends only to a
public address: a name that leads to the server itself, a private network
or a link-local address is not sent to.

**Answers from the gateway**

| Status | Body | Meaning |
|---|---|---|
| 201 | the request: `id`, `kind: "park"`, `bundle: "park"`, `report_url`, `state: "pending"`, ... | Queued. Keep `id`; the report carries it. |
| 400 | `{"error": "..."}` | The body is not a park request as above. Nothing is queued. |
| 403 | `{"error": "this key is not an operator key"}` | Not an operator key. |
| 403 | `{"error": "Only this server's own operator key (named operator, ...) may park it: ..."}` | Another operator key. |
| 409 | `{"error": "...", "reason": "no_data_disk"}` | The agent's latest look (under 5 minutes old) says this server keeps its apps' data on the root disk. The error is park's own words. |
| 409 | `{"error": "a park of this server is already waiting or running; wait for its report"}` | One park at a time. |
| 409 | `{"error": "This server is being parked: ...", "reason": "parking"}` | Answer to **any other** install request while a park waits, or runs under a lease the agent still renews: it would only run once the server is started again. |

A held workspace (unpaid or ended) can still be parked.

While the gateway still answers, `GET /api/installs` shows the request
`pending`, then `running` (with the latest line in `progress`, about every
minute), or `failed` with the reason in `message`. A `failed` there is
final: the park did not happen, or the server was started again (see the
report). Some refusals reach only the gateway, never the report address: a
request for another install, or one that is not well formed; so read a
gateway `failed` as the end too.

**Never read the gateway's `done` as safe.** Once a park has run, the
gateway is gone. When the server is started again (a reboot, or `up
--data-disk auto` here or on a new server), its gateway still holds the
request as `running`; once that lease has run out it no longer refuses
other requests, hands the request out again, and the agent answers it
`done` or `failed`, "already handled", without parking again.

**The report**

When the run ends, the agent sends:

```
POST <report_url>
Content-Type: application/json
X-Hatchyard-Signature: sha256=<hex HMAC-SHA256 of the body, keyed with the operator key>

{ "install_id": "<GET /api/install id>",
  "install_request": "<the id from the 201 answer>",
  "state": "parked",
  "safe_to_delete": true,
  "server_stopped": false,
  "message": "This server is parked: ... It is safe to delete this server and keep the data disk. ...",
  "at": "2026-12-11T09:00:00Z" }
```

`state` is `parked` or `failed`. `safe_to_delete` is `true` only with
`parked`, and only when this run of park unmounted the data disk itself.
Every refusal (no data disk, k3s on etcd, more than one machine, the disk not
mounted or without its marker, no recovery key, another hatchyard command
running) and every stop part way (the apps did not stop, the setup record
was not written, the disk would not unmount) is `failed`, with
`safe_to_delete: false` and park's own words in `message`, saying how the
server stands and what to do. A `failed` park is also reported to the
gateway, while it answers.

A park that stopped the apps and then failed starts the server again: it
binds the disk, starts k3s and lets the apps run, so the gateway answers
again and the park can be sent again once the cause is fixed; `message`
says so. Only if that start fails too is `server_stopped` `true`: the apps
and k3s stay stopped, the gateway does not answer, and someone with a shell
on the server must run `sudo hatchyard up --data-disk auto`. The console
shows that server as needing attention; it never deletes it.

The receiver:

1. Checks the signature over the raw body with the server's operator key, in
   constant time (`gateway.VerifyParkReport`), and that `install_id` and
   `install_request` are the ones of the park it queued. Anything else is
   answered 4xx and ignored.
2. Answers 2xx (204 is enough). The same report may arrive more than once:
   handle it once.
3. Deletes the server only on a checked report with `state: "parked"` and
   `safe_to_delete: true`. It keeps the disk.

The agent tries a report again after a network error, a 5xx, 408 or 429,
waiting 2 seconds and doubling to a minute, for about 15 minutes; a 3xx
(redirects are not followed) or another 4xx ends it. A report that never
arrives means **not safe**: treat a park with no report 45 minutes after the
gateway stopped answering as stopped part way, and do not delete the server.
Someone with a shell on the server can then run `sudo hatchyard park`, which
says "already parked" when it is.

After a park that finished, the agent stops its own service. The service
stays enabled and the disk stays in `/etc/fstab`, so a reboot of a parked
server mounts the disk and starts k3s and the agent again (the apps stay
stopped until `sudo hatchyard up --data-disk auto`): the server is then no
longer parked, and the earlier `safe_to_delete` no longer holds. Delete the
server soon after the report, and do not reboot it in between.

### When the server is replaced

Attach the disk to a new server (Ubuntu 24.04 or Debian 12, with nothing
installed), install the same version of Hatchyard or a newer one, then:

```sh
sudo hatchyard up --data-disk auto
```

It finds the setup record on the disk and asks for the recovery key (it is
not shown as you type). Before it changes anything on the server or the
disk, it reads the record through a temporary read-only mount of the disk
(at `/run/hatchyard-peek`, taken off again) and checks it and the key;
only then does it mount the disk in its place, write `/etc/fstab` and k3s's
drop-in, and put the files back. In a script, give it on standard input or in a file,
never on the command line:

```sh
sudo hatchyard up --data-disk auto --recovery-key-file - < recovery.key
```

It then puts k3s's datastore and files back, keeps the old node name (the
volumes are tied to it), installs k3s, lets every app start, starts the
agent if the old server ran it, and waits for the gateway. Every volume uses
its old folder on the disk, so the apps come back with their data, the same
versions and the same settings; nothing is restored from a backup. The
server keeps its domain: point the DNS names at the new server's address.
If the record was written by an older Hatchyard, the server runs that
version's setup until you run `sudo hatchyard upgrade`. If the run stops
part way, run the same command again.

It refuses, and changes nothing on the server or the disk ("Nothing on
this server or its data disk was changed."), when:

- the key is not the disk's recovery key ("This is not this data disk's
  recovery key.");
- the disk holds no setup record;
- the record was written by a newer Hatchyard, or with a newer k3s, than the
  one installed: install that version or a newer one;
- the server already has a k3s of its own;
- `--domain` names another domain: bring the server back on its own domain
  first, then move it with `hatchyard move --domain`;
- the record is of a server with no domain (IP mode), or the server kept
  k3s's state in etcd: neither can be brought back from its disk yet.

A disk with no setup record (a server set up before the record existed and
never upgraded since) cannot be brought back this way: restore the apps from
backups (`hatchyard backup restore`) on a new install.

## App sizes

Each app runs at a size: small, medium or large. The size sets how much CPU
and memory the app may use. By default a server allows every size. To allow
only smaller ones, set the biggest size when you install:

```sh
sudo hatchyard up --domain example.com --email you@example.com --max-size small
```

or later:

```sh
sudo hatchyard upgrade --max-size small
```

This saves `apps.max_size` in `policy.yaml` and restarts the gateway with it.
From then on the gateway refuses a bigger size wherever one is picked: a new
app in the console or through the API, `apps.install` from an AI, an app stack,
a template, and the parts an app starts for itself. The refusal says, for
example: "This server allows apps up to size small. A bigger size needs a
server that allows it." An app installed with no size gets small.

Apps that already run at a bigger size keep running and can still be upgraded
at their size. Only new apps, bigger sizes, and installing again an app that
was removed are refused. To allow every size again, run
`sudo hatchyard upgrade --max-size large`.

A console changes it with a policy request in the install queue (operator key;
the gateway client's `QueueMaxSize`, or `QueuePolicy` for both settings):

```json
{ "kind": "policy", "action": "set", "set": { "max_size": "small" }, "requested_by": "console:billing" }
```

`set` may hold `max_size` (small, medium or large), `retain_days`,
`visible_days` (see [Connect your AI](connect-your-ai.md)), or any of them,
and nothing else (`cookie_zone` goes in a request of its own; see
[Cookies for the parent domain](#cookies-for-the-parent-domain)). The gateway
tells the console the current biggest size in `GET /api/install`, as
`max_size`, next to `retain_days`, `visible_days`, `cookie_zone` and
`version`, the Hatchyard release the gateway runs (such as `v0.3.12`, or `dev`
for a local build).

For your own tracking, an operator key reads what one app is given and uses:

```sh
curl -H "Authorization: Bearer $(sudo cat /etc/hatchyard/operator.key)"   https://hatchyard.example.com/api/apps/<app id>/resources
```

```json
{ "app": "<app id>", "name": "blog", "size": "small",
  "limit": { "cpu_millicores": 250, "memory_bytes": 268435456 },
  "reserved": { "cpu_millicores": 25, "memory_bytes": 134217728 },
  "used": { "cpu_millicores": 4, "memory_bytes": 98566144 } }
```

`limit` is the most the app may use, `reserved` what the server holds for it,
both with the parts it started for itself (a shared database is the server's,
not the app's). `used` is what the app uses now, read from the cluster's
metrics; it is `null` when those cannot be read. Observer keys and AI keys
cannot read it.

## Stop, start and restart an app

An operator key (the console) may restart, stop and start one app:

```sh
key=$(sudo cat /etc/hatchyard/operator.key)
curl -X POST -H "Authorization: Bearer $key" https://hatchyard.example.com/api/apps/<app id>/restart
curl -X POST -H "Authorization: Bearer $key" https://hatchyard.example.com/api/apps/<app id>/stop
curl -X POST -H "Authorization: Bearer $key" https://hatchyard.example.com/api/apps/<app id>/start
```

Each answers `204` when done (a start returns at once; the app is running a
minute or so later). Other keys get `403`, an unknown app `404`. The gateway
client has `RestartApp`, `StopApp` and `StartApp`; each call is in the audit
log as `apps.restart`, `apps.stop` or `apps.start` with the key's name.

- **Restart** replaces the app's pods and the app stays running. An app that
  upgrades blue/green (an Argo Rollout) restarts through the Rollout's own
  restart; any other app gets a new pod before the old one goes, except an app
  with a volume, whose old pod stops first because the volume mounts on one pod
  at a time.
- **Stop** stops the app and the parts it started for itself (its own
  database, say) until someone starts it. Its state becomes `stopped`. It uses
  no CPU or memory, but its room on the server stays reserved, so starting it
  never fails for room. A visit to its address gets a plain page that says
  "This app is stopped. A team admin can start it.", and a visit never starts
  it, unlike a sleeping app. Its data stays, its files are backed up as usual,
  and so is a database on the server's shared database; a database of its own
  can only be dumped while it runs: a scheduled backup skips that dump (it is
  not counted as a failed backup) until the app is started, while "Back up
  now" from the console, and the backup taken before a remove that deletes
  its data, start that database for the dump only and stop it again after.
  Its own AI tools answer that it is stopped. A sleeping app may be stopped.
  Work on a stopped app keeps it stopped: an upgrade is refused with
  `app_stopped` until it is started, because a deploy starts the app and waits
  for it. A change of its domains is kept, and so is a deploy of the app as it
  is (refused with `app_stopped`, saying the change is saved): the app's
  `deploy_pending` is `true`, and the start deploys it by itself once the app
  runs. A restore of its files leaves it at 0, and a restore from the console
  of a database of its own starts that database for the restore only and stops
  it after (unless someone started the app meanwhile). Run by hand on the
  server, `hatchyard backup restore` and `hatchyard backup now` refuse that
  database while the app is stopped, and say to use the console or start the
  app first: nothing tells the gateway to leave the database running for
  them. It may be removed as it is.
- **Start** starts a stopped app again. While it starts its state is
  `starting`, and visitors see the same "Starting" page as for a sleeping app;
  once everything is ready it is `running`. Starting an app that runs or is
  starting does nothing. A start is refused (`busy`) while a backup or a
  request for the app runs, since a restore or a dump may be using its
  database.

A refusal is a `409` with a `reason` (the client's `Reason`):

| `reason` | When |
| --- | --- |
| `not_running` | Stop or restart of an app that is not running (new, installing, failed, stopped), and a restart of one that is starting. A sleeping app cannot be restarted: it starts fresh on its next visit. |
| `block_in_use` | Stop of an app other apps take values from and that run. The answer names them in `used_by` (the client's `UsedBy`); stop those first. |
| `busy` | Stop, start or restart while an install, upgrade, remove or backup runs. Try again once it is done. |
| `cannot_stop` | Stop of an app built from source: its deploy tool keeps it running. |
| `not_stopped` | Start of an app that is neither stopped nor running (being installed, failed or removed). |
| `app_stopped` | An upgrade, or any other deploy of the app but a remove, while it is stopped. Start it first. A deploy of the app as it is (new domains, say) is kept instead, and the start deploys it. |

```json
{ "error": "docs is in use by crm, which would stop working. Stop crm first.", "reason": "block_in_use", "used_by": ["crm"] }
```

On a server reached by its IP address apps cannot be stopped, started or
restarted this way; the answer says so.

The gateway's rights for this are held by admission policies on the cluster,
for its own service account only: it may change the replicas of workloads
only in an app's own namespace (through their scale subresource, which holds
nothing else); a write of an Argo Rollout must leave the whole object as it
was apart from `spec.restartAt`; and a write of a Deployment, in any namespace
(the `kube.deployment_restart` tool restarts building blocks too), must leave
the whole object as it was apart from the pod template's
`hatchyard.dev/restartedAt` annotation. Only what the API server itself keeps
(generation, managed fields, resource version, status) may differ.

## Who can reach an app

An app may be limited to the networks its users are on, for example a
rewrite of a client's SOAP service that only that client's offices call. A
team admin chooses it on the app's page (Who can reach it), or an AI with an
admin key calls `apps.allow_from` (see [Connect your AI](connect-your-ai.md)).
The operator key may set it too:

```sh
curl -X PATCH -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
  -d '{"allow_mode": "networks", "allow_from": [{"cidr": "203.0.113.0/24", "label": "Head office"}]}' \
  https://hatchyard.example.com/api/apps/<app id>
```

`{"allow_mode": "anyone"}` opens it again; `{"allow_mode": "networks"}`
alone keeps the list. The answer is the app, with `applies` (`now`,
`on_install` or `unchanged`) and a `note`: the app is deployed again, which
takes about a minute. A stopped app is refused until it is started, and so is
a server without a domain. The check is made on every address of the app, its own and
its domains; a visitor from another network gets `403 Forbidden`. A sleeping
app is not woken by a visitor it would refuse.

The check needs the client's real address. The installer sets Traefik's
service to `externalTrafficPolicy: Local`, so the address is not replaced on
the way in; this is applied by `hatchyard up` and by an upgrade, and Traefik
restarts once when it changes (a few seconds of refused connections).
Every machine the domain points at must run Traefik: with `Local`, one
without it answers nothing on ports 80 and 443.
A manual app's setup page is reached through the gateway's setup host
(`hatchyard-setup.<domain>`), not the app's addresses, so the list does not
apply to it; a private link from the console guards it.
Traefik ignores `X-Forwarded-For` for this check, so a client cannot claim
another address.

When the app replaces a SOAP service other systems already call:

- Record real requests and answers from the old service and test the new one
  against them before switching over.
- Keep the same WSDL, namespaces and `SOAPAction` values, so callers change
  nothing.
- Mark the app as one that never sleeps if callers cannot wait about 13
  seconds for it to wake.
- Run two copies with rolling updates, and give it a health check path.

## Who can open an app

An app can ask people to sign in with their Hatchyard account before they
open it, so only the team, or only some people on it, can use it. A team
admin chooses it on the app's page (Who can open it), or an AI with an admin
key calls `apps.access` (see [Connect your AI](connect-your-ai.md)). It needs
a domain; a server on its IP address only cannot ask.

The console turns sign-in on for a server when it connects to it: it gives
the gateway an app login of the server's own (`PUT /api/admin/door-client`
with the operator key; `GET` shows it without its secret, `DELETE` turns
sign-in off and signs everyone out). Until then apps stay open to anyone with
the address, and asking for the team is refused with the reason `no_door`.
The operator key may set who can open an app too:

```sh
curl -X PATCH -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
  -d '{"access": "members", "member_scope": "listed", "members": [12, 15]}' \
  https://hatchyard.example.com/api/apps/<app id>
```

`member_scope` is `team` (everyone on the team, the default) or `listed`
(only the people in `members`, by account number; with nobody listed, team
admins only). Team admins may always open it. `members` replaces the list;
`members_add` and `members_remove` change it as it is when saved, so two
changes at once both count (not together with `members`). A change of the
scope or the list applies at once; a change of `access` deploys the app again (about a minute),
and a stopped app is refused until it is started.

How it works:

- Every address of a private app first asks the gateway whether the visitor
  is signed in (Traefik's `forwardAuth`, to
  `http://hatchyard.hatchyard.svc.cluster.local/api/door/check`; the check
  answers on that name only, inside the cluster). A visitor who is not is sent
  to `/.hatchyard/door/start` on the app's own address, signs in at the
  console, and comes back to the page they asked for.
- The gateway asks the console again every 10 minutes whether the person is
  still on the team. Someone removed from the team is locked out at the next
  check. If the console cannot be reached, people already signed in keep
  working for 20 minutes more, then see "We can't check your sign-in right
  now" until it answers again.
- The app gets `X-Hatchyard-User` (the person's email) and `X-Hatchyard-Role`.
  A plugin of Traefik's, `doorstrip`, removes every `X-Hatchyard-` header a
  visitor sends, on every address of the server, and removes the sign-in's
  own cookie before a request reaches the app. Like the cookie guard below it
  is built into the `hatchyard` program and mounted from a ConfigMap
  (`traefik-doorstrip`, with a Middleware `doorstrip`, in `kube-system`); it
  is installed by `hatchyard up` and by an upgrade, and Traefik restarts once
  when it is first added or changes.
- The sign-in pages are routed by one Ingress of the gateway's own,
  `hatchyard/hatchyard-door`, and the network limit of the app applies to them
  too.
- A sleeping private app is not woken for someone who is not signed in.
- Some apps keep addresses open that cannot sign in: a status page's public
  pages and badges, an analytics script, a newsletter's subscription pages,
  webhooks. Each app's recipe lists them (`open_paths`). Apps that their own phone or
  desktop programs sign in to (Vaultwarden, Immich) and public sites (Ghost)
  start open to anyone.

## Remove a tool

```sh
hatchyard remove gitea
```

The tool is removed, but **its data is kept**. Its gateway keys (the ones it
used to reach other tools) are revoked; adding it again makes new ones. To
delete the data and secrets as well, now or after a plain remove:

```sh
hatchyard remove gitea --purge
```

You are asked to type the tool's name to confirm. Without a terminal, add
`--yes`. The `--yes` flag only matters together with `--purge`. You cannot remove a tool that another one needs: remove `jenkins`
before `gitea`.

## Your own domain

An sslip.io name such as `yard.203.0.113.10.sslip.io` is made from the box's
IP address, so anyone who sees it can read the IP. To keep the IP out of your
addresses, use a domain you own.

**For the stack itself** (the gateway, the MCP address and the platform
tools), the domain is set when you install: point `yard.example.com`, or a
wildcard `*.example.com`, at the box with an **A record** whose value is the
box's public IP address, then run `hatchyard up --domain example.com` as in
[Install the gateway](#install-the-gateway).

**For an app**, add the domain in the console: open the app, then **Domains
and certificates**. The console shows the A record to create and a TXT
record, `_hatchyard-verify.<name>`, holding your team's token, which proves the
name is yours. It checks both, then deploys the app again so it answers at the
new name. A **base domain** in the stack's settings gives every new app
`<app>.<base>` (one wildcard record, `*.<base>`, plus the same TXT proof for
the base). A stack may add at most 10 domains a day, and one name may change
at most 3 times a day, to stay within Let's Encrypt's limits. See [Your own domain](console.md#your-own-domain) in the console
guide.

**Certificates are automatic.** You never upload one. Traefik asks Let's
Encrypt for a certificate for each name as soon as something serves it, and
renews it. Let's Encrypt checks the name over plain HTTP, so:

- Port 80 must be open to the internet (it redirects to HTTPS afterwards).
- The name must point only at the box. Remove any other A or AAAA record for
  it, or the check can reach somewhere else and fail.
- DNS changes take time to spread: usually minutes, sometimes up to an hour.
  Until then the name does not answer or shows a certificate warning; nothing
  is broken, the certificate is issued once the name points at the box.

By default each name gets its own certificate. A wildcard DNS record is fine;
a wildcard certificate needs the DNS challenge below, which is off unless you
turn it on.

### Wildcard certificates (DNS-01)

Let's Encrypt issues at most 50 certificates a week for one registered
domain. When many servers have names under one parent domain (for example
`acme.example.com` and `blog.example.com`, both under `example.com`), one
certificate per name uses that up. With wildcard certificates on, the server
gets one certificate for `example.com` and `*.example.com` (its own domain
and every name directly under it), and all its names share it.

Let's Encrypt then checks the domain through DNS rather than over port 80:
Traefik writes a TXT record, `_acme-challenge.example.com`, at your DNS
provider, and removes it afterwards. There are two ways to do that:

- **Through the console** (`--dns-provider console`), for a server whose
  domain is a workspace address the console gave it, such as
  `acme.example.com` under the console's workspace domain `example.com`.
  The console holds the only DNS token, and writes the challenge records
  for this server's own address and nothing else. No token is on the
  server. See [Through the console](#through-the-console) below.
- **With your own DNS token** (`--dns-provider digitalocean`), for a domain
  in your own DigitalOcean DNS. Steps 1 to 4 below.

This is optional; without it, any DNS host works.

Names that are not directly under the domain, such as an app's own domain
(`shop.example.test`), still get their own certificate over HTTP, as before.
Without the two settings below nothing changes, and IP mode has no
certificates at all.

**1. Make the token.** In DigitalOcean, create an API token with a custom
scope: only `domain:read`, `domain:create`, `domain:update` and
`domain:delete`. A DigitalOcean token cannot be limited to one domain: it
reaches every domain of the account or team that makes it. So keep the
domain in a DigitalOcean team of its own, and make the token there. Where a
DNS provider lets you limit a token to one zone, do that.

Anyone with root on the server can read the token. Turn this on only on
servers you run yourself.

**2. Save it in a file only root can read.** The file holds the token and
nothing else. Hatchyard refuses a file that other users can read, a file
owned by another user, and a link.

```sh
sudo install -m 600 -o root -g root /dev/null /etc/hatchyard/dns-token
sudoedit /etc/hatchyard/dns-token
```

Paste the token on one line, then save. Never put it in a command line, an
environment variable, a commit or a chat.

**3. Turn it on.** On a new server, add the two flags to `up`:

```sh
sudo hatchyard up --domain example.com --email you@example.com \
  --dns-provider digitalocean --dns-token-file /etc/hatchyard/dns-token
```

On a server that is already installed, use `upgrade`:

```sh
sudo hatchyard upgrade --dns-provider digitalocean --dns-token-file /etc/hatchyard/dns-token
```

Hatchyard checks the file, copies the token into the Kubernetes Secret
`kube-system/traefik-dns-token`, and restarts Traefik with a second
certificate resolver that uses it. It never prints the token, and never puts
it in `hatchyard.yaml` or a ConfigMap: `hatchyard.yaml` keeps only the
provider and the file's path. Every later `upgrade` and `move` reads the file
again, so to change the token, change the file and run
`sudo hatchyard upgrade`.

The gateway's names and every app or tool deployed from then on use the
shared certificate. Apps and tools that were deployed before keep their own
certificates, which go on working and renewing, until they are next deployed
or upgraded.

**4. Check it.** The first certificate takes a minute or two, while the DNS
record spreads.

```sh
sudo k3s kubectl -n kube-system get secret traefik-dns-token
sudo k3s kubectl -n kube-system logs deployment/traefik | grep -i acme
echo | openssl s_client -connect yard.example.com:443 -servername yard.example.com 2>/dev/null \
  | openssl x509 -noout -issuer -ext subjectAltName
```

The Secret is listed (do not print its contents), the log has no errors from
`letsencrypt-dns`, and the certificate's names are `example.com` and
`*.example.com`, issued by Let's Encrypt. If the log says the token was
refused, check its scopes and that its team holds the domain.

**To turn it off**, run `sudo hatchyard upgrade --dns-provider none`. Traefik
goes back to one certificate per name, and Hatchyard deletes its token
Secret. Delete the token in DigitalOcean too.

`hatchyard move` keeps wildcard certificates on for the new domain, so the
token must reach that domain as well.

#### Through the console

A server linked to a console can have its wildcard certificate through the
console instead of a token of its own. Linked means the console has the
server and sign-in is on for it: a server the console ordered has it from
the start; for a server added by hand, a team admin turns it on in the
server's settings in the console. The server's domain must be its
workspace address under the console's workspace domain: for a server whose
gateway is `yard.acme.example.com`, that is `acme.example.com`, and the
certificate is for `acme.example.com` and `*.acme.example.com`. An address
the console gave an ordered server stays that server's, even after the
order is gone, until the console lets it be used again. A server added by
hand holds its address from the moment it takes its credential: no order
and no other server can take it then, until the server is removed from the
console. Turning sign-in off, or removing the server or its order, deletes
its credential in the console.

On the server, run:

```sh
sudo hatchyard upgrade --dns-provider console
```

There is no token file. The gateway asks the console for a credential with
its sign-in client, and Hatchyard keeps it in the Kubernetes Secret
`kube-system/traefik-acme-console` (the console's address, a user name and
a password). Traefik's DNS-01 resolver then uses lego's `httpreq` provider:
it asks the console to write each challenge record, and the console writes
it only for this server's own address. Hatchyard never prints the password,
and never puts it in `hatchyard.yaml`, which keeps only
`dnsProvider: console`.

**Traefik restarts once**, to take the new settings. Every app keeps
answering: the certificates Traefik already has stay in its store and are
served until the shared certificate is issued, a minute or two later. Apps
and tools deployed before keep their own certificates, which go on working
and renewing, until they are next deployed or upgraded, as with a token of
your own.

Each new credential makes the console drop the one before, so a later
`sudo hatchyard upgrade` keeps the credential the cluster has: it asks for
a new one only when the Secret is missing, or when the console moved to
another address. To get a new one anyway, for example if you think the
password leaked, run:

```sh
sudo hatchyard upgrade --renew-acme-credential
```

Traefik restarts once to read it.

Hatchyard refuses, before it changes anything, when the server is not
linked to a console with sign-in on (turn it on, wait a few minutes, then
run again), and the console refuses a server whose address is not under
its workspace domain, or that does not hold its address now (use a token
of your own for that domain). The console's answer names the address it is
for, and Hatchyard refuses it unless that is the server's domain. A gateway
older than this release cannot ask for the credential yet: then the
upgrade updates it with the certificate settings as they are, and says to
run `sudo hatchyard upgrade --dns-provider console` once more.

To check it, list the Secret (do not print its contents) and look at
Traefik's log and the certificate as in step 4:

```sh
sudo k3s kubectl -n kube-system get secret traefik-acme-console
```

To turn it off, run `sudo hatchyard upgrade --dns-provider none`, which
deletes the Secret. `hatchyard move` refuses while certificates go through
the console, since the console answers only for the server's address now:
turn them off first with `sudo hatchyard upgrade --dns-provider none`, move
the server, then turn them on again with a token of your own.

If a run stops after it saved a new credential but before Traefik
restarted, the next `sudo hatchyard upgrade` restarts Traefik: Traefik's
pods carry a hash of the credential they started with (the annotation
`hatchyard.dev/dns-credential`), and a Secret that no longer matches it
restarts them. This holds for a DigitalOcean token too.

### Cookies for the parent domain

When a server's domain has a parent shared with other servers, such as
`acme.example.com` under `example.com`, a browser lets a page at
`blog.acme.example.com` set a cookie with `Domain=example.com`. The browser
then sends that cookie to every site under `example.com`, including other
people's apps. A bad app could use this to plant a cookie, such as a fake
login session, on someone else's app.

The cookie filter stops that. It is off unless you turn it on, because on
your own domain you may share cookies across your own names on purpose. Turn
it on by naming the shared parent, the cookie zone:

```sh
sudo hatchyard upgrade --cookie-zone example.com
```

`hatchyard up` and `hatchyard move` take `--cookie-zone` too. The zone is
saved in `hatchyard.yaml` (`cookieZone`), so later upgrades keep the filter
on. Turn it off with `--cookie-zone none`. The server's domain must be under
the zone, so `acme.example.com` can use `example.com` but not
`acme.example.com` itself. IP mode and sslip.io names cannot have one.
Before a move to a domain outside the saved zone, pass the new zone or
`none`.

With the filter on, Traefik drops such cookies on their way out. A
`Set-Cookie` header is removed from a response when its `Domain` is:

- the zone (`example.com`) or a parent of it (`com`);
- another name under the zone that is not this server's domain or under it,
  such as `bank.example.com`;
- on an app's own domain (one not under this server's domain), a name that is
  not that domain or a parent of it, which browsers refuse anyway.

Cookies with no `Domain` (the usual kind), cookies for this server's domain
or a name under it, and every other header pass unchanged.

The filter is a small Traefik plugin that is part of the `hatchyard` program;
it is not downloaded from anywhere. It is a ConfigMap `traefik-cookieguard`
and a Middleware `cookieguard` in `kube-system`, which Traefik's `websecure`
entry point runs for every route. The `web` entry point does not run it: all it
serves is the redirect to https and Let's Encrypt's challenges, and with the
filter there a challenge right after Traefik restarts could get a 404, before
Traefik had loaded the Middleware. Running the command again changes nothing.

Hatchyard turns the filter on only once the gateway answers. It then checks
that Traefik restarted, that the gateway still answers through it, and that
the log of each new Traefik pod shows the plugin loaded and the filter built
(the plugin writes `cookieguard ...: on for zone example.com` there), within
two minutes, and that the gateway still answers after that. Errors in the log
about the `cookieguard` middleware from before it was built are normal while
Traefik starts. If any check fails, it reads what the new Traefik pods show
(their settings, events and log), puts Traefik's previous settings back,
removes the ConfigMap and Middleware, and says: "The cookie filter could not
be turned on; Traefik is back as it was.", followed by the reason and what it
read. Your sites keep working without the filter; fix the cause it names,
then run `sudo hatchyard upgrade` again.

A console turns the filter on for a server it runs with a policy request in
the install queue (operator key; the gateway client's `QueueCookieZone`),
with `cookie_zone` alone in `set`:

```json
{ "kind": "policy", "action": "set", "set": { "cookie_zone": "example.com" }, "requested_by": "console:order" }
```

The gateway refuses a zone that is not a parent of the server's domain, and
`cookie_zone` together with other settings. The agent turns the filter on
with the same checks, saves the zone in `hatchyard.yaml` only once it is on,
and restarts the gateway, which then reports the zone in force in
`GET /api/install` as `cookie_zone` (`""` while the filter is off, also after
a rollback). `none` turns the filter off and saves that.

Its limits:

- A page's JavaScript can still set such a cookie with `document.cookie`
  (though not an `HttpOnly` one), and WebSocket handshakes pass through
  unchanged.
- The real fix is the [Public Suffix List](https://publicsuffix.org/). Once
  the parent domain is on it, browsers treat each server's domain as a site of
  its own and refuse cookies for the parent, from any source. See
  [Apply to the Public Suffix List](workspace-names.md#6-apply-to-the-public-suffix-list).

## Move a server to a new domain

A server installed with one domain (for example an sslip.io name such as
`203.0.113.10.sslip.io`) can move to another one, such as `example.com`.

1. In DNS, point the new names at the server: `yard.example.com`, a wildcard
   `*.example.com` for the apps, and, if you prefer named records to the
   wildcard, one for each tool (`gitea.example.com`, `argocd.example.com`...).
   Use an A record (AAAA for IPv6) whose value is the server's public address.
2. On the server, run:

   ```sh
   sudo hatchyard move --domain example.com
   ```

   Add `--email you@example.com` to change the email used for certificates.

`move` first checks that the new domain differs from the current one, that
the new names point at this server, and that no app already uses a name
under the new domain as a domain of its own. If a check fails, it says which
record to add or what to change, and nothing is changed.

Then it moves everything that carries the domain: the gateway (its address,
its certificate and the domain it knows), each tool (Gitea's address and SSH
name, ArgoCD's and Jenkins' addresses, the registry's sign-in address), the
repository addresses ArgoCD reads from Gitea, the demo site, and every app,
which is deployed again so it answers under the new domain. Certificates for
the new names are made automatically. At the end it restarts the installer
agent and saves the new domain in `hatchyard.yaml`.

The old addresses stop answering. Change the address in:

- every AI client: the new MCP address is `https://yard.example.com/mcp`
  (keys do not change);
- `HATCHYARD_GATEWAY` in your shell, if you set it;
- the console, only if this server's installer agent does not run, or the
  server or the console is older than check-ins: otherwise the agent tells
  the console the new address as soon as it restarts (see
  [Check-ins](#check-ins));
- your Git checkouts of Gitea repositories:
  `git remote set-url origin https://gitea.example.com/<owner>/<repo>.git`.

**If it stops part way** (a tool does not start, the certificate takes too
long), run the same command again: `hatchyard.yaml` notes the move
(`movingFrom`) until it is finished, and a second run carries on, skipping
what already moved. `hatchyard status` says when a move is not finished.

**What `move` does not change:**

- Template installs keep their old names, because their plan comes from the
  console. Deploy each again from the console once it shows the new address.
- Addresses you typed into a tool yourself, such as a Gitea webhook or push
  mirror, a Jenkins job or an ArgoCD repository added by hand, keep the old
  name. Change them in the tool.
- Tools connected with `hatchyard connect --url` keep the address you gave.
- A server in IP mode cannot move to a domain yet.

## When an address does not answer yet

You may see "does not answer" from `hatchyard up`, `hatchyard add` or
`hatchyard status`. Almost always, DNS is not pointed at the box yet, or the
change has not spread.

1. Check that the name (for example `yard.example.com`) points at the box's
   public IP address.
2. Wait a few minutes. Certificates can take a while.
3. Run `hatchyard status` to look again.

Nothing is broken. The install is saved; it is waiting for the name.

## Safe to run again

Every `hatchyard add` can be run again after a failure. It carries on and does
not duplicate anything. The same goes for `hatchyard up`: if it stopped partway,
run the same command again. It will not make a second operator key.

## Where things live

- `/etc/hatchyard/hatchyard.yaml`: what you installed (domain, tools, versions).
- `/etc/hatchyard/policy.yaml`: the policy for scans (whether findings block or
  warn), how long tool call records are kept and shown, and the biggest app
  size.
- The gateway's data volume (`hatchyard-data`, mounted at `/var/lib/hatchyard`
  in the gateway): its database, and the call archive in `archive/calls`,
  tool call records older than `audit.retain_days` as usage metadata only
  (see [The call archive](connect-your-ai.md#the-call-archive)). Backups copy
  the database, not the archive.
- `/etc/hatchyard/operator.key`: your operator key. Root only.
- `/etc/hatchyard/recovery.key`: with a data disk, the key that seals the
  setup record. Root only; keep a copy elsewhere.
- `/var/lib/hatchyard/data/setup/record`: with a data disk, the sealed
  [setup record](#the-setup-record-and-the-recovery-key).
- `/etc/hatchyard/firewall-v4.rules` and `firewall-v6.rules`, with
  `/etc/systemd/system/hatchyard-firewall.service` and `.timer`: the
  [firewall](#firewall) for the Kubernetes ports.
- Every app's data: k3s's storage, `/var/lib/rancher/k3s/storage`; with a
  [data disk](#a-data-disk), that folder is bound to
  `/var/lib/hatchyard/data/storage` on the disk.
- The DNS token file, only with [wildcard certificates](#wildcard-certificates-dns-01):
  wherever you put it, such as `/etc/hatchyard/dns-token`. Root only.
- The gateway runs in the Kubernetes namespace `hatchyard`.
- Each tool gets its own namespace, named after it.

To keep these files somewhere else, pass `--config-dir <folder>` to `up`, `add`,
`remove`, `status` or `upgrade` (or set `HATCHYARD_CONFIG_DIR`). The `keys` and
`logs` commands use `--operator-key-file` and `--gateway` instead (or
`HATCHYARD_OPERATOR_KEY_FILE` and `HATCHYARD_GATEWAY`).

## Use the console

The console is a web page for managing your installs: the marketplace, your
AI's keys, the call log and scan results. To use one:

1. In the console, choose **Add an install** and paste your gateway address
   and operator key (`sudo cat /etc/hatchyard/operator.key` shows the key).
2. On this box, start the agent, so tools you pick in the console get
   installed here:

   ```sh
   sudo hatchyard agent install
   ```

   It runs as a system service and only connects out to your own gateway.

The agent takes requests from the gateway's install queue, one at a time,
under the same lock as your own hatchyard commands. Each request has a kind:

| Kind | Actions | What the agent does |
|---|---|---|
| `bundle` | `add`, `upgrade`, `remove` | adds, upgrades or removes a building block, as `hatchyard add`, `upgrade` and `remove` do |
| `recipe` | `add`, `upgrade`, `publish`, `remove` | deploys, upgrades, publishes or removes an app |
| `template` | `add`, `remove` | prepares or removes a template install's namespace and parts |
| `backup` | `now`, `restore` | backs up now, or puts a snapshot back |
| `policy` | `set` | sets how many days of tool call records the gateway keeps (`set: {retain_days: "90"}`, 1 to 3650) and shows (`visible_days`, 1 to the days kept), the biggest size an app may have (`set: {max_size: "small"}`), or any of them together, as `hatchyard upgrade --retain-days`, `--visible-days` and `--max-size` do, and restarts the gateway; see [App sizes](#app-sizes) and [Connect your AI](connect-your-ai.md). Or, alone in its request, the cookie filter (`set: {cookie_zone: "example.com"}`, a parent of the server's domain, or `none` to turn it off), as `hatchyard upgrade --cookie-zone` does: on failure Traefik is put back and the request fails with "The cookie filter could not be turned on; Traefik is back as it was." and the reason; see [Cookies for the parent domain](#cookies-for-the-parent-domain). Or, alone in its request, the workspace hold (`set: {hold: "unpaid"}`, `"ended"`, or `""` to clear it), which the gateway applies itself: the agent never gets it; see below |
| `upgrade` | `run` | moves the server to another Hatchyard release (`version: "v0.3.13"`, not older than the gateway's): downloads it, checks it against the release's `SHA256SUMS` and the version it prints, checks the release's Sigstore signature on `SHA256SUMS` offline, keeps the old program as `hatchyard-previous`, runs the new `hatchyard upgrade`, then restarts into it; when that upgrade fails, or the new agent does not start, the old program is put back; see [Upgrade from the console](#upgrade-from-the-console) |

The workspace hold is how a hosted console holds a workspace whose plan is
unpaid or has ended (the gateway client's `QueueHold`):

```json
{ "kind": "policy", "action": "set", "set": { "hold": "unpaid" }, "requested_by": "console:billing" }
```

The gateway refuses `hold` with any other setting, and any value but
`unpaid`, `ended` or `""`. It saves the hold in its own database, so a
restart keeps it, applies it at once and answers with the request already
`done`. `GET /api/install` reports it as `hold` (`""` when there is none).
While it is on, starting, restarting or waking an app, and installing,
deploying, publishing or upgrading an app, a template or a building block,
and upgrading Hatchyard itself (an `upgrade` request: its
`hatchyard upgrade` can restart apps), are refused through the API and the AI tools alike, with 409, reason
`workspace_held`, and one of these sentences:

- unpaid: "This workspace is stopped because the plan is unpaid. A team admin can update the card in Billing."
- ended: "This team's plan has ended. A team admin can choose a plan in Billing."

Stopping, removing, reading, logs and backups go on, so the console stops
the apps itself, one by one, with `POST /api/apps/{id}/stop`. A visit to a
sleeping or stopped app starts nothing and shows the same sentence. Clear
the hold with `{"hold": ""}`; the apps stay stopped until someone starts
them.

### Proposed pull requests

A caller that may only propose changes to a Gitea repository (`gitea:propose`
without `write`, `merge` or `admin`) can open pull requests, which a person
with merge access reviews. The gateway records each pull request such a
caller opens with `gitea.repo_create_pull_request`, and notes it merged or
closed when it sees `gitea.repo_merge_pull_request` or
`gitea.repo_edit_pull_request` go through, whoever calls them. A pull
request merged or closed in Gitea's own pages is found too: each read of the
list asks Gitea for up to 10 open ones not read in the last 5 minutes.

| Route | What it does |
|---|---|
| `GET /api/admin/gitea-proposals` | operator key only. `{"proposals": [{"repo": "team/site", "number": 3, "url": "https://git.example.com/team/site/pulls/3", "state": "open", "key_name": "hatch", "opened_at": "2026-12-12T10:00:00Z"}]}`: the open pull requests and those merged or closed in the last 7 days (`closed_at` set), the oldest first, at most 500. `repo` is in lower case; `state` is `open`, `merged` or `closed`. A gateway older than the route answers 404. |

Ended ones are removed after 30 days. The console reads this list every 2
minutes and keeps a review item in the team's Needs you queue for each open
one.

### Check-ins

The console tells the gateway where the agent should check in, with an
operator-key route:

| Route | What it does |
|---|---|
| `PUT /api/admin/console-link` | sets the link: `{"checkin_url": "https://console.example.com/api/servers/checkin", "console_install": "<the console's 32-character id for this install>"}`. `checkin_url` must be https with a domain name, with no user, query or `#fragment`, at most 512 characters (plain http is taken only to the machine itself, for tests); unknown fields are refused. Saved in the gateway's database and audited as `console_link.set`. |
| `GET /api/admin/console-link` | reads it; both fields are `""` when none is set. A gateway older than the route answers 404. |
| `DELETE /api/admin/console-link` | clears it (`console_link.clear`): the agent checks in nowhere. |

When a link is set, the agent POSTs a check-in to `checkin_url` as soon as
it starts and then every 5 minutes (give or take 30 seconds); one that does
not get through is tried again a minute later. `hatchyard move` restarts the
agent once the gateway answers at its new address, and an upgrade the agent
runs restarts it into the new release, so the console hears of both at
once. The body is:

```json
{
  "install_id": "<the gateway's install id>",
  "console_install": "<console_install from the link>",
  "gateway_url": "https://yard.example.com",
  "version": "v0.4.0",
  "at": "2026-12-12T10:00:00Z"
}
```

`gateway_url` is the gateway's address from `hatchyard.yaml` when the agent
started. The request carries `X-Hatchyard-Signature: sha256=<hex>`, the
HMAC-SHA256, keyed with the operator key, of the text
`hatchyard-checkin-v1` and a newline followed by the body; the key itself is
never sent. A park report is signed without that prefix, so neither passes
for the other. The agent sends check-ins only to public addresses, and no
redirect is followed.

To run a console yourself, see [The Hatchyard console](console.md).

## Trust

Hatchyard keeps each tool's tokens in the gateway, and a building block's setup
hands them over through Kubernetes Secrets in that building block's namespace. Anyone who can
edit Secrets there, or who is a cluster admin, could change what the gateway
uses. Keep that access to yourself.

A building block's setup job and the Secret that carries its output are deleted once
setup is done, so they do not stay in the cluster.

Servers never accept SSH passwords. `hatchyard up` and the agent, each time
they start, write `/etc/ssh/sshd_config.d/00-hatchyard.conf`, which turns
password and keyboard-interactive sign-in off; sign in with an SSH key. A
server the console orders has it from its first boot, and its root password
is locked. Hatchyard support signs in only with short-lived certificates.

## Next

Give your AI a key: [Connect your AI](connect-your-ai.md). To see the whole
stack work, follow the [demo](demo.md).
