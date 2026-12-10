package gateway

// {kind: policy} requests in the install queue: a change to the stack's
// policy.yaml, run by the installer agent on the box. The only settings a
// request may change are audit.retain_days, how many days of tool call
// records the gateway keeps, and apps.max_size, the biggest size an app
// may be given. The console sends one when a team's plan changes. The
// agent saves the new values in policy.yaml and re-applies the gateway,
// which restarts with them; the gateway itself never writes the policy.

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
	// PolicyMaxSize is the other set key of a policy request: the biggest
	// size an app may be given, small, medium or large.
	PolicyMaxSize = "max_size"
)

// policyTakes is what a refusal says a policy request takes.
const policyTakes = `a policy request takes retain_days, max_size or both in set, such as {"retain_days": "7"} or {"max_size": "small"}, and nothing else`

// retainDaysRe is a whole number with no sign, no leading zero and at most
// four digits; the range is checked after.
var retainDaysRe = regexp.MustCompile(`^[1-9][0-9]{0,3}$`)

// checkPolicyRequest checks a {kind: policy} request: action set, and in
// set retain_days (a whole number of days from 1 to 3650), max_size
// (small, medium or large), or both. Nothing else may be in it.
func checkPolicyRequest(in InstallInput) error {
	if in.Action != PolicyAction {
		return refuse(http.StatusBadRequest, "a policy request's action is set")
	}
	if in.App != "" || in.Purge || in.Template != nil || (in.Bundle != "" && in.Bundle != PolicyBundle) {
		return refuse(http.StatusBadRequest, "%s", policyTakes)
	}
	if len(in.Set) == 0 {
		return refuse(http.StatusBadRequest, "%s", policyTakes)
	}
	for k, v := range in.Set {
		switch k {
		case PolicyRetainDays:
			n, err := strconv.Atoi(v)
			if !retainDaysRe.MatchString(v) || err != nil || config.ValidateRetainDays(n) != nil {
				return refuse(http.StatusBadRequest, "retain_days must be a whole number of days from 1 to %d, such as 7 or 90", config.MaxRetainDays)
			}
		case PolicyMaxSize:
			if config.ValidateMaxSize(v) != nil {
				return refuse(http.StatusBadRequest, "max_size must be small, medium or large")
			}
		default:
			return refuse(http.StatusBadRequest, "%s", policyTakes)
		}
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
