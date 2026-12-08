# Umami

Umami is simple website analytics: visitors, page views, referrers,
countries and devices, without cookies and without collecting personal
data. This recipe installs Umami with its own PostgreSQL database next to
it.

## After install

1. Open the console's page for the app and copy the admin login it shows
   once. Umami starts with a password everyone knows; Hatchyard changed it
   to a generated one before the app got its address.
2. Sign in at `https://stats.<your domain>` and add a website under
   Settings > Websites.
3. Copy the tracking code it gives you into your site's pages.

## Good to know

- Umami keeps everything in its database; the app itself has no volume, so
  upgrades start the new version next to the old one and switch over once
  it is healthy.
- **Telemetry and update checks are off** (`DISABLE_TELEMETRY` and
  `DISABLE_UPDATES`).
- Ad blockers may block the default script name. Umami's docs explain how
  to rename it.

Why it is not verified yet: it runs as the image's own user, but we have
not run this version on a test workspace yet.

Licence: MIT.

## Tools

**What it offers your AI.** None yet. Your AI sees Umami only through the
gateway's apps tools (status, logs, upgrade).

**Left out on purpose.** Umami serves no OpenAPI document for the gateway
to import. A later revision could offer, in a read group: list websites,
and read a site's visitors, page views and top pages for a date range.
Never exposed: users, teams and website settings, which change who can see
the data.

**How they are tested.** There are no tools, so there is nothing to test. The recipe itself is checked by `hatchyard recipe check` and the shipped-catalog tests in CI.
