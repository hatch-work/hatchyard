#!/bin/sh
# Install hatchyard: download a release, check it, put it on the machine.
#
#   curl -fsSL https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh | sh
#   curl -fsSL https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh | sh -s -- --domain example.com --email you@example.com
#
# For an exact version, take this script from the release's tag
# (https://raw.githubusercontent.com/hatch-work/hatchyard/v0.1.0/deploy/install.sh)
# and set HATCHYARD_VERSION to the same tag; see docs/install.md.
#
# With arguments, they are passed to `hatchyard up` once the install is done.
#
# Settings (environment):
#   HATCHYARD_VERSION       install this release (for example v0.1.0) instead of the latest
#   HATCHYARD_DOWNLOAD_URL  take the files from this address instead of GitHub
#                           (a mirror, or a box with no internet). It must be
#                           https, except http://127.0.0.1 for testing.
#   HATCHYARD_BIN_DIR       put the hatchyard command here instead of /usr/local/bin
#   HATCHYARD_LIB_DIR       keep the program here instead of /usr/local/lib/hatchyard
#                           (by default: lib/hatchyard next to the bin folder)
#
# The program is installed in its own folder, which only root may change
# (/usr/local/lib/hatchyard/hatchyard), and the command is a link to it
# (/usr/local/bin/hatchyard). The installer agent may replace the program
# in that folder when the console upgrades the server, and nothing else.
#
# Everything is inside main(), which is called on the last line. If the
# download is cut short, the shell never reaches that line and runs nothing.

set -eu

REPO_URL="https://github.com/hatch-work/hatchyard"
SIGNER_RE='^https://github\.com/hatch-work/hatchyard/\.github/workflows/release\.yml@refs/tags/v'
OIDC_ISSUER="https://token.actions.githubusercontent.com"
MIN_FREE_KB=2097152

die() {
  echo "$*" >&2
  exit 1
}

# free_kb prints the free space, in KB, where hatchyard keeps its data.
free_kb() {
  dir=/var/lib
  [ -d "$dir" ] || dir=/var
  [ -d "$dir" ] || dir=/
  df -Pk "$dir" | awk 'NR == 2 { print $4 }'
}

# is_loopback_http: true only for http://127.0.0.1, optionally with :port and a
# path. Anything else, such as 127.0.0.1.example.net or 127.0.0.1@host, is false.
is_loopback_http() {
  case "$1" in
    http://127.0.0.1) return 0 ;;
    http://127.0.0.1/* | http://127.0.0.1:[0-9]*) ;;
    *) return 1 ;;
  esac
  host=${1#http://127.0.0.1}
  host=${host%%/*}
  case "${host#:}" in
    *[!0-9]*) return 1 ;;
  esac
  return 0
}

# can_write: true when the folder, or the nearest one above it that exists,
# may be written by this user.
can_write() {
  d=$1
  while [ ! -e "$d" ]; do
    d=$(dirname "$d")
  done
  [ -d "$d" ] && [ -w "$d" ]
}

main() {
  # 1. Can this machine run hatchyard at all?
  [ "$(uname -s)" = "Linux" ] || die "hatchyard runs on Linux only, and this machine is $(uname -s). Nothing was installed."
  case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) die "hatchyard is built for x86_64 and arm64 only, and this machine is $(uname -m). Nothing was installed." ;;
  esac
  command -v curl >/dev/null 2>&1 || die "curl is needed to download hatchyard and was not found. Install curl and run this again."
  command -v sha256sum >/dev/null 2>&1 || die "sha256sum is needed to check the download and was not found. Install coreutils and run this again."

  bindir=${HATCHYARD_BIN_DIR:-/usr/local/bin}
  libdir=${HATCHYARD_LIB_DIR:-$(dirname "$bindir")/lib/hatchyard}
  # writable: both folders are ours to write (or, for one not made yet,
  # the nearest folder above it that is there).
  writable=no
  if can_write "$bindir" && can_write "$libdir"; then
    writable=yes
  fi
  run_sudo=""
  if [ "$(id -u)" -ne 0 ]; then
    if command -v sudo >/dev/null 2>&1; then
      run_sudo=sudo
    elif [ $# -gt 0 ] || [ "$writable" = no ]; then
      die "This needs root to install into $libdir and $bindir and to run hatchyard up, and sudo was not found. Run it as root, or install sudo."
    fi
  fi
  # run_sudo is how `hatchyard up` runs: as root, whatever the folder. The
  # install itself asks for sudo only when the folders are not ours to write.
  install_sudo=$run_sudo
  if [ -n "$install_sudo" ] && [ "$writable" = yes ]; then
    install_sudo=""
  fi

  free=$(free_kb)
  case "$free" in
    '' | *[!0-9]*) die "Could not tell how much disk space is free on /var/lib, so nothing was installed." ;;
  esac
  [ "$free" -ge "$MIN_FREE_KB" ] || die "Less than 2 GB is free on /var/lib, and hatchyard needs room for Kubernetes and its images. Free some space and run this again."

  # Where the files come from.
  if [ -n "${HATCHYARD_DOWNLOAD_URL:-}" ]; then
    base=${HATCHYARD_DOWNLOAD_URL%/}
  elif [ -n "${HATCHYARD_VERSION:-}" ]; then
    base="$REPO_URL/releases/download/$HATCHYARD_VERSION"
  else
    base="$REPO_URL/releases/latest/download"
  fi
  proto='=https'
  case "$base" in
    https://*) ;;
    *) is_loopback_http "$base" || die "The download address must start with https:// (plain http is allowed only for 127.0.0.1, for testing), so nothing was downloaded. Address given: $base"; proto='=http,https' ;;
  esac

  # 2. A private work folder, removed however this ends.
  tmp=$(mktemp -d) || die "Could not make a temporary folder, so nothing was installed."
  trap 'rm -rf "$tmp"' EXIT

  # 3. Download the checksums first. They name the binary for this release,
  # which is how we learn the version when asking for "latest".
  fetch() {
    curl -fsSL --proto "$proto" --tlsv1.2 -o "$tmp/$1" "$base/$1" ||
      die "Could not download $1 from $base. Check the address and your connection, then run this again. Nothing was installed."
  }
  fetch SHA256SUMS

  # Find the single line for this platform. With a pinned version the name is
  # known exactly; otherwise it is the one line ending in _linux_<arch>.
  if [ -n "${HATCHYARD_VERSION:-}" ]; then
    suffix="hatchyard_${HATCHYARD_VERSION}_linux_${arch}"
    shown=$suffix
  else
    suffix="_linux_${arch}"
    shown="hatchyard_<version>_linux_${arch}"
  fi
  matches=$(awk -v suf="$suffix" '
    { f = $2; sub(/^\*/, "", f) }
    length(f) >= length(suf) && substr(f, length(f) - length(suf) + 1) == suf { print $1 " " f }
  ' "$tmp/SHA256SUMS")
  [ -n "$matches" ] || die "The release has no checksum for $shown; not installing it."
  case "$matches" in
    *"
