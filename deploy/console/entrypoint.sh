#!/bin/sh
# Starts the console in a plain container. The data volume may arrive owned by
# root, so this runs as root just long enough to hand the data folder to the
# console user, then drops to that user. The console itself makes the master
# key on the volume the first time it starts (32 random bytes, mode 0600,
# never printed) and keeps it after that. The database and that key together
# hold every stored operator key: back up the volume and keep it private.
# PORT (set by most container hosts) wins over HATCHYARD_CONSOLE_LISTEN.
set -eu
data=$(dirname "${HATCHYARD_CONSOLE_DB:-/data/console.db}")
keydir=$(dirname "${HATCHYARD_CONSOLE_MASTER_KEY_FILE:-/data/console-master.key}")
if [ "$(id -u)" = "0" ]; then
  mkdir -p "$data" "$keydir"
  chown hatchyard:hatchyard "$data" "$keydir"
  chmod 0700 "$data" "$keydir"
  # A container host can only pass settings as variables: a DigitalOcean
  # token given as HATCHYARD_CONSOLE_DO_TOKEN is written to a private file
  # on the data volume (mode 0600, the console user's) and the variable is
  # dropped before the console starts, so it never sits in its environment.
  if [ -n "${HATCHYARD_CONSOLE_DO_TOKEN:-}" ] && [ -z "${HATCHYARD_CONSOLE_DO_TOKEN_FILE:-}" ]; then
    umask 077
    printf '%s' "$HATCHYARD_CONSOLE_DO_TOKEN" > "$data/do-token"
    chown hatchyard:hatchyard "$data/do-token"
    export HATCHYARD_CONSOLE_DO_TOKEN_FILE="$data/do-token"
  fi
  unset HATCHYARD_CONSOLE_DO_TOKEN
  exec su-exec hatchyard "$0" "$@"
fi
exec /usr/local/bin/hatchyard "$@"
