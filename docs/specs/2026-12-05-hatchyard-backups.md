# Hatchyard backups, restore and moving a stack: design

**Status:** draft, 2026-12-05, for the owner's review. Phase 1 (section 10) is built; the rest is design. Choices are marked as rulings with what they cost if wrong.

## 0. Why
The owner's words: "we don't want a break to erase data, that would be really bad", and "if they first started in a shared Gitea and Jenkins and wanted to migrate to their own droplet and Kubernetes, can we do that?"

Today every byte a team has sits on one droplet disk: Gitea's repositories and database, Jenkins home, the registry's images, the gateway's SQLite file (with the master key that opens its stored tokens in a Secret next to it), and every app volume. k3s's `local-path` StorageClass has `reclaimPolicy: Delete`. Removing an app keeps its volumes 7 days unless the person purges (internal/cluster/apps_remove.go), and upgrades never prune volumes, so Hatchyard itself does not throw data away. But if the droplet dies, its disk fails, or someone deletes it, everything is gone. There are no backups.

The idea this design rests on: **a backup restored onto a different stack is a migration.** One mechanism serves "the box died", "I deleted the wrong thing", "roll back this upgrade" and "move me from the shared plan to my own server". Every restore path is a migration path and is tested the same way.

## 1. Words
| Word | Meaning |
|---|---|
| **Item** | One thing backed up on its own: an app, a platform tool (Gitea, Jenkins, the registry) or the gateway. Each has an id: `app:<app id>`, `gitea`, `jenkins`, `registry`, `gateway`. |
| **Snapshot** | One saved copy of one item at one time, in the repository. |
| **Repository** | Where snapshots live: a restic repository in S3-compatible storage, one per stack. |
| **Repository key** | The password that encrypts the repository. Made per stack. Without it nobody, including us, can read a backup. |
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
**Ruling B2:** backups go to S3-compatible object storage, one repository per stack. The default target for the own-server plan is a DigitalOcean Spaces bucket in our account, in the same region as the droplet but a different service, billed to the customer at cost. A customer may point their stack at their own bucket (Spaces, AWS S3, Backblaze B2, Cloudflare R2, MinIO) instead.
- Why: object storage outlives the droplet, survives a deleted account resource, costs cents per GB, and every provider speaks S3. Our default means nobody has to sign up anywhere for their data to be safe.
- Cost if wrong: a region-wide outage at DigitalOcean takes both copies. A second target (another provider) is a later setting; the format allows it because restic can copy between repositories (`restic copy`).

The target is a small credentials file given to `hatchyard backup setup --target <file>` on the box (mode 0600 required):
```yaml
endpoint: fra1.digitaloceanspaces.com   # any S3-compatible host; https always
bucket: hatchyard-backups
path: stacks/<stack id>                 # optional prefix
region: fra1
access_key_id: ...
secret_access_key: ...
```
The box keeps the target in one Kubernetes Secret (`hatchyard-backups/hatchyard-backup`). It is never stored in the console's database in plaintext, never printed, never sent to the gateway and never written to a log. The CLI checks it before saving: it writes, reads back and deletes one small object with a signed request, so a wrong key fails at setup and not at the first backup at 3 am.

For our Spaces account, the console makes one key per stack scoped to that stack's prefix when it orders the droplet (phase 2; today the owner makes the key by hand). Spaces keys can be limited to one bucket; per-prefix scoping needs a bucket policy, which Spaces supports.

## 4. The tool
**Ruling B3:** restic, pinned by digest (`docker.io/restic/restic:0.20.0@sha256:93999df8…`), run as short-lived pods on the box.
- Why: encryption on our side before anything leaves the box (AES-256 in counter mode with Poly1305 MACs, scrypt for the key), deduplication (an hourly snapshot of a 10 GB volume that changed by 5 MB stores 5 MB), S3 support, a documented and stable repository format, and a single static binary in a small image. Above all: **a customer can restore with stock restic and their key, without Hatchyard and without us.** That is the promise that makes "your data is safe" true even if we disappear.
- Kopia was the other candidate: also encrypted and deduplicated, a faster engine and usable as a Go library. We chose restic because its format is older, more widely restored from, and simpler to explain to a customer who wants to check our work. Kopia as a library would put a large dependency in every Hatchyard binary.
- Cost if wrong: switching tools means a new repository; old snapshots stay readable with restic until they expire.

