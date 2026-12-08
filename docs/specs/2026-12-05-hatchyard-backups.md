# Hatchyard backups, restore and moving a stack: design

**Status:** design draft, 2026-12-05. Phase 1 (section 10) is built; the rest is design. Choices are marked as rulings with what they cost if wrong.

## 0. Why
Two requirements: a failure must never erase a team's data, and a team that started on a shared Gitea and Jenkins must be able to move to its own server and Kubernetes.

Today every byte a team has sits on one droplet disk: Gitea's repositories and database, Jenkins home, the registry's images, the gateway's SQLite file (with the master key that opens its stored tokens in a Secret next to it), and every app volume. k3s's `local-path` StorageClass has `reclaimPolicy: Delete`. Removing an app keeps its volumes 7 days unless the person purges (internal/cluster/apps_remove.go), and upgrades never prune volumes, so Hatchyard itself does not throw data away. But if the droplet dies, its disk fails, or someone deletes it, everything is gone. There are no backups.

The idea this design rests on: **a backup restored onto a different stack is a migration.** One mechanism serves "the box died", "I deleted the wrong thing", "roll back this upgrade" and "move me from the shared plan to my own server". Every restore path is a migration path and is tested the same way.

## 1. Words
| Word | Meaning |
|---|---|
| **Item** | One thing backed up on its own: an app, a platform tool (Gitea, Jenkins, the registry) or the gateway. Each has an id: `app:<app id>`, `gitea`, `jenkins`, `registry`, `gateway`. |
| **Snapshot** | One saved copy of one item at one time, in the repository. |
| **Repository** | Where snapshots live: a restic repository in S3-compatible storage, one per stack. |
| **Repository key** | The password that encrypts the repository. Made per stack. Without it nobody, including the operator, can read a backup. |
| **Target** | The storage the repository is in: endpoint, bucket, path and an access key. |

## 2. What is backed up
| Item | How | Why that way |
|---|---|---|
| App with a database (Postgres) | The recipe's **backup hook**: a command run inside the app's pod that writes a consistent dump to stdout (`pg_dump -Fc`). Restore runs the recipe's restore command with the dump on stdin (`pg_restore --clean --if-exists`). | Copying a live database's files gives a copy that may not open. A dump is consistent without stopping the app. |
| App with plain files (Uptime Kuma, Open WebUI) | Every volume, file by file, read-only, from a backup pod mounting the volume. A recipe can narrow it with `backup.files`. | Works for any app without its author doing anything. SQLite apps get a crash-consistent copy (see B5). |
| Gitea | `gitea dump --type tar --file -` inside the Gitea pod: repositories, the SQLite database as SQL, attachments, LFS and `app.ini`, in one consistent tar. | Gitea's own tool takes the database lock; a file copy of a live SQLite can tear. |
| Jenkins | Jenkins home, file by file, without `workspace`, `caches`, `war`, `plugins` and `logs`. | Pipelines are code in Gitea (Jenkinsfile) and the image pins the plugins, so what is not rebuildable is small: credentials, `secrets/`, users, job config. |
| Registry | The registry volume, file by file. | Images can be rebuilt from Gitea, but a rebuild of every app after a disaster takes hours and needs every build to still work. The repository deduplicates layers, so keeping them is cheap. |
| Gateway | An online copy of its SQLite file (`VACUUM INTO`, which reads a consistent snapshot while the gateway runs) plus the master key, together in one tar. | The database holds keys (as hashes), bundles, app records, the queue and the stored tokens, which only open with the master key. A restore without the key gets tokens nobody can read. |

**Ruling B1:** an app's data is backed up by the recipe's own hook when it declares one, and by a file copy of its volumes otherwise. Recipes say how in a new `backup:` field.
- Why: the recipe author knows how their app makes a consistent copy; nobody else does. The file copy keeps every app covered from day one.
- Cost if wrong: an app whose files are not crash-safe and whose recipe has no hook restores into a broken state. We review hooks with recipes and add them to every database recipe we ship.

