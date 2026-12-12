package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/vault"
)

// needsOf is the Hatch token env for one of an app team's browsers.
func (f *appTeam) needsToken(t *testing.T, b *browser, acct int64, secret string) string {
	t.Helper()
	e := &tokenEnv{oidcEnv: &oidcEnv{testEnv: f.e, acct: acct}, secret: secret, b: b}
	return e.needsToken(b)
}

// bindNeed is the queue's item for a bind of cred to ref.
func bindNeed(t *testing.T, f *appTeam, cred, ref string) needItem {
	t.Helper()
	m, _ := f.e.store.MembershipOf(f.adminID)
	it, err := f.e.store.NeedBySourceRef(m.TeamID, sourceHatchyard, bindNeedRef(cred, ref))
	if err != nil {
		t.Fatalf("no queue item for the bind: %v", err)
	}
	return it
}

// A bind request puts an approval for the credential's owner in the queue;
// deciding it there decides the binding, and the Credentials page closes
// it, so the two never disagree.
func TestBindRequestIsAQueueApproval(t *testing.T) {
	f := newAppTeam(t)
	secret := f.e.addClient(oidcHatch)
	bossCred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", openAIKey("B"))
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {"ask:" + bossCred}})
	if code != http.StatusSeeOther {
		t.Fatalf("ask: %d %s", code, appID)
	}
	ref := appRef(gwInstallID, appID)
	it := bindNeed(t, f, bossCred, ref)
	if it.Kind != needApproval || it.State != needOpen || it.Source != sourceHatchyard || it.CreatedBy != f.devID ||
		len(it.Approvers) != 1 || it.Approvers[0] != f.adminID || it.Link != "/credentials" || it.Title != "Approve your credential for chat" {
		t.Fatalf("item %+v", it)
	}

	admin := f.needsToken(t, f.admin, f.adminID, secret)
	dev := f.needsToken(t, f.dev, f.devID, secret)
	path := "/api/needs/" + it.ID
	wantNeedsError(t, "developer decides", f.e.needsCall("POST", path+"/decide", dev, `{"decision":"approve"}`), http.StatusForbidden, "not_an_approver")
	// Only the console, its source, withdraws it: not Hatch.
	wantNeedsError(t, "hatch dismisses", f.e.needsCall("POST", path+"/dismiss", admin, `{"reason":"x"}`), http.StatusForbidden, "approval_not_closable")
	got := needOf(t, "approve", f.e.needsCall("POST", path+"/decide", admin, `{"decision":"approve"}`), http.StatusOK)
	if got.State != needApproved {
		t.Fatalf("decided %+v", got)
	}
	m, _ := f.e.store.MembershipOf(f.adminID)
	if b, err := f.e.srv.vault.BindingOf(t.Context(), m.TeamID, bossCred, ref); err != nil || b.State != vault.BindingActive {
		t.Fatalf("binding after the queue approved: %+v %v", b, err)
	}
	// The Credentials page agrees: nothing waits.
	if rec := f.admin.do("POST", "/credentials/"+bossCred+"/approve", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {ref}}); rec.Code != http.StatusNotFound {
		t.Fatalf("approving again on the page: %d", rec.Code)
	}
}

func TestBindDecidedOnThePageClosesTheItem(t *testing.T) {
	f := newAppTeam(t)
	secret := f.e.addClient(oidcHatch)
	bossCred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", openAIKey("B"))
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {"ask:" + bossCred}})
	if code != http.StatusSeeOther {
		t.Fatalf("ask: %d %s", code, appID)
	}
	ref := appRef(gwInstallID, appID)
	if rec := f.admin.do("POST", "/credentials/"+bossCred+"/decline", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {ref}}); rec.Code != http.StatusOK {
		t.Fatalf("decline: %d", rec.Code)
	}
	it := bindNeed(t, f, bossCred, ref)
	if it.State != needDeclined || it.ClosedBy != f.adminID {
		t.Fatalf("after the page declined: %+v", it)
	}
	// Asked again: the same item opens again.
	tok := f.dev.csrf("/installs/" + f.devIn + "/apps/" + appID)
	if rec := f.dev.do("POST", "/installs/"+f.devIn+"/apps/"+appID+"/credentials", url.Values{"csrf": {tok}, "cred.openai": {"ask:" + bossCred}}); rec.Code != http.StatusOK {
		t.Fatalf("ask again: %d %s", rec.Code, rec.Body.String())
	}
	again := bindNeed(t, f, bossCred, ref)
	if again.ID != it.ID || again.State != needOpen || again.ClosedBy != 0 {
		t.Fatalf("asked again: %+v", again)
	}
	if rec := f.admin.do("POST", "/credentials/"+bossCred+"/approve", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {ref}}); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d", rec.Code)
	}
	if it := bindNeed(t, f, bossCred, ref); it.State != needApproved || it.ClosedBy != f.adminID {
		t.Fatalf("after the page approved: %+v", it)
	}
	admin := f.needsToken(t, f.admin, f.adminID, secret)
	wantNeedsError(t, "decide after the page", f.e.needsCall("POST", "/api/needs/"+it.ID+"/decide", admin, `{"decision":"decline"}`), http.StatusConflict, "not_open")
	var events []string
	rows, err := f.e.store.db.Query(`SELECT action FROM needs_events WHERE item_id = ? ORDER BY id`, it.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		events = append(events, a)
	}
	if want := "create decide reopen decide"; strings.Join(events, " ") != want {
		t.Errorf("events %v, want %s", events, want)
	}
}

