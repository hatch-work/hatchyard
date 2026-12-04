#!/bin/sh
# Print SHA256SUMS for the files given, in sha256sum format, names sorted.
#   deploy/release/checksums.sh file... > SHA256SUMS
set -eu

if [ "$#" -eq 0 ]; then
  echo "usage: checksums.sh FILE..." >&2
  exit 2
fi

printf '%s\n' "$@" | LC_ALL=C sort | while IFS= read -r f; do
  sha256sum -- "$f"
done
