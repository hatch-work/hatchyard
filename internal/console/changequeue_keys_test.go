package console

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// keyChangeForm posts the Keys page's change form for key name as b.
func keyChangeForm(b *browser, f *appTeam, name string, form url.Values) *httpResult {
	form.Set("csrf", b.csrf("/installs/"+f.adminIn+"/keys"))
	rec := b.do("POST", "/installs/"+f.adminIn+"/keys/"+name+"/changes", form)
	return &httpResult{code: rec.Code, body: rec.Body.String()}
}

// A new key records the admin who made it as its owner.
func TestKeyOwnerOnCreate(t *testing.T) {
	f := newAppTeam(t)
	if rec := f.admin.createKey(f.adminIn, "claude-laptop", gateway.ScansReportGrant); rec.Code != http.StatusOK {
		t.Fatalf("create: %d", rec.Code)
	}
	ps := f.g.keyPatches()
	if len(ps) != 1 || ps[0].Name != "claude-laptop" || ps[0].Patch.Owner == nil || *ps[0].Patch.Owner != subjectOf(f.adminID) || ps[0].Patch.ChangeMode != nil {
		t.Fatalf("patches %+v", ps)
	}
}

// The sweep fills in the owner of an older key from the console's audit,
// once: also a key made by a member who has since left, and a key whose
// row is older than 500 others. A key nobody here made, and a platform
// key, are left without one; the first is logged once and the Keys page
// asks an admin to set who acts for it.
func TestKeyOwnerBackfill(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.bundles = append(f.g.bundles, gateway.Bundle{Name: "jenkins"})
	f.g.keys = append(f.g.keys, gateway.Key{Name: "old-laptop", Grants: []string{"gitea:read"}}, gateway.Key{Name: "box-made", Grants: []string{"gitea:read"}},
		gateway.Key{Name: "owned", Grants: []string{"gitea:read"}, Owner: "77"}, gateway.Key{Name: "left-laptop", Grants: []string{"gitea:read"}},
		gateway.Key{Name: "jenkins-abc", Grants: []string{"gitea:read"}})
	f.g.mu.Unlock()
	f.e.srv.audit(f.adminID, "key_created", "install "+f.adminIn+" key old-laptop")
	f.e.srv.audit(f.adminID, "key_created", "install "+f.adminIn+" key owned")
	// The developer made a key (when they were an admin), then 600 more
	// keys were made, then they left the team.
	f.e.srv.audit(f.devID, "key_created", "install "+f.adminIn+" key left-laptop")
	for i := range 600 {
		f.e.srv.audit(f.adminID, "key_created", "install "+f.adminIn+" key gone-"+itoa(int64(i)))
	}
	if _, err := f.e.store.RemoveMember(settingsTeam(t, f), f.devID, f.e.srv.now()); err != nil {
		t.Fatal(err)
	}
	f.e.srv.syncChangePolicies(context.Background())
	got := map[string]string{}
	for _, p := range f.g.keyPatches() {
		got[p.Name] = *p.Patch.Owner
	}
	if len(got) != 2 || got["old-laptop"] != subjectOf(f.adminID) || got["left-laptop"] != subjectOf(f.devID) {
		t.Fatalf("owners %v", got)
	}
	f.e.srv.syncChangePolicies(context.Background())
	if n := len(f.g.keyPatches()); n != 2 {
		t.Fatalf("again: %d patches", n)
	}
	if n := strings.Count(f.e.log.String(), "a key has no owner and the console did not make it"); n != 1 {
		t.Fatalf("logged %d times", n)
	}
	// The audit was read once in full; a later sweep reads only newer
	// rows, and still finds a maker written since.
	f.e.srv.keyMakersMemo.mu.Lock()
	read := f.e.srv.keyMakersMemo.byIn[f.adminIn]
	f.e.srv.keyMakersMemo.mu.Unlock()
	if read.upTo == 0 || len(read.makers) < 600 {
		t.Fatalf("memo upTo %d, %d makers", read.upTo, len(read.makers))
	}
	if got, _, err := f.e.store.keyMakers(settingsTeam(t, f), installOf(t, f), read.upTo); err != nil || len(got) != 0 {
		t.Fatalf("nothing new: %v %v", got, err)
	}
	page := html.UnescapeString(f.admin.do("GET", "/installs/"+f.adminIn+"/keys", nil).Body.String())
	if cell := between(page, `data-key-changes="box-made"`, `</td>`); !strings.Contains(cell, changeOwnerUnknown) {
		t.Errorf("box-made: %s", cell)
	}
	if cell := between(page, `data-key-changes="left-laptop"`, `</td>`); !strings.Contains(cell, changeOwnerGone) {
		t.Errorf("left-laptop: %s", cell)
	}
	// A maker written after the full read is found by the next sweep.
	f.e.srv.audit(f.adminID, "key_created", "install "+f.adminIn+" key box-made")
	f.e.srv.syncChangePolicies(context.Background())
	if ps := f.g.keyPatches(); len(ps) != 3 || ps[2].Name != "box-made" || *ps[2].Patch.Owner != subjectOf(f.adminID) {
		t.Fatalf("patches %+v", ps)
	}
}

