# Paperless-ngx

Paperless-ngx turns scans and PDFs into a searchable archive: it reads the
text (OCR), keeps an archived PDF of each document, and learns to file them
by tag, correspondent and document type. This recipe installs it with its
own PostgreSQL database and job queue (`valkey`) next to it.

## After install

1. Open the console's page for the app and copy the admin login it shows
   once. Hatchyard set this password before the app got its address.
2. Sign in at `https://docs.<your domain>` and upload a first document, or
   use the mobile app or the email fetcher (Settings > Mail).
3. Add other people under Settings > Users & Groups.

## Good to know

- **OCR language.** Choose the language most of your documents are in at
  install. The image carries English, German, French, Italian and Spanish;
  other languages need the container to start as root, which this recipe
  does not allow.
- **Space.** Documents live in the media volume: 10 GB on small, 30 GB on
  medium, 100 GB on large. The search index has its own 2 GB volume, and
  the consume folder (files there are read in, then removed) another 2 GB.
- **AI tools.** The admin's API token is kept by the Hatchyard gateway, so
  your AI can search and file documents through Paperless-ngx's own API
  once AI tools from app APIs are switched on.
- **Telemetry:** none.

Why it is not verified yet: it runs as user 1000, as upstream's rootless
setup does, but we have not run this version on a test workspace yet.

Licence: GPL-3.0.

## Tools

**What it offers your AI.** Tools made from Paperless-ngx's own API
(`/api/schema/`), signed in with the admin's API token, which the bootstrap
made and the Hatchyard gateway keeps. Only these operations are included,
picked from what a person would ask their AI to do:

| Group | Operation | What a person asks |
|---|---|---|
| read | `documents_list` | "Find my electricity bills from last year" (full-text and filter search) |
| read | `documents_retrieve` | "What does this letter say, and who sent it?" |
| read | `tags_list`, `correspondents_list`, `document_types_list` | "Which tags do I have?" |
| write: `filing` | `documents_partial_update` | "Tag these as tax 2026 and set the correspondent" |
| write: `filing` | `tags_create` | "Make a tag called insurance" |

No admin tools.

**Left out on purpose.** Users, groups and permissions; the profile and
token endpoints; mail accounts (they hold mail passwords); the app
configuration (it can hold AI provider keys); workflows and their webhooks
(they act on every new document and can call out); share links (they make
a document public); bulk edit, delete and the trash; storage paths; logs,
tasks and the system status. These change who sees what, read secrets or
destroy documents.

**How they are tested.** Hatchyard records `tools.openapi` today and
imports it in a later release. Until then the recipe check and the
shipped-catalog tests prove the block is well formed and its token comes
from the bootstrap. When import lands, each included operation needs a
gateway test against this recipe's pinned image (or its schema), checking
the operation exists, is in the group above and is refused without the
token; the operation names here must be confirmed against that schema then.
