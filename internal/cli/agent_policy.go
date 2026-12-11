package cli

// The agent's side of {kind: policy} requests: the console changes how
// many days of tool call records the gateway keeps (audit.retain_days)
// and shows (audit.visible_days), and the biggest size an app may be
// given (apps.max_size), when a team's plan changes. The agent does what
// hatchyard upgrade --retain-days, --visible-days and --max-size do to
// the gateway, with the same code: it rewrites
// policy.yaml keeping the rest of the file, and re-applies the gateway
// (the hatchyard-policy ConfigMap and the Deployment, whose pods carry the
// policy's digest), so the gateway restarts and uses the new values. The
// image, certificates and listen choice stay as they are.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// agentRestartPatience is how long the agent keeps trying to report a
// request that restarts the gateway: the gateway is away while its new
// pod starts, and the request must not stay "running" because of it.
const agentRestartPatience = 5 * time.Minute

// reportPatience is how long the final report of req is retried at least.
func reportPatience(req gateway.InstallRequest) time.Duration {
	if req.Kind == "policy" || req.Kind == "upgrade" {
		return agentRestartPatience
	}
	return 0
}

// checkPolicy refuses a policy request this agent must not run, with the
// same rules as the gateway: action set, and only retain_days and
// visible_days (1 to 3650) and max_size (small, medium or large). Whether
// visible_days fits the days kept is checked against policy.yaml when the
// request runs (gatewayPolicy).
func (a *agent) checkPolicy(req gateway.InstallRequest) string {
	if req.Action != gateway.PolicyAction {
		return fmt.Sprintf("The action %q is not one a policy request has (set), so nothing was run.", req.Action)
	}
	if req.Template != nil || req.App != "" || req.Purge || req.Bundle != gateway.PolicyBundle {
		return "A policy request changes how long tool call records are kept and shown, the biggest size an app may have, or the cookie filter, and nothing else; nothing was run."
	}
	if _, err := policyRequestChange(req); err != nil {
		return sentence(err) + " Nothing was run."
	}
	return ""
}

// policyRequestChange is what a policy request changes.
func policyRequestChange(req gateway.InstallRequest) (policyChange, error) {
	var c policyChange
	if zone, ok := cookieZoneOf(req); ok {
		// Checked against the server's domain when it runs.
		if len(req.Set) != 1 {
			return c, errors.New("cookie_zone must be alone in its request, without retain_days, visible_days or max_size")
		}
		if zone != config.CookieZoneOff && config.ValidateDomain(zone) != nil {
			return c, fmt.Errorf("cookie_zone must be a domain, such as example.com, or none")
		}
		return c, nil
	}
	if len(req.Set) == 0 {
		return c, errors.New("a policy request takes retain_days, visible_days, max_size or any of them")
	}
	for k, v := range req.Set {
		switch k {
		case gateway.PolicyRetainDays:
			n, err := strconv.Atoi(v)
			if err != nil || strconv.Itoa(n) != v {
				return c, fmt.Errorf("retain_days must be a whole number of days from 1 to %d, such as 7 or 90", config.MaxRetainDays)
			}
			if err := config.ValidateRetainDays(n); err != nil {
				return c, fmt.Errorf("retain_days %s", err.Error())
			}
			c.RetainDays = n
		case gateway.PolicyVisibleDays:
			n, err := strconv.Atoi(v)
			if err != nil || strconv.Itoa(n) != v {
				return c, fmt.Errorf("visible_days must be a whole number of days from 1 to %d, such as 7 or 90", config.MaxRetainDays)
			}
			if err := config.ValidateRetainDays(n); err != nil {
				return c, fmt.Errorf("visible_days %s", err.Error())
			}
			c.VisibleDays = n
		case gateway.PolicyMaxSize:
			if err := config.ValidateMaxSize(v); err != nil {
				return c, fmt.Errorf("max_size %s", err.Error())
			}
			c.MaxSize = v
		default:
			return c, errors.New("a policy request takes only retain_days, visible_days and max_size, or cookie_zone alone")
		}
	}
	if c.RetainDays > 0 && c.VisibleDays > c.RetainDays {
		return c, fmt.Errorf("visible_days (%d) must not be more than retain_days (%d): tool call records cannot be shown longer than they are kept", c.VisibleDays, c.RetainDays)
	}
	return c, nil
}

// runPolicyRequest runs a checked policy request and returns what changed,
// in plain words.
func (a *agent) runPolicyRequest(ctx context.Context, io IO, req gateway.InstallRequest) (string, error) {
	change, err := policyRequestChange(req)
	if err != nil {
		return "", err
	}
	if zone, ok := cookieZoneOf(req); ok {
		return runCookieZoneRequest(ctx, io, a.dir, zone)
	}
	return setPolicy(ctx, io, a.dir, change)
}

