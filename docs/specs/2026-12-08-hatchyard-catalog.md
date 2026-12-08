# Hatchyard catalog: design

**Status:** design draft, 2026-12-08, written before the code. Nothing in this spec is built unless it says "exists". Anything marked **new** is proposed. Choices are rulings with what they cost if wrong.

This spec covers what goes **into** the marketplace: the fields every entry carries, where entries come from, how they are checked, signed and updated. It is the contract the browsing pages build on. The browsing pages themselves (front page, collections, cards, item pages, likes and installs, "hot this week", the update badge's look) belong to another session and are not designed here.

It builds on the engine spec ([2026-12-04-hatchyard-engine.md](2026-12-04-hatchyard-engine.md), sections 4.1 and 5, which first planned a signed index) and the templates spec ([2026-12-04-hatchyard-templates.md](2026-12-04-hatchyard-templates.md)). Where they differ, this spec wins.

## 1. What the catalog is

The marketplace is browse-first. It is for people who do not know yet what to build. They should find one-click bundles of proven open-source stacks: self-hosted Whisper; a website with Loki logs and email alerts; a battle-tested email service. We do not rebuild those projects. We package them so they install, update and back up the Hatchyard way.

There is no new manifest format. An entry is one of three things that exist today:

| Kind | File | Package | What it is |
|---|---|---|---|
| app | `recipe.yaml` | `internal/recipes` | one program, run by the engine |
| template | `template.yaml` | `internal/templates` | a proven stack: recipes, plus optional starter code built by the platform |
| tool | `bundles/<name>/hatchyard.yaml` | `internal/bundles` | a platform building block (Gitea, Jenkins, ArgoCD, ...) |

Each entry has one of three trust levels:

| Trust | Who checked it | Where it lives | Who sees it |
|---|---|---|---|
| **Verified** | us: review, and the verified rules (own image, non-root, smoke test) | shipped in the Hatchyard binary | everyone |
| **Community** | CI (validator, image scan, smoke install) and a maintainer's review | the signed public index (new) | everyone |
| **Private** | the importer's checks only | the team's own stack (new) | that team only |

Hatchyard never calls an AI model. When an import has gaps, the person's own AI fixes them through gateway tools (section 4). CI jobs never call a model either.

### Rulings

**C1. The contract is a computed view, not a new file.** A new package, `internal/catalog`, builds one `Entry` per item from the manifest, the index (for Community) or the team's drafts (for Private). The UX reads `Entry` and nothing else.
- Why: the console today reads `recipes.Recipe`, `templates.Template` and bundle manifests through the `marketItem` interface (`internal/console/market_item.go`, exists). One view keeps the three kinds and three trust levels from leaking into every page.
- Cost if wrong: one more layer. The `marketItem` interface becomes a thin wrapper over `Entry`.

**C2. Verified means shipped in the binary, and nothing else.** `listing.verified` is honoured only for items loaded with `LoadShipped` (exists: `Recipe.Verified`, `Template.Verified`). The signed index never carries Verified, even though the comment on `listing.Listing.Verified` says "later, the signed index"; that comment changes when the index lands.
- Why: the binary is signed with Sigstore at release (exists, `docs/releasing.md`). The badge then has exactly one root of trust.
- Cost if wrong: a fix to a Verified entry waits for a Hatchyard release. Open question 4.

**C3. Likes, install counts and trending are not catalog fields.** Ranking (owner, 2026-12-08) combines installs, counted once per workspace per entry after the app has kept running for 24 hours, and likes, one per account with a real workspace; "hot this week" weighs installs about three times likes. Both live in the console database and are owned by the browsing work. They live in the console database and are owned by the browsing work. The catalog never reads or signs them, and the index never carries them.
- Why: they change by the minute and are per console. Signing them would be meaningless; putting them in the index would leak usage.

## 2. The listing fields contract

`Entry` (new, `internal/catalog`) is what the UX may rely on. Every field below has a type, a source and whether it is always set.

Sources:
- **manifest**: written by the entry's author in `recipe.yaml`, `template.yaml` or `hatchyard.yaml`.
- **CI**: filled by the catalog CI (section 5). For Verified entries CI writes it into the manifest (as `listing.scan` is today). For Community entries it lives in the signed index entry, so a re-scan does not change the manifest's SHA-256.
- **computed**: derived by `internal/catalog` when the entry is loaded.

"Today" says whether the field exists now and where.

### 2.1 Identity and words

| Field | Type | Source | Required | Today |
|---|---|---|---|---|
| `kind` | `app` \| `template` \| `tool` | computed | always | exists as `marketItem.Kind()` (app, template; tools as `bundleItem`) |
| `name` | DNS label, unique within its kind and trust | manifest | always | exists in all three |
| `title` | string, at most 80 chars | manifest; tools computed (`platformTitle`) | always | exists for recipes and templates |
| `summary` | string, at most 300 chars | manifest | always | exists in all three |
| `headline` | plain outcome phrase, at most 60 chars, such as "Your own photo library" | manifest | required for Verified; optional otherwise (cards fall back to `title`) | **new** |
| `search_terms` | up to 3 names people may search for, each at most 40 chars, `^[A-Za-z0-9][A-Za-z0-9 .&+'-]*$`, such as `["Google Photos"]` | manifest | optional | **new**. Used by search only and **never shown** on any page, label, filter or shelf. Owner, 2026-12-08: no other company's brand names appear anywhere in the console, to avoid over-promising and legal exposure. Shown text (headline, summary, use_when, README) must not name other companies' products either. |
| `use_when` | one sentence, at most 160 chars | manifest | required for Verified and Community; optional for Private | exists for templates; **new** for recipes and bundles |
| `category` | one of the closed list in 2.6 | manifest; tools computed (`platform`) | always | exists as a free `^[a-z][a-z0-9-]*$` string; the closed list is **new** |
| `tags` | at most 8 of `^[a-z][a-z0-9-]{0,23}$` | manifest | optional | exists for templates; **new** for recipes and bundles |
| `homepage` | https URL | manifest | optional | exists for recipes |
| `license` | SPDX id; the listing's text wins when set | manifest | required for Verified and Community | exists (`license`, `listing.license`) |

**Other companies' names: the one exception (owner, 2026-12-09).** The no-brand rule above stands for listings, headlines, summaries, use_when, READMEs and anything else shown, and search_terms keep their rule (names allowed, never shown). The one place another company's name is shown is where a person connects their own account on that company's service: a **credential type** (`internal/console/credtypes`) may carry the name in its title, its field labels and its note on the form, such as "LinkedIn app keys". Pages that list a credential type by its title (an app's "asked at install" and "your credentials" lines) show that title as it is.

