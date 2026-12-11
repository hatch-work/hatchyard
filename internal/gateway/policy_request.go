package gateway

// {kind: policy} requests in the install queue: a change to the stack's
// policy.yaml, run by the installer agent on the box. The only settings a
// request may change are audit.retain_days, how many days of tool call
// records the gateway keeps, audit.visible_days, how many of those days
// it shows, and apps.max_size, the biggest size an app may be given. The
// console sends one when a team's plan changes. The agent saves the new
// values in policy.yaml and re-applies the gateway, which restarts with
// them; the gateway itself never writes the policy.
//
// cookie_zone is the other setting, alone in its request: the shared
// parent domain whose cookies Traefik drops (the cookie filter), or none
// to turn the filter off. The agent turns the filter on with the checks
// and rollback hatchyard upgrade --cookie-zone has, saves the zone in
// hatchyard.yaml only once it is on, and restarts the gateway with the
// zone in force, which GET /api/install reports.
//
// hold is the third kind, also alone in its request: the workspace hold
// (hold.go). The gateway applies and saves it itself when the request
// comes in, and records the request as done; the agent never sees it.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/config"
)

const (
	// PolicyBundle is the queue target of every policy request: one at a
	// time per stack.
	PolicyBundle = "policy"
	// PolicyAction is a policy request's only action.
	PolicyAction = "set"
	// PolicyRetainDays is a set key of a policy request: the days of tool
	// call records to keep, 1 to config.MaxRetainDays, in decimal.
	PolicyRetainDays = "retain_days"
	// PolicyVisibleDays is a set key of a policy request: the days of
	// tool call records the gateway shows, 1 to the retained days, in
	// decimal.
	PolicyVisibleDays = "visible_days"
	// PolicyMaxSize is a set key of a policy request: the biggest size an
	// app may be given, small, medium or large.
	PolicyMaxSize = "max_size"
	// PolicyCookieZone is a set key of a policy request, alone in it: the
	// cookie zone, a parent domain of this server's domain such as
	// example.com for acme.example.com, or none (config.CookieZoneOff) to
	// turn the cookie filter off.
	PolicyCookieZone = "cookie_zone"
)

// policyTakes is what a refusal says a policy request takes.
const policyTakes = `a policy request takes retain_days, visible_days, max_size or any of them together in set, such as {"retain_days": "90", "visible_days": "7"} or {"max_size": "small"}, and nothing else; or cookie_zone alone, such as {"cookie_zone": "example.com"} or {"cookie_zone": "none"}; or hold alone, such as {"hold": "unpaid"} or {"hold": ""}`

// retainDaysRe is a whole number with no sign, no leading zero and at most
// four digits; the range is checked after.
var retainDaysRe = regexp.MustCompile(`^[1-9][0-9]{0,3}$`)

// checkPolicyRequest checks a {kind: policy} request: action set, and in
// set retain_days (a whole number of days from 1 to 3650), visible_days
// (the same, and no more than the retained days in effect after the
// request), max_size (small, medium or large), or any of them. Nothing
// else may be in it.
func (g *Gateway) checkPolicyRequest(in InstallInput) error {
	if in.Action != PolicyAction {
		return refuse(http.StatusBadRequest, "a policy request's action is set")
	}
	if in.App != "" || in.Purge || in.Template != nil || (in.Bundle != "" && in.Bundle != PolicyBundle) {
		return refuse(http.StatusBadRequest, "%s", policyTakes)
	}
	if len(in.Set) == 0 {
		return refuse(http.StatusBadRequest, "%s", policyTakes)
	}
	if hold, ok := in.Set[PolicyHold]; ok {
		return checkHold(in.Set, hold)
	}
	if zone, ok := in.Set[PolicyCookieZone]; ok {
		return g.checkCookieZone(in.Set, zone)
	}
	// The days in effect once the request is done: a key it does not set
	// stays as it is, and visible_days not set at all follows retain_days.
	retain, visible := g.RetainDays(), g.opts.AuditVisibleDays
	for k, v := range in.Set {
		switch k {
		case PolicyRetainDays, PolicyVisibleDays:
			n, err := strconv.Atoi(v)
			if !retainDaysRe.MatchString(v) || err != nil || config.ValidateRetainDays(n) != nil {
				return refuse(http.StatusBadRequest, "%s must be a whole number of days from 1 to %d, such as 7 or 90", k, config.MaxRetainDays)
			}
			if k == PolicyRetainDays {
				retain = n
			} else {
				visible = n
			}
		case PolicyMaxSize:
			if config.ValidateMaxSize(v) != nil {
				return refuse(http.StatusBadRequest, "max_size must be small, medium or large")
			}
		default:
			return refuse(http.StatusBadRequest, "%s", policyTakes)
		}
	}
	if visible > retain {
		return refuse(http.StatusBadRequest, "visible_days (%d) must not be more than retain_days (%d): tool call records cannot be shown longer than they are kept. Set visible_days to %d or fewer in the same request", visible, retain, retain)
	}
	return nil
}

// checkCookieZone checks a policy request that sets cookie_zone: it must
// be alone, since turning the filter on restarts Traefik and is undone on
// its own when that fails, and it must be none or a parent of this
// server's domain (config.ValidateCookieZone).
func (g *Gateway) checkCookieZone(set map[string]string, zone string) error {
	if len(set) != 1 {
		return refuse(http.StatusBadRequest, "cookie_zone must be alone in its request: turning the cookie filter on restarts Traefik, and is undone if Traefik does not work with it, so it is not mixed with retain_days, visible_days or max_size. Send those in a request of their own")
	}
	if zone == config.CookieZoneOff {
		return nil
	}
	if err := config.ValidateCookieZone(zone, g.opts.Domain); err != nil {
		return refuse(http.StatusBadRequest, "cookie_zone: %s. Send a parent of the server's domain, or none to turn the cookie filter off", err.Error())
	}
	return nil
}

// strictPolicyBody refuses a {kind: policy} body with a field the request
// does not have. Other kinds keep their lenient decoding.
func strictPolicyBody(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var in InstallInput
	if err := dec.Decode(&in); err != nil {
		return refuse(http.StatusBadRequest, "a policy request takes only kind, action, set and requested_by: %s", err.Error())
	}
	return nil
}