// An admin sets who acts for a key: only a member of the team.
func TestKeyOwnerSet(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.keys = append(f.g.keys, gateway.Key{Name: "box-made", Grants: []string{"gitea:read"}})
	f.g.mu.Unlock()
	base := url.Values{"change_mode": {model.ChangeModeAdmin}, "change_approver_set": {model.ChangeApproversAny}}
	bad := url.Values{"owner": {"424242"}}
	for k, v := range base {
		bad[k] = v
	}
	if res := keyChangeForm(f.admin, f, "box-made", bad); res.code != http.StatusBadRequest {
		t.Fatalf("stranger: %d", res.code)
	}
	good := url.Values{"owner": {subjectOf(f.devID)}}
	for k, v := range base {
		good[k] = v
	}
	if res := keyChangeForm(f.admin, f, "box-made", good); res.code != http.StatusOK {
		t.Fatalf("set: %d", res.code)
	}
	ps := f.g.keyPatches()
	if len(ps) != 1 || ps[0].Patch.Owner == nil || *ps[0].Patch.Owner != subjectOf(f.devID) {
		t.Fatalf("patches %+v", ps)
	}
	var detail string
	f.e.store.db.QueryRow(`SELECT detail FROM audit WHERE action = 'key_changes_set'`).Scan(&detail)
	if !strings.HasSuffix(detail, " owner "+subjectOf(f.devID)) {
		t.Fatalf("audit %q", detail)
	}
	if n := f.auditCount("key_changes_set", detail); n != 1 {
		t.Fatalf("%d audit rows with the owner", n)
	}
}

// An admin sets how an AI key's changes are decided after a recent
// sign-in: the gateway gets the whole setting, and the page says it.
func TestKeyChangeMode(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.keys = append(f.g.keys, gateway.Key{Name: "claude-laptop", Grants: []string{"sites:publish"}, Owner: subjectOf(f.adminID), ChangeMode: model.ChangeModeAdmin})
	f.g.apps = []gateway.App{{ID: hex32("1"), Name: "crm", State: "running"}, {ID: hex32("2"), Name: "shop", State: "running"}}
	f.g.mu.Unlock()
	page := f.admin.do("GET", "/installs/"+f.adminIn+"/keys", nil).Body.String()
	cell := between(page, `data-key-changes="claude-laptop"`, `</td>`)
	for _, want := range []string{changeModeWords[model.ChangeModeAdmin], "All apps", changeApproverSetWords[model.ChangeApproversAny], "Acts for " + personName("boss@example.test"),
		`name="change_mode" value="request"`, `name="app" value="crm"`, `name="may_approve"`} {
		if !strings.Contains(html.UnescapeString(cell), want) {
			t.Errorf("the key's cell lacks %q", want)
		}
	}
	res := keyChangeForm(f.admin, f, "claude-laptop", url.Values{"change_mode": {model.ChangeModeRequest}, "change_approver_set": {model.ChangeApproversAdmins},
		"app": {"shop"}, "may_approve": {"on"}})
	if res.code != http.StatusOK || !strings.Contains(res.body, "Saved. claude-laptop asks for approval.") {
		t.Fatalf("save: %d %s", res.code, between(res.body, "<main", "</main>"))
	}
	ps := f.g.keyPatches()
	p := ps[len(ps)-1].Patch
	if *p.ChangeMode != model.ChangeModeRequest || *p.ChangeApproverSet != model.ChangeApproversAdmins || !slices.Equal(*p.ChangeApps, []string{"shop"}) || !*p.MayApprove || p.Owner != nil {
		t.Fatalf("patch %+v", p)
	}
	if n := f.auditCount("key_changes_set", "install "+f.adminIn+" key claude-laptop mode request approvers admins may_approve on apps 1"); n != 1 {
		t.Fatalf("%d audit rows", n)
	}
	// An app not on the workspace, or an unknown mode, is refused.
	for name, form := range map[string]url.Values{
		"unknown app":  {"change_mode": {model.ChangeModeAdmin}, "change_approver_set": {model.ChangeApproversAny}, "app": {"elsewhere"}},
		"unknown mode": {"change_mode": {"god"}, "change_approver_set": {model.ChangeApproversAny}},
	} {
		if res := keyChangeForm(f.admin, f, "claude-laptop", form); res.code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, res.code)
		}
	}
}

// Saving needs a recent sign-in, an admin, and a key made for an AI tool.
func TestKeyChangeRefusals(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.keys = append(f.g.keys, gateway.Key{Name: "claude-laptop", Grants: []string{"sites:publish"}}, gateway.Key{Name: "gitea-abc", Grants: []string{"gitea:read"}})
	f.g.mu.Unlock()
	form := func() url.Values {
		return url.Values{"change_mode": {model.ChangeModeRequest}, "change_approver_set": {model.ChangeApproversAny}}
	}
	if res := keyChangeForm(f.dev, f, "claude-laptop", form()); res.code != http.StatusForbidden {
		t.Fatalf("developer: %d", res.code)
	}
	if res := keyChangeForm(f.admin, f, "gitea-abc", form()); res.code != http.StatusBadRequest {
		t.Fatalf("platform key: %d", res.code)
	}
	if res := keyChangeForm(f.admin, f, "nope", form()); res.code != http.StatusNotFound {
		t.Fatalf("unknown key: %d", res.code)
	}
	f.e.clock.Advance(time.Hour)
	if page := f.admin.do("GET", "/installs/"+f.adminIn+"/keys", nil).Body.String(); !strings.Contains(page, html.EscapeString(stepUpWords[stepUpChangeRules].Text)) {
		t.Fatal("the stale page doesn't ask to confirm")
	}
	if res := keyChangeForm(f.admin, f, "claude-laptop", form()); res.code != http.StatusForbidden {
		t.Fatalf("stale: %d", res.code)
	}
	if ps := f.g.keyPatches(); len(ps) != 0 {
		t.Fatalf("patches %+v", ps)
	}
}