The format, in the recipe:
```yaml
backup:
  hook:
    command: [sh, -c, 'exec pg_dump -Fc -U "$POSTGRES_USER" "$POSTGRES_DB"']   # dump to stdout
    restore: [sh, -c, 'exec pg_restore --clean --if-exists --no-owner -U "$POSTGRES_USER" -d "$POSTGRES_DB"']  # dump on stdin
    name: postgres.dump        # the file name inside the snapshot
  # or
  files: [/app/data]           # paths inside the app's volumes; default: every volume
```
Commands are argument lists run with Kubernetes exec, never through a shell on our side, and come only from the recipe (which is reviewed and pinned by digest). The `sh -c` above runs inside the app's own container and reads the app's own environment; no value a person typed is ever put into a command. A platform tool says the same thing in its `hatchyard.yaml`, with the pod's label selector and container (section 10).

## 3. Where backups go
**Ruling B2:** backups go to S3-compatible object storage, one repository per stack. The default target for the own-server plan is a DigitalOcean Spaces bucket in the operator's account, in the same region as the droplet but a different service, billed to the customer at cost. A customer may point their stack at their own bucket (Spaces, AWS S3, Backblaze B2, Cloudflare R2, MinIO) instead.
- Why: object storage outlives the droplet, survives a deleted account resource, costs cents per GB, and every provider speaks S3. The default means nobody has to sign up anywhere for their data to be safe.
- Cost if wrong: a region-wide outage at DigitalOcean takes both copies. A second target (another provider) is a later setting; the format allows it because restic can copy between repositories (`restic copy`).

The target is a small credentials file given to `hatchyard backup setup --target <file>` on the box (mode 0600 required):
```yaml
endpoint: fra1.digitaloceanspaces.com   # any S3-compatible host; https always
bucket: hatchyard-backups
path: stacks/<stack id>                 # optional prefix
bucket_lookup: path                     # optional: path (default) or dns
region: fra1
access_key_id: ...
secret_access_key: ...
```
The box keeps the target, the repository key and the stack id in one file only root can read, `/etc/hatchyard/backup-settings.json` (mode 0600, in a directory of mode 0700; a file others can read is refused), not in the cluster. A run puts them into a Secret in the backup namespace (`hatchyard-backups/hatchyard-backup`) when it starts and deletes it when it ends, so between runs the keys are not in the cluster at all, and the session pods that read them exist only while a run lasts. Settings an older Hatchyard kept in that Secret are moved to the file once, and the Secret deleted. The target is never stored in the console's database in plaintext, never printed, never sent to the gateway and never written to a log. The CLI checks it before saving: it writes, reads back and deletes one small object with a signed request, so a wrong key fails at setup and not at the first backup at 3 am.

For the operator's Spaces account, the console makes one key per stack scoped to that stack's prefix when it orders the droplet (phase 2; today the operator makes the key by hand). Spaces keys can be limited to one bucket; per-prefix scoping needs a bucket policy, which Spaces supports.

## 4. The tool
**Ruling B3:** restic, pinned by digest (`docker.io/restic/restic:0.20.0@sha256:93999df8…`), run as short-lived pods on the box.
- Why: encryption on our side before anything leaves the box (AES-256 in counter mode with Poly1305 MACs, scrypt for the key), deduplication (an hourly snapshot of a 10 GB volume that changed by 5 MB stores 5 MB), S3 support, a documented and stable repository format, and a single static binary in a small image. Above all: **a customer can restore with stock restic and their key, without Hatchyard and without the operator.** That is the promise that makes "your data is safe" true even if the operator disappears.
- Kopia was the other candidate: also encrypted and deduplicated, a faster engine and usable as a Go library. We chose restic because its format is older, more widely restored from, and simpler to explain to a customer who wants to check our work. Kopia as a library would put a large dependency in every Hatchyard binary.
- Cost if wrong: switching tools means a new repository; old snapshots stay readable with restic until they expire.

