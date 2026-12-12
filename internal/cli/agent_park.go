package cli

// {kind: park} requests: the installer agent parks the server as sudo
// hatchyard park does (park.go), for a console that has no shell on it.
//
// Park stops k3s, and with it the gateway, and unmounts the disk that
// holds the gateway's database, so the outcome cannot be reported to the
// gateway. The agent runs on the server itself and outlives k3s: when the
// run ends it POSTs a gateway.ParkReport to the request's report address,
// signed with the operator key. safe_to_delete is true only when this run
// of parkServer returned nil, which means this run unmounted the disk.
// Anything else, including a report that never arrives, means the server
// must not be deleted.
//
// The agent's service runs in a sandbox (ProtectSystem and PrivateTmp in
// its unit), which gives it a mount namespace of its own: an unmount made
// there does not unmount the disk on the server. So under systemd the park
// itself runs outside it, in a transient unit (systemd-run), as hatchyard
// agent park-run, which writes its outcome to a file in the config folder;
// the agent reads that file. Run by hand, the agent parks in its own
// process, which shares the server's mounts.
//
// A park request is run at most once on a server: it is recorded as
// handled before anything is stopped, and as done just before the setup
// record is written, so a server brought back from the disk acknowledges
// the request (which its gateway hands out again) without parking again.
//
// A park that stopped the apps and then failed starts the server again
// (binds the disk, starts k3s, lets the apps run), so the gateway answers
// again and the console can send the park again. If that fails too, the
// report says server_stopped: someone with a shell on the server must
// start it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/datadisk"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// agentParkDeps is how the agent parks and sends a park report. Tests
// replace it.
var agentParkDeps = struct {
	// post sends body to url with the signature header; it returns the
	// HTTP status.
	post func(ctx context.Context, url string, body []byte, sig string) (int, error)
	// patience is how long a report that does not get through is tried.
	patience time.Duration
	// underSystemd says the agent runs as its systemd service.
	underSystemd func() bool
	// parkOutside runs hatchyard agent park-run for the request in a
	// transient systemd unit, outside the agent's sandbox, and waits for
	// it; its output goes to out.
	parkOutside func(ctx context.Context, dir, id string, out io.Writer) error
}{
	post:         postSigned,
	patience:     15 * time.Minute,
	underSystemd: func() bool { return agentUpgradeDeps.underSystemd() },
	parkOutside:  parkInTransientUnit,
}

// parkResultFile, in the config folder, is where a run of park for a
// request writes how it ended. Root only, on the root disk.
const parkResultFile = "park-result.json"

// parkUnitName is the transient unit park runs in. One at a time: a
// second systemd-run with the name of a unit that still runs fails.
const parkUnitName = "hatchyard-park"

// parkResult is how one run of park for a request ended.
type parkResult struct {
	Request string `json:"request"`
	// Parked: this run unmounted the data disk.
	Parked bool `json:"parked"`
	// ServerStopped: the apps and k3s were stopped, park did not finish,
	// and starting the server again did not work either.
	ServerStopped bool   `json:"server_stopped"`
	Message       string `json:"message"`
}

func writeParkResult(dir string, r parkResult) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return writeFile0600(filepath.Join(dir, parkResultFile), append(b, '\n'))
}

// readParkResult reads the outcome of the run for request id; ok is false
// when there is none for it.
func readParkResult(dir, id string) (parkResult, bool) {
	b, err := os.ReadFile(filepath.Join(dir, parkResultFile))
	if err != nil {
		return parkResult{}, false
	}
	var r parkResult
	if json.Unmarshal(b, &r) != nil || r.Request != id {
		return parkResult{}, false
	}
	return r, true
}

// parkRequestID is the shape of a request id on the park-run command line.
var parkRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// parkInTransientUnit runs hatchyard agent park-run in a transient unit and
// waits for it. The program is the one the agent runs; nothing from the
// request but its checked id is on the command line.
func parkInTransientUnit(_ context.Context, dir, id string, out io.Writer) error {
	exe, err := agentDeps.executable()
	if err != nil {
		return fmt.Errorf("could not find the hatchyard program: %v", err)
	}
	// Not tied to the agent's context: once started, the park runs to its
	// end even when the agent is stopped. No --pipe: the park's output
	// goes to the journal, so a stopped agent (and the pipe it held) can
	// never cut the park off part way.
	fmt.Fprintf(out, "The park runs outside the agent's sandbox, in the unit %s; its lines are in: journalctl -u %s\n", parkUnitName, parkUnitName)
	cmd := exec.Command("systemd-run", "--wait", "--collect", "--quiet",
		"--unit="+parkUnitName, "--description=Hatchyard park, run for the installer agent",
		exe, "agent", "park-run", "--config-dir", dir, "--request", id)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("the park, run outside the agent's sandbox (systemd-run), ended with: %v", err)
	}
	return nil
}

