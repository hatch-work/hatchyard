package gateway

// {kind: upgrade} requests in the install queue: install another Hatchyard
// release on the box and run its hatchyard upgrade, which the hosted
// console sends to keep a server it ordered up to date without SSH. The
// installer agent downloads the release's binary from GitHub, checks it
// against the release's SHA256SUMS and the version it prints, keeps the
// old binary, puts the new one in its place and runs its hatchyard
// upgrade; when that fails, it puts the old binary back. The gateway only
// checks and stores the request.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
)

const (
	// UpgradeBundle is the queue target of every upgrade request: one at a
	// time per stack.
	UpgradeBundle = "upgrade"
	// UpgradeAction is an upgrade request's only action.
	UpgradeAction = "run"
	// UpgradeVersionKey is the set key an upgrade request's version is
	// kept under.
	UpgradeVersionKey = "version"
)

// upgradeTakes is what a refusal says an upgrade request takes.
const upgradeTakes = `an upgrade request takes only kind, action, version and requested_by, such as {"kind": "upgrade", "action": "run", "version": "v0.3.12"}`

// releaseVersionRe is a Hatchyard release name: v and three whole numbers.
var releaseVersionRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// ParseReleaseVersion reads a release name such as v0.3.12 into its three
// numbers. ok is false for anything else, a number too big to read
// included.
func ParseReleaseVersion(v string) (n [3]int, ok bool) {
	if !releaseVersionRe.MatchString(v) {
		return n, false
	}
	parts := bytes.Split([]byte(v[1:]), []byte("."))
	for i, p := range parts {
		x, err := strconv.Atoi(string(p))
		if err != nil || x < 0 {
			return n, false
		}
		n[i] = x
	}
	return n, true
}

// CompareReleaseVersions is -1, 0 or 1 as a is lower than, the same as or
// higher than b.
func CompareReleaseVersions(a, b [3]int) int {
	for i := range a {
		switch {
		case a[i] < b[i]:
			return -1
		case a[i] > b[i]:
			return 1
		}
	}
	return 0
}

// checkUpgradeRequest checks a {kind: upgrade} request: action run, a
// version such as v0.3.12 that is not lower than the release the gateway
// runs (the same one is allowed, to run the upgrade again), and nothing
// else. A gateway that runs a local build (dev) takes none: it cannot tell
// which release is newer.
func (g *Gateway) checkUpgradeRequest(in InstallInput) error {
	if in.Action != UpgradeAction {
		return refuse(http.StatusBadRequest, "an upgrade request's action is run")
	}
	if in.App != "" || in.Purge || in.Template != nil || len(in.Set) != 0 || (in.Bundle != "" && in.Bundle != UpgradeBundle) {
		return refuse(http.StatusBadRequest, "%s", upgradeTakes)
	}
	want, ok := ParseReleaseVersion(in.Version)
	if !ok {
		return refuse(http.StatusBadRequest, "version must be a Hatchyard release such as v0.3.12: v and three whole numbers")
	}
	cur := g.version()
	if cur == "dev" {
		return refuse(http.StatusBadRequest, "This gateway runs a local build of Hatchyard (dev), not a release, so it cannot tell whether %s is newer. Upgrade this server by hand on the server instead", in.Version)
	}
	have, ok := ParseReleaseVersion(cur)
	if !ok {
		return refuse(http.StatusBadRequest, "This gateway runs %q, which is not a Hatchyard release name, so it cannot tell whether %s is newer. Upgrade this server by hand on the server instead", cur, in.Version)
	}
	if CompareReleaseVersions(want, have) < 0 {
		return refuse(http.StatusBadRequest, "%s is older than %s, which this server runs now. Hatchyard is not moved back to an older release; send %s or a newer one", in.Version, cur, cur)
	}
	return nil
}

// strictUpgradeBody refuses a {kind: upgrade} body with a field the
// request does not have.
func strictUpgradeBody(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var in InstallInput
	if err := dec.Decode(&in); err != nil {
		return refuse(http.StatusBadRequest, "%s: %s", upgradeTakes, err.Error())
	}
	return nil
}
