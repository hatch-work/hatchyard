#!/bin/sh
# Makes the folder the website serves: sh site-build.sh <repository> <site>.
# The Dockerfile runs it in its first stage; only <site> reaches the image.
#
# - A package.json with a "build" script is an npm project: its packages
#   are installed (npm ci with a package-lock.json, else npm install), the
#   build runs (npm run build), and the first of OUTPUT_FOLDERS it made is
#   the site. None made: the build fails and says so.
# - Anything else is served as it is.
#
# Either way, the files below are taken out of the site. Names match in
# any case. Tests read these lists (internal/templates), so keep each
# on one line.
set -eu
set -f # the names hold patterns such as *.map: never expand them here

# The folders a build writes the site to, in the order they are looked for:
# the same as SiteOutputFolders in internal/templates/siteshape.go.
OUTPUT_FOLDERS="dist build out public"

# Never in the build, nor on the site. .dockerignore lists the same names:
# NOT_IN_BUILD_TOP as they are (the top of the repository only),
# NOT_IN_BUILD_ANY with **/ in front (at any depth).
NOT_IN_BUILD_TOP="Dockerfile .dockerignore README.md deploy .hatchyard"
NOT_IN_BUILD_ANY=".git node_modules .env .env.* *.map"

# Needed by the build, never on the site: this script, npm's files, and
# server code uploaded by mistake (a server's code on a website can be
# downloaded by anyone, with any password written in it).
NOT_SERVED_TOP="site-build.sh"
NOT_SERVED_ANY="package.json package-lock.json npm-shrinkwrap.json yarn.lock pnpm-lock.yaml server.js server.mjs server.cjs server.ts *.py requirements.txt Pipfile Pipfile.lock pyproject.toml go.mod go.sum *.go"

fail() {
  echo "site-build: $*" >&2
  exit 1
}

src=${1:?the repository folder}
site=${2:?the folder to make}

# has_build: 0 when package.json has a build script, 1 when it has none,
# and the build fails when package.json is not valid JSON.
has_build() {
  node -e '
    const f = process.argv[1];
    let p;
    try { p = JSON.parse(require("fs").readFileSync(f, "utf8")); }
    catch (e) { console.error("site-build: package.json is not valid JSON: " + e.message); process.exit(2); }
    const b = p && p.scripts && p.scripts.build;
    process.exit(typeof b === "string" && b.trim() !== "" ? 0 : 1);
  ' "$1"
}

served=$src
if [ -f "$src/package.json" ]; then
  rc=0
  has_build "$src/package.json" || rc=$?
  case $rc in
    0)
      echo "site-build: package.json has a build script: installing packages, then npm run build"
      cd "$src"
      if [ -f package-lock.json ] || [ -f npm-shrinkwrap.json ]; then
        npm ci || fail "npm ci failed (see above). Check that package-lock.json matches package.json, or run npm install and commit the new package-lock.json."
      else
        npm install || fail "npm install failed (see above)."
      fi
      npm run build || fail "npm run build failed (see above). Fix the error, then push again."
      served=
      for d in $OUTPUT_FOLDERS; do
        if [ -d "$src/$d" ]; then
          served=$src/$d
          break
        fi
      done
      [ -n "$served" ] || fail "npm run build finished but made none of these folders: $OUTPUT_FOLDERS. Set your build to write the site into one of them (dist is the usual one)."
      echo "site-build: serving ${served#"$src"/}/"
      ;;
    1) echo "site-build: package.json has no build script: serving the files as they are" ;;
    *) fail "package.json could not be read (see above). Fix it, then push again." ;;
  esac
fi

mkdir -p "$site"
cp -R "$served/." "$site/"

for name in $NOT_IN_BUILD_TOP $NOT_SERVED_TOP; do
  rm -rf "${site:?}/$name"
done
set --
for name in $NOT_IN_BUILD_ANY $NOT_SERVED_ANY; do
  [ $# -eq 0 ] || set -- "$@" -o
  set -- "$@" -iname "$name"
done
find "$site" -mindepth 1 \( "$@" \) -prune -exec rm -rf {} +
