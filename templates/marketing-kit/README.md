# Marketing kit

A newsletter, a blog and visitor stats on your own domain, installed in
one go.

## What it sets up

Three apps, each installed exactly as the app order page installs it, each
in its own space with its own database, backups and upgrades. Nothing is
shared between them, so removing or upgrading one never touches the
others.

- **mail** (listmonk), named `<install name>-mail`: your mailing list and
  newsletters, with its own PostgreSQL. You choose its admin password at
  install; it is sent to your workspace and never shown again.
- **stats** (Umami), named `<install name>-stats`: cookie-free visitor
  counts, top pages and referrers, with its own PostgreSQL. Hatchyard
  replaces its well-known first password before it gets its address.
- **blog** (Ghost), named `<install name>-blog`: your articles, members and
  member newsletters, with its own MySQL. Hatchyard makes the owner before
  it gets its address. Pick an outgoing mail credential at install, or add
  one later from its page, so it can send sign-in links and newsletters.

The apps are installed one after the other, in that order.

## After install

1. **mail**: sign in at `https://lists.<your domain>/admin/` with the
   admin name `admin` and the password you chose. Under Settings, set the
   Root URL to that address and enter your mail provider's details.
2. **stats**: open its page, copy the admin login shown once, sign in, add
   your site under Settings > Websites and paste the tracking code into
   your site (the blog's code injection setting is a good place).
3. **blog**: open its page, copy the owner login shown once, and sign in
   at `https://blog.<your domain>/ghost/`.

Each app's own page in the marketplace says more about it.

## Removing it

Remove the install from its progress page: the apps are removed newest
first and their data is kept for a week, as for any app (or deleted at
once if you tick that box). If one app fails to install, the apps already
installed stay in place; the progress page says which one failed and why,
and Try again carries on from there.

## Tools

**What it offers your AI.** The gateway's apps tools: your AI can list the
apps, read each one's state, addresses and settings, and install one again
or remove it. The three apps offer no tools of
their own yet.

**Left out on purpose.** Sending campaigns, changing subscriber lists and
publishing posts: each reaches your readers directly, so none is given to
an AI key.
