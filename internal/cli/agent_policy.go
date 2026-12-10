package cli

// The agent's side of {kind: policy} requests: the console changes how
// many days of tool call records the gateway keeps (audit.retain_days)
// when a team's plan changes. The agent does what hatchyard upgrade
// --retain-days does to the gateway, with the same code: it rewrites
// policy.yaml keeping the rest of the file, and re-applies the gateway
// (the hatchyard-policy ConfigMap and the Deployment, whose pods carry the
// policy's digest), so the gateway restarts and uses the new number. The
// image, certificates and listen choice stay as they are.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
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
	if req.Kind == "policy" {
		return agentRestartPatience
	}
	return 0
}

// checkPolicy refuses a policy request this agent must not run, with the
// same rules as the gateway: action set, and only retain_days, 1 to 3650.
func (a *agent) checkPolicy(req gateway.InstallRequest) string {
	if req.Action != gateway.PolicyAction {
		return fmt.Sprintf("The action %q is not one a policy request has (set), so nothing was run.", req.Action)
	}
	if req.Template != nil || req.App != "" || req.Purge || req.Bundle != gateway.PolicyBundle {
		return "A policy request changes how long tool call records are kept, and nothing else; nothing was run."
	}
	if _, err := policyRetainDays(req); err != nil {
		return sentence(err) + " Nothing was run."
	}
	return ""
}

// policyRetainDays is a policy request's retain_days.
func policyRetainDays(req gateway.InstallRequest) (int, error) {
	v, ok := req.Set[gateway.PolicyRetainDays]
	if !ok || len(req.Set) != 1 {
		return 0, errors.New("a policy request takes only retain_days")
	}
	n, err := strconv.Atoi(v)
	if err != nil || strconv.Itoa(n) != v {
		return 0, fmt.Errorf("retain_days must be a whole number of days from 1 to %d, such as 7 or 90", config.MaxRetainDays)
	}
	if err := config.ValidateRetainDays(n); err != nil {
		return 0, fmt.Errorf("retain_days %s", err.Error())
	}
	return n, nil
}

// runPolicyRequest runs a checked policy request and returns what changed,
// in plain words.
func (a *agent) runPolicyRequest(ctx context.Context, io IO, req gateway.InstallRequest) (string, error) {
	days, err := policyRetainDays(req)
	if err != nil {
		return "", err
	}
	return setRetainDays(ctx, io, a.dir, days)
}

// setRetainDays sets audit.retain_days to days and restarts the gateway
// with it, under the installer lock, then waits until the gateway answers
// again. When the policy already says days, nothing is touched. It returns
// a sentence saying what changed.
func setRetainDays(ctx context.Context, io IO, dir string, days int) (string, error) {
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
	old := env.policy.Audit.RetainDays
	if old == days {
		msg := fmt.Sprintf("Already %d days; nothing changed.", days)
		fmt.Fprintln(io.Stdout, msg)
		return msg, nil
	}
	policy, _, err := gatewayPolicy(env, days)
	if err != nil {
		return "", err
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
	fmt.Fprintf(io.Stdout, "Saved audit.retain_days: %d in %s (it was %d).\n", days, path, old)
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
	msg := retainChanged(old, days)
	fmt.Fprintln(io.Stdout, msg)
	return msg, nil
}

// retainChanged says in plain words what a new audit.retain_days does.
func retainChanged(old, days int) string {
	if days < old {
		return fmt.Sprintf("Tool call records are now kept %d days; records older than %d days will be deleted.", days, days)
	}
	return fmt.Sprintf("Tool call records are now kept %d days instead of %d.", days, old)
}
