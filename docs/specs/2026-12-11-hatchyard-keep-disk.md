# Keep the disk, lose the server: setup record, park and restore

Status: built on branch keep-disk (engine side). The console's stop and
start flow is later work and not part of this.

## Goal

The owner: "remove the apps from running and the server, but keep the
volume as well as the infra". A Hatchyard server must be able to go away
completely while its data disk is kept. A new server with that disk
attached later comes back with the same apps, versions, settings, secrets
and data, with no backup restore. While the server is gone, the only cost
is the disk.

Owner rules that shape it: nothing ever deletes customer data or a data
disk on its own; self-hosters depend on no outside platform; few settings;
customers see only Running / Setting up / Needs your input.

## What was missing

The data disk (internal/datadisk) already holds every volume's folder and
the gateway's database (the gateway's `hatchyard-data` claim is a
local-path volume, so `gateway.db` is on the disk). Lost with the root
disk were:

- `/etc/hatchyard`: the install config, the policy, the operator and agent
  keys, the backup settings.
- k3s's own state: every Kubernetes object (Secrets, Deployments, the
  ArgoCD Applications an AI made, Traefik's settings, the claims and
  volumes) lives in k3s's datastore, `/var/lib/rancher/k3s/server/db`, on
  the root disk, with its certificates and token next to it.
- The gateway's master key, a Kubernetes Secret, without which the
  credentials sealed in `gateway.db` cannot be read.

A new k3s made new claims with new `pvc-*` folder names, so the folders on a
reattached disk were not used.

## Choice: bring k3s's own state back, not reinstall

Two ways were weighed.

1. Reinstall: record the building blocks, apps, Secrets and the claim to
   folder map; on a new server install them again, pre-create static
   volumes that point at the old folders, and put the Secrets back.
2. Restore k3s's state: record k3s's datastore (SQLite, the default for a
   one-machine k3s), its token and certificates, and the host files k3s and
   Hatchyard need; on a new server put them back before k3s starts.

We chose 2. It brings back everything exactly, including what no record of
ours describes: ArgoCD Applications made over MCP, template installs, Argo
Rollouts' state, stopped apps, quotas, Traefik's and the cookie guard's
settings, the registry's and Gitea's objects. Every claim comes back as the
same object bound to the same volume, which names the same folder under
`/var/lib/rancher/k3s/storage` (the disk), so no claim is made again and no
static volume is needed. Reinstalling would have to re-derive each of those
and gets one of them wrong sooner or later; Helm charts that generate random
passwords would make new ones; the engine's template installs need the
console's plan again.

This is what k3s itself documents as backup and restore for SQLite (the
`server/db` folder and the token), done for one machine. Two details make
it work on a new machine:

- local-path volumes are pinned to the node by name. The new server keeps
  the old node name: restore writes `node-name` to
  `/etc/rancher/k3s/config.yaml.d/50-hatchyard-node-name.yaml` when the new
  hostname differs.
- k3s checks a node's password. `/etc/rancher/node/password` is in the
  record and put back.

## The setup record

One file on the disk: `/var/lib/hatchyard/data/setup/record`.

- Line one is a small JSON header in plain text: format (1), the Hatchyard
  version that wrote it, when, the domain, whether the server was parked,
  the recovery key's id, and a random salt. It holds no secret; it lets a
  new server say what the disk holds, and refuse a newer format, before it
  asks for the key.
- The rest is the payload, sealed: a gzip'd tar of
  - `manifest.json`: the node name, k3s version, whether the installer agent
    ran as a service, the building blocks and their revisions, and the
    claim to folder map (namespace, name, folder, size) for checks after a
    restore;
  - `config/*`: every file of `/etc/hatchyard` (the install config, policy,
    operator key, agent key, agent settings, backup settings), but not the
    recovery key, locks or progress files;
  - `host/...`: k3s's token, `server/tls`, `server/cred`,
    `server/manifests`, `/etc/rancher/node/password`,
    `/etc/rancher/k3s/{config.yaml,config.yaml.d,registries.yaml}`, and the
    DNS token file when wildcard certificates are on;
  - `k3s/state.db`: a consistent copy of k3s's datastore, taken with
    SQLite's `VACUUM INTO` (safe while k3s runs; k3s is stopped when park
    takes it).
