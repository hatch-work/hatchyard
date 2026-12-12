package gateway

// The console link: where this server checks in with the console that
// keeps it, so the console learns the server's current address on its
// own after hatchyard move --domain.
//
// The console sets it with PUT /api/admin/console-link (operator key
// only): its check-in address and its own id for this install. GET reads
// it ({} fields empty when none is set; a gateway older than the route
// answers 404 "there is no such route"); DELETE clears it. The gateway
// saves it in its store, so it outlives a restart.
//
// The installer agent, which runs on the server, reads the link and POSTs
// a Checkin to the address every few minutes and as soon as it starts
// (after a move or an upgrade it is restarted), signed with the operator
// key (SignCheckin). The gateway itself never calls the address.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ConsoleLink is where the agent checks in.
type ConsoleLink struct {
	// CheckinURL is the console's check-in address: https and a domain
	// name, such as https://console.example.com/api/servers/checkin. Plain
	// http is taken only to the machine itself (127.0.0.1, ::1,
	// localhost), for tests.
	CheckinURL string `json:"checkin_url"`
	// ConsoleInstall is the console's id for this install: 32 lower-case
	// hex characters. The agent sends it back in every check-in.
	ConsoleInstall string `json:"console_install"`
}

// Checkin is what the installer agent POSTs to the link's address. Its
// CheckinSignatureHeader carries SignCheckin of the body.
type Checkin struct {
	// InstallID is the gateway's install id (GET /api/install).
	InstallID string `json:"install_id"`
	// ConsoleInstall is the link's console_install.
	ConsoleInstall string `json:"console_install"`
	// GatewayURL is the gateway's public address as the server knows it
	// now (hatchyard.yaml gateway.url): after a move, its new one.
	GatewayURL string `json:"gateway_url"`
	// Version is the hatchyard release the agent runs.
	Version string `json:"version"`
	// At is when the check-in was sent.
	At time.Time `json:"at"`
	// Metrics is how the server is doing, when the agent could read it.
	// An agent older than the field sends none, and a console older than
	// it refuses a check-in that has it (it takes no field it does not
	// know): the agent then checks in again without it.
	Metrics *CheckinMetrics `json:"metrics,omitempty"`
}

// CheckinMetrics is a small reading of the server, taken by the agent at
// each check-in. Percentages are 0 to 100.
type CheckinMetrics struct {
	// CPUPct is how busy the processors were since the last reading, from
	// /proc/stat; -1 on the first reading after the agent starts.
	CPUPct float64 `json:"cpu_pct"`
	// MemPct is the memory in use (total less available), from
	// /proc/meminfo.
	MemPct float64 `json:"mem_pct"`
	// Load1 is the one-minute load average.
	Load1 float64 `json:"load1"`
	// RootDiskPct is how full the root file system is.
	RootDiskPct float64 `json:"root_disk_pct"`
	// DataDiskPct is how full the data disk is, or nil when the server has
	// none mounted.
	DataDiskPct *float64 `json:"data_disk_pct,omitempty"`
	// RxBytes and TxBytes are the bytes received and sent on the server's
	// network interfaces (not loopback) in the last IntervalS seconds; 0
	// with IntervalS 0 on the first reading.
	RxBytes   uint64 `json:"rx_bytes"`
	TxBytes   uint64 `json:"tx_bytes"`
	IntervalS int    `json:"interval_s"`
}

// CheckinAnswer is what a console may answer a check-in with (HTTP 200 and
// JSON); a console with nothing to say answers 204 with no body.
type CheckinAnswer struct {
	// SSHCA is the console's SSH certificate authority public key, in
	// authorized_keys form, for a server the console created and runs:
	// the agent makes the server's sshd trust it for the one principal
	// SSHPrincipal, mapped to root. Empty: the server trusts no console
	// key, and the agent removes one it set before.
	SSHCA string `json:"ssh_ca,omitempty"`
	// SSHPrincipal is the principal a certificate must name to sign in as
	// root on this server: SSHPrincipalFor its install id.
	SSHPrincipal string `json:"ssh_principal,omitempty"`
}

// CheckinNotUnderstood is the error a console answers (HTTP 400) to a
// check-in body it can not read, such as one with a field it does not
// know. Consoles from before the field had the same words, so an agent
// leaves a newer field out only on this answer.
const CheckinNotUnderstood = "the body is not a check-in"

// MaxCheckinAnswerBytes caps a check-in answer the agent reads.
const MaxCheckinAnswerBytes = 8 << 10

// SSHPrincipalFor is the SSH certificate principal for the server whose
// gateway has install id installID.
func SSHPrincipalFor(installID string) string { return "hatchyard-" + installID }

// CheckMetrics refuses a reading with a value out of its range.
func CheckMetrics(m *CheckinMetrics) error {
	pct := func(v float64) bool { return v >= 0 && v <= 100 }
	switch {
	case !(m.CPUPct == -1 || pct(m.CPUPct)), !pct(m.MemPct), !pct(m.RootDiskPct):
		return errors.New("a percentage is not between 0 and 100")
	case m.DataDiskPct != nil && !pct(*m.DataDiskPct):
		return errors.New("the data disk percentage is not between 0 and 100")
	case !(m.Load1 >= 0 && m.Load1 <= 100000):
		return errors.New("the load is out of range")
	case m.IntervalS < 0 || m.IntervalS > 24*3600:
		return errors.New("the interval is out of range")
	case m.RxBytes > 1<<50 || m.TxBytes > 1<<50:
		return errors.New("the byte counts are out of range")
	}
	return nil
}

