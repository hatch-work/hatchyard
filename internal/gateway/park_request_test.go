package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const testReportURL = "https://console.example.com/api/servers/park-report"

// parkHarness is the queue harness whose operator key is the install's
// own, named operator: the only key that may park. The harness's first
// operator key (named ops) is left in otherOperator.
func parkHarness(t *testing.T) (apiHarness, *fakeClock) {
	t.Helper()
	h, clk := queueHarness(t)
	op, _, err := h.g.CreateKey(context.Background(), ParkKeyName, []string{OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	otherOperator = h.operator
	h.operator = op
	return h, clk
}

var otherOperator string

// Another operator key may not park: the report is signed with the
// install's own, so a console holding another could never check it.
func TestQueueParkOnlyWithTheInstallsOwnOperatorKey(t *testing.T) {
	h, _ := parkHarness(t)
	code, m, raw := h.do(t, otherOperator, "POST", "/api/installs", parkBody())
	if code != http.StatusForbidden || !strings.Contains(m["error"].(string), "operator.key") {
		t.Fatalf("other operator key: %d %s", code, raw)
	}
}

// A park whose lease ran out, as a server brought back from its disk
// holds it, does not shut the queue: its agent acknowledges it.
func TestQueueParkWithALapsedLeaseDoesNotRefuse(t *testing.T) {
	h, clk := parkHarness(t)
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", parkBody()); code != http.StatusCreated {
		t.Fatalf("queue: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/installs/next", nil); code != 200 {
		t.Fatalf("next: %d %s", code, raw)
	}
	if code, m, _ := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "add", "bundle": "gitea"}); code != http.StatusConflict || m["reason"] != ReasonParking {
		t.Fatalf("while running: %d %v", code, m)
	}
	clk.Add(InstallLease + time.Minute)
	queue(t, h, "add", "gitea")
}

func parkBody() map[string]any {
	return map[string]any{"kind": "park", "action": "run", "report_url": testReportURL, "requested_by": "console:park"}
}

// A park request is queued under its own target, one at a time, handed
// out with its report address, and audited with the address's host only.
func TestQueueParkRequest(t *testing.T) {
	h, _ := parkHarness(t)
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", parkBody())
	if code != http.StatusCreated {
		t.Fatalf("queue: %d %s", code, raw)
	}
	if m["kind"] != "park" || m["action"] != "run" || m["bundle"] != ParkBundle || m["report_url"] != testReportURL || m["state"] != "pending" || m["id"] == "" {
		t.Fatalf("created %v", m)
	}
	code, m, _ = h.do(t, h.operator, "POST", "/api/installs", parkBody())
	if code != http.StatusConflict || !strings.Contains(m["error"].(string), "park of this server is already waiting or running") {
		t.Fatalf("second: %d %v", code, m)
	}
	rows := installRows(t, h)
	if len(rows) == 0 || !strings.Contains(rows[0].ArgsSummary, `"kind":"park","action":"run","report_host":"console.example.com","state":"pending"`) {
		t.Fatalf("audit rows %+v", rows)
	}
	code, _, raw = h.do(t, h.operator, "GET", "/api/installs/next", nil)
	var got InstallRequest
	json.Unmarshal([]byte(raw), &got)
	if code != 200 || got.Kind != "park" || got.ReportURL != testReportURL || InstallKind(got) != "park" {
		t.Fatalf("next: %d %s", code, raw)
	}
}

// While a park is open, the server takes no other request: it would run
// only after the server is brought back.
func TestQueueRefusesOtherRequestsWhileParking(t *testing.T) {
	h, _ := parkHarness(t)
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", parkBody()); code != http.StatusCreated {
		t.Fatalf("queue: %d %s", code, raw)
	}
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "add", "bundle": "gitea"})
	if code != http.StatusConflict || m["reason"] != ReasonParking || !strings.Contains(m["error"].(string), "being parked") {
		t.Fatalf("add while parking: %d %s", code, raw)
	}
	// Once the park failed, the server takes requests again.
	_, _, raw = h.do(t, h.operator, "GET", "/api/installs/next", nil)
	var got InstallRequest
	json.Unmarshal([]byte(raw), &got)
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/installs/"+got.ID, map[string]any{"state": "failed", "message": "no"}); code != 200 {
		t.Fatalf("finish: %d %s", code, raw)
	}
	queue(t, h, "add", "gitea")
}