Every backup pod runs with a read-only root, no service account token, all capabilities dropped and the RuntimeDefault seccomp profile. There are two kinds, and **the restic key and the bucket's keys never leave the backup namespace**:
- **Session pods**, in `hatchyard-backups` only. They hold the keys (from the run's Secret, as environment) and run as 65532. They do nothing on their own (`sleep`); the agent runs restic in them with Kubernetes exec, and restic's input and output go through the API server to the agent, never through logs.
- **File pods**, in the item's own namespace (an app's or a tool's). They mount the item's claims (read-only for a backup, writable for a restore), hold no secret at all, have no network (a NetworkPolicy with no rules), and run as the app's own uid (the recipe's `run.user`), so they read what the app wrote and nothing it could not; for an app that runs as root, so do they (shown on the Backups page). They only run `tar`: `tar -c` for a backup, `tar -x` for a restore. The agent pipes one into the other: file pod's tar into the session pod's `restic backup --stdin`, or `restic dump` into the file pod's `tar -x`.

**The backup namespace is fenced.** Before each round the agent makes it so: the namespace enforces Pod Security `restricted`; every Role and RoleBinding in it is deleted (Hatchyard needs none there: the agent works with its own cluster role); every pod that is not one of ours is deleted; and a NetworkPolicy denies all traffic to and from every pod in it. Then the agent asks the API server (SubjectAccessReview) whether any service account outside the trusted namespaces (`kube-system`, `kube-public`, `kube-node-lease`, `hatchyard`, `argocd`, `rollouts`, `hatchyard-backups`) may do any of these. In the backup namespace: get, list or watch Secrets; create, patch or update pods; exec or attach into pods; patch or update their ephemeral containers (an ephemeral container can take the keys as environment and shares the pod's way out); create a service account token; impersonate a service account; create workloads (Deployments, StatefulSets, DaemonSets, ReplicaSets, Jobs, CronJobs); create, patch or update NetworkPolicies; create RoleBindings, or bind or escalate Roles. Anywhere in the cluster (asked with no namespace): bind or escalate ClusterRoles; create ClusterRoleBindings; impersonate users or groups; get or create `nodes/proxy` (the kubelet's own exec). If any may (Jenkins's service account through a ClusterRoleBinding, say), backups stop with a plain message naming it and what it may do. ArgoCD is trusted because it already runs every app's manifests with cluster-wide rights; a compromised ArgoCD is a compromised box either way. Argo Rollouts (the `rollouts` platform bundle) is trusted for the same reason: its controller must create ReplicaSets and Jobs, update pods and read Secrets in every app namespace, so its chart grants those cluster-wide; RBAC has no deny rule to cut one namespace out, and with those rights it can already read the gateway's master key, so fencing it out of the backup namespace alone would protect nothing. `hatchyard-backups` is also one of the namespaces nothing may be deployed into: no bundle, no app, and no ArgoCD deploy through the gateway.
- The check is a tripwire, not a lock. It runs before each round, so an account given those rights between rounds is found within the hour, not stopped at once. Between rounds there is nothing in the namespace to take (no Secret, no pod), which is why the keys live in a root-only file on the box and not in the cluster: an account that can read Secrets cluster-wide could read them only during a round, and the check would then name it.

**Egress, exactly.** While a round runs, one extra NetworkPolicy in `hatchyard-backups` lets the session pods open TCP connections to the target's port (443, or the endpoint's own port) on the IP addresses the bucket's host name resolved to when this round started, and nothing else: no DNS (the session pods get the host name pinned to those addresses with `hostAliases`, so restic never looks it up), no other port, no other address. The policy is deleted when the round ends, and the fence's deny-all is all that is left. Because the pod can only resolve that one pinned name, restic is always told how to name the bucket (`-o s3.bucket-lookup=path`: `https://<endpoint>/<bucket>`). Without that, restic would use `https://<bucket>.<endpoint>` for Amazon and Google endpoints, a name the pod cannot resolve. A target that needs the bucket in the host name says `bucket_lookup: dns`; then `<bucket>.<endpoint>` is the name looked up, pinned and allowed, and restic gets `-o s3.bucket-lookup=dns`. Providers that take the bucket in the path, as most do, need nothing set. The tests cover both flags against the fake; a run against a live AWS bucket has not been done yet. The host is resolved again at every round, so a provider that moves its addresses is followed. If the host resolves to a private, loopback, link-local, carrier-grade NAT or other non-public address, the round stops with a plain message ("the backup storage address … is not on the public internet") rather than opening a path into the box's own network.
- What this does not stop: storage providers share their addresses between customers, so a session pod could in principle reach another bucket on the same addresses. NetworkPolicy works on addresses and ports, not on host names or buckets, so it cannot tell them apart. The keys a session pod holds only open this stack's bucket, and only restic runs in it, so this matters only if restic itself were subverted. A small egress proxy that allows only the bucket's host name (and checks TLS's server name) is later work.

**Ruling B4:** the agent on the box drives backups, not a CronJob.
- Why: hook backups stream from `exec` in the app's pod into restic's stdin. That needs the Kubernetes API, which the agent already has and backup pods must not. One process also owns the schedule, the pre-upgrade snapshots and the status report, so they cannot race.
- Cost if wrong: if the agent is down, backups stop. The Backups page shows "Last good backup" in red after 3 missed hours, and the console's stack health turns amber.

## 5. Keys
**Ruling B5:** the repository key is made on the box, per stack, at `hatchyard backup setup`: 32 random bytes. It is printed **once** for the admin to store in their password manager, and sealed into the console's vault through a one-time handoff. The box keeps it in its root-only settings file so scheduled backups run unattended.
- Why: an unattended backup needs the key on the box. "Never only on the same disk" is met by the two other copies. If the box dies, the admin's copy or the console's opens the repository on a new box.
- The handoff: the agent puts the key to the gateway once (`PUT /api/backups/key`, agent key only); the console takes it once (`POST /api/backups/key/take`, operator key), seals it with its master key bound to the stack id, and the gateway deletes its copy. A second take gets nothing.
- Cost if wrong: if the admin loses their copy and the console is gone too, the backups are unreadable. That is the price of nobody else being able to read them. The setup output and the Backups page say this in plain words.

The gateway's master key is inside the gateway item's snapshot, so it is protected by the repository key. A restore onto a new box brings the master key with it, which is what lets the restored gateway open its stored tokens.
- What that protects against, and what not: the repository key also sits on the box (in its settings file), so the master key in the backups is under a key stored on the same box. That protects against losing the disk or the droplet, not against someone who takes over the box: they can read the master key from its own Secret anyway. The mitigation is that the repository key is shown once and kept off the box by the admin and the console; a later setting lets the admin remove it from the box (backups then wait for the key to be given again), for teams who want that trade.

**Setup checks before it saves.** `hatchyard backup setup` first tries the key against the bucket: with a temporary Secret it runs `restic cat config` in a session pod. No repository yet: it makes one (`restic init`). A repository the key opens: it is used. A repository the key does not open (`--key-file` with the wrong key, or a bucket that holds another stack's backups): setup stops with "the key does not open the backups already in this bucket. Nothing was changed.", the temporary Secret is deleted, and the saved settings are left as they were. Running setup again on a box that is already set up, without `--key-file`, would make a new key and lose the way into the old backups, so it is refused unless the admin passes `--replace`.

**Stack id.** Setup makes a stable stack id (kept in the settings file, reported to the gateway, and kept with the sealed key in the console). Every snapshot is tagged with it (restic's `--host`), so snapshots stay findable when the stack moves to a new box with a new install id. On a new box, `hatchyard backup list --from-stack <id>` lists the old stack's snapshots and `hatchyard backup restore <item> --from-stack <id> [--from-item <old item>] --snapshot <id> --yes` restores from them. The Backups page shows the stack id beside the key fingerprint.

## 6. Schedule, retention and automatic snapshots
**Ruling B6:** every item is backed up every hour. Kept: every hourly snapshot for 48 hours, one a day for 30 days, one a week for 12 weeks (`restic forget --keep-hourly 48 --keep-daily 30 --keep-weekly 12 --group-by host,tags`), pruned once a day. Each stack's minute past the hour comes from its install id, so a thousand stacks do not all write at :00.
- Why: an hour is the most a team loses; the daily and weekly copies catch "it broke last Tuesday and nobody noticed".
- Cost if wrong: more storage for large, fast-changing apps. Retention becomes a per-stack setting later; the minimum stays 7 daily.

Automatic snapshots, tagged `reason=pre-upgrade` or `reason=pre-remove`:
- Before an app is upgraded, and before it is removed. A failed snapshot **stops a purge** (the data would be gone) and **stops an upgrade** of an app whose recipe sets `upgrade.backup: true` (Postgres does). A plain remove goes ahead, because its volumes stay 7 days.
- Before a platform tool is upgraded or purged, the same rules.
- With no backup target set, the agent logs "Backups are not set up on this stack, so no copy was taken first" and goes on, so a stack without backups behaves as it does today.
- When the backup settings cannot even be read (the cluster does not answer, say), a purge of a platform tool from the CLI stops: "Could not check backups, so nothing was deleted." `hatchyard remove <tool> --purge --no-backup` deletes without a copy first, and says that once deleted the data is gone unless an older backup holds it.

Snapshots named by `pre-*` reasons are kept by the same policy; restic counts them as hourly snapshots like any other. A purged app's `pre-remove` snapshot is kept by retention like the rest (up to 12 weeks), then dropped.

**A backup counts as good only if it looks right.** A snapshot of 0 bytes is a failed backup. One under 10% of the size of the item's last good backup is recorded as failed ("much smaller than the last good one") and does not move "Last good backup", unless the admin runs `hatchyard backup now <item> --accept-small` to say the app really shrank. Pre-upgrade, pre-remove and pre-restore snapshots are kept whatever their size, since the action they protect has to go ahead. A backup that failed after restic saved a snapshot has that snapshot forgotten; if forgetting it fails too, its id is remembered, it is never listed for a restore, and the next round forgets it. The gateway's database copy is checked for length (the stream must carry exactly the bytes the gateway said) and for the SQLite header before it is saved.

## 7. Storage on the box
**Ruling B7:** the StorageClass stays `local-path` with `reclaimPolicy: Delete` for now. We do not install a `Retain` class in phase 1.
- Why: with `Retain`, a deleted claim's directory stays on the droplet disk forever: local-path never cleans a released volume, and nothing in Hatchyard would either. A disk filling with orphaned volumes is a likelier outage than an accidental claim delete, which Hatchyard already guards: volumes are never pruned, a remove keeps them 7 days, a purge is a separate, confirmed action, and Kubernetes's own `pvc-protection` finalizer stops a claim in use from being deleted.
- Phase 2: a `hatchyard-local` class with `Retain`, and the existing retention sweeper (SweepRetained) extended to delete a released volume's directory once its delete-after day has passed and a snapshot of it exists. Then Retain is safe and becomes the default for new volumes.
- Cost if wrong: an operator who deletes a claim by hand with kubectl loses it at once. The hourly backup bounds the loss to an hour.

## 8. Restore
Three sizes, one engine:
1. **One file or one table.** `hatchyard backup list <item>` shows snapshots; `hatchyard backup restore <item> --snapshot <id> --to-file <path>` writes the dump (or a tar of the files) to the box for the admin to open. No app changes.
2. **One app.** `hatchyard backup restore <item> --snapshot <id> --yes`, or **Restore** on the console's Backups page (admins only). A hook item: restic `dump` streams into the recipe's restore command in the running app. A files item: the app is scaled to zero, a file pod (as the app's uid, no secrets, no network) unpacks the snapshot's tar over its volumes, and the app is scaled back up. Before overwriting anything, a fresh `reason=pre-restore` snapshot is taken, so a restore can be undone.

**Always a snapshot someone picked.** A restore never means "the newest": the CLI needs `--snapshot` (a full id, or a unique prefix of at least 8 characters), and the console sends the full 64-character id of one the admin chose from a list. The console lists each item's snapshots with their time, size and why they were taken (hourly, by hand, before an upgrade, before a delete), marks the last good one, and lists the copies taken just before a restore separately, under "Copies taken just before a restore", so undoing a restore is a choice and not an accident. The console only queues a snapshot the stack lists for that item right now; the gateway refuses a restore without a full id; the agent checks again that the snapshot belongs to the item and holds the file it expects. Refused restores are audited too.

**Nothing is deleted on a files restore.** The tar is unpacked over the volumes, only the paths the item backs up are written, and nothing else is touched: paths the backup leaves out (Jenkins's build history and logs, workspaces, caches) stay as they are, and files the app made since the snapshot stay too. That is the safe side; a restore that deletes is easy to get wrong in the one case it matters. An app that needs an exact copy can be removed with its data and restored into a fresh volume.

**If the app cannot be stopped, nothing is restored.** A files restore scales the app's workloads to zero first. If that fails, the restore stops ("could not stop … for the restore, so nothing was restored and it is started again") and whatever was scaled down is scaled back up. Scaling back up runs in a deferred step that runs whatever happens: after a good restore, a failed one or a cancelled one.

**Nothing starts the app again in the middle.** Three things could, and each is handled before anything is stopped:
- **ArgoCD.** If an ArgoCD Application deploys into the app's namespace with automatic sync on, its automatic sync (and with it self-heal, which would put the replicas back) is turned off first and put back exactly as it was in a deferred step that runs last, after the app is started again, whatever happens. If it cannot be turned off, nothing is stopped or restored.
- **Argo Rollouts.** An app deployed as a Rollout (blue/green) is stopped and started by setting the Rollout's replicas, not the Deployment's, which the Rollout controller would put back. A Deployment a Rollout runs through `workloadRef` is left to the Rollout.
- **Autoscalers.** If a HorizontalPodAutoscaler scales any of the app's workloads, the restore is refused before anything changes, with a plain message naming the autoscaler: it would start the app again in the middle. The admin removes or pauses the autoscaler, restores, then puts it back. Hatchyard does not change an autoscaler by itself.
3. **The whole stack**, which is section 9.

**Ruling B8:** restore is admin-only, audited on both sides, and goes through the gateway's install queue as `{kind: backup, action: restore}`.
- Why: the queue already gives one request at a time, leases, progress, the agent's check-then-run and an audit row. The console audits who asked; the gateway audits which key queued it.
- Cost if wrong: a restore waits behind a running install. That is the right order. The other way round holds too: the hourly round runs between queue requests, so a large backup delays the next queued install by as long as it takes.

Notes on what phase 1 does not do:
- Postgres dumps only the app's own database (`$POSTGRES_DB`), not other databases a person made by hand in the same server, nor roles.
- Gitea's dump is Gitea's own and not a cut taken at one instant across the repositories and the database; a push during the dump can land in one and not the other. Gitea documents the same.
- The console takes the key with the stack's operator key; any operator key of that stack can take it, once. Narrowing that to a key made for the console alone is phase 2.

## 9. Moving a stack (migration)
`hatchyard stack export` and `hatchyard stack import` are backup and restore with a manifest.

**Own server to own server** (or "my droplet died"):
1. On the new box: `hatchyard up` as usual, then `hatchyard backup setup --target <file> --key-file <file with the repository key>` (an existing repository is opened, not made), then `hatchyard backup list --from-stack <old stack id>`.
2. `hatchyard stack import --from <old stack id>`: restores the gateway item first (database and master key; the gateway restarts on them), then the platform tools in order (registry, Gitea, Jenkins, ArgoCD), then every app record's namespace and volumes, then queues a deploy of every app. Each app's recipe digest is checked against the binary, as on any install.
3. DNS cutover: the console shows the new box's address. With a domain on the operator's DNS, the console moves the records; with the customer's own, the page lists the records to change. Old and new run side by side until the person says the new one is right.

**Read-only window.** For a planned move, `hatchyard stack export --freeze` on the old box: stops the agent taking new requests, puts Gitea in read-only mode (`[repository] DISABLE_HTTP_GIT`, maintenance banner), scales apps to zero after a final dump, takes the final snapshots, and prints the snapshot ids `import` should use. The window is as long as the final snapshot plus the restore: minutes for a small team, and the console says so before the person starts.

**Shared plan to own server.** On the shared plan a team is an organisation in a shared Gitea, folders in a shared Jenkins, a namespace per app, and bindings in the console vault. Export is per team, not per item:
- Gitea: each of the org's repositories, mirrored with their history, issues, pull requests, labels, releases and wiki through Gitea's migration API (`POST /repos/migrate` on the new Gitea, pulling from the old with a short-lived token for that org only). This is Gitea's own, tested path; no database surgery on a shared instance.
- Jenkins: nothing to copy but credentials, because pipelines live in the repositories; the team's credentials are re-bound from the console vault on the new stack.
- Registry: the org's images, copied by digest (`crane copy` semantics) so deployed apps do not need a rebuild.
- Apps: each app's snapshots (its namespace is already one item), restored into the new stack's namespaces.
- Vault bindings: the console re-binds the same credentials to the same app names on the new stack; no secret leaves the console.
Then the DNS cutover as above, and the shared org is archived (read-only) for 30 days before deletion.

**Ruling B9:** shared-to-own moves Gitea data through Gitea's migration API, not a dump of the shared database.
- Why: a shared Gitea's dump holds every tenant; filtering it is a data-leak bug waiting to happen. The API only ever sees one org's data with that org's token.
- Cost if wrong: the API does not move a few things (webhook secrets, deploy keys, user avatars). The importer lists them; webhooks Hatchyard made are re-made by the bundles' setup.

## 10. Phase 1 (built)
- `backup:` in recipes (hook or files) with validation; the Postgres recipe's hook. `backup:` in platform tool manifests: Gitea (dump), Jenkins (home without caches), registry (volume).
- `internal/backup`: the target file (checked, never printed), the repository key, the retention and schedule, the plan of items, restic pod and NetworkPolicy specs, and the runner: back up, list, restore (hook and files), forget, and a test restore.
- A signed S3 probe (AWS Signature V4) that checks the target at setup, tested against an in-process fake S3 on 127.0.0.1.
- The engine takes a snapshot before an app's upgrade and remove (rules in section 6).
- The gateway: an online database copy for the agent, the backup status the agent reports, the one-time key handoff, and `{kind: backup}` requests.
- The agent: hourly backups, daily prune, weekly test restore, and backup requests from the queue.
- `hatchyard backup setup | now | list | restore | status`.
- The console's **Backups** page for each stack: last good backup per item, the next run, the last test restore, and a Restore button for admins.

**Ruling B10:** a backup nobody restored is not a backup. Once a week the agent reads back each item's last good snapshot in full (`restic dump`, streamed through the agent, never to disk), checks that it is a whole tar (and for the gateway, that it holds a SQLite database and the master key), and runs `restic check --read-data-subset 5%` on the repository. The Backups page shows "Last test restore" per item; a failure there is shown like a failed backup.
- Phase 2: hook items get a real restore into a scratch app (a throwaway Postgres in a `hatchyard-backup-check` namespace that loads the dump and answers a query), not only a byte check.
- Cost if wrong: weekly is a week of silent breakage at worst; the schedule tightens if we see it happen.

Not built yet (phases 2 and 3): `stack export`/`import`, shared-plan export, the per-stack Spaces key made by the console, the `Retain` class, a second target, the console revealing the sealed repository key to an admin, and Gitea restore beyond handing the dump to the admin (Gitea has no `restore` command; its documented restore is to unpack the dump and load its SQL, which phase 2 automates).

## 11. Security summary
- Data is encrypted on the box before it leaves, with a key the customer and the console hold. The operator cannot read customer backups, even in its own Spaces account.
- Target credentials live in one Kubernetes Secret on the box. Never in the console database, never printed, never logged; the CLI reads the file and does not echo it.
- The restic key and the bucket's keys never leave `hatchyard-backups`: only session pods there hold them. File pods in app namespaces hold no secret and have no network. The namespace is fenced (Pod Security restricted, no Roles or RoleBindings, no foreign pods, deny-all traffic) and backups stop if any service account outside the trusted namespaces could read its Secrets or start pods there.
- Backup pods: pinned image, non-root unless the app is root, read-only root, no API token. Egress only while a round runs, only TCP to the bucket's addresses resolved for that round, no DNS, and never to a private address.
- No shell on our side with anything a person typed: commands are argument lists from reviewed recipes, item ids are checked against a pattern, snapshot ids against `^[0-9a-f]{8,64}$` (full 64 characters from the console and the gateway).
- Restore: admins only in the console, `--yes` on the CLI, always of a snapshot someone picked, audited in the console (refusals too) and the gateway, and preceded by a snapshot so it can be undone.

## 12. Open questions
- Spaces account: one bucket for all stacks with per-stack keys and prefixes, or one bucket per stack (simpler policies, bucket limits apply)?
- Price: pass storage through at cost, or include N GB per plan?
- Retention as a plan feature (longer on paid plans), or one policy for everyone?