"*) die "The release lists more than one file for $shown, so it is not clear which to install; not installing it." ;;
  esac
  sum=${matches% *}
  asset=${matches#* }

  # The name came from a file we have not verified yet, so make sure it is a
  # plain file name before using it in a path and an address.
  case "$asset" in
    hatchyard_*_linux_"$arch") ;;
    *) die "The checksum list names an unexpected file ($asset); not installing it." ;;
  esac
  case "$asset" in
    *[!A-Za-z0-9._-]*) die "The checksum list names an unexpected file ($asset); not installing it." ;;
  esac
  case "$sum" in
    *[!0-9a-fA-F]*) die "The checksum list has a damaged line for $asset; not installing it." ;;
  esac
  [ "${#sum}" -eq 64 ] || die "The checksum list has a damaged line for $asset; not installing it."
  version=${asset#hatchyard_}
  version=${version%_linux_"$arch"}

  fetch "$asset"

  # 4. Check the download against its checksum before anything else.
  (cd "$tmp" && printf '%s  %s\n' "$sum" "$asset" | sha256sum -c - >/dev/null 2>&1) ||
    die "The download does not match its checksum; not installing it. Try again; if it keeps failing, report it."

  # 5. If cosign is here, also check that the checksums were signed by this
  # project's release workflow.
  if command -v cosign >/dev/null 2>&1; then
    fetch SHA256SUMS.sigstore.json
    (cd "$tmp" && cosign verify-blob \
      --bundle SHA256SUMS.sigstore.json \
      --certificate-identity-regexp "$SIGNER_RE" \
      --certificate-oidc-issuer "$OIDC_ISSUER" \
      SHA256SUMS) ||
      die "cosign could not confirm the signature on the release checksums (its output is above); not installing it. Common causes are an old cosign or no route to Sigstore; otherwise report it."
    echo "Checked the checksum and the release signature."
  else
    echo "The signature was not checked, because cosign is not installed. The checksum matched, but it came from the same server as the download, so it only shows the file arrived whole; only the signature proves who built it. To check the signature, see \"Check a release\" in docs/install.md."
  fi

  # 6. Install.
  if [ ! -d "$bindir" ]; then
    $install_sudo install -d -m 0755 "$bindir" || die "Could not create $bindir. Nothing was installed."
  fi
  $install_sudo install -d -m 0755 "$libdir" || die "Could not create $libdir. Nothing was installed."
  # The program goes in under a temporary name, then takes its own in one
  # step; the command becomes a link to it.
  $install_sudo install -m 0755 "$tmp/$asset" "$libdir/.hatchyard-new" || die "Could not write $libdir/hatchyard. Nothing was installed."
  $install_sudo mv -f "$libdir/.hatchyard-new" "$libdir/hatchyard" || die "Could not write $libdir/hatchyard. Nothing was installed."
  $install_sudo ln -sfn "$libdir/hatchyard" "$bindir/hatchyard" || die "Could not link $bindir/hatchyard to $libdir/hatchyard. The program is in $libdir/hatchyard; run it from there, or link it yourself."

  # exec skips the EXIT trap, so clean up first.
  rm -rf "$tmp"
  trap - EXIT

  if [ $# -gt 0 ]; then
    echo "Installed hatchyard $version. Running: hatchyard up $*"
    exec $run_sudo "$bindir/hatchyard" up "$@"
  fi
  cmd=hatchyard
  [ "$bindir" = "/usr/local/bin" ] || cmd="$bindir/hatchyard"
  echo "Installed hatchyard $version. Next: sudo $cmd up --domain <your domain> --email <your email> (no domain: sudo $cmd up --ip <this server's IP address>)"
}

main "$@"