func TestQueueParkRequestRefusals(t *testing.T) {
	h, _ := parkHarness(t)
	for name, c := range map[string]struct {
		body map[string]any
		want string
	}{
		"no report address":      {map[string]any{"kind": "park", "action": "run"}, "report_url is required"},
		"plain http":             {map[string]any{"kind": "park", "action": "run", "report_url": "http://console.example.com/x"}, "https"},
		"an IP address":          {map[string]any{"kind": "park", "action": "run", "report_url": "https://192.0.2.10/x"}, "name"},
		"metadata address":       {map[string]any{"kind": "park", "action": "run", "report_url": "https://169.254.169.254/x"}, "name"},
		"localhost":              {map[string]any{"kind": "park", "action": "run", "report_url": "https://localhost/x"}, "name"},
		"user in the address":    {map[string]any{"kind": "park", "action": "run", "report_url": "https://me:pw@console.example.com/x"}, "user"},
		"another action":         {map[string]any{"kind": "park", "action": "add", "report_url": testReportURL}, "a park request's action is run"},
		"a set value":            {map[string]any{"kind": "park", "action": "run", "report_url": testReportURL, "set": map[string]string{"a": "b"}}, "a park request takes only"},
		"a version":              {map[string]any{"kind": "park", "action": "run", "report_url": testReportURL, "version": "v1.2.3"}, "version is only for upgrade requests"},
		"an unknown field":       {map[string]any{"kind": "park", "action": "run", "report_url": testReportURL, "force": true}, "a park request takes only"},
		"report on another kind": {map[string]any{"action": "add", "bundle": "gitea", "report_url": testReportURL}, "report_url is only for park requests"},
	} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", c.body)
		if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), c.want) {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	// Only an operator key may park.
	if code, _, raw := h.do(t, h.reader, "POST", "/api/installs", parkBody()); code != http.StatusForbidden {
		t.Fatalf("reader: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/installs/next", nil); code != http.StatusNoContent {
		t.Fatalf("something was queued: %d %s", code, raw)
	}
}

// When the agent's latest look says this server has no data disk, the
// gateway refuses at once, in park's own words. With no fresh look, the
// agent decides.
func TestQueueParkRefusedWithoutADataDisk(t *testing.T) {
	h, _ := parkHarness(t)
	if err := h.g.ReportDataDisk(context.Background(), DataDiskReport{}); err != nil {
		t.Fatal(err)
	}
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", parkBody())
	if code != http.StatusConflict || m["reason"] != ReasonNoDataDisk || !strings.Contains(m["error"].(string), "keeps its apps' data on the root disk") {
		t.Fatalf("no disk: %d %s", code, raw)
	}
	if err := h.g.ReportDataDisk(context.Background(), DataDiskReport{Expected: true, Mounted: true, Marker: true, Bound: true, SizeBytes: 10, UsedBytes: 1}); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", parkBody()); code != http.StatusCreated {
		t.Fatalf("with a disk: %d %s", code, raw)
	}
}

// A held workspace can still be parked: parking is how an unpaid server
// is put away.
func TestQueueParkAllowedWhileHeld(t *testing.T) {
	h, _ := parkHarness(t)
	setHold(t, h, "unpaid")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", parkBody()); code != http.StatusCreated {
		t.Fatalf("held: %d %s", code, raw)
	}
}

// The report is signed with the operator key over the exact body; any
// other key or body does not verify.
func TestParkReportSignature(t *testing.T) {
	body := []byte(`{"install_id":"i","install_request":"r","state":"parked","safe_to_delete":true}`)
	sig := SignParkReport("hy_operatorkey", body)
	if !strings.HasPrefix(sig, "sha256=") || len(sig) != len("sha256=")+64 {
		t.Fatalf("signature %q", sig)
	}
	if !VerifyParkReport("hy_operatorkey", body, sig) {
		t.Fatal("a good signature did not verify")
	}
	for name, c := range map[string]struct {
		key  string
		body []byte
		sig  string
	}{
		"other key":  {"hy_other", body, sig},
		"other body": {"hy_operatorkey", []byte(strings.Replace(string(body), "true", "false", 1)), sig},
		"no prefix":  {"hy_operatorkey", body, strings.TrimPrefix(sig, "sha256=")},
		"empty":      {"hy_operatorkey", body, ""},
		"empty key":  {"", body, SignParkReport("", body)},
		"not hex":    {"hy_operatorkey", body, "sha256=zz"},
	} {
		if VerifyParkReport(c.key, c.body, c.sig) {
			t.Errorf("%s verified", name)
		}
	}
}
