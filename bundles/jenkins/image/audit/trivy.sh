# Sourced by audit.sh and build.sh: trivy with the install's one scanner cache.
#
# trivy downloads its vulnerability database into the cache when it is out of
# date. Audits and image scans share the cache, and two runs that start
# together both download it: one then reads the other's half-written metadata
# and fails ("json decode error: EOF"). So trivy runs one at a time per cache,
# behind a lock file in the cache; a run waits up to TRIVY_LOCK_WAIT seconds
# for the one before it.
TRIVY_CACHE_DIR=${TRIVY_CACHE_DIR:-/var/jenkins_home/trivy-cache}
TRIVY_LOCK_WAIT=${TRIVY_LOCK_WAIT:-1200}
export TRIVY_CACHE_DIR

trivy_locked() {
  mkdir -p "$TRIVY_CACHE_DIR"
  flock -w "$TRIVY_LOCK_WAIT" "$TRIVY_CACHE_DIR/hatchyard.lock" trivy "$@"
}
