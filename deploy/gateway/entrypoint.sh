#!/bin/sh
# Starts the gateway in a plain container. The master key lives on the data
# volume: made once, 32 random bytes, readable only by the gateway user, never
# printed. Back up the volume and you back up the key with the database.
# PORT (set by most container hosts) wins over HATCHYARD_LISTEN.
set -eu
key=${HATCHYARD_MASTER_KEY_FILE:-/data/master-key}
if [ ! -s "$key" ]; then
  umask 077
  head -c 32 /dev/urandom > "$key.tmp" && mv "$key.tmp" "$key"
  echo "hatchyard: made a new master key at $key (keep the volume backed up)" >&2
fi
if [ -n "${PORT:-}" ]; then
  export HATCHYARD_LISTEN=":$PORT"
fi
exec /usr/local/bin/hatchyard "$@"
