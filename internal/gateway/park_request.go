package gateway

// {kind: park} requests in the install queue: the hosted console, which
// has no shell on its servers, puts a server away with them, keeping its
// data disk (docs/specs/2026-12-11-hatchyard-keep-disk.md). The installer
// agent runs what sudo hatchyard park runs.
//
// Park stops k3s, and with it this gateway, and unmounts the disk that
// holds this gateway's database, so the outcome cannot be read from here
// afterwards. The request therefore names a report address: when the run
// ends, the agent, which runs on the server itself and outlives k3s, POSTs
// a ParkReport there, signed with the operator key (the key the request
// was sent with). safe_to_delete is true only when that run of park
// unmounted the disk itself. A report that never arrives means "not safe".

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// ParkBundle is the queue target of every park request: one at a time.
	ParkBundle = "park"
	// ParkAction is a park request's only action.
	ParkAction = "run"
	// ParkReportURLKey is the set key a park request's report address is
	// kept under.
	ParkReportURLKey = "report_url"
	// ParkSignatureHeader carries a ParkReport's signature:
	// "sha256=" and the hex HMAC-SHA256 of the body, keyed with the
	// operator key.
	ParkSignatureHeader = "X-Hatchyard-Signature"
	// ReasonParking: a park of this server is waiting or running, so it
	// takes no other request.
	ReasonParking = "parking"
	// ReasonNoDataDisk: this server keeps its apps' data on the root disk,
	// so it cannot be parked.
	ReasonNoDataDisk = "no_data_disk"
	// maxReportURL is the longest report address taken.
	maxReportURL = 2048
)

// Park report states.
const (
	// ParkStateParked: this run of park stopped every app and k3s, wrote
	// the setup record and unmounted the data disk. The only state with
	// SafeToDelete.
	ParkStateParked = "parked"
	// ParkStateFailed: park was refused or stopped part way. Message says
	// why and what to do; the server must not be deleted.
	ParkStateFailed = "failed"
)

// ParkReport is what the installer agent POSTs to a park request's
// report_url when the run ends.
type ParkReport struct {
	// InstallID is the gateway's install id (GET /api/install).
	InstallID string `json:"install_id"`
	// InstallRequest is the park request's id, as POST /api/installs
	// answered it.
	InstallRequest string `json:"install_request"`
	// State is parked or failed.
	State string `json:"state"`
	// SafeToDelete is true only with state parked: this run unmounted the
	// data disk, so the server may be deleted and the disk kept.
	SafeToDelete bool `json:"safe_to_delete"`
	// ServerStopped, with state failed: park stopped the apps and k3s,
	// did not finish, and starting the server again did not work either.
	// The server answers nothing until someone with a shell on it starts
	// it (sudo hatchyard up --data-disk auto). False otherwise: a park
	// that failed before stopping anything, or that started the server
	// again, leaves it running and its gateway answering.
	ServerStopped bool `json:"server_stopped"`
	// Message says what happened, in plain words.
	Message string `json:"message"`
	// At is when the run ended.
	At time.Time `json:"at"`
}

// parkTakes is what a refusal says a park request takes.
const parkTakes = `a park request takes only kind, action, report_url and requested_by, such as {"kind": "park", "action": "run", "report_url": "https://console.example.com/api/park-report"}`

// noDataDiskText is park's own refusal for a server without a data disk.
const noDataDiskText = "This server keeps its apps' data on the root disk, so parking it would not keep the data. Move it to a data disk first: sudo hatchyard move-data --data-disk auto"

// CheckReportURL checks a park request's report address: https, a name
// (not an IP address or localhost), no user or password, no fragment.
// The agent POSTs the outcome there from the server itself, so an address
// on the server's own network is not taken.
func CheckReportURL(s string) error {
	if s == "" {
		return refuse(http.StatusBadRequest, "report_url is required: park stops this gateway, so the outcome is sent to that address instead")
	}
	if len(s) > maxReportURL {
		return refuse(http.StatusBadRequest, "report_url must be at most %d characters", maxReportURL)
	}
	u, err := url.Parse(s)
	if err != nil || !u.IsAbs() || u.Opaque != "" {
		return refuse(http.StatusBadRequest, "report_url must be a whole https address, such as https://console.example.com/api/park-report")
	}
	if u.Scheme != "https" {
		return refuse(http.StatusBadRequest, "report_url must start with https://: the report says whether the server may be deleted")
	}
	if u.User != nil {
		return refuse(http.StatusBadRequest, "report_url must not hold a user or password; the report is signed with the operator key instead")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return refuse(http.StatusBadRequest, "report_url must not have a #fragment")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || net.ParseIP(host) != nil || !strings.Contains(host, ".") || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return refuse(http.StatusBadRequest, "report_url must name its server by a domain name, such as console.example.com, not an IP address or localhost")
	}
	return nil
}

