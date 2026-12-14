package gateway

// The workspace hold: the hosted console holds a workspace whose plan is
// unpaid or has ended. It stops the apps itself, one by one, through
// POST /api/apps/{id}/stop; the hold makes sure nothing starts them again
// while it is on, so a member cannot undo it over MCP or the API.
//
// The console sets it with a {kind: policy} request whose set holds hold
// alone: unpaid, ended, or "" to clear it. Unlike the other policy keys it
// is not handed to the installer agent: it needs nothing on the box, so
// the gateway applies it when the request comes in, saves it in its store
// (it outlives a restart) and records the request as done at once.
//
// While it is on, these are refused with 409 and reason workspace_held,
// through the API and the MCP tools alike: starting, restarting and waking
// an app; queueing an install, deploy, publish or upgrade of an app, a
// template or a building block, and an upgrade of Hatchyard itself (its
// hatchyard upgrade can restart apps). Stopping, reading, logs, backups and
// removing stay allowed. A visit to a sleeping or stopped app's address
// starts nothing and reads the hold's sentence.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"
)

// PolicyHold is a set key of a policy request, alone in it: the workspace
// hold, HoldUnpaid or HoldEnded, or "" to clear it.
const PolicyHold = "hold"

// The hold's reasons.
const (
	// HoldUnpaid: the plan is unpaid.
	HoldUnpaid = "unpaid"
	// HoldEnded: the team's plan has ended.
	HoldEnded = "ended"
)

// ReasonWorkspaceHeld is the reason of a refusal while the workspace is
// held (409).
const ReasonWorkspaceHeld = "workspace_held"

// HoldText is what a refusal says, and a visitor of an app reads, while
// the workspace is held for reason; "" for no hold.
func HoldText(reason string) string {
	switch reason {
	case HoldUnpaid:
		return "This workspace is stopped because the plan is unpaid. A team admin can update the card in Billing."
	case HoldEnded:
		return "This team's plan has ended. A team admin can choose a plan in Billing."
	}
	return ""
}

// initHold reads the hold saved in the store.
func (g *Gateway) initHold() error {
	hold, err := g.store.Hold()
	if err != nil {
		return fmt.Errorf("read the workspace hold: %w", err)
	}
	g.hold.Store(&hold)
	return nil
}

// Hold is the workspace hold in force: "", HoldUnpaid or HoldEnded.
func (g *Gateway) Hold() string {
	if p := g.hold.Load(); p != nil {
		return *p
	}
	return ""
}

// refuseHeld is the refusal of a start, restart, wake, install or deploy
// while the workspace is held, or nil when it is not.
func (g *Gateway) refuseHeld() error {
	text := HoldText(g.Hold())
	if text == "" {
		return nil
	}
	return refuseFor(ReasonWorkspaceHeld, http.StatusConflict, "%s", text)
}

// holdBlocks reports whether a queue request starts or deploys something
// a hold keeps off: any building block, app or template request but a
// remove, and any upgrade of Hatchyard, whose hatchyard upgrade can
// restart apps. Backups, restores and policy requests go on.
func holdBlocks(in InstallInput) bool {
	switch in.Kind {
	case "", "bundle", "recipe", "template":
		// A remove takes nothing new; routes only apply who can reach
		// what already runs.
		return in.Action != "remove" && in.Action != RoutesAction
	case "upgrade":
		return true
	}
	return false
}

// checkHold checks a policy request that sets hold: it must be alone, and
// unpaid, ended or "".
func checkHold(set map[string]string, hold string) error {
	if len(set) != 1 {
		return refuse(http.StatusBadRequest, "hold must be alone in its request: it takes effect at once in the gateway, while the other settings are applied by the agent on the server, so it is not mixed with retain_days, visible_days, max_size or cookie_zone. Send those in a request of their own")
	}
	switch hold {
	case "", HoldUnpaid, HoldEnded:
		return nil
	}
	return refuse(http.StatusBadRequest, `hold must be unpaid, ended, or "" to clear it`)
}

// applyHold saves and applies a checked hold request, and records it as a
// policy request that is already done: the agent is never handed it. Holds
// ctlMu, so no start or queued request slips in under the old value.
func (g *Gateway) applyHold(ctx context.Context, keyName string, in InstallInput) (InstallRequest, error) {
	if utf8.RuneCountInString(in.RequestedBy) > maxRequestedBy {
		return InstallRequest{}, refuse(http.StatusBadRequest, "requested_by must be at most %d characters", maxRequestedBy)
	}
	hold := in.Set[PolicyHold]
	g.ctlMu.Lock()
	defer g.ctlMu.Unlock()
	if err := g.store.SetHold(hold); err != nil {
		return InstallRequest{}, fmt.Errorf("the hold could not be saved: %w", err)
	}
	g.hold.Store(&hold)
	at := g.now().UTC()
	msg := "The workspace hold is off: apps may be started again."
	if hold != "" {
		msg = "The workspace is held (" + hold + "): no app is started, restarted, installed or deployed until the hold is cleared."
	}
	r := InstallRequest{
		ID: randomHex(16), Nonce: randomHex(16), Kind: "policy", Action: PolicyAction, Bundle: PolicyBundle,
		Set: map[string]string{PolicyHold: hold}, RequestedBy: scrubText(in.RequestedBy, maxRequestedBy), KeyName: keyName,
		State: "done", CreatedAt: at, UpdatedAt: at, FinishedAt: at, Message: msg,
	}
	if err := g.store.InsertInstallRequest(r); err != nil {
		return InstallRequest{}, fmt.Errorf("the hold is in force, but its request could not be recorded: %w", err)
	}
	// The insert does not take the finish and the message.
	if got, err := g.store.UpdateInstallRequest(r.ID, func(x *InstallRequest) error {
		x.FinishedAt, x.Message = at, msg
		return nil
	}); err == nil {
		r = got
	}
	g.auditInstall(ctx, keyName, "installs.create", r, fmt.Sprintf(`,"requested_by":%q`, r.RequestedBy))
	g.auditInstall(ctx, keyName, "installs.finish", r, "")
	slog.Default().InfoContext(ctx, "hold: the workspace hold changed", "kind", "hold", "hold", hold, "install", g.installID, "by", keyName)
	return g.withInstallID(r), nil
}

// serveHeld answers a visit of an app while the workspace is held: 503
// with no Retry-After (it does not come back by itself), a calm page for
// a browser's GET and the hold's sentence as plain text for anything else.
func serveHeld(w http.ResponseWriter, r *http.Request, text string) {
	if r.Method != http.MethodGet || !acceptsHTML(r) {
		http.Error(w, text, http.StatusServiceUnavailable)
		return
	}
	head, rest, _ := strings.Cut(text, ". ")
	if rest != "" {
		head += "."
	}
	writeCalmPage(w, head, head, rest)
}