const (
	// CheckinSignatureHeader carries a check-in's signature:
	// "sha256=" and the hex HMAC-SHA256, keyed with the operator key, of
	// CheckinSignContext followed by the body.
	CheckinSignatureHeader = ParkSignatureHeader
	// CheckinSignContext comes before the body in a check-in's signature,
	// so no other body the agent signs passes as a check-in.
	CheckinSignContext = "hatchyard-checkin-v1\n"
	// CheckinPath is the console's check-in route.
	CheckinPath = "/api/servers/checkin"
	// MaxCheckinBytes caps a check-in's body.
	MaxCheckinBytes = 4 << 10
	// maxCheckinURL is the longest check-in address taken.
	maxCheckinURL = 512
)

// consoleInstallRe is a console install id.
var consoleInstallRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// SignCheckin is the CheckinSignatureHeader value for body.
func SignCheckin(operatorKey string, body []byte) string {
	return signBody(operatorKey, CheckinSignContext, body)
}

// VerifyCheckin says sig is SignCheckin's signature of body under the
// operator key, compared in constant time. An empty key never verifies.
func VerifyCheckin(operatorKey string, body []byte, sig string) bool {
	return verifyBody(operatorKey, CheckinSignContext, body, sig)
}

// CheckConsoleLink checks a link the console sends.
func CheckConsoleLink(l ConsoleLink) error {
	if !consoleInstallRe.MatchString(l.ConsoleInstall) {
		return errors.New("console_install must be the console's id for this install: 32 lower-case hex characters")
	}
	return checkCheckinURL(l.CheckinURL)
}

func checkCheckinURL(s string) error {
	const rule = "checkin_url must be the console's https check-in address, such as https://console.example.com" + CheckinPath
	if s == "" || len(s) > maxCheckinURL {
		return errors.New(rule)
	}
	u, err := url.Parse(s)
	if err != nil || !u.IsAbs() || u.Opaque != "" || u.User != nil || u.Fragment != "" || u.RawFragment != "" || u.RawQuery != "" || u.ForceQuery {
		return errors.New(rule + ", with no user, query or #fragment")
	}
	host := strings.ToLower(u.Hostname())
	switch u.Scheme {
	case "https":
		if host == "" || net.ParseIP(host) != nil || !strings.Contains(host, ".") || host == "localhost" || strings.HasSuffix(host, ".localhost") {
			return errors.New("checkin_url must name the console by a domain name, such as console.example.com, not an IP address or localhost")
		}
	case "http":
		if host != "localhost" && !loopbackIP(host) {
			return errors.New(rule + ": plain http is taken only to this machine itself")
		}
	default:
		return errors.New(rule)
	}
	return nil
}

func loopbackIP(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ConsoleLinkNow is the saved console link, or nil when none is set or the
// saved one no longer passes.
func (g *Gateway) ConsoleLinkNow() (*ConsoleLink, error) {
	raw, err := g.store.ConsoleLink()
	if err != nil {
		return nil, fmt.Errorf("read the console link: %w", err)
	}
	if raw == "" {
		return nil, nil
	}
	var l ConsoleLink
	if json.Unmarshal([]byte(raw), &l) != nil || CheckConsoleLink(l) != nil {
		return nil, nil
	}
	return &l, nil
}

// SetConsoleLink checks and saves a console link; nil clears it.
func (g *Gateway) SetConsoleLink(l *ConsoleLink) error {
	raw := ""
	if l != nil {
		if err := CheckConsoleLink(*l); err != nil {
			return refuse(http.StatusBadRequest, "%s", err.Error())
		}
		b, _ := json.Marshal(l)
		raw = string(b)
	}
	if err := g.store.SetConsoleLink(raw); err != nil {
		return fmt.Errorf("the console link could not be saved: %w", err)
	}
	return nil
}

// --- the admin route ---

// apiPutConsoleLink sets the console link (operator key only).
func (g *Gateway) apiPutConsoleLink(w http.ResponseWriter, r *http.Request) {
	var l ConsoleLink
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		writeError(w, http.StatusBadRequest, "the console link takes checkin_url and console_install: "+err.Error())
		return
	}
	err := g.SetConsoleLink(&l)
	g.auditChange(r, "console_link.set", nameSummary("checkin_url", l.CheckinURL, "console_install", l.ConsoleInstall), err)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

// apiGetConsoleLink reads the console link: its fields are empty when none
// is set, so a 404 means a gateway older than the route.
func (g *Gateway) apiGetConsoleLink(w http.ResponseWriter, r *http.Request) {
	l, err := g.ConsoleLinkNow()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the console link could not be read")
		return
	}
	if l == nil {
		l = &ConsoleLink{}
	}
	writeJSON(w, http.StatusOK, l)
}

// apiDeleteConsoleLink clears the console link: the agent checks in
// nowhere after it.
func (g *Gateway) apiDeleteConsoleLink(w http.ResponseWriter, r *http.Request) {
	err := g.SetConsoleLink(nil)
	g.auditChange(r, "console_link.clear", "", err)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