- Sealing: AES-256-GCM in 1 MiB chunks (the internal/seal cipher), with a
  key derived by HKDF-SHA256 from the recovery key and the header's salt.
  Each chunk's nonce is its counter plus a last-chunk flag, and the header
  line is the additional data of every chunk: a changed header, a dropped,
  reordered or cut chunk does not open.
- Written atomically: a temporary file in the same folder, fsync, rename,
  fsync of the folder. Never written unless the disk is mounted and carries
  Hatchyard's marker.

### When it is written

- `up` with a data disk, at the end of the install.
- `move-data`, at the end of the move, and on a run that finds the data
  moved already (a server moved before this had no record).
- `upgrade` on a server with a data disk.
- The installer agent: after every request it runs, and every hour (the
  datastore copy is cheap: tens of MB for a busy server).
- `park`, last, with k3s stopped.
- The end of a restore.

So a server lost without a park comes back with its cluster state at most an
hour old; the apps' data on the disk is always current. Park is the clean
way.

### Where the restore key lives

A recovery key, 32 random bytes shown as `hyrk_` and 43 base64url
characters.

- It is made once, by `up` or `move-data` (or by the first `upgrade` or
  `park` on a server set up before this), and shown once on the terminal,
  like the operator key. The console, which provisions hosted servers, makes it and hands it
  to `up --recovery-key-file`, so it already holds it; `up` then does not
  print it.
- The server keeps it in `/etc/hatchyard/recovery.key` (root only) on the
  root disk, so the agent can refresh the record unattended.
- Nothing on the data disk can open the record: not the key, not the token,
  not the datastore in plain form. A stolen data disk gives the record's
  header (the domain) and the apps' own files, not the cluster's Secrets,
  the gateway's master key, the operator and agent keys or k3s's
  certificates. Without the master key, the credentials sealed in
  `gateway.db` stay sealed.

`hatchyard status` says when a server with a data disk has no recovery key
or no setup record (a line starting `Recovery:`), and that `sudo hatchyard
upgrade` makes them.

Limit, stated plainly: the apps' own data is on the disk as the apps wrote
it (databases, Gitea's repositories and its `app.ini`). Making the disk
itself unreadable when stolen means encrypting the whole disk (LUKS) with a
key kept the same way; that is the next step, not this one.

Why a symmetric key on the server and not a public key: the server already
holds every secret the record holds (it runs them), so a key pair would add
no protection there, and one key is simpler to hand over.

## Park

`sudo hatchyard park`: stop this server, keep the disk.

1. Checks: Linux, root, installed on this server's k3s, a data disk set up
   and ready, k3s on SQLite, one machine. Makes the recovery key if there
   is none (and shows it).
2. Stops the installer agent's service, when the server runs one (it takes
   no request while parking).
3. Stops every app gently (`kubectl drain`, as move-data does), then k3s and
   its containers (`k3s-killall.sh`).
4. Writes the setup record, marked parked.
5. Flushes (`sync`), unmounts k3s's storage bind and the disk.
6. Says it is now safe to delete the server and keep the disk, and how to
   start again.

A console with no shell on the server queues `{"kind": "park", "action":
"run", "report_url": ...}` instead; the installer agent runs the same steps
and, since the gateway is gone by the end, sends the outcome to
`report_url`, signed with the operator key. `safe_to_delete` is true only
when that run unmounted the disk; no report means not safe. The contract is
in docs/install.md, "Park from the console".

