# Postiz

Postiz is a social media scheduler: write a post once, see how it will
look on each network, put it on a shared calendar and let it go out on
time. It has comments and review for teams, a library for pictures and
videos, and can help write posts with AI. This recipe installs it with
its own PostgreSQL database, its own queue (`valkey`) and its own workflow
engine (`temporal`, with a second PostgreSQL for it) next to it.

## After install

1. Open the console's page for the app and copy the admin login it shows
   once. Hatchyard made this account before the app got its address.
   Postiz then closes sign-up, so nobody else can make an account.
2. Sign in at `https://social.<your domain>` and change your name, email
   and password under Settings.
3. Connect your social accounts (next section).

## Connecting social accounts

Some networks only need you to sign in to them from inside Postiz, with no
setup on the server: for example the open, decentralised networks, the
chat apps that use a bot token, and blogs that give you a personal API key.
Postiz shows which ones are ready under "Add channel".

The large commercial networks are different: Postiz can only post to them
through a developer app that **you** register with each network, once.
Each one gives you an app ID (or client ID) and a secret, and asks for the
address Postiz sends you back to after you sign in, which is
`https://social.<your domain>/integrations/social/<name>`. The exact
settings for each network are in Postiz's docs under "Providers":
https://docs.postiz.com/providers

Hatchyard passes those keys to Postiz as credentials. Add one under
Credentials in the console (its form says where to make the app and which
address to give it), then pick it for this app at install or later from
the app's page; the app restarts with it. Each is optional:

| Credential type | Binds as | `<name>` in the address |
|---|---|---|
| `social.x` | `x` | `x` |
| `social.linkedin` | `linkedin` | `linkedin`, and `linkedin-page` for company pages |
| `social.facebook` | `facebook` | `facebook`, and `instagram` for business accounts linked to a page |
| `social.instagram` | `instagram` | `instagram-standalone`, for accounts without a page |
| `social.threads` | `threads` | `threads` |
| `social.youtube` | `youtube` | `youtube`, and `gmb` for business profiles, which use the same keys |
| `social.tiktok` | `tiktok` | `tiktok` |
| `social.pinterest` | `pinterest` | `pinterest` |
| `social.reddit` | `reddit` | `reddit` |
| `social.mastodon` | `mastodon` | `mastodon`, for the one server in the credential; any other server needs no keys |

A few networks Postiz 2.26.2 also reads keys for are not offered yet
(the second short-video login for business accounts, chat servers that
post through a bot, and some smaller networks); ask if you need one.

## Sizes

The web app, the API and the worker that posts run side by side in one
container, under a process manager, behind a small web server. On a test
run it used 1.4 GB of memory once started and 1.8 GB at its peak while
starting; upstream says only that it was tested on a 2 GB machine. Small
gives it 2.5 GB, so a start does not run out of memory.

| Size | Postiz | Its database | Its queue | Temporal and its database |
|---|---|---|---|---|
| small | 1 CPU, 2.5 GB, 5 GB disk | 0.25 CPU, 256 MB | 0.1 CPU, 128 MB | 0.5 CPU, 512 MB; 0.25 CPU, 256 MB |
| medium | 2 CPU, 4 GB, 20 GB disk | 1 CPU, 1 GB | 0.25 CPU, 512 MB | 1 CPU, 1 GB; 1 CPU, 1 GB |
| large | 4 CPU, 8 GB, 50 GB disk | 2 CPU, 4 GB | 0.5 CPU, 1 GB | 2 CPU, 2 GB; 2 CPU, 4 GB |

The whole stack on small asks for about 3.6 GB of memory.

## Good to know

- **Sign-up stays closed.** Postiz takes one sign-up while it has no
  organisation; Hatchyard uses it for the admin. A teammate joins through
  an invite link, but a new account cannot be made while sign-up is closed.
  To add one, turn off the "Keep signup closed" setting
  (`keep_signup_closed`; the app restarts), send them an invite link from
  Postiz's team settings, let them sign up through it, then turn the
  setting on again. While it is off, anyone who can open the app can make
  an account of their own. Signing in with another service (single
  sign-on) is also off while sign-up is closed.
- **No email.** This revision sends no email, so new accounts are active at
  once and password resets are not mailed. Turning email on in Postiz also
  turns on email activation, which the first-run setup cannot click
  through; a later revision may add it.
- **AI help is optional.** Bind an AI model API key at install (`ai`) to
  write posts and pictures with AI; without it those buttons do nothing.
- **Uploads** live in the app's volume: 5 GB on small, 20 GB on medium,
  50 GB on large. Postiz serves them at `/uploads`.
- **It runs as the image's `www` user** (uid 100), not as root as
  upstream's own setup does: root with every capability dropped, as every
  app runs here, cannot start the image's web server. The consequences:
  - At every start Postiz runs its database tool, which the image caches
    only for root. The first start downloads it from the public package
    registry into a 1 GB `tools` volume, so the first start needs the
    internet; later starts use the copy.
  - The log shows a "permission denied" when that tool tries to rebuild
    the app's database client. The client ships ready-built in the image,
    so this is harmless. The web server also warns that its `user` line
    is ignored.
  - The start command is upstream's, with the web server's pid file moved
    to `/tmp`. If a later Postiz changes how it starts, the recipe must
    follow.
- **Logs inside the container.** The process manager keeps a copy of every
  log line under `/www/.pm2` as well as sending it to the app's log. It
  counts against the app's scratch space (2 GB on small) and is cleared
  when the app restarts.
- **Telemetry.** Postiz's frontend has optional analytics and error
  reporting that are only on when their keys are set; none are set here.
  The web framework's own telemetry is off (`NEXT_TELEMETRY_DISABLED`).
- **Upgrades are never automatic.** Postiz releases every week or two and
  every start updates the database to the new version's tables; read the
  notes, and Hatchyard takes a backup first.
- **Licence.** Postiz is AGPL-3.0. If you change its code and let others
  use it over the network, you must offer them your changed source.

Why it is not verified yet: we ran this image, with its Temporal, database
and queue, as these settings describe, but not yet on a test workspace.

## Tools

**What it offers your AI.** None yet. Your AI sees Postiz only through the
gateway's apps tools (status, logs, upgrade).

**Left out on purpose.** Postiz has a public API (`/public/v1`) with a key
you make under Settings, and its own MCP server for AI agents; the
first-run setup cannot make that key, so the gateway has no token. A later
revision could offer, in a read group: list channels and scheduled posts;
and in a write group named `posts`: draft a post for review. Never exposed:
publishing or deleting posts without review, connecting or removing
channels (they hold tokens to your social accounts), team members and API
keys.

**How they are tested.** There are no tools, so there is nothing to test.
The recipe itself is checked by `hatchyard recipe check` and the
shipped-catalog tests in CI.
