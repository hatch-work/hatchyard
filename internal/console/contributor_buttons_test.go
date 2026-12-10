package console

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// A contributor is shown no button they cannot use: no Finish setup in the
// workspace's apps or its Needs your input, no Add an app row, and no Open
// settings for a key only a team admin can reconnect. Admins and
// developers still see them.
func TestContributorSeesNoUnusableButtons(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f) // blog needs its setup
	ws := "/installs/" + f.conIn
	con := f.con.do("GET", ws, nil).Body.String()
	const finish = `#setup">Finish setup</a>`
	if strings.Contains(con, finish) {
		t.Error("a contributor's workspace page offers Finish setup")
	}
	if !strings.Contains(con, "Create the blog") {
		t.Error("a contributor's workspace page does not say what blog waits on")
	}
	if apps := f.con.do("GET", ws+"/apps", nil).Body.String(); strings.Contains(apps, finish) || strings.Contains(apps, "Add an app") {
		t.Error("a contributor's apps list offers Finish setup or Add an app")
	}
	if body := f.con.do("GET", "/workspaces", nil).Body.String(); strings.Contains(body, `">Finish setup</a>`) {
		t.Error("a contributor's team overview offers Finish setup")
	}
	dev := f.dev.do("GET", ws, nil).Body.String()
	if !strings.Contains(dev, finish) {
		t.Error("a developer's workspace page lacks Finish setup")
	}
	if apps := f.dev.do("GET", ws+"/apps", nil).Body.String(); !strings.Contains(apps, finish) || !strings.Contains(apps, "Add an app") {
		t.Error("a developer's apps list lacks Finish setup or Add an app")
	}

	// The key to-do: text for everyone, the button for team admins only.
	in, err := f.e.store.Install(teamOf(t, f.e, f.adminID), f.adminIn)
	if err != nil {
		t.Fatal(err)
	}
	reach := &reachNote{Text: "Hatchyard can't reach this workspace with its key.", NeedsInput: true}
	for who, b := range map[string]*browser{"contributor": f.con, "developer": f.dev, "admin": f.admin} {
		r := httptest.NewRequest("GET", ws, nil)
		for _, c := range b.cookies {
			r.AddCookie(c)
		}
		st := f.e.srv.loadSession(httptest.NewRecorder(), r)
		items := f.e.srv.inputItems(withState(r, st), &in, nil, reach)
		if len(items) == 0 || items[0].Todo != reach.Text {
			t.Fatalf("%s: the key to-do is missing: %+v", who, items)
		}
		if got := items[0].Button != ""; got != (who == "admin") {
			t.Errorf("%s: Open settings shown %v", who, got)
		}
	}
}
