package console

import (
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// markHosted records an order for the install row: the console ordered
// its server, so we look after it.
func markHosted(t *testing.T, e *testEnv, accountID int64, installRow string) {
	t.Helper()
	now := ts(e.clock.Now())
	if _, err := e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, install_row, created_at, updated_at)
		VALUES (?, ?, ?, 'Hosted box', 'ready', ?, 'nyc3', 's-2vcpu-4gb', 'ubuntu-24-04-x64', ?, ?, ?)`,
		strings.Repeat("e", 32), accountID, teamOf(t, e, accountID), now, installRow, now, now); err != nil {
		t.Fatal(err)
	}
}

// On a server we host, a key the workspace no longer accepts is ours to
// fix: the customer reads the calm line, a site admin the detail.
func TestHostedRefusedKeyIsCalm(t *testing.T) {
	f := newAppTeam(t)
	markHosted(t, f.e, f.adminID, f.adminIn)
	f.g.mu.Lock()
	f.g.key = "a key the console does not hold"
	f.g.mu.Unlock()
	path := "/installs/" + f.adminIn + "/apps"
	body := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, `<p class="hint" role="status">`+settingUpProblem+`</p>`) {
		t.Errorf("hosted, refused key: no calm line:\n%s", body)
	}
	for _, bad := range []string{"Needs your input", "operator key", `class="error"`} {
		if strings.Contains(body, bad) {
			t.Errorf("hosted, refused key: the customer reads %q", bad)
		}
	}
	makeSiteAdmin(t, f.e, "boss@example.test")
	if body := f.admin.do("GET", path, nil).Body.String(); !strings.Contains(body, "For site admins: the gateway refused the operator key.") {
		t.Error("hosted, refused key: a site admin does not see the detail")
	}
}

// The other team's order does not make a workspace hosted.
func TestInstallOrderedIsScopedByTeam(t *testing.T) {
	f := newAppTeam(t)
	markHosted(t, f.e, f.adminID, f.adminIn)
	team := teamOf(t, f.e, f.adminID)
	if ok, err := f.e.store.InstallOrdered(team, f.adminIn); err != nil || !ok {
		t.Fatalf("own team: %v %v", ok, err)
	}
	if ok, err := f.e.store.InstallOrdered(team+1000, f.adminIn); err != nil || ok {
		t.Fatalf("another team: %v %v", ok, err)
	}
}

// An agent that does not report is the customer's to look after only on
// a server they run. On one we host they read the request as setting up;
// a site admin reads the hint.
func TestAgentHintsHostedOrSelfHosted(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		e, a, g, id := marketSetup(t)
		acct := acctOf(t, e, "alice@example.test")
		if hosted {
			markHosted(t, e, acct, id)
		}
		now := e.clock.Now()
		g.requests = []gateway.InstallRequest{{ID: "pend1", Action: "add", Bundle: "jenkins", State: "pending", CreatedAt: now, UpdatedAt: now}}
		e.clock.Advance(3 * time.Minute)
		const hint = "No agent has picked this up yet. On the box, run: sudo hatchyard agent install"
		body := a.do("GET", "/installs/"+id+"/requests/pend1", nil).Body.String()
		if got := strings.Contains(body, hint); got == hosted {
			t.Errorf("hosted=%v: the customer sees the agent hint: %v", hosted, got)
		}
		install := a.do("GET", "/installs/"+id, nil).Body.String()
		if got := strings.Contains(install, "Installer agent"); got == hosted {
			t.Errorf("hosted=%v: the server page shows the installer agent: %v", hosted, got)
		}
		if hosted {
			makeSiteAdmin(t, e, "alice@example.test")
			if body := a.do("GET", "/installs/"+id+"/requests/pend1", nil).Body.String(); !strings.Contains(body, "For site admins: "+hint) {
				t.Error("hosted: a site admin does not see the agent hint")
			}
		}
	}
}
