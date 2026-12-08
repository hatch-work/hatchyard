# Immich

Immich is a photo and video library: phone apps that back up your camera
roll, a web page with a timeline, albums, shared links, a map and search.
This recipe installs the Immich server with its own database
(`immich-postgres`) and job queue (`valkey`), next to it in the same space.

## After install

1. Open the console's page for the app and copy the admin login it shows
   once. Hatchyard made this account before the app got its address, so
   nobody else could claim it.
2. Sign in at `https://photos.<your domain>` and change the admin's email
   to your own under Account settings.
3. Install the Immich app on your phone, enter the same address, sign in
   and turn on backup.
4. Add other people under Administration > Users.

## Good to know

- **Smart search and face recognition are not included yet.** They need
  Immich's separate machine-learning service, which needs about 2 GB more
  memory and is not part of this first recipe. Turn them off under
  Administration > Settings > Machine Learning, or Immich keeps trying to
  reach the service and logs errors. Everything else works without it.
- **Space.** Photos and videos live in the app's volume: 20 GB on small,
  50 GB on medium, 100 GB on large. 100 GB is the most one app's volume
  holds today.
- **Upgrades are never automatic.** Immich asks you to read its release
  notes before each upgrade; Hatchyard takes a backup first.
- **Time zone.** Set it at install for photos that carry no time zone of
  their own.
- **Version check.** Immich checks online for new releases; turn that off
  under Administration > Settings > Version Check if you prefer.

Why it is not verified yet: it runs as user 1000, as upstream's own
rootless setup does, but we have not run this version on a test workspace
yet.

Licence: AGPL-3.0.

## Tools

**What it offers your AI.** None yet. Your AI sees Immich only through the
gateway's apps tools (status, logs, upgrade).

**Left out on purpose.** This first version adds no tools: the bootstrap
makes no API key, so there is no token for the gateway to hold. Good
candidates for a later revision, in a read group: search the library, list
albums; and in a write group named `albums`: make an album and add photos
to it. Never exposed: user management, server settings, jobs and the
database backup and restore endpoints, which act on the whole server or
read other people's data.

**How they are tested.** There are no tools, so there is nothing to test. The recipe itself is checked by `hatchyard recipe check` and the shipped-catalog tests in CI.