// setPolicy saves change in policy.yaml and restarts the gateway with it,
// under the installer lock, then waits until the gateway answers again.
// When the policy already says the same, nothing is touched. It returns
// sentences saying what changed.
func setPolicy(ctx context.Context, io IO, dir string, change policyChange) (string, error) {
	env, err := openInstall(dir)
	if err != nil {
		return "", err
	}
	unlock, err := env.hold()
	if err != nil {
		return "", err
	}
	defer unlock()
	// What another command saved while the lock was taken counts.
	if err := env.reload(); err != nil {
		return "", err
	}
	path := filepath.Join(env.dir, policyFile)
	if env.policy, err = config.LoadPolicy(path); err != nil {
		return "", fmt.Errorf("%s Fix %s, then queue the change again. Nothing was changed.", sentence(err), path)
	}
	old, oldVisible, oldMax := env.policy.Audit.RetainDays, env.policy.VisibleDays(), env.policy.MaxSize()
	policy, changed, err := gatewayPolicy(env, change)
	if err != nil {
		return "", err
	}
	if !changed {
		msg := alreadySet(change)
		fmt.Fprintln(io.Stdout, msg)
		return msg, nil
	}
	kube, _, err := installDeps.connect(env.cfg.Kubeconfig)
	if err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	// The gateway keeps its image and its error reporting: only the policy
	// changes.
	image, err := moveDeps.gatewayImage(ctx, kube)
	if err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	if image == "" {
		return "", errors.New("There is no Hatchyard gateway in the cluster to give the new policy to, so nothing was changed. Run on the server: sudo hatchyard upgrade")
	}
	dsn, err := installDeps.gatewaySentryDSN(ctx, kube)
	if err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	listen := env.cfg.Listen
	if env.cfg.IPMode() && listen == "" {
		listen = config.ListenLocal
	}
	opts, err := gatewayOpts(env, image, listen, env.cfg.Certificates != nil, policy)
	if err != nil {
		return "", err
	}
	opts.SentryDSN = dsn
	if _, err := cluster.GatewayManifests(opts); err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	// Saved first, as upgrade does: a run that stops part way is finished
	// by queueing the change again, or by a plain hatchyard upgrade.
	if err := writeFile0600(path, policy); err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	if days := change.RetainDays; days > 0 && days != old {
		fmt.Fprintf(io.Stdout, "Saved audit.retain_days: %d in %s (it was %d).\n", days, path, old)
	}
	if days := change.VisibleDays; days > 0 && days != oldVisible {
		fmt.Fprintf(io.Stdout, "Saved audit.visible_days: %d in %s (it was %d).\n", days, path, oldVisible)
	}
	if size := change.MaxSize; size != "" && size != oldMax {
		fmt.Fprintf(io.Stdout, "Saved apps.max_size: %s in %s (it was %s).\n", size, path, oldMax)
	}
	fmt.Fprintln(io.Stdout, "Restarting the gateway with the new policy…")
	_, created, err := installDeps.ensureGateway(ctx, kube, opts)
	if created {
		return "", errors.New("This was not expected: the gateway had lost the record of its operator key, so a new one was made. It is not shown here. If the saved operator key stops working, on a machine with a working key create another with: hatchyard keys create --name operator2 --grant operator")
	}
	if err != nil {
		return "", fmt.Errorf("%s The new policy is saved in %s; fix this, then run on the server: sudo hatchyard upgrade", sentence(err), path)
	}
	if err := installDeps.waitHealthy(ctx, env.cfg.Gateway.URL, gatewayHealthTimeout); err != nil {
		return "", fmt.Errorf("%s The gateway was restarted with the new policy but does not answer yet. Check it on the server with: hatchyard status", sentence(err))
	}
	var said []string
	if days := change.RetainDays; days > 0 && days != old {
		said = append(said, retainChanged(old, days))
	}
	if days := change.VisibleDays; days > 0 && days != oldVisible {
		said = append(said, visibleChanged(oldVisible, days))
	}
	if size := change.MaxSize; size != "" && size != oldMax {
		said = append(said, maxSizeChanged(oldMax, size))
	}
	msg := strings.Join(said, " ")
	fmt.Fprintln(io.Stdout, msg)
	return msg, nil
}

// alreadySet says a policy change changes nothing.
func alreadySet(change policyChange) string {
	var parts []string
	if change.RetainDays > 0 {
		parts = append(parts, fmt.Sprintf("%d days", change.RetainDays))
	}
	if change.VisibleDays > 0 {
		parts = append(parts, fmt.Sprintf("%d days shown", change.VisibleDays))
	}
	if change.MaxSize != "" {
		parts = append(parts, "apps up to size "+change.MaxSize)
	}
	return "Already " + strings.Join(parts, " and ") + "; nothing changed."
}

// maxSizeChanged says in plain words what a new apps.max_size does.
func maxSizeChanged(old, size string) string {
	if config.SizeRank(size) < config.SizeRank(old) {
		return fmt.Sprintf("Apps may now be up to size %s; apps already bigger keep running at their size.", size)
	}
	return fmt.Sprintf("Apps may now be up to size %s instead of %s.", size, old)
}

// retainChanged says in plain words what a new audit.retain_days does.
func retainChanged(old, days int) string {
	if days < old {
		return fmt.Sprintf("Tool call records are now kept %d days; records older than %d days will be moved to the call archive, as usage metadata only.", days, days)
	}
	return fmt.Sprintf("Tool call records are now kept %d days instead of %d.", days, old)
}

// visibleChanged says in plain words what a new audit.visible_days does.
func visibleChanged(old, days int) string {
	if days < old {
		return fmt.Sprintf("Tool call records are now shown for %d days; older ones are kept but not shown.", days)
	}
	return fmt.Sprintf("Tool call records are now shown for %d days instead of %d.", days, old)
}
