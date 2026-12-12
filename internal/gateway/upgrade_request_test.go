package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// upgradeHarness is the queue harness with a gateway that runs version.
func upgradeHarness(t *testing.T, version string) apiHarness {
	t.Helper()
	h, _ := queueHarness(t)
	h.g.opts.Version = version
	return h
}

// An upgrade request is queued with its version, under its own target,
// one at a time, handed out with the version, and audited with it.
func TestQueueUpgradeRequest(t *testing.T) {
	h := upgradeHarness(t, "v0.3.12")
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13", "requested_by": "console:upgrade"})
	if code != http.StatusCreated {
		t.Fatalf("queue: %d %s", code, raw)
	}
	set, _ := m["set"].(map[string]any)
	if m["kind"] != "upgrade" || m["action"] != "run" || m["bundle"] != UpgradeBundle || m["version"] != "v0.3.13" || set["version"] != "v0.3.13" || m["state"] != "pending" {
		t.Fatalf("created %v", m)
	}
	// One at a time.
	code, m, _ = h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.14"})
	if code != http.StatusConflict || m["error"] != "an upgrade of Hatchyard on this server is already waiting or running; wait until it has finished, then send another" {
		t.Fatalf("second: %d %v", code, m)
	}
	// Other kinds are not held up by it.
	queue(t, h, "add", "gitea")
	rows := installRows(t, h)
	if len(rows) == 0 || !strings.Contains(rows[0].ArgsSummary, `"kind":"upgrade","action":"run","version":"v0.3.13","state":"pending"`) || !strings.Contains(rows[0].ArgsSummary, "console:upgrade") {
		t.Fatalf("audit rows %+v", rows)
	}
	code, _, raw = h.do(t, h.operator, "GET", "/api/installs/next", nil)
	var got InstallRequest
	json.Unmarshal([]byte(raw), &got)
	if code != 200 || got.Kind != "upgrade" || got.Version != "v0.3.13" || got.Set[UpgradeVersionKey] != "v0.3.13" || InstallKind(got) != "hatchyard_upgrade" {
		t.Fatalf("next: %d %s", code, raw)
	}
	// Once it has finished, another may be sent.
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/installs/"+got.ID, map[string]any{"state": "done"}); code != 200 {
		t.Fatalf("finish: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.14"}); code != http.StatusCreated {
		t.Fatalf("after: %d %s", code, raw)
	}
}

// A held workspace is not upgraded: its hatchyard upgrade can restart
// apps. The refusal is the hold's, and nothing is queued; once the hold is
// cleared the upgrade may be sent.
func TestQueueUpgradeRequestRefusedWhileHeld(t *testing.T) {
	h := upgradeHarness(t, "v0.3.12")
	setHold(t, h, "ended")
	body := map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13"}
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", body)
	held(t, "upgrade of Hatchyard", code, m, raw, endedText)
	// The same release too: it runs hatchyard upgrade again.
	body["version"] = "v0.3.12"
	code, m, raw = h.do(t, h.operator, "POST", "/api/installs", body)
	held(t, "upgrade of Hatchyard to the same release", code, m, raw, endedText)
	if code, _, raw := h.do(t, h.operator, "GET", "/api/installs/next", nil); code != http.StatusNoContent {
		t.Fatalf("next while held: %d %s", code, raw)
	}
	setHold(t, h, "")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", body); code != http.StatusCreated {
		t.Fatalf("after the hold: %d %s", code, raw)
	}
}

// The version the gateway runs may be sent again, to run the upgrade
// again.
func TestQueueUpgradeRequestSameVersion(t *testing.T) {
	h := upgradeHarness(t, "v0.3.12")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.12"}); code != http.StatusCreated {
		t.Fatalf("same: %d %s", code, raw)
	}
}

