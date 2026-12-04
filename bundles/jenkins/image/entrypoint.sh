#!/bin/bash
# Refuses to start without a sign-in, then starts Jenkins the way the official
# image does. Runs as the jenkins user; the volume is writable through the
# pod's fsGroup, so nothing here needs root.
set -e
if [ -z "${JENKINS_ADMIN_PASSWORD:-}" ]; then
  echo "Hatchyard CI: JENKINS_ADMIN_PASSWORD is not set; not starting without a sign-in." >&2
  exit 1
fi
exec /usr/bin/tini -- /usr/local/bin/jenkins.sh "$@"
