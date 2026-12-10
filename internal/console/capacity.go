package console

// Room for new apps. A workspace holds as many apps as fit on its server;
// the gateway refuses new apps when they do not fit, or when they would
// pass its ceiling on apps (gateway.ReasonNoRoom, gateway.ReasonAppLimit).
//
// On a workspace we host, capacity is ours to handle: the customer never
// reads about CPU, memory, a bigger server or limits. They read that we
// are making room; a site admin reads the gateway's own sentence, and the
// problem is logged at Error, so it reaches Sentry and /admin/health. On a
// workspace the team runs, the gateway's sentence says what to do.

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// selfHostedLimitRaise replaces gateway.AppLimitRaise on a workspace the
// team runs: they are the operator.
const selfHostedLimitRaise = "Your gateway's app limit (HATCHYARD_MAX_APPS) can be raised."

// hostedNoRoom is what a customer reads when their workspace we host has
// no room for what (an app or a stack).
func hostedNoRoom(what string) string {
	return "There isn't room for " + what + " on this workspace yet. We've been told and are making room; please try again a little later."
}

// roomProblem is the answer to a gateway's room or app-limit refusal, and
// true; false for any other error. what is the app's or stack's name,
// apps the apps asked for (for the log).
func (s *Server) roomProblem(r *http.Request, in *Install, err error, what string, apps []string) (int, string, bool) {
	reason := client.Reason(err)
	if reason != gateway.ReasonNoRoom && reason != gateway.ReasonAppLimit {
		return 0, "", false
	}
	// The gateway refuses only an install being made, never a view.
	status, msg := s.capacityProblem(r, in, reason, client.RefusalText(err), what, apps, true)
	return status, msg, true
}

// capacityProblem words a capacity refusal (reason, in the gateway's
// words text) for the person asking, and logs it. attempt says an install
// was being made: on a workspace we host only that is logged at Error; a
// view (the stack form's preview) is logged at Info, so a page looked at
// again and again does not repeat the alert.
func (s *Server) capacityProblem(r *http.Request, in *Install, reason, text, what string, apps []string, attempt bool) (int, string) {
	ctx := r.Context()
	if s.hosted(ctx, in) {
		logMsg := "a hosted workspace has no room for new apps"
		if reason == gateway.ReasonAppLimit {
			logMsg = "a hosted workspace is at its limit of apps"
		}
		level := slog.LevelError
		if !attempt {
			level = slog.LevelInfo
		}
		s.logFrom(ctx).Log(ctx, level, logMsg, "kind", reason, "install_id", in.ID, "what", what, "apps", strings.Join(apps, ", "), "gateway_says", text)
		msg := hostedNoRoom(what)
		if st := stateOf(r); st.account != nil && st.account.Admin {
			msg += " For site admins: " + text
		}
		return http.StatusConflict, msg
	}
	s.logFrom(ctx).InfoContext(ctx, "a workspace refused new apps", "kind", reason, "install_id", in.ID, "what", what, "apps", strings.Join(apps, ", "))
	if reason == gateway.ReasonAppLimit {
		text = strings.Replace(text, gateway.AppLimitRaise, selfHostedLimitRaise, 1)
	}
	return http.StatusConflict, text
}
