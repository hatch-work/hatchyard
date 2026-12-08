# Ad studio

Plan and schedule your social media posts, see which ones bring visitors to
your landing pages, and keep the people who sign up on your own mailing
list, installed in one go.

## What it sets up

Three apps, each installed exactly as the app order page installs it, each
in its own space with its own database, backups and upgrades. Nothing is
shared between them, so removing or upgrading one never touches the
others.

- **social** (Postiz), named `<install name>-social`: a social media
  scheduler with a shared calendar, post previews, team review and optional
  AI help to write posts. It brings its own PostgreSQL, its own queue
  (Valkey) and its own workflow engine (Temporal, with a second
  PostgreSQL). Hatchyard makes the admin before it gets its address.
- **stats** (Umami), named `<install name>-stats`: cookie-free visitor
  counts, top pages, referrers and campaign links, with its own
  PostgreSQL. Hatchyard replaces its well-known first password before it
  gets its address.
- **mail** (listmonk), named `<install name>-mail`: your mailing list,
  sign-up forms and newsletters, with its own PostgreSQL. You choose its
  admin password at install; it is sent to your workspace and never shown
  again.

The apps are installed one after the other, in that order.

At install you can also pick credentials for the scheduler: an AI model
API key, and the app keys of each social network that needs them (the
scheduler's own page in the marketplace lists them). All are optional, and
each can be added later from the app's page.

## Size

On small the whole stack asks for about 3.1 CPU and 4.9 GB of memory:

| App | CPU | Memory |
|---|---|---|
| social, with its database, queue, workflow engine and that engine's database | 2.1 | 3.6 GB |
| stats, with its database | 0.5 | 768 MB |
| mail, with its database | 0.5 | 512 MB |

That fits a server with 4 CPU and 8 GB of memory next to Hatchyard's own
services, but leaves little room for more apps on it. The scheduler alone
needs most of it: its web app, API and posting worker run in one
container.

## After install

1. **social**: open its page, copy the admin login shown once, and sign in
   at `https://social.<your domain>`. Change your name, email and password
   under Settings. Connect your social accounts under "Add channel"; the
   scheduler's own README says which networks need app keys first and
   which address to give each one.
2. **stats**: open its page, copy the admin login shown once, sign in, add
   your landing pages' site under Settings > Websites and paste the
   tracking code into those pages. Tag the links in your posts with
   campaign parameters (`utm_source`, `utm_campaign`) to see which post
   brought each visitor.
3. **mail**: sign in at `https://lists.<your domain>/admin/` with the
   admin name `admin` and the password you chose. Under Settings, set the
   Root URL to that address and enter your mail provider's details. Put
   its sign-up form on your landing pages.

To send newsletters from the scheduler's calendar too, add the mailing list
as a channel in the scheduler: make an API user in the list app (Admin >
Users), then give the scheduler the list's address and that user.

## Why the apps are not wired together

No app here needs a value another one makes: the stats app's tracking code
goes into your landing pages, not into an app, and the scheduler takes the
mailing list's address and API user from its own "Add channel" form, not
from its settings. So each app is set up on its own, as above.

## Removing it

Remove the install from its progress page: the apps are removed newest
first and their data is kept for a week, as for any app (or deleted at
once if you tick that box). If one app fails to install, the apps already
installed stay in place; the progress page says which one failed and why,
and Try again carries on from there.

## Tools

**What it offers your AI.** The gateway's apps tools: your AI can list the
apps, read each one's state, addresses and settings, and install one again
or remove it. The three apps offer no tools of their own yet.

**Left out on purpose.** Publishing or scheduling posts, sending campaigns
and changing subscriber lists: each reaches your audience directly, so
none is given to an AI key. Connecting or removing social channels is
never offered: they hold tokens to your own accounts.