// A bind approval follows the vault when it is read: a request removed
// some other way (its app removed) closes it, and so does a binding
// approved directly. Asking again while approved does not reopen it.
func TestBindItemFollowsTheVault(t *testing.T) {
	f := newAppTeam(t)
	secret := f.e.addClient(oidcHatch)
	bossCred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", openAIKey("B"))
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {"ask:" + bossCred}})
	if code != http.StatusSeeOther {
		t.Fatalf("ask: %d %s", code, appID)
	}
	ref := appRef(gwInstallID, appID)
	it := bindNeed(t, f, bossCred, ref)
	m, _ := f.e.store.MembershipOf(f.adminID)
	if err := f.e.srv.vault.ReleaseApp(t.Context(), m.TeamID, bossCred, ref); err != nil {
		t.Fatal(err)
	}
	admin := f.needsToken(t, f.admin, f.adminID, secret)
	if l := listOf(t, f.e.needsCall("GET", "/api/needs", admin, "")); len(l) != 0 {
		t.Errorf("a gone request is still listed: %+v", l)
	}
	if got := needOf(t, "read", f.e.needsCall("GET", "/api/needs/"+it.ID, admin, ""), http.StatusOK); got.State != needDismissed || got.ClosedBy != nil || got.Reason == "" {
		t.Errorf("gone request %+v", got)
	}

	// Asked again and approved straight in the vault.
	tok := f.dev.csrf("/installs/" + f.devIn + "/apps/" + appID)
	if rec := f.dev.do("POST", "/installs/"+f.devIn+"/apps/"+appID+"/credentials", url.Values{"csrf": {tok}, "cred.openai": {"ask:" + bossCred}}); rec.Code != http.StatusOK {
		t.Fatalf("ask again: %d %s", rec.Code, rec.Body.String())
	}
	if it := bindNeed(t, f, bossCred, ref); it.State != needOpen {
		t.Fatalf("asked again: %+v", it)
	}
	adminM, _ := f.e.store.MembershipOf(f.adminID)
	if err := f.e.srv.vault.ApproveBind(t.Context(), adminM.vaultMember(), bossCred, ref); err != nil {
		t.Fatal(err)
	}
	if got := needOf(t, "read", f.e.needsCall("GET", "/api/needs/"+it.ID, admin, ""), http.StatusOK); got.State != needApproved || got.ClosedBy == nil {
		t.Errorf("approved in the vault: %+v", got)
	}
	// Asking while it is approved leaves the item closed.
	f.e.srv.needBindRequested(t.Context(), f.devMember(t), bossCred, ref, "chat")
	if it := bindNeed(t, f, bossCred, ref); it.State != needApproved {
		t.Errorf("asking while approved reopened it: %+v", it)
	}
}

func (f *appTeam) devMember(t *testing.T) vault.Member {
	t.Helper()
	m, err := f.e.store.MembershipOf(f.devID)
	if err != nil {
		t.Fatal(err)
	}
	return m.vaultMember()
}

// A request no longer waiting (withdrawn some other way) is closed when
// someone tries to decide it, and the decision is refused.
func TestBindDecideAfterRequestGone(t *testing.T) {
	f := newAppTeam(t)
	secret := f.e.addClient(oidcHatch)
	bossCred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", openAIKey("B"))
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {"ask:" + bossCred}})
	if code != http.StatusSeeOther {
		t.Fatalf("ask: %d %s", code, appID)
	}
	ref := appRef(gwInstallID, appID)
	it := bindNeed(t, f, bossCred, ref)
	m, _ := f.e.store.MembershipOf(f.adminID)
	if err := f.e.srv.vault.ReleaseApp(t.Context(), m.TeamID, bossCred, ref); err != nil {
		t.Fatal(err)
	}
	admin := f.needsToken(t, f.admin, f.adminID, secret)
	wantNeedsError(t, "gone", f.e.needsCall("POST", "/api/needs/"+it.ID+"/decide", admin, `{"decision":"approve"}`), http.StatusConflict, "request_gone")
	if it := bindNeed(t, f, bossCred, ref); it.State != needDismissed {
		t.Errorf("after the request went: %+v", it)
	}
	if _, err := f.e.srv.vault.BindingOf(t.Context(), m.TeamID, bossCred, ref); err == nil {
		t.Error("deciding a gone request made a binding")
	}
}
