package console

// Template rows follow the gateway's apps. An AI installs and removes
// templates over MCP (templates.install, apps.remove), and the gateway runs
// those installs itself, so the console learns of them only from the apps
// it already reads for the overview: no extra gateway call.
//
//   - A template install the gateway lists that an AI made (its app has a
//     template and was created by an MCP key) and the console has no row
//     for gets a row marked as made by the AI, with the same states as the
//     console's own. Its state follows the app's on every read.
//   - A row whose app the gateway no longer has (not listed, or removed
//     with its data) is cleared, but only when two reads at least
//     templateGoneAfter apart both miss it; a read that lists it again
//     starts over. A read with no apps at all (a rebuilt server, a blip)
//     changes nothing.
//   - An install the console started for the workspace to run (from a
//     repository or uploaded files, sites_upload.go) has its row from the
//     start, and follows its app's state as an AI's does.
//
// Nothing here deletes anything on the gateway.

import (
	"context"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// templateGoneAfter is how long a template install's app must stay missing
// from its workspace's apps, over at least two reads, before its row is
// cleared.
const templateGoneAfter = 5 * time.Minute

// aiTemplateState is the row state of an AI's install whose app is in
// gateway state st: the same states the console's own installs have.
func aiTemplateState(st string) string {
	switch st {
	case "new", "installing":
		return "running"
	case "failed":
		return "failed"
	case "removing":
		return "removing"
	case "removed":
		return "removed"
	}
	// running, needs-setup, sleeping, stopped: installed.
	return "done"
}

// madeByAnAI says the gateway's app a is a template install an AI made
// over MCP.
func madeByAnAI(a gateway.App) bool {
	return a.Template != "" && strings.HasPrefix(a.CreatedBy, "mcp:") && isInstallID(a.ID)
}

// appHeld says the gateway still holds app a: listed, and not removed with
// its data.
func appHeld(a gateway.App) bool { return !(a.State == "removed" && !a.DataKept) }

// syncTemplateRows brings the team's template rows for workspace in in line
// with apps, the gateway's apps as the overview just read them.
func (s *Server) syncTemplateRows(ctx context.Context, in *Install, apps []gateway.App) {
	if len(apps) == 0 {
		return
	}
	rows, err := s.store.TemplateInstalls(in.TeamID, in.InstallID)
	if err != nil {
		s.log.ErrorContext(ctx, "templates: the workspace's template installs could not be read", "install_id", in.ID, "err", err)
		return
	}
	now := s.now()
	held := map[string]gateway.App{}
	for _, a := range apps {
		if appHeld(a) {
			held[a.ID] = a
		}
	}
	known := map[string]bool{}
	for _, ti := range rows {
		known[ti.AppID] = true
		if a, ok := held[ti.AppID]; ok {
			s.tmplGoneMiss.forget(ti.ID)
			if st := aiTemplateState(a.State); workspaceRuns(ti.MadeBy) && st != ti.State {
				if err := s.store.SetAITemplateState(ti.ID, st, now); err != nil {
					s.log.WarnContext(ctx, "templates: an AI's install's state could not be recorded", "install_id", in.ID, "template_install", ti.ID, "err", err)
				}
			}
			continue
		}
		// The console's own install is the runner's while it runs, and a
		// removed one is the record of its remove.
		if !workspaceRuns(ti.MadeBy) && ti.State != "done" && ti.State != "failed" {
			continue
		}
		if since := s.tmplGoneMiss.note(ti.ID, ti.AppID, now); now.Sub(since) < templateGoneAfter {
			continue
		}
		s.tmplGoneMiss.forget(ti.ID)
		if err := s.store.ClearTemplateInstall(ti.ID, ti.State); err != nil {
			continue
		}
		if !workspaceRuns(ti.MadeBy) {
			// What the console kept for the app: its credentials' hold on
			// the vault, and its record.
			if creds, err := s.store.AppCreds(ti.TeamID, ti.StackID, ti.AppID); err == nil {
				for _, c := range creds {
					_ = s.vault.ReleaseApp(ctx, ti.TeamID, c.CredentialID, appRef(ti.StackID, ti.AppID))
				}
			}
			_ = s.store.SetAppCreds(ti.TeamID, ti.StackID, ti.AppID, nil)
		}
		if ti.MadeBy != madeByAI {
			// The console recorded the app as the team's (an install it
			// started for the workspace has no credentials).
			_ = s.store.DeleteStackApp(ti.TeamID, ti.StackID, ti.AppID)
		}
		s.audit(0, "template_install_cleared", "stack "+ti.StackID+" install "+ti.ID+": the workspace no longer has it")
	}
	for _, a := range apps {
		if known[a.ID] || !madeByAnAI(a) || !appHeld(a) {
			continue
		}
		ti := templateInstall{ID: newTemplateID(), TeamID: in.TeamID, StackID: in.InstallID, StackURL: in.URL, StackPin: in.PinIP, InstallRow: in.ID,
			Template: shorten(a.Template), Name: shorten(a.Name), AppID: a.ID, PlanJSON: `{}`, State: aiTemplateState(a.State),
			CreatedAt: now, UpdatedAt: now, MadeBy: madeByAI}
		if !a.CreatedAt.IsZero() {
			ti.CreatedAt = a.CreatedAt
		}
		if err := s.store.InsertTemplateInstall(ti, nil); err != nil {
			// A row of that name the console still holds: the next read
			// tries again once it is gone.
			s.log.WarnContext(ctx, "templates: an AI's install could not be recorded", "install_id", in.ID, "err", err)
			continue
		}
		s.audit(0, "template_install_seen", "stack "+in.InstallID+" install "+ti.ID+": made by an AI over MCP")
	}
}
