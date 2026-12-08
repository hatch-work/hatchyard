# Install Hatchyard

This guide takes you from an empty Linux box to a running gateway with Gitea,
Jenkins and ArgoCD behind it. It is often a few minutes; DNS changes can take longer.

## What you need

- A fresh Ubuntu 24.04 box with a public IP address, and root (or `sudo`).
  2 vCPU and 8 GB of memory is enough for the gateway with Gitea, Jenkins and
  ArgoCD all installed; that size was tested. A DigitalOcean droplet is one
  example; any host works.
- Ports 80 and 443 open to the internet. Port 80 is needed to get
  certificates, and it redirects to HTTPS afterwards. Keep 6443 (the
  Kubernetes API) closed to the internet.
- A name for the box. Either:
  - **A domain you control.** This guide uses `example.com`; use yours. Point
    these records at the box's public IP address: `yard.example.com` (the
    gateway), and one for each tool you plan to add (`gitea.example.com`,
    `jenkins.example.com`, `argocd.example.com`), or one wildcard record,
    `*.example.com`, which covers all of them. If you will run the [demo](demo.md),
    its sample site needs `site.example.com` too; a wildcard covers it. Make the records first; the
    certificates can only be issued once the names point at the box.
  - **No domain at all.** Pass the box's IP address, `--domain 203.0.113.10`.
    Hatchyard routes each tool by name, and an IP has no names under it, so
    `up` uses `203.0.113.10.sslip.io` instead: `sslip.io` is a free service
    that answers `<ip>.sslip.io` with that IP. (Passing
    `--domain 203.0.113.10.sslip.io` yourself does the same.) The gateway is at
    `yard.203.0.113.10.sslip.io`, Gitea at `gitea.203.0.113.10.sslip.io`, and
    so on. Certificates work the same way. This was tested end to end.
- Kubernetes 1.30 or newer (k3s installed by Hatchyard already is). This only
  matters with `--kubeconfig` and a cluster of your own: Jenkins limits what
  its build pipeline may do outside its namespace with a
  ValidatingAdmissionPolicy, which older clusters do not have, and
  `hatchyard add jenkins` stops there with
  `jenkins needs Kubernetes 1.30 or newer (it uses a ValidatingAdmissionPolicy); this cluster does not have it.`

Installing Kubernetes needs Linux. On another system, `up` stops with:
`Installing Kubernetes needs Linux. On this machine, pass --kubeconfig for an existing cluster.`

## Get the program

One line, on the box. It downloads a release, checks it, installs `hatchyard`,
and, because of the arguments after `--`, runs `hatchyard up` for you (as root,
through `sudo`):

```sh
curl -fsSL https://hatchyard.dev/install.sh | sh -s -- --domain example.com --email you@example.com
```

The site hatchyard.dev is not live yet. Until it is, take the same script from
GitHub; it is the same file:

```sh
curl -fsSL https://raw.githubusercontent.com/hatch-work/hatchyard/main/deploy/install.sh | sh -s -- --domain example.com --email you@example.com
```

With no arguments, the script only installs the program and prints what to run
next. Settings, as environment variables:

| Variable | Meaning |
|---|---|
| `HATCHYARD_VERSION` | Install this release (for example `v0.1.0`) instead of the latest. |
| `HATCHYARD_DOWNLOAD_URL` | Take the files from this address instead of GitHub: a mirror, or a box with no internet. It must be https. |
| `HATCHYARD_BIN_DIR` | Install here instead of `/usr/local/bin`. |

If the download says there is no release yet, build from source (below).

## Check a release

The installer checks the download against `SHA256SUMS`. If `cosign` is
installed it also checks the signature on that file. You can do both by hand.
Download `SHA256SUMS`, `SHA256SUMS.sigstore.json` and the binary from the
[release page](https://github.com/hatch-work/hatchyard/releases), then in that
folder:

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

What happens:

1. Hatchyard installs Kubernetes (k3s) if the box does not have it.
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

## Add the tools

Add Gitea first:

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
| `rollouts` | nothing |
| `argocd` | `gitea` and `rollouts` |
| `jenkins` | `gitea` and `argocd` |

So the order is:

```sh
hatchyard add gitea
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
something does not answer.

## Upgrade

```sh
hatchyard upgrade
```

With no name, this updates the gateway. On a machine where `hatchyard up`
installed Kubernetes (k3s), it refreshes the HTTPS settings in Traefik, so a
newer version can bring in setting changes. It also tells you which tools have a
newer version. To upgrade a tool:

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

Each name gets its own certificate. A wildcard DNS record is fine, but there
is no wildcard certificate: that would need a DNS challenge, which Hatchyard
does not use.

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
- `/etc/hatchyard/policy.yaml`: the policy for scans (whether findings block or warn).
- `/etc/hatchyard/operator.key`: your operator key. Root only.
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

To run a console yourself, see [The Hatchyard console](console.md).

## Trust

Hatchyard keeps each tool's tokens in the gateway, and a bundle's setup hands
them over through Kubernetes Secrets in that bundle's namespace. Anyone who can
edit Secrets there, or who is a cluster admin, could change what the gateway
uses. Keep that access to yourself.

A bundle's setup job and the Secret that carries its output are deleted once
setup is done, so they do not stay in the cluster.

## Next

Give your AI a key: [Connect your AI](connect-your-ai.md). To see the whole
stack work, follow the [demo](demo.md).
