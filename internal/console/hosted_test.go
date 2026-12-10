package console

import (
	"html/template"
	"net/http"
	"net/url"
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
		install := a.do("GET", "/installs/"+id+"/edit", nil).Body.String()
		if got := strings.Contains(install, "Installer agent"); got == hosted {
			t.Errorf("hosted=%v: the workspace settings show the installer agent: %v", hosted, got)
		}
		if hosted {
			makeSiteAdmin(t, e, "alice@example.test")
			if body := a.do("GET", "/installs/"+id+"/requests/pend1", nil).Body.String(); !strings.Contains(body, "For site admins: "+hint) {
				t.Error("hosted: a site admin does not see the agent hint")
			}
		}
	}
}

// An action the workspace refuses for its key: on a server we host the
// customer reads that we are on it; on one they run, the key words stay.
func TestHostedActionRefusedKey(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		// queueProblem: a building block from the Platform section.
		e, a, g, id := marketSetup(t)
		if hosted {
			markHosted(t, e, acctOf(t, e, "alice@example.test"), id)
		}
		g.bundles = nil
		g.refuse = http.StatusUnauthorized
		tok := a.csrf("/installs/" + id + "/market")
		body := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"gitea"}}).Body.String()
		if got := strings.Contains(body, template.HTMLEscapeString(hostedActionProblem)); got != hosted {
			t.Errorf("queue, hosted=%v: the calm words shown %v:\n%s", hosted, got, body)
		}
		if got := strings.Contains(body, "can&#39;t reach this workspace with its key"); got == hosted {
			t.Errorf("queue, hosted=%v: the key words shown %v", hosted, got)
		}

		// appGatewayProblem: an app's upgrade.
		f := newAppTeam(t)
		_, path := sleepyApp(t, f, "stats")
		if hosted {
			markHosted(t, f.e, f.adminID, f.adminIn)
		}
		f.g.mu.Lock()
		f.g.refuse = http.StatusUnauthorized
		f.g.mu.Unlock()
		body = f.admin.do("POST", path+"/requests", url.Values{"csrf": {f.admin.csrf(path)}, "action": {"upgrade"}}).Body.String()
		if got := strings.Contains(body, template.HTMLEscapeString(hostedActionProblem)); got != hosted {
			t.Errorf("app, hosted=%v: the calm words shown %v:\n%s", hosted, got, body)
		}
		if got := strings.Contains(body, "can&#39;t reach this workspace with its key"); got == hosted {
			t.Errorf("app, hosted=%v: the key words shown %v", hosted, got)
		}
	}
}