Restic pods run as a non-root user (65532) with a read-only root, no service account token, all capabilities dropped and the RuntimeDefault seccomp profile. A pod that reads an app's volume runs as the app's own uid (the recipe's `run.user`), so it can read what the app wrote and nothing it could not; for an app that runs as root, so does its backup pod (shown on the Backups page). A NetworkPolicy lets backup pods reach only cluster DNS and the target's addresses on port 443, resolved when each run starts.

**Ruling B4:** the agent on the box drives backups, not a CronJob.
- Why: hook backups stream from `exec` in the app's pod into restic's stdin. That needs the Kubernetes API, which the agent already has and backup pods must not. One process also owns the schedule, the pre-upgrade snapshots and the status report, so they cannot race.
- Cost if wrong: if the agent is down, backups stop. The Backups page shows "Last good backup" in red after 3 missed hours, and the console's stack health turns amber.

## 5. Keys
**Ruling B5:** the repository key is made on the box, per stack, at `hatchyard backup setup`: 32 random bytes. It is printed **once** for the admin to store in their password manager, and sealed into the console's vault through a one-time handoff. The box keeps it in the backup Secret so scheduled backups run unattended.
- Why: an unattended backup needs the key on the box. "Never only on the same disk" is met by the two other copies. If the box dies, the admin's copy or the console's opens the repository on a new box.
- The handoff: the agent puts the key to the gateway once (`PUT /api/backups/key`, agent key only); the console takes it once (`POST /api/backups/key/take`, operator key), seals it with its master key bound to the stack id, and the gateway deletes its copy. A second take gets nothing.
- Cost if wrong: if the admin loses their copy and the console is gone too, the backups are unreadable. That is the price of nobody else being able to read them. The setup output and the Backups page say this in plain words.

The gateway's master key is inside the gateway item's snapshot, so it is protected by the repository key. A restore onto a new box brings the master key with it, which is what lets the restored gateway open its stored tokens.

## 6. Schedule, retention and automatic snapshots
**Ruling B6:** every item is backed up every hour. Kept: every hourly snapshot for 48 hours, one a day for 30 days, one a week for 12 weeks (`restic forget --keep-hourly 48 --keep-daily 30 --keep-weekly 12 --group-by host,tags`), pruned once a day. Each stack's minute past the hour comes from its install id, so a thousand stacks do not all write at :00.
- Why: an hour is the most a team loses; the daily and weekly copies catch "it broke last Tuesday and nobody noticed".
- Cost if wrong: more storage for large, fast-changing apps. Retention becomes a per-stack setting later; the minimum stays 7 daily.

Automatic snapshots, tagged `reason=pre-upgrade` or `reason=pre-remove`:
- Before an app is upgraded, and before it is removed. A failed snapshot **stops a purge** (the data would be gone) and **stops an upgrade** of an app whose recipe sets `upgrade.backup: true` (Postgres does). A plain remove goes ahead, because its volumes stay 7 days.
- Before a platform tool is upgraded or purged, the same rules.
- With no backup target set, the agent logs "Backups are not set up on this stack, so no copy was taken first" and goes on, so a stack without backups behaves as it does today.

Snapshots named by `pre-*` reasons are kept by the same policy; restic counts them as hourly snapshots like any other.

## 7. Storage on the box
**Ruling B7:** the StorageClass stays `local-path` with `reclaimPolicy: Delete` for now. We do not install a `Retain` class in phase 1.
- Why: with `Retain`, a deleted claim's directory stays on the droplet disk forever: local-path never cleans a released volume, and nothing in Hatchyard would either. A disk filling with orphaned volumes is a likelier outage than an accidental claim delete, which Hatchyard already guards: volumes are never pruned, a remove keeps them 7 days, a purge is a separate, confirmed action, and Kubernetes's own `pvc-protection` finalizer stops a claim in use from being deleted.
- Phase 2: a `hatchyard-local` class with `Retain`, and the existing retention sweeper (SweepRetained) extended to delete a released volume's directory once its delete-after day has passed and a snapshot of it exists. Then Retain is safe and becomes the default for new volumes.
- Cost if wrong: an operator who deletes a claim by hand with kubectl loses it at once. The hourly backup bounds the loss to an hour.

## 8. Restore
Three sizes, one engine:
1. **One file or one table.** `hatchyard backup list <item>` shows snapshots; `hatchyard backup restore <item> --snapshot <id> --to-file <path>` writes the dump (or a tar of the files) to the box for the admin to open. No app changes.
2. **One app.** `hatchyard backup restore <item> [--snapshot <id>] --yes`, or **Restore** on the console's Backups page (admins only). A hook item: restic `dump` streams into the recipe's restore command in the running app. A files item: the app is scaled to zero, a restore pod (as the app's uid) restores the snapshot over its volumes with `--delete`, and the app is scaled back up. Before overwriting anything, a fresh `reason=pre-restore` snapshot is taken, so a restore can be undone.
3. **The whole stack**, which is section 9.

**Ruling B8:** restore is admin-only, audited on both sides, and goes through the gateway's install queue as `{kind: backup, action: restore}`.
- Why: the queue already gives one request at a time, leases, progress, the agent's check-then-run and an audit row. The console audits who asked; the gateway audits which key queued it.
- Cost if wrong: a restore waits behind a running install. That is the right order.

## 9. Moving a stack (migration)
`hatchyard stack export` and `hatchyard stack import` are backup and restore with a manifest.

**Own server to own server** (or "my droplet died"):
1. On the new box: `hatchyard up` as usual, then `hatchyard backup setup --target <file> --key <the repository key>` (an existing repository is opened, not made).
2. `hatchyard stack import --from <old stack id>`: restores the gateway item first (database and master key; the gateway restarts on them), then the platform tools in order (registry, Gitea, Jenkins, ArgoCD), then every app record's namespace and volumes, then queues a deploy of every app. Each app's recipe digest is checked against the binary, as on any install.
3. DNS cutover: the console shows the new box's address. With a domain on our DNS, the console moves the records; with the customer's own, the page lists the records to change. Old and new run side by side until the person says the new one is right.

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

**Ruling B10:** a backup nobody restored is not a backup. Once a week the agent restores each item's latest snapshot into a scratch pod with `restic restore --verify`, and runs `restic check --read-data-subset 5%` on the repository. The Backups page shows "Last test restore" per item; a failure there is shown like a failed backup.
- Phase 2: hook items get a real restore into a scratch app (a throwaway Postgres in a `hatchyard-backup-check` namespace that loads the dump and answers a query), not only a byte check.
- Cost if wrong: weekly is a week of silent breakage at worst; the schedule tightens if we see it happen.

Not built yet (phases 2 and 3): `stack export`/`import`, shared-plan export, the per-stack Spaces key made by the console, the `Retain` class, a second target, the console revealing the sealed repository key to an admin, and Gitea restore beyond handing the dump to the admin (Gitea has no `restore` command; its documented restore is to unpack the dump and load its SQL, which phase 2 automates).

## 11. Security summary
- Data is encrypted on the box before it leaves, with a key the customer and the console hold. We cannot read customer backups in our own Spaces account.
- Target credentials live in one Kubernetes Secret on the box. Never in the console database, never printed, never logged; the CLI reads the file and does not echo it.
- Backup pods: pinned image, non-root unless the app is root, read-only root, no API token, egress only to DNS and the target.
- No shell on our side with anything a person typed: commands are argument lists from reviewed recipes, item ids are checked against a pattern, snapshot ids against `^[0-9a-f]{8,64}$`.
- Restore: admins only in the console, `--yes` on the CLI, audited in the console and the gateway, and preceded by a snapshot so it can be undone.

## 12. Open questions for the owner
- Spaces account: one bucket for all stacks with per-stack keys and prefixes, or one bucket per stack (simpler policies, bucket limits apply)?
- Price: pass storage through at cost, or include N GB per plan?
- Retention as a plan feature (longer on paid plans), or one policy for everyone?
