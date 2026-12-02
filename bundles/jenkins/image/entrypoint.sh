#!/bin/bash
# The persistent volume at /var/jenkins_home may arrive owned by root. Give it
# to the jenkins user (top level only: everything inside is created by Jenkins
# itself) and start Jenkins the way the official image does.
set -e
if [ -z "${JENKINS_ADMIN_PASSWORD:-}" ]; then
  echo "Hatchyard CI: JENKINS_ADMIN_PASSWORD is not set; not starting without a sign-in." >&2
  exit 1
fi
chown jenkins:jenkins /var/jenkins_home
exec gosu jenkins /usr/bin/tini -- /usr/local/bin/jenkins.sh "$@"
