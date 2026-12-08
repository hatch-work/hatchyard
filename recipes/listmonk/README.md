# listmonk

listmonk is a newsletter and mailing list manager: subscriber lists,
sign-up forms, templates, campaigns, and open and click counts. It is one
small program that handles lists of millions. This recipe installs it with
its own PostgreSQL database next to it.

## After install

1. Sign in at `https://lists.<your domain>/admin/` with the admin user
   name and the password you chose at install. listmonk made this account
   at its first start, before it served any page, so its open first-run
   setup page never appears.
2. Under Settings > General, set **Root URL** to
   `https://lists.<your domain>`. listmonk keeps it in its database and
   starts with `http://localhost:9000`, so until you set it, links in your
   emails (unsubscribe, view in browser) point nowhere.
3. Under Settings > SMTP, enter your mail provider's details and send a
   test email. Until then listmonk cannot send anything.
4. Make a list, add a sign-up form (Lists > Forms) or import subscribers,
   and send your first campaign.

## Good to know

- **Mail settings are set in listmonk, not at install.** listmonk reads
  its mail settings only from its own database, so Hatchyard cannot pass
  it an outgoing mail credential. Enter them once on the Settings page.
  Sending to a large list usually needs a provider made for bulk mail.
- **The admin password** you chose is used only at the first start.
  Change it later under your profile; changing the install setting does
  nothing once the admin exists.
- **Uploads** (images for campaigns) live in the app's volume: 2 GB on
  small, 10 GB on medium, 30 GB on large.
- **Version 7 is in beta.** This recipe follows the 6 line and the update
  bot will not move it to 7 on its own.
- **Telemetry:** none.

Why it is not verified yet: it runs as user 1000 with a read-only
filesystem, but we have not run this version on a test workspace yet.

Licence: AGPL-3.0.

## Tools

**What it offers your AI.** None yet. Your AI sees listmonk only through
the gateway's apps tools (status, logs, upgrade).

**Left out on purpose.** listmonk's API accepts only the tokens of "API
users", and listmonk shows a new token once, on its own page; no request
the bootstrap could send returns one. The app also does not serve its API
description over HTTP. A later revision could offer, in a read group: list
subscribers and lists, read a campaign's open and click counts; and in a
write group named `subscribers`: add a subscriber to a list. Never exposed:
sending or scheduling a campaign (it reaches every subscriber at once),
deleting or exporting subscribers, the settings (they hold mail
passwords), users and roles.

**How they are tested.** There are no tools, so there is nothing to test.
The recipe itself is checked by `hatchyard recipe check` and the
shipped-catalog tests in CI.