// agentParkRun is hatchyard agent park-run: the park of one request, run
// by the agent in a transient unit. Exit 0 only when this run unmounted the
// disk; the outcome is also in park-result.json.
func agentParkRun(args []string, io IO) int {
	fs := newFlagSet("agent park-run", io)
	var f installFlags
	f.bind(fs)
	var id string
	fs.StringVar(&id, "request", "", "the park request's id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || !parkRequestID.MatchString(id) {
		return fail2(io, "agent park-run is run by the installer agent for a park request: hatchyard agent park-run --config-dir <dir> --request <id>")
	}
	dir := f.dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	ignoreHangup()
	r := parkForRequest(context.Background(), dir, id, func(line string) { fmt.Fprintln(io.Stdout, line) })
	if err := writeParkResult(dir, r); err != nil {
		fmt.Fprintf(io.Stderr, "hatchyard: could not write %s: %v\n", parkResultFile, err)
		return 1
	}
	if !r.Parked {
		fmt.Fprintln(io.Stderr, "hatchyard: "+r.Message)
		return 1
	}
	return 0
}

// parkForRequest parks the server for request id, in the namespace it runs
// in. A park that stopped the apps and failed starts the server again.
func parkForRequest(ctx context.Context, dir, id string, log func(string)) parkResult {
	r := parkResult{Request: id}
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		r.Message = sentence(err) + " Nothing was changed."
		return r
	}
	again := "sudo hatchyard park"
	if dir != systemConfigDir {
		again += " --config-dir " + shellWord(dir)
	}
	stopped := false
	err = parkServer(ctx, parkRun{dir: dir, cfg: cfg, log: log, again: again,
		stopping: func() { stopped = true },
		beforeRecord: func() {
			// In the record as done: a server brought back from this disk
			// acknowledges the request without parking again. If this
			// write fails, the note from before says failed, which still
			// keeps the request from running again.
			if err := recordAgentDone(dir, agentDoneEntry{ID: id, State: "done"}); err != nil {
				log("Could not note the request as done (" + sentence(err) + "); it is still never run again.")
			}
		}})
	if err == nil {
		r.Parked = true
		r.Message = "This server is parked: every app and k3s are stopped, the setup record on the data disk is up to date, and the disk is unmounted. Nothing was deleted. It is safe to delete this server and keep the data disk. To start it again, on this server or a new one with this disk attached: sudo hatchyard up --data-disk auto"
		return r
	}
	r.Message = sentence(err)
	if !stopped {
		return r
	}
	_ = recordAgentDone(dir, agentDoneEntry{ID: id, State: "failed"})
	log("The park did not finish; starting the server again, so its apps run and the park can be sent again…")
	if serr := parkDeps.startAgain(ctx, dir, log); serr != nil {
		r.ServerStopped = true
		r.Message += " Starting the server again did not work either (" + sentence(serr) + "): its apps and k3s stay stopped and the server must not be deleted. Someone with a shell on the server must run: sudo hatchyard up --data-disk auto"
		return r
	}
	r.Message += " The server was started again: k3s runs and its apps are starting, so the park can be sent again once the cause is fixed."
	return r
}

// parkReportClient sends park reports and check-ins: no redirects (a
// report goes to the address it was given, or nowhere), certificates
// checked, and only to public addresses: the agent sends from the
// server's own network.
var parkReportClient = &http.Client{
	// Each send is bounded by its context too: a park report by
	// agentReportTimeout, a check-in by agentCheckinTimeout.
	Timeout:       agentCheckinTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, Control: publicOnly}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	},
}

// publicOnly refuses a connection to an address that is not public: the
// server itself, a private or shared network, link-local (the cloud
// metadata service), multicast.
func publicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !publicIP(ip) {
		return fmt.Errorf("the report address leads to %s, which is not a public address, so the report was not sent there", host)
	}
	return nil
}

// sharedAddressSpace is 100.64.0.0/10 (carrier-grade NAT, RFC 6598).
var sharedAddressSpace = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func publicIP(ip net.IP) bool {
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || sharedAddressSpace.Contains(ip))
}

