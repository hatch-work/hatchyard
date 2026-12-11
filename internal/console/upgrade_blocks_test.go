package console

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// blockUpgradeEnv is an ordered server on v0.3.14 that was sent the upgrade
// to the pin, and the site admin who ordered it.
func blockUpgradeEnv(t *testing.T) (*orderEnv, *browser, string) {
	t.Helper()
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.71")
	id := b.mustOrder("Blocks server")
	if rec := e.register(e.do.tokenOf(t, 0), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	e.gw.setUpgradeInfo("v0.3.14", "")
	e.srv.syncUpgradesOnce(context.Background())
	if n := len(upgradeRequestsSent(e.gw)); n != 1 {
		t.Fatalf("%d upgrade requests, want 1", n)
	}
	return e, b, e.order(acct, id).InstallRow
}

// finishUpgradeWithBlocks ends the open upgrade done, with blocks as the
// agent reported them (nil as an old gateway does), and puts the server
// on the pin.
func finishUpgradeWithBlocks(e *orderEnv, blocks []gateway.BlockUpgrade) {
	e.gw.mu.Lock()
	for i := range e.gw.requests {
		if e.gw.requests[i].Kind == "upgrade" && e.gw.requests[i].State != "done" {
			e.gw.requests[i].Blocks = blocks
		}
	}
	e.gw.mu.Unlock()
	endUpgradeRequests(e.gw, "done", "", e.srv.now())
	e.gw.setUpgradeInfo(upgradePinTest, "")
	e.srv.syncUpgradesOnce(context.Background())
}

// blockProblems are the open block upgrade problems.
func blockProblems(t *testing.T, e *orderEnv) []consoleProblem {
	t.Helper()
	ps, err := e.srv.store.OpenProblems()
	if err != nil {
		t.Fatal(err)
	}
	var out []consoleProblem
	for _, p := range ps {
		if p.Kind == problemBlockUpgrade {
			out = append(out, p)
		}
	}
	return out
}

// blockAudits are the audit rows about block upgrades.
func blockAudits(t *testing.T, e *orderEnv) []string {
	t.Helper()
	rows, err := e.srv.store.db.Query(`SELECT detail FROM audit WHERE action = 'block_upgrade_incomplete'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

const blockLineGitea = "Gitea stayed on version 1.22.6 revision 5; its upgrade to 1.23.1 revision 6 didn't finish. The Hatchyard team has been told."

// A done upgrade with a block left behind shows one line on the workspace
// page, raises one problem with the gateway's message and writes one audit
// row, however many sweeps read it. A later upgrade that leaves nothing
// behind takes the line away and clears the problem.
func TestBlockUpgradeFailedShown(t *testing.T) {
	e, b, row := blockUpgradeEnv(t)
	finishUpgradeWithBlocks(e, []gateway.BlockUpgrade{
		{Bundle: "argocd", From: "2.13.0 revision 3", To: "2.14.0 revision 4", State: "upgraded"},
		{Bundle: "gitea", From: "1.22.6 revision 5", To: "1.23.1 revision 6", State: "failed", Message: "the gitea upgrade timed out; run hatchyard upgrade again"},
		{Bundle: "notes-store", From: "1.0.0 revision 1", To: "1.1.0 revision 2", State: "failed", Message: "the notes-store chart was refused"},
	})
	e.srv.syncUpgradesOnce(context.Background())
	body := plainText(b.do("GET", "/installs/"+row, nil).Body.String())
	if !strings.Contains(body, blockLineGitea) ||
		!strings.Contains(body, "notes-store stayed on version 1.0.0 revision 1; its upgrade to 1.1.0 revision 2 didn't finish. The Hatchyard team has been told.") {
		t.Fatalf("the workspace page has no line for the blocks left behind: %s", body)
	}
	if strings.Contains(body, "ArgoCD stayed") {
		t.Fatalf("an upgraded block is shown: %s", body)
	}
	for _, w := range []string{"droplet", "bundle", "failed", "down"} {
		for _, l := range e.srv.blockUpgradeLines(row) {
			if strings.Contains(strings.ToLower(l), w) {
				t.Errorf("the line %q says %q", l, w)
			}
		}
	}
	ps := blockProblems(t, e)
	if len(ps) != 1 || !strings.Contains(ps[0].Detail, "the gitea upgrade timed out; run hatchyard upgrade again") ||
		!strings.Contains(ps[0].Detail, "the notes-store chart was refused") || strings.Contains(ps[0].Detail, "argocd") || ps[0].TeamID == 0 {
		t.Fatalf("block problems: %+v", ps)
	}
	if a := blockAudits(t, e); len(a) != 1 || !strings.Contains(a[0], "gitea stayed on 1.22.6 revision 5") {
		t.Fatalf("audit rows: %q", a)
	}
	// A restart forgets the console's memory: the next sweep reads it
	// again, and raises and audits nothing more.
	e.srv.upgrades.mu.Lock()
	e.srv.upgrades.blocks = nil
	e.srv.upgrades.mu.Unlock()
	e.srv.syncUpgradesOnce(context.Background())
	if body := plainText(b.do("GET", "/installs/"+row, nil).Body.String()); !strings.Contains(body, blockLineGitea) {
		t.Fatalf("the line is gone after a restart: %s", body)
	}
	if n, a := len(blockProblems(t, e)), blockAudits(t, e); n != 1 || len(a) != 1 {
		t.Fatalf("%d problems and %d audit rows after a restart, want 1 and 1", n, len(a))
	}
	// A later upgrade, whoever sent it, upgrades everything.
	e.gw.mu.Lock()
	later := e.srv.now().Add(1)
	e.gw.requests = append(e.gw.requests, gateway.InstallRequest{ID: "req-later", Kind: "upgrade", State: "done", Version: upgradePinTest, CreatedAt: later,
		FinishedAt: later, Blocks: []gateway.BlockUpgrade{{Bundle: "gitea", From: "1.22.6 revision 5", To: "1.23.1 revision 6", State: "upgraded"}}})
	e.gw.mu.Unlock()
	e.srv.syncUpgradesOnce(context.Background())
	if body := plainText(b.do("GET", "/installs/"+row, nil).Body.String()); strings.Contains(body, "stayed on version") {
		t.Fatalf("the line stays after a later upgrade: %s", body)
	}
	if ps := blockProblems(t, e); len(ps) != 0 {
		t.Fatalf("problems after a later upgrade: %+v", ps)
	}
}

// Every block upgraded, or a gateway that sends no blocks: nothing more
// than before.
func TestBlockUpgradeQuiet(t *testing.T) {
	for name, blocks := range map[string][]gateway.BlockUpgrade{
		"all upgraded": {{Bundle: "gitea", From: "1.22.6 revision 5", To: "1.23.1 revision 6", State: "upgraded"}},
		"no blocks":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			e, b, row := blockUpgradeEnv(t)
			finishUpgradeWithBlocks(e, blocks)
			body := plainText(b.do("GET", "/installs/"+row, nil).Body.String())
			if strings.Contains(body, "stayed on version") || strings.Contains(body, "Hatchyard team has been told") {
				t.Fatalf("the workspace page shows a block line: %s", body)
			}
			if ps := blockProblems(t, e); len(ps) != 0 {
				t.Fatalf("problems: %+v", ps)
			}
			if a := blockAudits(t, e); len(a) != 0 {
				t.Fatalf("audit rows: %q", a)
			}
			if p := upgradeProblem(t, e, row); p != nil {
				t.Fatalf("an upgrade problem: %+v", p)
			}
			if n := len(upgradeRequestsSent(e.gw)); n != 1 {
				t.Fatalf("%d upgrade requests, want 1", n)
			}
		})
	}
}
