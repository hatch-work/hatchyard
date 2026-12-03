# Install Hatchyard

This guide takes you from an empty Linux box to a running gateway with Gitea,
Jenkins and ArgoCD behind it. It takes about twenty minutes, most of it waiting.

## What you need

- A Linux box with a public IP address. You need root, so you can use `sudo`.
- A domain name you control. This guide uses `example.com`; use yours.
- DNS records that point at the box's public IP address:
  - `yard.example.com` (the gateway), and
  - one for each tool you plan to add: `gitea.example.com`,
    `jenkins.example.com`, `argocd.example.com`.
  - Or one wildcard record, `*.example.com`, which covers all of them.

Make the DNS records first. The certificates (HTTPS) can only be issued once
the names point at the box.

## Install the gateway

Run this on the box:

```sh
sudo hatchyard up --domain example.com --email you@example.com
```

Your email is used for Let's Encrypt certificates and for scan alerts.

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

It then prints two lines to run in your shell before the other `hatchyard`
commands. They look like this:

```sh
export HATCHYARD_OPERATOR_KEY_FILE=/etc/hatchyard/operator.key
export HATCHYARD_GATEWAY=https://yard.example.com
```

If you installed to the default folder, `/etc/hatchyard`, the first line is not
printed. Run the second one.

If you run `up` again after it worked, it says Hatchyard is already installed
and changes nothing.

### Use a cluster you already have

If you already run Kubernetes, point Hatchyard at it. It will not install k3s:

```sh
hatchyard up --domain example.com --email you@example.com --kubeconfig /path/to/kubeconfig
```

If your cluster does not use Traefik, add `--ingress-class <name>`. The
default is `traefik`.

With your own cluster, Hatchyard does not set up certificates for you. Your
cluster must already issue them for the addresses above.

## Add the tools

Add Gitea first:

```sh
hatchyard add gitea
```

When it finishes it prints `gitea is ready at https://gitea.example.com` and a
line showing how to give an AI access.

Then add the others. Some tools need others first:

| Tool | Needs |
|---|---|
| `gitea` | nothing |
| `argocd` | `gitea` |
| `jenkins` | `gitea` and `argocd` |

So the order is:

```sh
hatchyard add gitea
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

With no name, this updates the gateway. It also tells you which tools have a
newer version. To upgrade a tool:

```sh
hatchyard upgrade gitea
```

If the tool is already current, it says so and does nothing.

## Remove a tool

```sh
hatchyard remove gitea
```

The tool is removed, but **its data is kept**. To delete the data and secrets
as well:

```sh
hatchyard remove gitea --purge
```

You are asked to type the tool's name to confirm. Without a terminal, add
`--yes`. You cannot remove a tool that another one needs: remove `jenkins`
before `gitea`.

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

To keep these files somewhere else, pass `--config-dir <folder>` to any of the
commands above.

## Trust

Anyone who can change Secrets in a tool's namespace, or who is a cluster admin,
can change what the gateway stores for that tool. Keep cluster admin access to
yourself.

## Next

Give your AI a key: [Connect your AI](connect-your-ai.md).