// postSigned POSTs a signed JSON body (a park report or a check-in) to url
// with parkReportClient and returns the HTTP status.
func postSigned(ctx context.Context, url string, body []byte, sig string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "hatchyard-agent/"+Version)
	req.Header.Set(gateway.ParkSignatureHeader, sig)
	resp, err := parkReportClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}

// parkReportURLOf is a park request's report address.
func parkReportURLOf(req gateway.InstallRequest) string {
	return req.Set[gateway.ParkReportURLKey]
}

// checkPark refuses a park request that is not well formed. What the
// server is (a data disk, one machine) is looked at when it runs, and
// reported to the report address too.
func (a *agent) checkPark(req gateway.InstallRequest) string {
	if req.Action != gateway.ParkAction {
		return fmt.Sprintf("The action %q is not one a park request has (run), so nothing was run.", req.Action)
	}
	if req.Template != nil || req.App != "" || req.Purge || req.Bundle != gateway.ParkBundle || len(req.Set) != 1 {
		return "A park request names its report address and nothing else; nothing was run."
	}
	u := parkReportURLOf(req)
	if req.ReportURL != "" && req.ReportURL != u {
		return "The park request's report address is not the one it was queued with, so nothing was run."
	}
	if err := gateway.CheckReportURL(u); err != nil {
		return sentence(err) + " So nothing was run."
	}
	if !parkRequestID.MatchString(req.ID) {
		return "The park request's id is not one the agent passes on, so nothing was run."
	}
	return ""
}

