package console

import (
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// An app keeps its state while a change of it is open; its page says the
// change waits or when it goes live, and links to it. An app still being
// added says "Waits for approval" or "Goes live at …". The Overview's
// rail says how many changes wait and when the next goes live.
func TestChangeLinesOnAppAndOverview(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	at := time.Date(2027, 1, 4, 9, 0, 0, 0, time.UTC) // a Monday
	f.g.addChange(model.Change{Number: 1, Kind: model.ChangeKindCode, State: model.ChangeWaitingApproval, AppName: "crm", Summary: "x",
		RequestedBy: model.ChangeActor{Member: "424242"}, ApproverSet: model.ChangeApproversAny})
	f.g.addChange(model.Change{Number: 2, Kind: model.ChangeKindInstall, State: model.ChangeScheduled, AppName: "stats", Summary: "y",
		GoesLiveAt: at, RequestedBy: model.ChangeActor{Member: "424242"}, ApproverSet: model.ChangeApproversAny})
	// Listed first (newest), with no time yet: it must not hide the next.
	f.g.addChange(model.Change{Number: 4, Kind: model.ChangeKindCode, State: model.ChangeScheduled, AppName: "shop", Summary: "w",
		RequestedBy: model.ChangeActor{Member: "424242"}, ApproverSet: model.ChangeApproversAny})
	f.g.addChange(model.Change{Number: 3, Kind: model.ChangeKindCode, State: model.ChangeLive, AppName: "blog", Summary: "z",
		RequestedBy: model.ChangeActor{Member: "424242"}, ApproverSet: model.ChangeApproversAny})

	crm := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("1"), nil).Body.String()
	assertChangePage(t, "crm", crm, "Running", "A change waits for approval")
	assertHas(t, "crm", crm, `href="/installs/`+f.devIn+`/changes/1"`)
	stats := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("3"), nil).Body.String()
	assertChangePage(t, "stats", stats, "Setting up", "Goes live at Mon 4 Jan 09:00")
	if blog := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("2"), nil).Body.String(); strings.Contains(blog, "data-change-line") {
		t.Error("an app with no open change has a change line")
	}
	over := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	line := between(over, "data-open-changes", "</p>")
	for _, want := range []string{"1 change waits for approval", "2 approved changes go live, the next Mon 4 Jan 09:00", `href="/installs/` + f.devIn + `/changes"`} {
		if !strings.Contains(line, want) {
			t.Errorf("the rail line lacks %q: %s", want, line)
		}
	}
	// A workspace older than the change queue shows no line.
	f.g.mu.Lock()
	f.g.chg.none = true
	f.g.mu.Unlock()
	if over := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String(); strings.Contains(over, "data-open-changes") {
		t.Error("a line without a queue")
	}
}