Enforced by `listing.CheckWords` (exists): `listing.Brands` is the list of names the credential types carry, and a headline, summary or use_when of a recipe or template that holds one as a whole word, in the case written there, is refused (rule `words` for recipes, `meta` for templates). Names that are also everyday words (the one-letter name of one network, "Threads", "Meta") are not matched, since that would refuse ordinary sentences; review catches those. A credential type that names a new company adds the name to `listing.Brands`; `TestBrandNamesOnlyInCredentialTypes` checks that the shipped types' titles carry names the list knows and that the same words are refused as an entry's text.

### 2.2 Listing (the existing `listing:` block)

All of these exist today in `internal/listing.Listing`, with the checks in `listing.Check` and `CheckFiles`.

| Field | Type | Source | Required |
|---|---|---|---|
| `listing.icon` | SVG file in the entry's folder, at most 64 KiB, passes `CheckSVG` | manifest | required for Verified and Community |
| `listing.icon_credit` | `{name, url}` | manifest | when the icon's licence asks for it |
| `listing.screenshots` | up to 4 PNG or WebP, at most 1 MiB and 4096 px a side | manifest | optional |
| `listing.publisher` | `{name, url}`; who maintains the entry, not the upstream project | manifest | always |
| `listing.source_url`, `listing.docs_url` | https URL | manifest | `source_url` required for Verified and Community |
| `listing.verified` | bool; the author's request only | manifest | optional; honoured only when shipped (C2) |
| `listing.scan` | `{scanner, date, digest, critical, high, medium, low}` | CI | absent means "not scanned yet"; the console says so |

### 2.3 Trust and origin (new)

| Field | Type | Source | Required |
|---|---|---|---|
| `trust` | `verified` \| `community` \| `private` | computed | always |
| `origin` | `shipped` \| `index` \| `team` | computed | always |
| `revoked` | `{date, reason, action: warn\|stop}` or absent | index (section 3.6) | absent unless revoked |

`trust` is computed like this: shipped and `listing.verified` and the verified rules pass gives `verified`. Shipped but not verified (Uptime Kuma, not yet run on a test stack) gives `community` with `origin: shipped`: we reviewed it, but it does not earn the badge. An index entry is always `community`. A team draft is always `private`. The UX shows `trust`, never `listing.verified` directly.

### 2.4 Version and checks

