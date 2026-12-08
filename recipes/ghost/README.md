# Ghost

Ghost is a publishing platform: a fast blog with themes, members who sign
up with their email, newsletters sent to them, and paid subscriptions if you
want them. This recipe installs Ghost with its own MySQL database next to
it.

## After install

1. Open the console's page for the app and copy the owner login it shows
   once. Hatchyard made the owner before the site got its address, so
   nobody else could claim it.
2. Sign in at `https://blog.<your domain>/ghost/`, then change the owner's
   email and name under your profile, and the site title under Settings.
3. Bind an outgoing mail credential (or add one later and upgrade), so
   Ghost can send newsletters, staff invites and member sign-in links.

## Good to know

- **Mail.** Without it, the site works but newsletters, invites and
  member sign-in emails cannot be sent. Bulk newsletters to many members
  usually need a mail provider made for bulk sending; Ghost's docs explain
  the options.
- **New-device codes are off by default.** Ghost can email staff a code
  when they sign in from a new device. Turn it on at install once mail
  works; with it on and no mail, staff cannot sign in.
- **Update checks and Gravatar lookups are off** (`privacy__useUpdateCheck`
  and `privacy__useGravatar` are false). Logs go to the console's log view,
  not to files.
- **Your address.** Ghost builds every link from its address. If you add a
  domain later, upgrade the app so Ghost picks it up.

Why it is not verified yet: it runs as the image's node user, but we have
not run this version on a test workspace yet.

Licence: MIT.

## Tools

**What it offers your AI.** None yet. Your AI sees Ghost only through the
gateway's apps tools (status, logs, upgrade).

**Left out on purpose.** Ghost's Admin API needs a staff key made in its
settings page, which the bootstrap cannot make, so there is no token for
the gateway. A later revision could offer, in a read group: list posts and
members' counts; and in a write group named `drafts`: save a draft post.
Never exposed: publishing or sending a newsletter (it reaches every member
at once), members' personal data, staff users, integrations and theme
uploads (a theme runs code on the workspace).

**How they are tested.** There are no tools, so there is nothing to test. The recipe itself is checked by `hatchyard recipe check` and the shipped-catalog tests in CI.