// ParkKeyName is the only key that may queue a park: the install's own
// operator key (/etc/hatchyard/operator.key on the server), which the
// installer agent signs the report with.
const ParkKeyName = "operator"

// checkParkRequest checks a {kind: park} request: sent with the install's
// own operator key, action run, a good report address, and nothing else.
// A server whose agent last said it has no data disk is refused at once,
// in park's own words.
func (g *Gateway) checkParkRequest(keyName string, in InstallInput) error {
	if keyName != ParkKeyName {
		return refuse(http.StatusForbidden, "Only this server's own operator key (named operator, the one in /etc/hatchyard/operator.key) may park it: the outcome is signed with that key, so a report for another key could not be checked")
	}
	if in.Action != ParkAction {
		return refuse(http.StatusBadRequest, "a park request's action is run")
	}
	if in.Version != "" {
		return refuse(http.StatusBadRequest, "version is only for upgrade requests")
	}
	if in.App != "" || in.Purge || in.Template != nil || len(in.Set) != 0 || (in.Bundle != "" && in.Bundle != ParkBundle) {
		return refuse(http.StatusBadRequest, "%s", parkTakes)
	}
	if err := CheckReportURL(in.ReportURL); err != nil {
		return err
	}
	if rep, ok := g.freshDiskReport(); ok && !rep.Expected {
		return refuseFor(ReasonNoDataDisk, http.StatusConflict, "%s", noDataDiskText)
	}
	return nil
}

// freshDiskReport is the agent's latest look at the data disk, when it is
// recent enough to trust.
func (g *Gateway) freshDiskReport() (DataDiskReport, bool) {
	g.health.mu.Lock()
	defer g.health.mu.Unlock()
	d := g.health.disk
	if d == nil || g.now().Sub(d.at) > diskStale {
		return DataDiskReport{}, false
	}
	return d.rep, true
}

// refuseWhileParking refuses a request of another kind while a park
// request is waiting, or running under a lease the agent still renews.
// A park whose lease ran out is not counted: that is the old request a
// server brought back from its disk still holds, and its agent
// acknowledges it without parking again. The caller holds ctlMu.
func (g *Gateway) refuseWhileParking(kind string) error {
	if kind == "park" {
		return nil
	}
	open, err := g.store.OpenInstallRequests()
	if err != nil {
		return refuse(http.StatusInternalServerError, "the install queue could not be read")
	}
	now := g.now()
	for _, r := range open {
		if r.Kind == "park" && (r.State == "pending" || r.LeaseUntil.After(now)) {
			return refuseFor(ReasonParking, http.StatusConflict, "This server is being parked: every app is stopping and the server will be put away, so it takes no other request. Send it again once the server is started again.")
		}
	}
	return nil
}

// reportHost is the host of a park request's report address, for the
// audit row.
func reportHost(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// strictParkBody refuses a {kind: park} body with a field the request
// does not have.
func strictParkBody(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var in InstallInput
	if err := dec.Decode(&in); err != nil {
		return refuse(http.StatusBadRequest, "%s: %s", parkTakes, err.Error())
	}
	return nil
}

// SignParkReport is the ParkSignatureHeader value for body: "sha256="
// and the hex HMAC-SHA256 of body keyed with the operator key.
func SignParkReport(operatorKey string, body []byte) string {
	return signBody(operatorKey, "", body)
}

// VerifyParkReport says sig is the signature of body under the operator
// key, compared in constant time. An empty key never verifies.
func VerifyParkReport(operatorKey string, body []byte, sig string) bool {
	return verifyBody(operatorKey, "", body, sig)
}

// signBody is "sha256=" and the hex HMAC-SHA256, keyed with the operator
// key, of context followed by body. Each kind of body the agent signs has
// its own context ("" for a park report, which came first), so a body
// signed as one kind never verifies as another.
func signBody(operatorKey, context string, body []byte) string {
	m := hmac.New(sha256.New, []byte(operatorKey))
	m.Write([]byte(context))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// verifyBody says sig is signBody's signature of body under the operator
// key and context, compared in constant time. An empty key never
// verifies.
func verifyBody(operatorKey, context string, body []byte, sig string) bool {
	if operatorKey == "" {
		return false
	}
	got, ok := strings.CutPrefix(sig, "sha256=")
	if !ok {
		return false
	}
	raw, err := hex.DecodeString(got)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, []byte(operatorKey))
	m.Write([]byte(context))
	m.Write(body)
	return hmac.Equal(raw, m.Sum(nil))
}
