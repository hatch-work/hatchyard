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
	"StartTemplateInstall", "StartTemplateInstallFiles", "WireAppEnv", "QueueInstallActing", "DeleteAppActing",
	"SetAppExtraHosts", "DeleteAppCredential", "PutSecret", "DeleteSecret", "SetBundleRoles",
	// Requests of other kinds through POST /api/installs.
	"QueueCookieZone", "QueueHold", "QueueMaxSize", "QueuePark", "QueuePolicy", "QueuePolicySettings", "QueueRetainDays",
	"QueueUpgrade", "QueueVisibleDays",
	// The private network's changes.
	"SetNetwork", "AddConnector", "RemoveConnector", "AddVPN", "RemoveVPN", "RemoveMemberVPNs", "NameOfficeTarget"}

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
	"appenv.go appEnvWire":             "person",
	"toolsignin.go toolRoles":          "person",
	"backups.go queueBackup":           "person for a restore (an admin, after Confirm it's you); own for a backup",
	// The private network's pages are the team's, not an install page's:
	// each change attaches the signed-in member itself (netAsMember).
	"network.go networkSwitch":          "person",
	"network.go networkAddConnector":    "person",
	"network.go networkRemoveConnector": "person",
	"network.go networkAddVPN":          "person (the device's owner is acting's member)",
	"network.go networkRevokeVPN":       "person",
	"network.go networkNameOffice":      "person",

	"domains.go redeployFor": "member: who chose the bought domain's app (pointBought), or the person on the domain pages",
	// The template runner's steps act for the run's person
	// (templates_acting.go): queueAsMember and deleteAsMember.
	"templates_acting.go queueAsMember":  "member: who runs the template install",
	"templates_acting.go deleteAsMember": "member: who runs the template install (stepForget, stepForgetApps)",
	"access_requests.go addToApp":        "member: the approving admin, with their role now",
	"domains.go applyDomainChange":       "member: as redeployFor (the person on the domain pages, the admin releasing a bought domain, or who chose its app in the sweep)",

	"apps_flow.go undoCreate":           "own: taking back an app that never went live",
	"access_requests.go removeFromApp":  "own: access that ended, taken away at once",
	"door_members.go dropFromServer":    "own: a member removed from the team loses access at once",
	"testrun_apps.go removeAppWithData": "own: the site admins' test runs and the hourly test customer",
	"canary.go steps1to7":               "own: the hourly test customer",
	"canary.go queue":                   "own: the hourly test customer",
	"canary.go membersOnly":             "own: the hourly test customer",
	"testrun_apps.go testApp":           "own: the site admins' test runs",
	"calldays.go syncCallDays":          "own: the push of the team's call-record settings",
	"cookiezone.go syncCookieZone":      "own: the push of the console's sign-in cookie zone",
	"stopstart.go serverStop":           "own: parking a server changes no released version; the admin is audited",
	"upgrade_button.go installUpgrade":  "own: the server's Hatchyard upgrade; the admin is audited",
	"upgrade.go sendUpgrade":            "own: the console's upgrade of a server's Hatchyard",
	"network.go revokeLeavers":          "own: VPN devices of people no longer on the team, found by a read (consoleOwn)",
	"network.go revokeMemberVPNs":       "own: a member removed from the team loses their VPN devices at once (consoleOwn)",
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
		if ast.IsExported(fn) && fn != "WithActing" && fn != "WithoutActing" && fn != "ActingFrom" && fn != "WithOperator" && fn != "ActingRoute" && fn != "ActingRequired" {
			got = append(got, fn)
		}
	}
	slices.Sort(got)
	want := slices.Sorted(slices.Values(actingMethods))
	if !slices.Equal(got, want) {
		t.Errorf("the client's methods that send acting %v, actingMethods %v", got, want)
	}
}
