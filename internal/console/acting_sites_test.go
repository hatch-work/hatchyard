package console

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

// actingMethods are the client methods for the routes that take acting
// (gateway/client/acting.go).
var actingMethods = []string{"QueueInstall", "PatchAppEnv", "UseAppEnvVersion", "UpgradeApp", "DeleteApp", "PutAppCredential",
	"SetAppAllow", "SetAppAccess", "SetAppMemberAccess", "AddAppMembers", "RemoveAppMembers", "SetAppRoles", "SetAppSleep",
	"StartTemplateInstall", "StartTemplateInstallFiles"}

// actingSites is every console function that calls one of
// actingMethods, by "file func", and how it sends acting:
//   - "person": a person's install page (withInstall puts the Acting on
//     the request), or the function attaches it itself; a test shows it
//     arrives (acting_test.go);
//   - anything else: the console acting for itself, with the reason.
var actingSites = map[string]string{
	"appdoor.go reachPeople":           "person",
	"appdoor.go reachWho":              "person",
	"appenv.go appEnvSave":             "person",
	"appenv.go appEnvUse":              "person",
	"appreach.go appReach":             "person",
	"apps_flow.go appCreate":           "person",
	"apps_flow.go appForget":           "person",
	"apps_flow.go execPush":            "person",
	"apps_flow.go queueApp":            "person",
	"apps_flow.go credentialRevoke":    "person",
	"appsignin.go appRoles":            "person",
	"domains.go redeployFor":           "person", // from the domain pages; the DNS sweep (domains_point.go) calls it without one
	"market.go queueRequest":           "person",
	"sites_upload.go templateFromRepo": "person",
	"sites_upload.go templateUpload":   "person",

	"apps_flow.go undoCreate":           "own: taking back an app that never went live (WithoutActing)",
	"backups.go queueBackup":            "own: a backup or restore changes nothing that runs (WithoutActing)",
	"access_requests.go addToApp":       "own: a front-door access request, which takes effect at once (the contract's known limit)",
	"access_requests.go removeFromApp":  "own: access that ended, taken away at once",
	"door_members.go dropFromServer":    "own: a member removed from the team loses access at once",
	"templates_blocks.go stepBlock":     "own: the console's template runner (change queue 1b's part)",
	"templates_run.go stepCluster":      "own: the console's template runner (change queue 1b's part)",
	"templates_run.go stepForget":       "own: the console's template runner (change queue 1b's part)",
	"templates_run.go stepUncluster":    "own: the console's template runner (change queue 1b's part)",
	"templates_stack.go stepApp":        "own: the console's template runner (change queue 1b's part)",
	"templates_stack.go stepForgetApps": "own: the console's template runner (change queue 1b's part)",
	"templates_stack.go stepUnapp":      "own: the console's template runner (change queue 1b's part)",
	"testrun_apps.go removeTestApp":     "own: the site admins' test runs",
	"testrun_apps.go testApp":           "own: the site admins' test runs",
}

// Every call of an acting method is in actingSites: a new one fails here
// until it is classed, so none goes out as the operator's by mistake.
func TestActingSitesAreAllKnown(t *testing.T) {
	fs := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fs, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fd, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if se, ok := c.Fun.(*ast.SelectorExpr); ok && slices.Contains(actingMethods, se.Sel.Name) {
						site := name + " " + fd.Name.Name
						seen[site] = true
						if _, ok := actingSites[site]; !ok {
							t.Errorf("%s calls %s and is not in actingSites: send acting for a person, or class it as the console's own", site, se.Sel.Name)
						}
					}
				}
				return true
			})
		}
	}
	for site := range actingSites {
		if !seen[site] {
			t.Errorf("actingSites lists %s, which calls no acting method any more", site)
		}
	}
}
