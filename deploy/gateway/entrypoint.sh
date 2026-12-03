#!/bin/sh
# Starts the gateway in a plain container. The data volume may arrive owned by
# root, so this runs as root just long enough to hand /data to the gateway
# user, then drops to that user. The master key lives on the volume: made once,
# 32 random bytes, readable only by the gateway user, never printed. Back up the
# volume and you back up the key with the database.
# PORT (set by most container hosts) wins over HATCHYARD_LISTEN.
set -eu
data=$(dirname "${HATCHYARD_MASTER_KEY_FILE:-/data/master-key}")
if [ "$(id -u)" = "0" ]; then
  chown hatchyard:hatchyard "$data"
  exec su-exec hatchyard "$0" "$@"
fi
key=${HATCHYARD_MASTER_KEY_FILE:-/data/master-key}
if [ ! -s "$key" ]; then
  umask 077
  if ! head -c 32 /dev/urandom > "$key.tmp"; then
    echo "hatchyard: cannot write the master key to $key; is the volume mounted and writable?" >&2
    exit 1
  fi
  mv "$key.tmp" "$key"
  echo "hatchyard: made a new master key at $key (keep the volume backed up)" >&2
fi
if [ -n "${PORT:-}" ]; then
  export HATCHYARD_LISTEN=":$PORT"
fi
exec /usr/local/bin/hatchyard "$@"
