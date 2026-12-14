package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// A person's held PATCH names the app and says what changes, in words.
// A lockdown is judged again when it goes live: when the app changed
// meanwhile so that it would now let more people in, it fails with a
// plain reason and changes nothing.
func TestHeldPatchSaysWhatAndRechecksALockdown(t *testing.T) {
	h := newAppsHarness(t)
	h.g.SetReleaser(gatewayReleaser{g: h.g})
	id := h.createApp(t, "kuma", "uptime-kuma")
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	held := func(body map[string]any) model.Change {
		t.Helper()
		body["acting"] = dev3
		code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+id, body)
		if code != http.StatusAccepted {
			t.Fatalf("not held: %d %s", code, raw)
		}
		var ans struct {
			Change int64 `json:"change"`
		}
		_ = json.Unmarshal([]byte(raw), &ans)
		return changeNow(t, h.g, ans.Change)
	}
	c := held(map[string]any{"sleep": "never", "roles": map[string]string{"ana@example.com": "admin", "bo@example.com": "team"}})
	for _, want := range []string{"Change kuma: ", "Sleep: the app's default → never", "Give ana@example.com the admin role", "Give bo@example.com their team role back"} {
		if !strings.Contains(c.Summary, want) {
			t.Fatalf("summary %q lacks %q", c.Summary, want)
		}
	}
	if strings.Contains(c.Summary, id) {
		t.Fatalf("summary names the app's id: %q", c.Summary)
	}

	lock := held(map[string]any{"allow_mode": model.AllowNetworks, "allow_from": []map[string]string{{"cidr": "192.0.2.0/24"}}})
	if lock.Kind != model.ChangeKindLockdown || !strings.Contains(lock.Summary, "Reach: any network → only 192.0.2.0/24") {
		t.Fatalf("lockdown: %+v", lock)
	}
	// Meanwhile the operator lets in another network only.
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+id, map[string]any{"allow_mode": model.AllowNetworks, "allow_from": []map[string]string{{"cidr": "198.51.100.0/24"}}}); code != http.StatusOK {
		t.Fatalf("operator: %d %s", code, raw)
	}
	if cur := changeNow(t, h.g, lock.Number); cur.State == model.ChangeWaitingApproval {
		approveAsOperator(t, h.g, lock.Number)
	}
	tickChanges(t, h.g)
	got := changeNow(t, h.g, lock.Number)
	if got.State != model.ChangeFailed || !strings.Contains(got.StateReason, "would now let more people in") {
		t.Fatalf("the lockdown after the app changed: %s %q", got.State, got.StateReason)
	}
	if a, _ := h.g.GetApp(t.Context(), id); len(a.AllowFrom) != 1 || a.AllowFrom[0].CIDR != "198.51.100.0/24" {
		t.Fatalf("the lockdown applied: %+v", a.AllowFrom)
	}
}