| Field | Type | Source | Required | Today |
|---|---|---|---|---|
| `version` | upstream version, such as `2.5.13` | manifest | always | exists for recipes and bundles; **new** for templates (the template's own version) |
| `revision` | int >= 1, counts entry changes at one `version` | manifest | always | exists for recipes and bundles; **new** for templates |
| `sha256` | SHA-256 of the entry's manifest bytes | computed | always | exists for recipes (`recipes.Digest`, recorded by the gateway as `RecipeSHA256`) |
| `images` | list of `{ref, digest}`, every image the entry runs | computed | always (empty for a pure build) | `Recipe.ImageName`/`ImageDigest` exist; the list over a template's components is **new** |
| `released` | date this `(version, revision)` was published | CI (index `published`); shipped: the Hatchyard release date | always | **new** |
| `added` | date the entry first appeared, unchanged by later versions | CI (index first `published`); shipped: the Hatchyard release that first carried it | always | **new** |
| `security_fix` | bool: true when this revision fixes a known vulnerability, i.e. the previous revision's scan had CRITICAL or HIGH findings this one does not | CI | always (false for a first revision) | **new** |
| `upstream.latest` | newest upstream release the bot saw | CI | optional | **new** |
| `upstream.checked` | date of that check | CI | with `upstream.latest` | **new** |
| `scan` | worst-of `listing.Scan` over `images`, plus starter base images for templates | CI; computed for templates | absent means not scanned | exists per recipe as `listing.scan`; worst-of is **new** |
| `smoke` | `{date, passed, k3s, seconds, peak_memory}` | CI | Verified and Community; absent for Private | **new** |
| `upgrade_notes` | plain words on what to do before upgrading to this revision, at most 300 chars | manifest (`upgrade.notes`) | optional | **new** |
| `withdrawn` | list of `{version, revision, date, reason, action}`: older revisions of this entry that must not run any more (2.8) | `withdrawn.yaml` next to the manifest (shipped); the entry's `withdrawn` in `index.json` (index) | absent unless a revision was withdrawn; apps and tools only | **new** |

### 2.5 What it installs and needs

| Field | Type | Source | Required | Today |
|---|---|---|---|---|
| `components` | parts it creates, item first for an app | computed | always | exists (`marketItem.Components()`) |
| `needs_platform` | bundle names | manifest (templates) | templates only | exists |
| `credentials` | credential types it asks for, with required or optional | computed from `needs` / `credentials` | always (may be empty) | exists in the manifests; the list is computed in the console today |
| `ai_tools` | `{groups: [name], count, read, write, from_app_api: bool}` | computed: a recipe's `tools.openapi`, a template's `ai.tools`, a bundle's tools | always (may be empty) | exists as `marketItem.Tools()` and `itemTools`; the struct is **new** |
| `resources` | `{size, cpu, memory, storage}`; `size` uses the order form's size names, the smallest that fits, summed over components; templates add their built components | computed from `sizes` | always | **new** (sizes exist) |
| `facts` | `runs_as_root`, `builds_from_source`, `keeps_data` (has volumes), `public_web` (has a public port) | computed | always | partly exists (`RunsAsRoot`); the set is **new** |

GPU needs are not a field. Hatchyard stacks have no GPU nodes. A Whisper entry runs on CPU and its `resources` say so (open question 11).

### 2.6 Categories (new closed list)

`ai`, `analytics`, `automation`, `backup`, `chat`, `cms`, `crm`, `database`, `dev-tools`, `documents`, `email`, `files`, `finance`, `media`, `monitoring`, `notes`, `photos`, `project-management`, `search`, `security`, `web-app`, `website`, and `platform` (tools only). A category outside the list is a validator violation. Adding one is a one-line change reviewed like any other. Tags are free within their pattern.

### 2.7 What "update available" compares

An installed app is matched to catalog entries by `(kind, name, origin)`. The gateway already records `RecipeVersion`, `RecipeRevision` and `RecipeSHA256` per app (exists, `internal/gateway/apps.go`).

1. Take the newest entry with the same `(kind, name, origin)` that is not revoked. Newest means: higher `version`, compared as up to three dotted numbers (the parser `CheckCatalog` already uses for `requires`); for equal versions, higher `revision`. A version that does not parse falls back to the index's `published` order.
2. **Update available** when that entry is newer than the installed `(version, revision)`.
3. The kind of update is computed: `revision` (same upstream, recipe fix), `patch`, `minor` or `major`. A major update, or one with `upgrade_notes`, is shown as "read before you upgrade".
4. The same `(version, revision)` with a different `sha256` is never an update. It means tampering or a broken index. The console shows a warning and offers nothing.
5. A revoked installed revision shows its `revoked.reason`, even when no newer entry exists.
6. A withdrawn installed revision (2.8) shows its `reason` and `action` as a warning, with the update to take. Withdrawing never touches rule 4: the marks are outside every digest.

`Entry` gives the UX `update: {to_version, to_revision, kind, security, notes, scan, withdrawn}` (`security` is the newer entry's `security_fix`; `withdrawn` is the installed revision's mark, when it has one) per installed app. It never decides to upgrade. Upgrading uses the existing path: queue `upgrade`, take a pre-upgrade snapshot (exists, backups spec; refused on failure when `upgrade.backup: true`), then blue/green, or recreate for apps with a volume (exists, Ruling E3).

Moving an app to a newer revision goes through `POST /api/apps/{id}/upgrade` (`client.UpgradeApp`, `hatchyard app upgrade <name> [--to <version>]`). The body is `{to, sha256, requested_by}`: the version and digest the caller expects (the entry's `version` and `sha256`), never recipe bytes. The gateway upgrades only to the revision built into it, and refuses when that revision is not strictly newer than the record by the order above (`recipes.CompareRevision`), when `to` or `sha256` name anything else, and when the version and revision match with another digest (tampering). It records the target as the app's `upgrade_to` and queues an `upgrade` request that carries the target's digest. The record's `recipe_version`, `recipe_revision` and `recipe_sha256` change only when the agent reports the upgraded app running (or waiting for its setup) with the target's digest; a failure, or a request that ends without that report, clears `upgrade_to` and leaves the record on the old revision. Each step is in the audit log (`apps.upgrade`, `apps.upgrade.done`, `apps.upgrade.failed`).

For a template install, updates are shown per recipe component. The template's own `version` only changes what new installs get: the team owns its repository after install (templates Ruling T5).

### 2.8 Withdrawn revisions

A shipped revision that must not run any more, such as one whose upstream release turned out to be compromised, is **withdrawn**. Revoking (3.6) takes an index entry off the marketplace; withdrawing marks one older revision of an app or tool as bad and points the people running it at the revision that fixes it.

A maintainer ships the fixed revision first, then lists the bad one in `withdrawn.yaml` next to the manifest (`recipes/<name>/withdrawn.yaml`, `bundles/<name>/withdrawn.yaml`):

```yaml
withdrawn:
  - version: 2.5.12
    revision: 1
    date: 2026-12-08
    reason: The upstream release was compromised.
    action: Upgrade now, then rotate the keys this app could read.
```

- Every field is required. `reason` and `action` are plain words, at most 300 characters each, without `<` or `>`. At most 50 marks; unknown fields are refused.
- A mark must name a revision **older** than the manifest's own `version` and `revision` (the order of 2.7). So nothing new is installed from a withdrawn revision, and anyone on one always has an update to take. When no fixed upstream version exists yet, ship a new revision that stops the harm first (pin the last good image, say), then withdraw.
- **Why a separate file.** An app records the `sha256` of its revision, and for an app that is `recipes.Digest`, which covers its `recipe.yaml` *and those of every recipe it requires*. A mark written into a manifest would change that digest with no new revision. Installs of it would then look tampered with (2.7 rule 4), and a mark on a dependency such as `postgres` would do the same to every recipe that requires it. `withdrawn.yaml` is in no digest, so adding a mark changes no recorded install.
- **Dependencies.** An app's record names only its own recipe's revision, so a mark on a dependency's revision reaches nobody by itself. Withdraw each revision of the recipes that shipped it too.
- **Trust.** For shipped entries the file ships in the Hatchyard binary like the manifests, so the signed release covers it, and it reaches people with the next Hatchyard release. In the Community index the entry carries the same `withdrawn` list inside `index.json`, which the signature covers (3.3); a console never takes marks from anywhere else.

Where it shows:
- `catalog.Entry.withdrawn` lists the marks; `Entry.Update` (the update feed) sets `update.withdrawn` when the installed revision has one.
- The gateway's app records (`GET /api/apps`, `GET /api/apps/{id}`) carry `withdrawn: {version, revision, date, reason, action, upgrade_to: {version, revision, sha256}}` for an app on a withdrawn revision. It is worked out on each answer from the recipes built into the gateway and never stored. `upgrade_to` is what `POST /api/apps/{id}/upgrade` takes.
- `hatchyard app list` prints a warning under the table for each such app, with the reason, what to do and the upgrade command; `hatchyard app upgrade` repeats what to do, since the upgrade alone may not be enough (keys the bad revision could read stay leaked).
- `hatchyard upgrade` (the gateway) warns about each installed tool on a withdrawn revision, and `hatchyard upgrade <tool>` says what to do once it has moved off one.

## 3. The Community index

### 3.1 The repository

A public repository, `hatch-work/catalog` (new; the engine spec called it `hatch-work/recipes`, open question 1):

```
recipes/<name>/recipe.yaml, README.md, ASSETS.md, icon.svg, screenshots
templates/<name>/template.yaml, README.md, ASSETS.md, icon.svg, starter/...
types/<type>.yaml            # credential types
wave/decisions.yaml          # catalog wave: accepted and rejected projects (section 6)
CODEOWNERS                   # each entry's maintainers
```

The published index is built by CI on merge, never by hand, and is served as plain static files:

```
v1/index.json                # every entry
v1/index.json.sigstore.json  # Sigstore bundle: signed by the catalog repository's publish workflow
v1/blobs/sha256/<hex>        # content-addressed: one archive per entry revision, one icon per entry
```

Static files mean anyone can host a copy on any https server or a folder. Nothing in the format needs a service of ours.

### 3.2 `index.json`

```json
{
  "format": 1,
  "serial": 1042,
  "issued": "2026-12-08T10:00:00Z",
  "expires": "2026-12-22T10:00:00Z",
  "entries": [
    {
      "kind": "app",
      "name": "whisper-asr",
      "version": "1.4.1",
      "revision": 2,
      "published": "2026-12-08",
      "sha256": "<manifest sha256>",
      "archive": { "sha256": "<hex>", "size": 412345 },
      "icon": { "sha256": "<hex>", "size": 2048 },
      "card": { "title": "Whisper speech to text", "summary": "...", "use_when": "...", "category": "ai", "tags": ["speech", "transcription"] },
      "images": [ { "ref": "ghcr.io/example/whisper-asr:1.4.1", "digest": "sha256:<64 hex>" } ],
      "checks": {
        "validator": "v0.9.0",
        "scan": { "scanner": "trivy", "date": "2026-12-08", "digest": "sha256:<64 hex>", "critical": 0, "high": 1, "medium": 4, "low": 9 },
        "smoke": { "date": "2026-12-08", "passed": true, "k3s": "v1.31.4+k3s1", "seconds": 84, "peak_memory": "612Mi" }
      },
      "upstream": { "latest": "1.5.0", "checked": "2026-12-08" },
      "withdrawn": [ { "version": "1.4.0", "revision": 1, "date": "2026-12-08", "reason": "The upstream release was compromised.", "action": "Upgrade now, then rotate the keys this app could read." } ],
      "maintainers": ["example-maintainer"]
    }
  ],
  "revoked": [
    { "kind": "app", "name": "example-app", "sha256": "<manifest sha256>", "date": "2026-12-07", "reason": "The image sends data to an unknown server.", "action": "stop" }
  ]
}
```

- `serial` goes up by one on every publish. A console never accepts a lower serial than it has seen (rollback).
- `expires` is 14 days after `issued`. Nightly rescans republish, so a live index never comes near it (freeze).
- `card` repeats the manifest's words so the front page works from `index.json` and icons alone. When the console fetches the archive it checks that `card` matches the manifest, and drops the entry if not.
- Every published `(version, revision)` stays listed, up to 10 per entry, so an installed app can be reinstalled or restored exactly (engine spec 5.3). Older archives stay at their address for a year.
- An archive is a gzipped tar of the entry's folder: the manifest, README, ASSETS, listing files and starter. Only folders and regular files; no links, no absolute paths, no `..`.

### 3.3 Signing

**C4. Keyless Sigstore signing from the catalog repository's GitHub Actions publish workflow, the same way release `SHA256SUMS` are signed today.** There are no keys for anyone to hold, store or rotate. (Owner, 2026-12-08: no master keys, no key-management service.)
- How it works: when `publish` runs, GitHub Actions proves to Sigstore which workflow is running (`hatch-work/catalog`, `.github/workflows/publish.yml`, on `main`). Sigstore issues a certificate for that identity that lasts ten minutes. The workflow signs `index.json` with it and records the signature in Sigstore's public transparency log. The result is one file, `index.json.sigstore.json`, a Sigstore bundle.
- What the console checks: the bundle is valid, the certificate's identity is exactly that workflow on `main` of `hatch-work/catalog`, and the transparency log entry is included. That identity is pinned in the Hatchyard binary (new). Nothing else can produce a valid signature: not a copy of the files, not a fork, not a different workflow.
- Why this is enough: the only way to publish a signed index is to merge to `main` of the catalog repository, which needs review (section 5) and is protected like this repository. Compared with plain keys, nothing secret exists that could leak. And every signature is in a public log, so a bad publish cannot be hidden.
- Offline and air-gapped: a Sigstore bundle carries its certificate, signature and log inclusion proof, so it verifies with no network access against the Sigstore trusted root. That root is embedded in the binary and refreshed with each Hatchyard release (new). The library is `sigstore-go`, a new dependency.
- How n8n compares: n8n's template gallery is served from n8n's own API over HTTPS, with no signature; trust is "the server and HTTPS". We sign because a Hatchyard install runs the catalog's images on the customer's own server, and because the index is mirrored to folders and other hosts, where HTTPS to us no longer covers it.
- Cost if wrong: verification depends on Sigstore's public trusted root, which changes rarely and comes with a Hatchyard release. If Sigstore were ever unusable, the fallback is plain ed25519 keys held by the owner, with no format change except the signature file.

`serial` and `expires` (3.2) still guard against rollback and freezing.

### 3.4 How the console fetches and verifies

New, in `internal/catalog`:

1. Fetch `index.json` (at most 8 MiB) and `index.json.sigstore.json` (at most 64 KiB).
2. Verify the bundle against the embedded Sigstore trusted root and the pinned workflow identity (3.3), and that it signs exactly these bytes. Check `serial` (never lower than the last seen) and `expires`.
3. Only then parse `index.json`, with caps: at most 5000 entries, every string within the manifest's own caps.
4. Fetch icons for the cards (each at most 64 KiB, checked by SHA-256 and `CheckSVG`).
5. Fetch an archive only when someone opens the item page or installs. Check size, SHA-256 and the tar rules; run the same validator CI ran (`recipes.Parse`, `templates.Parse`, `listing.Check`, `CheckFiles`); check `card`.
6. Keep the last good copy. If a fetch fails or does not verify, nothing changes and the console says when the catalog last updated. After 48 hours without a fresh index it says so to admins.

Every hour, with `If-None-Match`, a 30 second timeout, and the public-address-only dialer (exists, `templates.GitClient` / `publicTransport`). The last seen serials are a new console table. Archives are cached by SHA-256 in the console's data folder, at most 2 GiB, oldest first out.

The stack checks again. Installing a Community entry sends the archive, `index.json` and its bundle to the stack. The agent verifies them against the identity and trusted root in its own binary before the engine runs (engine Ruling E6, new code). A compromised console therefore cannot install an unsigned entry.

**Sources.** The console reads a list of sources (new setting, default our https URL, open question 2). A source is an https base URL or a local folder.

**Offline and air-gapped.** `hatchyard catalog mirror --out <folder>` (new) downloads the index, its bundle, icons and every archive into a folder. Copy it across, then point the console at the folder. Verification is exactly the same. One difference: a folder source an admin imported is accepted past `expires`, with a visible "this catalog copy is N days old". A lower serial is still refused.

### 3.5 Size limits

| Thing | Limit |
|---|---|
| The Sigstore bundle | 64 KiB |
| `index.json` | 8 MiB, 5000 entries, 10 revisions per entry |
| An archive | 8 MiB compressed, 16 MiB unpacked, 2000 files |
| A template's starter (new rule) | 8 MiB, 1000 files |
| An icon / a screenshot | 64 KiB / 1 MiB (exists) |
| Archive cache on a console | 2 GiB |

### 3.6 Revoking an entry

A maintainer adds a line to `revoked` (by `sha256`, so one revision or all of them) with a date, a reason in plain words and an action, and CI publishes a new serial:
- `warn`: the entry leaves the marketplace. Installed apps show the reason and "remove or replace this app".
- `stop`: the same, and the agent refuses any new install or upgrade to it. Running apps are not stopped by us; the admin is told at once and offered Remove.

A revocation reaches every online console within the hour. A console that cannot fetch warns after 48 hours, and an online index expires after 14 days, so blocking the fetch cannot hide a revocation for long.

## 4. Import from a GitHub link

A person pastes a GitHub URL in the console, or their AI calls the import tool. Either way, the same code runs on the team's stack, in the gateway, and the draft stays there.

**C5. Private drafts live in a Gitea repository on the team's own stack: `<team-org>/catalog` (`yard/catalog` on an own stack).** New.
- Why: the draft never leaves the team's server. Every fix is a commit with history. The AI fixes gaps with tools it already has (`gitea.repo_change_files`, exists). The console lists drafts through the gateway, so it stores only names and SHA-256s.
- Cost if wrong: the console cannot show a team's drafts while its stack is down.

### 4.1 Steps

1. **Read the link.** Only `https://github.com/<owner>/<repo>`, optionally with `/tree/<ref>/<path>`. Refused: any other host (open question 9), `http`, a login in the URL, a port, a query or fragment.
2. **Pin it.** Resolve `ref` (default: the default branch) to a 40-hex commit. Everything after uses the commit.
3. **Fetch it.** A depth-1 clone of that commit with `GitClient` (exists: go-git, public addresses only, checked at connect time). No LFS, no submodules, symlinks as plain files. Caps: 50 MiB on the wire, 5000 files, 60 seconds.
4. **Find what runs it.** In `path` (default the root), the first of `compose.yaml`, `compose.yml`, `docker-compose.yaml`, `docker-compose.yml`. Overrides, `extends` and `include` are not followed; each is a gap.
5. **Draft it.**
   - Compose found: `templates.Import` (exists) with the shipped catalog and the registry resolver, so images are pinned by digest. One service with an image gives a recipe; more than one, or any `build:`, gives a template plus a recipe per image not in the catalog. The compose rules in templates spec section 6 apply unchanged.
   - No compose, but a `Dockerfile`: a recipe whose `source.build` is this repository at the pinned commit (the build path exists, `docs/builds.md`). `EXPOSE` gives the port, `VOLUME` the volumes, a numeric `USER` the user. Anything else is a gap. Every `FROM` must pin by digest, or it is a gap.
   - Neither: refused.
6. **Check it.** `recipes.Parse` and `CheckCatalog`, `templates.Parse` and `CheckCatalog`, `listing.Check` and `CheckFiles`. Every violation and every importer note becomes a gap.
7. **Save it.** Commit to `<team-org>/catalog` under `drafts/<name>/`, with `import.json`: source URL, commit, date, the Hatchyard version and the gap list.
8. **Report.** Plain words to the person, structured data to the AI (4.3).

A draft with no blocking gaps can be installed as Private. Until then the console shows the gaps and the install button says why it is off.

### 4.2 Limits and what is refused

Refused outright, with the reason and what to do:

| Refused | The message says |
|---|---|
| Not a github.com https link | "Hatchyard imports public GitHub repositories. Paste a link like https://github.com/owner/repo." |
| A private or missing repository | "This repository is private or does not exist. Hatchyard can import public repositories only." |
| Over the size caps | "This repository is larger than 50 MiB. Point the link at the folder with the docker-compose file." |
| No compose file and no Dockerfile | "No docker-compose file or Dockerfile at <path>. Hatchyard imports projects that run in containers." |
| A compose file over 256 KiB, or that does not parse | the parser's line and message |
| More than 8 services | "This stack has N services; a template holds at most 8." (`MaxComponents`, exists) |
| A name taken by a Verified or Community entry | the draft is named `<name>-local` instead, as the importer already does for recipes |

Rate limits: 20 imports per team per hour, 100 drafts per team.

Not refused, but gaps (never converted, as today): `privileged`, `cap_add`, host networking, devices, the Docker socket, bind mounts, `env_file`, compose `secrets`, port ranges.

### 4.3 How gaps are reported

Each gap has:

| Field | Meaning |
|---|---|
| `id` | the validator's stable rule id, or the importer's (new ids, `import-*`) |
| `blocks` | true when it stops a Private install (a `TODO-` marker, a violation); false for advice (no icon, no health check, runs as root) |
| `file`, `line` | where, in the draft |
| `message` | what is wrong, in plain words |
| `fix` | what to do, in plain words |
| `tools` | the gateway tools that can make the fix, such as `gitea.repo_change_files` then `catalog.check` |

Gap text is written by Hatchyard from rules. It never copies text from the repository (README, comments), so a repository cannot put instructions in front of the person's AI. A value that looks secret is never quoted; the gap says where it was and that it was left out.

Example, as the console shows it:

> 2 things block this install. The image `example/app:latest` could not be pinned to a digest: set `source.image` to a tag with a digest. `command` had a value removed (`TODO-value-removed`, line 14): put the setting in `config` instead.
> 3 suggestions. Add an icon. Add a health check. The image runs as root.

### 4.4 The MCP tools (new)

A new built-in gateway bundle, `catalog`, granted like any other (the way `templates.find` is, exists):

**`catalog.import`** (scope `catalog:write`)

Input:
```json
{ "url": "https://github.com/example/app", "path": "deploy", "ref": "v1.2.0", "name": "app" }
```
Only `url` is required.

Output:
```json
{
  "draft": { "kind": "template", "name": "app", "repo": "yard/catalog", "folder": "drafts/app", "commit": "<40 hex>" },
  "source": { "url": "https://github.com/example/app", "commit": "<40 hex>" },
  "files": ["drafts/app/template.yaml", "drafts/app/recipes/app-worker/recipe.yaml", "drafts/app/import.json"],
  "gaps": [ { "id": "import-pin-digest", "blocks": true, "file": "drafts/app/recipes/app-worker/recipe.yaml", "line": 9, "message": "...", "fix": "...", "tools": ["gitea.repo_change_files", "catalog.check"] } ],
  "installable": false,
  "next": "Fix the 2 blocking gaps, then call catalog.check."
}
```

**`catalog.check`** (scope `catalog:read`): input `{name}`, output the same `gaps` and `installable` for the draft as it is now in the repository. The AI calls it after each fix.

**`catalog.drafts`** (scope `catalog:read`): the team's drafts with name, kind, source, `installable` and gap counts.

The console's paste box calls `catalog.import` through a client key made for that call alone and revoked after it, as template installs already do with their keys.

### 4.5 Running a Private entry

New engine rules for `origin: team`:
- The agent accepts the recipe or template only from the stack's own `catalog` repository, at the commit the gateway recorded, with the SHA-256 checked. It never runs a draft with a blocking gap.
- **Egress denied by default.** The app's NetworkPolicy allows DNS and its own namespace only. An admin can open egress to the internet (the same blocked ranges as today) per app, with a warning, and the choice is audited. Hostname allowlists need an egress proxy and are not in this design (open question 8).
- **A scan is required.** Before the first install and every upgrade, the agent scans each image by digest with trivy, the same pod shape as build scans (exists). The install's `scans.block_on` decides (exists, `docs/policy.md`).
- Never Verified, never in the index. "Share with everyone" exports the folder; the person opens a pull request to the catalog repository themselves, where the full pipeline runs.

## 5. The trust pipeline

The same jobs run in this repository (for Verified, shipped entries) and in the catalog repository (for Community). Each one blocks the merge when it fails.

| Job | Runs | Blocks on |
|---|---|---|
| `validate` | every PR | any validator violation (`recipe check`, `template check`, `CheckCatalog`, listing checks); a category outside the list; a missing `use_when`, licence, icon or `source_url`; a reserved publisher name off the shipped catalog (exists for templates, extended to recipes); a name too close to another (section 7) without a maintainer's sign-off |
| `secrets` | every PR | gitleaks over the diff (the rules the Jenkins bundle uses) and the validator's own secret-shape checks |
| `pin` | every PR | an image without a digest, or a digest the registry does not serve; a starter `FROM` not pinned. Warns, for the reviewer, when the image's owner is not the `source_url` owner |
| `scan` | every PR | trivy (pinned by digest) on every image and starter base image: any CRITICAL vulnerability, or any secret in an image. HIGH is reported on the PR. CI writes the result to `listing.scan` (Verified) or the index (Community) |
| `smoke` | every PR | a throwaway k3s in the CI runner: install at `small` with fake credentials, wait for health within `health.start`, run `bootstrap` if any, upgrade from the last published revision, back up and restore once, remove. Any step failing. Records `smoke` with peak memory |
| `review` | every PR | no approval from a maintainer in CODEOWNERS (a new entry needs one of us). The PR template carries the checklist in section 6 |
| `publish` | merge to main (catalog repo) | builds archives and `index.json` with the next serial, signs it, uploads, then fetches the published copy and verifies it with the console's own code. A failed self-check does not publish |
| `rescan` | nightly | rescans every published digest with a fresh trivy database and republishes (new serial, new `checks.scan`). A new CRITICAL opens an issue for the maintainers, who decide on revoking |
| `resmoke` | weekly | reruns `smoke` on every entry's newest revision; a failure opens an issue |

**CVE policy (owner, 2026-12-08).** Many good projects ship fast and leave known CVEs unfixed; a hard block would hide a large share of them. So:
1. **Patch automatically first (new job `patch`, between `scan` and `smoke`).** Most CRITICAL and HIGH findings are in the image's operating-system packages, not the app. Copacetic (`copa`, an open-source CNCF project, no AI) takes trivy's report and adds a patched layer with the fixed packages. CI pushes the result to our registry as a new image, pinned by digest and recorded as `patched_from` the upstream digest, and `scan` runs again on it. Entries built from source are rebuilt on a fresh pinned base instead.
2. **Accept what is left for 30 days.** A maintainer may accept a remaining CRITICAL with a written reason. The acceptance expires after 30 days, and the item page shows it.
3. **Later, a maintainer-side fix bot (open question 15).** For CVEs in the app's own dependencies, which `copa` cannot patch, a bot in the catalog repository's CI could open a PR that bumps the dependency and rebuilds. It may use an AI model as a maintainer tool, separate from Hatchyard: Hatchyard itself and every install still never call a model. Every such PR goes through the same jobs and a human review.

## 6. The update bot and the catalog wave

### 6.1 The update bot

A scheduled job, also a CLI anyone can run in their own CI: `hatchyard catalog bump` (new). It reads a new optional manifest block:

```yaml
update:
  watch: github-releases      # or registry-tags
  repo: example/app           # for github-releases
  tag: '^v?(\d+\.\d+\.\d+)$'  # the version is the first group
  image_tag: '{version}'      # how a version maps to an image tag
```

For each entry, daily:
1. Find the newest upstream version that matches `tag`, skipping pre-releases.
2. Wait until the release is 7 days old, by the date upstream gives it (GitHub's `published_at`, or the image's build date for registry tags): a cooling-off period against releases whose publishing was hijacked, which are usually caught and pulled within hours to days (open question 7). A newer release still cooling off never hides an older one past it: the bot proposes the newest release past the cooling-off. When the entry's pinned image has CRITICAL or HIGH findings in its last scan (the `security_fix` test of 2.4), the wait is 2 days; it is never zero. The pull request says how old the release is. A maintainer can bump earlier by hand.
3. Resolve the new image tag to a digest with the registry resolver (exists, `templates.Registry`).
4. Open one pull request per entry (never two at once): new `version`, new digest, `revision: 1`, the upstream release link in the description. The PR also sets `upstream.latest`.
5. **Same tag, new digest** (upstream rebuilt the image): a PR with `revision` + 1 and the label "same version, new image". It always needs a human; it is also what an image swap looks like.
6. Templates: the bot bumps starter `FROM` digests, and the template's `revision` when a component recipe's new version leaves its `version` range.

Every PR runs the full pipeline. A human merges; nothing auto-merges in v1 (open question 6). On merge, `publish` puts the new revision in the index, consoles see it within the hour, and installed apps show "update available" (2.7). For Verified entries the PR is in this repository and reaches people with the next Hatchyard release.

### 6.2 The catalog wave

A weekly CI job, `wave` (new), drafts entries for well-known self-hosted projects.

Sourcing:
1. Read the awesome-selfhosted data (projects, licences, categories). It is CC BY-SA, so names and links are used with credit (open question 12).
2. Keep projects that are not archived, have an OSI-approved licence, and publish an official image or a compose file in their own repository.
3. Rank by activity: releases in the last 12 months, commits in the last 90 days, contributors in the last 12 months; stars only break ties.
4. Skip projects already in the catalog or in `wave/decisions.yaml` (accepted or rejected, with the reason).
5. For the top 20, run the importer headless (the same code as `catalog.import`) and open one draft PR each, with the gaps in the description.

No model is called. A person fills the gaps (with their own AI if they like, outside CI) and reviews the draft before it can become Verified or Community.

Review checklist, in the PR template:
- [ ] The image comes from the project's official publisher, and the digest is the release's.
- [ ] The name is the project's own name, not a near copy of another entry.
- [ ] It runs as non-root, or the reason it cannot is in the README (and it is then not Verified).
- [ ] It asks only for the credentials it needs.
- [ ] The health check fails when the program is broken; `health.start` covers a cold first start.
- [ ] Sizes match the smoke run's peak memory.
- [ ] Stateful apps set `upgrade.backup: true` and a backup hook where a file copy is not consistent.
- [ ] The licence is right, and the icon's licence allows us to show it (`ASSETS.md`).
- [ ] `use_when`, `category` and `tags` help someone who does not know the project.
- [ ] Telemetry is off by default, or the README says how to turn it off.
- [ ] The README says what to do after install (first admin, for example).
- [ ] `update:` is filled in, so the bot can watch it.
- [ ] Every tool sits in a scope group, has a live call, and the README has a Tools section (section 8).
- [ ] For Verified only: we ran it ourselves, and we will maintain it.

## 7. Security

Every entry, Private included, is untrusted input that runs on someone's server. The engine's model holds (engine spec section 6): baseline pod security, no raw Kubernetes objects, a quota, images by digest, credentials by type only.

| Threat | Mitigation |
|---|---|
| **Malicious compose**: privileged, host paths, the Docker socket, host network, devices, extra capabilities | The importer never converts them (exists) and the formats have no field for them; the engine enforces baseline and drops all capabilities (exists). Each becomes a gap the person sees. |
| **Compose or repository bombs**: YAML alias expansion, huge files, deep trees, path tricks | Caps before parsing (256 KiB compose, 50 MiB clone, 5000 files); symlinks as plain files; archives refuse links, absolute paths and `..`; 60 second timeout. |
| **Import used to reach internal addresses** | github.com only; every dial goes through the public-address check (exists in `GitClient` and the registry client); no redirects off the host. |
| **Image swap**: a tag moved, a registry compromised | Every image pinned by digest (exists); the agent refuses tags without a digest (exists); the bot flags "same version, new image" for a human; the nightly rescan reads the digest, not the tag. |
| **Malicious upstream release** | 7-day cooling-off (2 days for a security fix, never zero); scan and smoke on every bump; human merge; a shipped revision that got through is withdrawn (2.8), an index entry revoked with `stop`. Private apps have egress denied by default. |
| **Malicious starter code** in a template | It runs only inside a kaniko build (exists), is scanned before deploy (exists), and Community starters are read by a reviewer. |
| **Typosquats**: `postgress`, `uptime-kuma2`, a publisher named like us | CI compares each new name with every entry and wave project (edit distance 2 or less, and the same name with digits or dashes added) and blocks without a maintainer's sign-off; reserved publisher names (exists for templates, extended to recipes); a Private draft that takes a catalog name is renamed `-local`; Private entries always show the Private badge and the team. |
| **Index tampering**: a hostile mirror, a man in the middle, an old index replayed, updates withheld | a Sigstore signature over the exact bytes, from the one publish workflow whose identity is pinned in the binary; SHA-256 per archive and icon; `serial` never goes down; `expires` after 14 days; the stack verifies again before installing. |
| **Publish workflow abuse**: someone runs the publish workflow on unreviewed content | Only a merge to protected `main` runs it; the pinned identity names that branch; every signature is in Sigstore's public log; `publish` re-verifies what it published. |
| **Secret leaks** in manifests | The validator's secret-shape checks (exist) and gitleaks in CI. |
| **Secret leaks** through import | The importer never copies a value that looks secret (templates Ruling T7, exists); `env_file` and `.env` files are not read; gap messages never quote secret-looking values. |
| **Secret leaks** in images | trivy's secret scan blocks in CI and on Private installs. |
| **Secret leaks** through the index | The index is public and holds only what CI made from public files: no team, install or usage data (C3). Private drafts never leave the stack. |
| **Hostile listing files**: an SVG with scripts | `CheckSVG`, size caps and the asset CSP with `sandbox` (exist). |
| **Prompt injection** through an imported repository | Gap text is ours, from rules; repository text is never echoed to the AI. Tools the AI uses still need their own grants. |
| **Import abuse** | Per-team rate limits, caps and timeouts; the work runs on the team's own stack. |

Residual risk, named: a reviewed image can still turn bad between scans and do what any baseline container can. Revocation, the nightly rescan and Private egress rules limit how long and how far.

## 8. Tools an entry exposes

An entry can give a person's own AI tools through the gateway. They come from three places, and the same rules hold for all three:

- `tools.yaml` next to a bundle's manifest (`tools.custom`): written by hand, either an HTTP call (`upstream.kind: http`) or one of the gateway's executors (`argocd`, `jenkins`). Exists.
- The `openapi` include list in a bundle's `hatchyard.yaml`: one tool per listed `operationId` of the upstream's own OpenAPI document. Exists (Gitea).
- A recipe's `tools.openapi`: the same, for an app. Exists in the format; no shipped recipe uses it yet.

The gateway names each tool `<bundle>.<snake_case>` (`repoCreatePullRequest` becomes `gitea.repo_create_pull_request`).

### 8.1 The scope rule

**Start from the jobs a person asks an AI to do, not from the API surface.** "Open a pull request with this fix", "why did last night's build fail", "roll back the deploy from an hour ago". Each job needs a few operations; those are the tools. An operation nobody would ask an AI to do is not a tool just because the API has it.

**Every tool sits in a scope group**, and a key is granted groups, never single tools:

| Group | What it holds |
|---|---|
| `read` | operations that change nothing |
| one named write group per kind of work | `gitea` `write`, `argocd` `deploy`, `jenkins` `build`: the changes that job needs |
| `admin` | deleting things, making accounts or organisations, anything that reaches past one project |

`admin` is always apart from the write group, so a person can let an AI change things without letting it delete them.

**There is no blanket "advanced", "all" or raw passthrough group**, and no tool that sends a path or method the AI chooses. Breadth comes from adding operations to the `openapi` include list (or to `tools.yaml`), each placed in its group and tested like the others (8.4). A tool outside every group is refused by the coverage check.

### 8.2 What is never exposed

Whatever group it would sit in, nothing that is equal to **running code on the cluster** or **reading secrets**:

- running code: script consoles, job or pipeline definitions the server runs, plugin or extension installs, server-side Git hooks, "run a command" actions, exec into a pod;
- reading secrets: credential stores, access tokens (making or listing them), secret variables, deploy and SSH keys, ArgoCD repository and cluster credentials, Kubernetes Secrets;
- changing the access the stack itself relies on: ArgoCD projects and roles, the tokens and team rights of the accounts Hatchyard set up.

If a job someone asks for needs one of these, the answer is a narrower tool or a person doing it in the console, never the raw feature.

### 8.3 Jenkins: why it has six tools

Jenkins is Hatchyard's pipeline engine. It holds the Gitea credential that can write every repository in `yard` and the token that deploys through ArgoCD, and its jobs run on the build node. Its script console, its job configuration (`config.xml`) and its plugin manager are each root on that node, and through those credentials, on the stack's code and deploys. None of them is a tool, and neither is creating, changing or deleting jobs, credentials or nodes.

The AI changes builds the way a person does: it pushes code through Gitea. The repository's `Dockerfile` and `.hatchyard/pipeline.yaml` say what is built, and every push is audited before it is built. The six tools read jobs, runs and logs (`read`) and start and follow a build of a commit (`build`).

### 8.4 A tool that isn't tested isn't shipped

- **Every tool has a live call.** The nightly live test (`internal/livetest`, `.github/workflows/live.yml`, exists) installs the stack on a real cluster and calls each tool through the gateway over MCP, with a client key, the way an AI does. Read tools are called on real data. Write tools are called on a throwaway resource the test makes and removes: a branch, file, issue, pull request, fork or repository in Gitea; an application of its own in ArgoCD. Admin tools run only on those throwaway resources.
- **The coverage check** (`TestEveryShippedToolHasALiveCall` in `internal/livetest/coverage_test.go`) runs with `go test ./...`, without the live build tag. It reads every shipped bundle's `tools.yaml` and `openapi` include list, turns them into gateway names, and fails for a tool that is not called in the live test's source, or that sits in no scope group. A tool that truly cannot run in the nightly goes on the check's allowlist with a written reason; the list is empty today.
- A unit test against a fake upstream is still expected, but it does not count as the test: only a real instance shows that the operation, its arguments and the token's rights fit.
- For Community entries, the smoke install (section 5) calls the entry's tools in the same way (new).

### 8.5 The README "Tools" checklist

Every entry with tools has a "Tools" section in its README:

- [ ] **Groups covered.** Each group, the jobs it serves, and its tools.
- [ ] **What's left out, and why.** The upstream features that are not tools: running code, secrets, access the stack relies on, or not asked for yet.
- [ ] **How each tool is tested.** Which live-test step calls it and on what (real data or which throwaway resource), and any allowlist exception with its reason.

## 9. Phasing

**Slice 1: the contract and more Verified stacks.** The smallest slice that people feel.
- `internal/catalog.Entry` over the shipped recipes, templates and bundles, with every field marked exists or computed above; `use_when` and `tags` on recipes; `version` and `revision` on templates; the closed category list.
- The `update:` block and `hatchyard catalog bump` against this repository; "update available" for shipped entries (the console's binary has a newer revision than the stack runs).
- The catalog wave and checklist, landing reviewed entries in this repository as Verified (or shipped, not verified).
- Why first: no new trust machinery. It uses the importer, the validator and the shipped path that exist, and gives the browsing work real data and a stable contract.

**Slice 2: import from GitHub, Private.** `catalog.import`, `catalog.check`, `catalog.drafts`; the console paste box; drafts in `<team-org>/catalog`; Private installs with egress denied and a required scan.

**Slice 3: the Community index.** The catalog repository and its CI (`validate`, `secrets`, `pin`, `scan`, `smoke`, `review`, `publish`); keys and signing; console fetch and verify; agent verify (E6); revocation; `hatchyard catalog mirror`; CI-filled fields in the index.

**Slice 4: the rest.** `rescan` and `resmoke`; the wave targeting the catalog repository; "Share with everyone" from Private; hostname egress allowlists; other git hosts; previews in microVMs before installing (owner's direction, not designed here).

## 10. Open questions for the owner

Answered 2026-12-08:
- Other git hosts: GitHub first; GitLab, Codeberg and public Gitea later.
- Accepted CRITICALs: a 30-day exception for now, after automatic patching (section 5). The owner wants more projects to qualify, not fewer.
- Signing keys: none to hold. Keyless Sigstore from the publish workflow (3.3).
- Private repositories: yes, in slice 2, with a token from the team's vault.

Catalog decisions:
- n8n: not shipped; Sustainable Use licence forbids offering it as a paid service (owner, 2026-12-09)

Still open (the spec's defaults apply until answered):
1. **Repository name.** `hatch-work/catalog` (default) or `hatch-work/recipes`?
2. **Where the index is served.** Default: GitHub Pages of `hatch-work/catalog`, plus the release assets as a mirror. Any static https host works, because the signature, not the host, carries trust.
4. **Verified in the index.** Default: no; Verified fixes ride a Hatchyard release.
6. **Auto-merge.** Default: no for v1.
7. **Cooling-off.** Default: 7 days; 2 days when the update is a security fix (6.1).
8. **Private egress.** Default: none, or the whole internet; hostname allowlists later.
11. **GPU.** Default: CPU-only entries for now.
12. **awesome-selfhosted.** Default: use its data with credit.
13. **Shared plan.** Default: a `catalog` repository in each team's organisation.
14. **Categories.** Default: the list in 2.6.
15. **Maintainer-side CVE fix bot.** Default: not in v1; revisit after `copa` patching shows what is left.
