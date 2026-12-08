# Vaultwarden

Vaultwarden is a light server for personal and shared password vaults. It
works with the common open-source password manager apps for phones and
desktops and their browser extensions. This recipe installs it with its own
PostgreSQL database next to it.

## At install

You choose an **admin token**: the password for the admin page at
`https://vault.<your domain>/admin`. Use a long random phrase. You may
instead paste an Argon2 hash of it, made with `vaultwarden hash`; the page
then accepts the phrase but the token is never stored in plain text.

## After install

1. Open `https://vault.<your domain>/admin` and enter your admin token.
2. Under Users, invite yourself and the people who should have a vault.
3. Each person opens `https://vault.<your domain>`, chooses Create account
   with the invited email, and sets their master password. With a mail
   provider bound at install they also get an email; without one, tell them
   yourself.
4. In the apps and extensions, choose a self-hosted server and enter
   `https://vault.<your domain>`.

## Good to know

- **Sign-up is off** by default, so only people you invite can make an
  account. Turning it on lets anyone who reaches the page make one.
- **Nobody, not even the admin, can read a vault.** A forgotten master
  password cannot be recovered; the vault must be made again.
- **Mail is optional.** Bind an outgoing mail credential to send invites,
  new-device notices and two-step login codes by email.
- **Backups** cover the database (a consistent dump) and the data folder,
  which holds attachments and the server's signing keys.

Why it is not verified yet: it runs as user 1000 with a read-only
filesystem, as upstream documents, but we have not run this version on a
test workspace yet.

Telemetry: none. Licence: AGPL-3.0.

## Tools

**What it offers your AI.** None, and none are planned. Your AI sees
Vaultwarden only through the gateway's apps tools (status, logs, upgrade).

**Left out on purpose.** Everything. It holds passwords; no tool may read
or change a vault. The admin page is also left out, because it controls
who may have a vault.

**How they are tested.** There are no tools, so there is nothing to test. The recipe itself is checked by `hatchyard recipe check` and the shipped-catalog tests in CI.
