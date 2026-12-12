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
// A park request is run at most once on a server: it is recorded as
// handled before anything is stopped, and as done just before the setup
// record is written, so a server brought back from the disk acknowledges
// the request (which its gateway hands out again) without parking again.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/datadisk"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// agentParkDeps is how the agent sends a park report. Tests replace it.
var agentParkDeps = struct {
	// post sends body to url with the signature header; it returns the
	// HTTP status.
	post func(ctx context.Context, url string, body []byte, sig string) (int, error)
	// patience is how long a report that does not get through is tried.
	patience time.Duration
	// underSystemd says the agent runs as its systemd service.
	underSystemd func() bool
}{
	post:         postParkReport,
	patience:     15 * time.Minute,
	underSystemd: func() bool { return agentUpgradeDeps.underSystemd() },
}

// parkReportClient sends park reports: no redirects (a report goes to the
// address the request named, or nowhere), certificates checked.
var parkReportClient = &http.Client{
	Timeout:       agentReportTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func postParkReport(ctx context.Context, url string, body []byte, sig string) (int, error) {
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
	return ""
}

// runParkRequest parks the server. It returns the summary of a park this
// run finished, and sets a.parked; a park refused or cut off is an error
// that says how the server stands. The recovery key must be there already:
// the agent never makes one, since it would be shown in the request's
// message.
func (a *agent) runParkRequest(ctx context.Context, runIO IO, req gateway.InstallRequest) (string, error) {
	a.parked = false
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
	again := "sudo hatchyard park"
	if a.dir != systemConfigDir {
		again += " --config-dir " + shellWord(a.dir)
	}
	log := func(line string) { fmt.Fprintln(runIO.Stdout, line) }
	err = parkServer(ctx, parkRun{dir: a.dir, cfg: cfg, log: log, again: again,
		beforeRecord: func() {
			// In the record as done: a server brought back from this disk
			// acknowledges the request without parking again.
			if err := recordAgentDone(a.dir, agentDoneEntry{ID: req.ID, State: "done"}); err != nil {
				a.logf(ctx, slog.LevelWarn, "%s", sentence(err))
			}
		}})
	if err != nil {
		return "", &requestFailure{msg: sentence(err)}
	}
	a.parked = true
	return "This server is parked: every app and k3s are stopped, the setup record on the data disk is up to date, and the disk is unmounted. Nothing was deleted. It is safe to delete this server and keep the data disk. To start it again, on this server or a new one with this disk attached: sudo hatchyard up --data-disk auto", nil
}

// finishPark ends a park request the agent ran. The report address is
// told in every case; safe_to_delete only when this run parked the
// server. A park that did not finish is also reported failed to the
// gateway, which answers if k3s still runs, and recorded as failed.
func (a *agent) finishPark(ctx context.Context, req gateway.InstallRequest, state, msg string) {
	safe := state == "done" && a.parked
	rep := gateway.ParkReport{InstallID: a.installID, InstallRequest: req.ID, State: gateway.ParkStateFailed,
		Message: capTail(a.scrub(msg), agentMaxMessage), At: time.Now().UTC()}
	if safe {
		rep.State, rep.SafeToDelete = gateway.ParkStateParked, true
		a.logf(ctx, slog.LevelInfo, "request %s: the server is parked; the gateway stopped with it, so the outcome goes to the report address only", req.ID)
	} else {
		a.parked = false
		if msg == "" {
			msg = "The park did not finish."
		}
		// recorded as failed, and the gateway told while it answers
		a.finishWithin(ctx, req.ID, "failed", msg, true, 0)
	}
	a.sendParkReport(ctx, parkReportURLOf(req), rep)
}

// sendParkReport POSTs rep to url, signed with the operator key, trying
// again with a growing wait until it is taken (2xx), refused (4xx other
// than 408 and 429), or the patience runs out. A report that never gets
// through leaves the caller with no word, which it reads as not safe.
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
		case err == nil && code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests:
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
// the server it stops its own service: the gateway is gone, and up
// --data-disk auto starts the service again with the server.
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
	if err := agentDeps.systemctl("stop", "--no-block", agentUnitName); err != nil {
		a.logf(ctx, slog.LevelWarn, "the server is parked, but its service could not be stopped (%s); it starts again and waits for the gateway", sentence(err))
		return
	}
	a.logf(ctx, slog.LevelInfo, "the server is parked; the agent's service is stopped until the server is started again")
}