// A version that is not a release, is older than the gateway's, or any
// version on a gateway without a release, and anything else in the
// request, is refused and queues nothing.
func TestQueueUpgradeRequestRefused(t *testing.T) {
	h := upgradeHarness(t, "v0.3.12")
	for name, c := range map[string]struct {
		body map[string]any
		want string
	}{
		"no version":    {map[string]any{"kind": "upgrade", "action": "run"}, "version must be a Hatchyard release such as v0.3.12: v and three whole numbers"},
		"no v":          {map[string]any{"kind": "upgrade", "action": "run", "version": "0.3.13"}, "version must be"},
		"two numbers":   {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.4"}, "version must be"},
		"pre-release":   {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13-rc1"}, "version must be"},
		"shell":         {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13;reboot"}, "version must be"},
		"path":          {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13/../x"}, "version must be"},
		"newline":       {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13\n"}, "version must be"},
		"huge":          {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.99999999999999999999"}, "version must be"},
		"older patch":   {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.11"}, "v0.3.11 is older than v0.3.12, which this server runs now. Hatchyard is not moved back to an older release; send v0.3.12 or a newer one"},
		"older minor":   {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.2.99"}, "v0.2.99 is older than v0.3.12"},
		"add":           {map[string]any{"kind": "upgrade", "action": "add", "version": "v0.3.13"}, "an upgrade request's action is run"},
		"set":           {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13", "set": map[string]string{"version": "v0.3.13"}}, upgradeTakes},
		"app":           {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13", "app": "0123456789abcdef0123456789abcdef"}, upgradeTakes},
		"other target":  {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13", "bundle": "gitea"}, upgradeTakes},
		"purge":         {map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13", "purge": true}, upgradeTakes},
		"run on bundle": {map[string]any{"action": "run", "bundle": "gitea"}, "run is only for upgrade and park requests"},
		"version on":    {map[string]any{"action": "add", "bundle": "gitea", "version": "v0.3.13"}, "version is only for upgrade requests"},
	} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", c.body)
		msg, _ := m["error"].(string)
		if code != http.StatusBadRequest || !strings.Contains(msg, c.want) {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
	// Fields the request does not have.
	code, m := postRaw(t, h, h.operator, `{"kind":"upgrade","action":"run","version":"v0.3.13","image":"x"}`)
	if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "unknown field") {
		t.Fatalf("unknown field: %d %v", code, m)
	}
	_, _, raw := h.do(t, h.operator, "GET", "/api/installs", nil)
	if raw != "[]\n" {
		t.Fatalf("a refused request queued something: %s", raw)
	}
}

// A gateway that runs a local build, or no release name, cannot tell
// which release is newer, and says so.
func TestQueueUpgradeRequestNeedsAReleaseGateway(t *testing.T) {
	for version, want := range map[string]string{
		"":         "This gateway runs a local build of Hatchyard (dev), not a release, so it cannot tell whether v0.3.13 is newer. Upgrade this server by hand on the server instead",
		"dev":      "This gateway runs a local build of Hatchyard (dev), not a release, so it cannot tell whether v0.3.13 is newer. Upgrade this server by hand on the server instead",
		"v0.3.12x": `This gateway runs "v0.3.12x", which is not a Hatchyard release name, so it cannot tell whether v0.3.13 is newer. Upgrade this server by hand on the server instead`,
	} {
		h := upgradeHarness(t, version)
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13"})
		if code != http.StatusBadRequest || m["error"] != want {
			t.Fatalf("%q: %d %s", version, code, raw)
		}
	}
}

// Only an operator key queues an upgrade request.
func TestQueueUpgradeRequestNeedsOperator(t *testing.T) {
	h := upgradeHarness(t, "v0.3.12")
	observer, _, err := h.g.CreateKey(context.Background(), "console-overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13"}
	for name, key := range map[string]string{"reader": h.reader, "observer": observer} {
		if code, _, _ := h.do(t, key, "POST", "/api/installs", body); code != http.StatusForbidden {
			t.Fatalf("%s: %d", name, code)
		}
	}
	if code, _, _ := h.do(t, "hy_nope", "POST", "/api/installs", body); code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", code)
	}
}

func TestCompareReleaseVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"v0.3.12", "v0.3.12", 0},
		{"v0.3.12", "v0.3.9", 1},
		{"v0.10.0", "v0.9.99", 1},
		{"v1.0.0", "v0.99.99", 1},
		{"v0.3.1", "v0.3.10", -1},
	} {
		a, okA := ParseReleaseVersion(c.a)
		b, okB := ParseReleaseVersion(c.b)
		if !okA || !okB || CompareReleaseVersions(a, b) != c.want {
			t.Errorf("%s vs %s: %v", c.a, c.b, CompareReleaseVersions(a, b))
		}
	}
}

// A finished upgrade request keeps what the upgrade did to each building
// block, and the install list shows it; another request's blocks are not
// kept.
func TestUpgradeRequestKeepsBuildingBlocks(t *testing.T) {
	h := upgradeHarness(t, "v0.3.12")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "upgrade", "action": "run", "version": "v0.3.13"}); code != http.StatusCreated {
		t.Fatalf("queue: %d %s", code, raw)
	}
	_, _, raw := h.do(t, h.operator, "GET", "/api/installs/next", nil)
	var got InstallRequest
	json.Unmarshal([]byte(raw), &got)
	blocks := []map[string]any{
		{"bundle": "gitea", "from": "1.22.6 revision 5", "to": "1.22.6 revision 6", "state": "upgraded"},
		{"bundle": "jenkins", "from": "2.580.3 revision 5", "to": "2.580.3 revision 6", "state": "failed", "message": "The chart did not install."},
	}
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/installs/"+got.ID, map[string]any{"state": "done", "message": "Hatchyard on this server is now v0.3.13.", "blocks": blocks}); code != 200 {
		t.Fatalf("finish: %d %s", code, raw)
	}
	list, err := h.g.ListInstalls(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	var up *InstallRequest
	for i := range list {
		if list[i].ID == got.ID {
			up = &list[i]
		}
	}
	if up == nil || len(up.Blocks) != 2 || up.Blocks[0] != (BlockUpgrade{Bundle: "gitea", From: "1.22.6 revision 5", To: "1.22.6 revision 6", State: "upgraded"}) ||
		up.Blocks[1].State != "failed" || up.Blocks[1].Message != "The chart did not install." || up.State != "done" {
		t.Fatalf("listed %+v", up)
	}
	_, _, raw = h.do(t, h.operator, "GET", "/api/installs", nil)
	if !strings.Contains(raw, `"blocks":[{"bundle":"gitea"`) {
		t.Fatalf("api list: %s", raw)
	}

	// A building block request does not keep blocks.
	queue(t, h, "add", "gitea")
	_, _, raw = h.do(t, h.operator, "GET", "/api/installs/next", nil)
	var other InstallRequest
	json.Unmarshal([]byte(raw), &other)
	_, m, _ := h.do(t, h.operator, "PATCH", "/api/installs/"+other.ID, map[string]any{"state": "done", "blocks": blocks})
	if _, ok := m["blocks"]; ok {
		t.Fatalf("a bundle request kept blocks: %v", m)
	}
}