It deletes nothing. Run again after a cut-off, it picks up: k3s already
stopped skips the drain, the record is written again, the mounts that are
left are unmounted. The disk stays in `/etc/fstab` with `nofail`: a server
that is rebooted instead of deleted mounts it again, and k3s starts with
the node still drained; `up --data-disk auto` lets the apps run.

## Start again and restore

`sudo hatchyard up --data-disk auto` (or the disk's path). `--domain` and
`--email` are not needed: they come from the record.

On a server where Hatchyard is installed (the same server after a park, or
a restore cut off after it wrote the config): mounts and binds the disk,
starts k3s, lets the apps run (uncordon), waits for them, starts the agent,
writes the record. It needs no key.

On a new server, when the disk holds a setup record:

Steps 1 to 3 run on a look at the disk before anything on the server or the
disk changes: the disk is mounted read-only at a temporary folder
(`/run/hatchyard-peek`, `ro,noexec,nosuid,nodev`, taken off again), or read
where it is when it is mounted already. Only after they pass is it mounted
in its place, written to `/etc/fstab`, guarded and bound, and k3s's drop-in
written. So every refusal leaves both as they were, and says "Nothing on
this server or its data disk was changed." A disk with no record and no
`--domain` is refused the same way.

1. Refuses, in plain words, before anything is written: a record from a
   newer Hatchyard (or a newer k3s than this Hatchyard installs), a record
   of a server with no domain (IP mode; not handled yet), `--domain` given
   and not the record's (restore on the old domain first, then
   `hatchyard move`), a server that already has a k3s datastore.
2. Takes the recovery key from `--recovery-key-file <file>` (or `-` for
   standard input), or asks for it on the terminal without echo. Never from
   the command line, so it is not in shell history or process lists.
3. Opens the record. A key that is not the record's (its id differs): "This
   is not this data disk's recovery key." It says only that: a random key
   and another server's key look the same. The right key that does not
   open it: the record is damaged.
4. Puts the files back: k3s's token, certificates and datastore, the node
   password and node name, the registry and k3s settings, the DNS token,
   then `/etc/hatchyard` with the recovery key, the install config last,
   with the disk's device as found on this server.
5. Installs k3s (the version this Hatchyard pins); it starts on the
   restored datastore. Then the same steps as above: uncordon, wait for the
   apps, the agent as a service if it was one, the gateway's health, a new
   record.

Every step can run again. Killed before the install config is written, the
next run restores the files again; after, it is the "installed" path.

The domain: the same domain needs nothing (point its DNS at the new server;
the hosted console will do that itself). A changed domain is refused with
the command to use afterwards (`hatchyard move --domain`).

Versions: the restore runs the same gateway, building blocks and apps as
before, at the same revisions, because their objects come back as they
were. A newer `hatchyard` binary restores and then says to run
`hatchyard upgrade` to bring the server to its version. An older one is
refused.

## Removed apps keep their data

Separately from the record: a removed app's volumes are no longer deleted
after 7 days. The agent's daily sweep is gone; the volumes and the namespace
are labelled as kept, without a day, until someone removes the app again
with purge (console, MCP `apps.remove` with `purge`, or the gateway API).
A new app with the same name cannot take another app's kept volumes; it is
refused until the old one is purged. The refusal says how to install the
removed app itself again over its data: on the server, `hatchyard app
install <recipe> --name <name> --use-kept-data`, which queues
`{"kind":"recipe","action":"add","app":"<id>"}` for the removed app's own
record (so its volumes, settings and size); over MCP, `apps.install` with
the same recipe and name. `hatchyard app list` shows such an app as
`removed, data kept`, and one removed with its data as `removed, no data
kept`: its record stays, holding its name, until the console forgets it.

## Not in this change

- The console's stop and start buttons and passing the recovery key from
  the console (`up --recovery-key-file` is the hook).
- A changed domain during restore, and IP-mode servers.
- Encrypting the whole data disk.
- Clusters of more than one machine, or k3s on embedded etcd.