// runParkRequest parks the server. It returns the summary of a park this
// run finished, and sets a.parked; a park refused or cut off is an error
// that says how the server stands. The recovery key must be there already:
// the agent never makes one, since it would be shown in the request's
// message.
func (a *agent) runParkRequest(ctx context.Context, runIO IO, req gateway.InstallRequest) (string, error) {
	a.parked, a.serverStopped = false, false
	cfg, err := config.LoadInstall(a.dir)
	if err != nil {
		return "", &requestFailure{msg: sentence(err) + " Nothing was changed."}
	}
	if err := parkRefusal(a.dir, cfg); err != nil {
		msg := sentence(err)
		if !strings.Contains(msg, "Nothing was changed") {
			msg += " Nothing was changed."
		}
		return "", &requestFailure{msg: msg}
	}
	st, err := diskDeps.status()
	if err != nil {
		return "", &requestFailure{msg: sentence(err) + " Nothing was changed."}
	}
	if !st.Mounted || !st.Marker {
		return "", &requestFailure{msg: st.Problem(datadisk.DefaultLayout()) + " Nothing was changed; park stops the apps only once their disk is there."}
	}
	if _, err := loadRecoveryKey(a.dir); err != nil {
		if errors.Is(err, errNoRecoveryKey) {
			return "", &requestFailure{msg: "This server has no recovery key yet, so its setup record cannot be written and it cannot be parked. Nothing was changed. Make one on the server with: sudo hatchyard upgrade"}
		}
		return "", &requestFailure{msg: sentence(err) + " Nothing was changed."}
	}
	// From here the server changes: the request is handled, whatever
	// happens next, and is never run again on this server.
	if err := recordAgentDone(a.dir, agentDoneEntry{ID: req.ID, State: "failed"}); err != nil {
		return "", &requestFailure{msg: sentence(err) + " Nothing was changed, since without that note the request could run again."}
	}
	if err := os.Remove(filepath.Join(a.dir, parkResultFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", &requestFailure{msg: fmt.Sprintf("could not remove the outcome of an earlier park (%v). Nothing was changed.", err)}
	}
	var runErr error
	if agentParkDeps.underSystemd() {
		runErr = agentParkDeps.parkOutside(ctx, a.dir, req.ID, runIO.Stdout)
	} else {
		r := parkForRequest(ctx, a.dir, req.ID, func(line string) { fmt.Fprintln(runIO.Stdout, line) })
		if err := writeParkResult(a.dir, r); err != nil {
			runErr = err
		}
	}
	// Only the run's own word that it unmounted the disk counts.
	r, ok := readParkResult(a.dir, req.ID)
	if ok && r.Parked {
		a.parked = true
		return r.Message, nil
	}
	if !ok {
		msg := "The park ended without saying how it went, so the server must not be deleted."
		if runErr != nil {
			msg += " " + sentence(runErr)
		}
		return "", &requestFailure{msg: msg}
	}
	a.serverStopped = r.ServerStopped
	return "", &requestFailure{msg: r.Message}
}

// finishPark ends a park request the agent ran. The report address is
// told in every case; safe_to_delete only when this run parked the
// server. A park that did not finish is also reported failed to the
// gateway, which answers if k3s runs, and recorded as failed.
func (a *agent) finishPark(ctx context.Context, req gateway.InstallRequest, state, msg string) {
	safe := state == "done" && a.parked
	rep := gateway.ParkReport{InstallID: a.installID, InstallRequest: req.ID, State: gateway.ParkStateFailed,
		Message: capTail(a.scrub(msg), agentMaxMessage), At: time.Now().UTC()}
	if safe {
		rep.State, rep.SafeToDelete = gateway.ParkStateParked, true
		a.logf(ctx, slog.LevelInfo, "request %s: the server is parked; the gateway stopped with it, so the outcome goes to the report address only", req.ID)
	} else {
		a.parked = false
		rep.ServerStopped = a.serverStopped
		if msg == "" {
			msg = "The park did not finish."
		}
		// recorded as failed, and the gateway told while it answers
		a.finishWithin(ctx, req.ID, "failed", msg, true, 0)
	}
	a.serverStopped = false
	a.sendParkReport(ctx, parkReportURLOf(req), rep)
}

// sendParkReport POSTs rep to url, signed with the operator key, trying
// again with a growing wait until it is taken (2xx), refused (3xx, or 4xx
// other than 408 and 429), or the patience runs out. A report that never
// gets through leaves the caller with no word, which it reads as not
// safe.
func (a *agent) sendParkReport(ctx context.Context, url string, rep gateway.ParkReport) {
	body, err := json.Marshal(rep)
	if err != nil {
		a.logf(ctx, slog.LevelError, "could not encode the park report: %s", sentence(err))
		return
	}
	sig := gateway.SignParkReport(a.key, body)
	host := reportHostOf(url)
	b := backoff{}
	var waited time.Duration
	for {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentReportTimeout)
		code, err := agentParkDeps.post(rctx, url, body, sig)
		cancel()
		switch {
		case err == nil && code >= 200 && code < 300:
			a.logf(ctx, slog.LevelInfo, "request %s: the park report (%s, safe_to_delete %t) was taken by %s", rep.InstallRequest, rep.State, rep.SafeToDelete, host)
			return
		case err == nil && code >= 300 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests:
			a.logf(ctx, slog.LevelError, "request %s: %s refused the park report with HTTP %d, so it was not sent again", rep.InstallRequest, host, code)
			return
		}
		if err == nil {
			err = fmt.Errorf("HTTP %d", code)
		}
		if waited >= agentParkDeps.patience || ctx.Err() != nil {
			a.logf(ctx, slog.LevelError, "request %s: could not send the park report (%s, safe_to_delete %t) to %s: %s It is not sent again; whoever asked reads no answer as not safe to delete.", rep.InstallRequest, rep.State, rep.SafeToDelete, host, sentence(err))
			return
		}
		d := b.next()
		waited += d
		a.logf(ctx, slog.LevelWarn, "request %s: could not send the park report to %s: %s Trying again in %s.", rep.InstallRequest, host, sentence(err), d)
		agentDeps.sleep(ctx, d)
	}
}

// reportHostOf is the host of a report address, for log lines.
func reportHostOf(u string) string {
	host, _, _ := strings.Cut(strings.TrimPrefix(u, "https://"), "/")
	if host == "" {
		return "the report address"
	}
	return host
}

// afterLoop is what the agent does once its loop ended. After it parked
// the server it stops its own service: the gateway is gone. The service
// stays enabled, so a reboot starts it again, with the disk and k3s; up
// --data-disk auto lets the apps run again.
func (a *agent) afterLoop(ctx context.Context) {
	if !a.parked {
		return
	}
	if !agentParkDeps.underSystemd() {
		a.logf(ctx, slog.LevelInfo, "the server is parked; stopping. Start the agent again once the server is started again")
		return
	}
	// --no-block: systemctl must not wait for this process, which it
	// stops.
	if err := agentDeps.systemctl("stop", "--no-block", agentUnitName); err != nil && !killedByOwnStop(err) {
		a.logf(ctx, slog.LevelWarn, "the server is parked, but its service could not be stopped (%s); it starts again and waits for the gateway", sentence(err))
		return
	}
	a.logf(ctx, slog.LevelInfo, "the server is parked; the agent's service is stopped until the server is started again")
}
