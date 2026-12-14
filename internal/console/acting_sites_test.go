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
// (gateway/client/acting.go); TestActingMethodsMatchTheClient keeps it
// exact.
var actingMethods = []string{"QueueInstall", "PatchAppEnv", "UseAppEnvVersion", "UpgradeApp", "DeleteApp", "PutAppCredential",
	"SetAppAllow", "SetAppAccess", "SetAppMemberAccess", "AddAppMembers", "RemoveAppMembers", "SetAppRoles", "SetAppSleep",
	"StartTemplateInstall", "StartTemplateInstallFiles",
	// Requests of other kinds through POST /api/installs.
	"QueueCookieZone", "QueueHold", "QueueMaxSize", "QueuePark", "QueuePolicy", "QueuePolicySettings", "QueueRetainDays",
	"QueueUpgrade", "QueueVisibleDays"}

// actingSites is every console function that calls one of
// actingMethods, by "file func", and for whom it sends acting:
//   - "person": the signed-in member from a person's install page
//     (withInstall puts the Acting on the request), or the function
//     attaches it itself; acting_test.go shows it arrives;
//   - "member": a person, outside a request, with their role read then
//     (memberActing): a bought domain's deploy, a template run's steps;
//   - "own": the console's own work, {"operator":true} (asConsole), with
//     the reason.
//
// The guard in the fake gateway (guardActing) fails any test in which a
// call reaches one of these routes without acting.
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
	"market.go queueRequest":           "person",
	"sites_upload.go templateFromRepo": "person",
	"sites_upload.go templateUpload":   "person",
	"stopstart.go serverStop":          "person",
	"upgrade_button.go installUpgrade": "person",
	"backups.go queueBackup":           "person for a restore (an admin, after Confirm it's you); own for a backup",

	"domains.go redeployFor":            "member: who chose the bought domain's app (pointBought), or the person on the domain pages",
	"templates_blocks.go stepBlock":     "member: who runs the template install (templates_acting.go)",
	"templates_stack.go stepApp":        "member: who runs the template install",
	"templates_stack.go stepForgetApps": "member: who runs the template install",
	"templates_stack.go stepUnapp":      "member: who runs the template install",

	"apps_flow.go undoCreate":          "own: taking back an app that never went live",
	"access_requests.go addToApp":      "own: an approved access request takes effect at once (the contract's known limit); the approving admin is audited",
	"access_requests.go removeFromApp": "own: access that ended, taken away at once",
	"door_members.go dropFromServer":   "own: a member removed from the team loses access at once",
	"testrun_apps.go removeTestApp":    "own: the site admins' test runs",
	"testrun_apps.go testApp":          "own: the site admins' test runs",
	"calldays.go syncCallDays":         "own: the push of the team's call-record settings",
	"cookiezone.go syncCookieZone":     "own: the push of the console's sign-in cookie zone",
	"upgrade.go sendUpgrade":           "own: the console's upgrade of a server's Hatchyard",

	// change queue 1b's: templates_run.go is not this work's to edit.
	"templates_run.go stepCluster":   "1b: the template runner's cluster step",
	"templates_run.go stepForget":    "1b: the template runner's forget step",
	"templates_run.go stepUncluster": "1b: the template runner's uncluster step",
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

// actingMethods is exactly the client's exported methods that send acting:
// those that call act, doActing or withActingHeader, or another method of
// the client that does. A new route that takes acting cannot be left out
// of the list (and so of TestActingSitesAreAllKnown), nor a method that
// stopped sending it kept in it.
func TestActingMethodsMatchTheClient(t *testing.T) {
	dir := "../gateway/client"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fs := token.NewFileSet()
	calls := map[string][]string{} // each method or func: what it calls on the client
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fs, dir+"/"+name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fn := c.Fun.(type) {
				case *ast.SelectorExpr:
					calls[fd.Name.Name] = append(calls[fd.Name.Name], fn.Sel.Name)
				case *ast.Ident:
					calls[fd.Name.Name] = append(calls[fd.Name.Name], fn.Name)
				}
				return true
			})
		}
	}
	sends := map[string]bool{"act": true, "doActing": true, "withActingHeader": true}
	for changed := true; changed; {
		changed = false
		for fn, cs := range calls {
			if sends[fn] {
				continue
			}
			if slices.ContainsFunc(cs, func(c string) bool { return sends[c] }) {
				sends[fn], changed = true, true
			}
		}
	}
	var got []string
	for fn := range sends {
		if ast.IsExported(fn) && fn != "WithActing" && fn != "WithoutActing" && fn != "ActingFrom" && fn != "OperatorActing" && fn != "ActingRequired" {
			got = append(got, fn)
		}
	}
	slices.Sort(got)
	want := slices.Sorted(slices.Values(actingMethods))
	if !slices.Equal(got, want) {
		t.Errorf("the client's methods that send acting %v, actingMethods %v", got, want)
	}
}
