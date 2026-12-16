package cli

// Check-ins: the installer agent tells the console that keeps this server
// where its gateway answers now, so a server moved with hatchyard move
// --domain is found again without anyone typing its new address.
//
// The console sets the gateway's console link (gateway/console_link.go):
// its check-in address and its own id for this install. The agent reads
// the link from its gateway and, when one is set, POSTs a gateway.Checkin
// there, signed with the operator key (gateway.SignCheckin), as soon as it
// starts and then every agentCheckinEvery, give or take
// agentCheckinJitter. hatchyard move restarts the agent once the gateway
// answers at its new address, and an upgrade the agent ran restarts it
// into the new release, so both are told to the console at once. The body
// carries the address the agent reaches its gateway at (hatchyard.yaml
// gateway.url when it started); the console does not take it on its word,
// but checks that the gateway answers there with the key it keeps.
//
// A check-in that does not get through is tried again after
// agentCheckinRetry; nothing else waits on it.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	agentCheckinEvery  = 5 * time.Minute
	agentCheckinJitter = 30 * time.Second
	agentCheckinRetry  = time.Minute
	// agentCheckinTimeout bounds one check-in: the console may check a new
	// address with the gateway before it answers.
	agentCheckinTimeout = time.Minute
)

// agentCheckinDeps is how the agent reads its console link and sends a
// check-in. Tests replace it.
var agentCheckinDeps = struct {
	link func(ctx context.Context, url, key string) (gateway.ConsoleLink, error)
	post func(ctx context.Context, url string, body []byte, sig string) (int, []byte, error)
	now  func() time.Time
}{
	link: func(ctx context.Context, url, key string) (gateway.ConsoleLink, error) {
		return client.New(url, key).ConsoleLink(ctx)
	},
	post: postSignedAnswer,
	now:  time.Now,
}

// checkinState is when the agent next checks in, and whether the last
// try failed (said once, until one gets through).
type checkinState struct {
	next    time.Time
	failing bool
}

// maybeCheckIn checks in when one is due.
func (a *agent) maybeCheckIn(ctx context.Context) {
	now := agentCheckinDeps.now()
	if !a.checkin.next.IsZero() && now.Before(a.checkin.next) {
		return
	}
	jitter := time.Duration(rand.Int64N(int64(2*agentCheckinJitter))) - agentCheckinJitter
	a.checkin.next = now.Add(agentCheckinEvery + jitter)
	where, err := a.checkIn(ctx, now)
	switch {
	case err != nil:
		a.checkin.next = now.Add(agentCheckinRetry)
		if !a.checkin.failing {
			a.logf(ctx, slog.LevelWarn, "could not check in with the console: %s Trying again every minute.", sentence(err))
		}
		a.checkin.failing = true
	case a.checkin.failing && where != "":
		a.logf(ctx, slog.LevelInfo, "checked in with the console at %s again", where)
		a.checkin.failing = false
	default:
		a.checkin.failing = false
	}
}

// checkIn sends one check-in, when the gateway has a console link. It
// returns the console's host, or "" when there is no link.
func (a *agent) checkIn(ctx context.Context, now time.Time) (string, error) {
	lctx, cancel := context.WithTimeout(ctx, agentReportTimeout)
	l, err := agentCheckinDeps.link(lctx, a.url, a.key)
	cancel()
	if err != nil {
		if client.StatusCode(err) == 404 {
			// A gateway older than the console link: nothing to do.
			return "", nil
		}
		return "", fmt.Errorf("could not read the console link from the gateway: %s", a.scrub(sentence(err)))
	}
	if l.CheckinURL == "" {
		a.consoleLink.set("")
		return "", nil
	}
	if err := gateway.CheckConsoleLink(l); err != nil {
		a.consoleLink.set("")
		return "", fmt.Errorf("the gateway's console link is not one the agent uses: %s", sentence(err))
	}
	a.consoleLink.set(l.CheckinURL)
	c := gateway.Checkin{InstallID: a.installID, ConsoleInstall: l.ConsoleInstall,
		GatewayURL: a.url, Version: Version, At: now.UTC().Truncate(time.Second)}
	if !a.noMetrics {
		c.Metrics = a.metricsNow(now)
	}
	host := reportHostOf(l.CheckinURL)
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentCheckinTimeout)
	defer cancel()
	send := func() (int, []byte, error) {
		body, err := json.Marshal(c)
		if err != nil {
			return 0, nil, err
		}
		return agentCheckinDeps.post(pctx, l.CheckinURL, body, gateway.SignCheckin(a.key, body))
	}
	code, answer, err := send()
	if err == nil && code == 400 && c.Metrics != nil && notUnderstood(answer) {
		// A console older than the reading takes no field it does not
		// know: the check-in goes again without it, and so do the next.
		// Any other 400 (a clock off, say) leaves the reading on.
		a.noMetrics = true
		c.Metrics = nil
		code, answer, err = send()
	}
	if err != nil {
		return "", fmt.Errorf("%s did not take the check-in: %s", host, a.scrub(sentence(err)))
	}
	if code < 200 || code > 299 {
		return "", fmt.Errorf("%s refused the check-in with HTTP %d", host, code)
	}
	// The answer: whether this server trusts the console's support
	// certificates (agent_ssh.go). A 204 says it does not; an answer that
	// cannot be read changes nothing.
	switch code {
	case 204:
		a.applySSHTrust(ctx, nil)
	case 200:
		var ans gateway.CheckinAnswer
		if json.Unmarshal(answer, &ans) == nil {
			a.applySSHTrust(ctx, &ans)
		}
	}
	return host, nil
}

// notUnderstood reports whether a console's 400 answer says it could not
// read the check-in's body (gateway.CheckinNotUnderstood).
func notUnderstood(answer []byte) bool {
	var e struct {
		Error string `json:"error"`
	}
	return json.Unmarshal(answer, &e) == nil && e.Error == gateway.CheckinNotUnderstood
}

// postSignedAnswer is postSigned that also returns the answer's body, at
// most gateway.MaxCheckinAnswerBytes of it.
func postSignedAnswer(ctx context.Context, url string, body []byte, sig string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "hatchyard-agent/"+Version)
	req.Header.Set(gateway.CheckinSignatureHeader, sig)
	resp, err := parkReportClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, gateway.MaxCheckinAnswerBytes))
	if err != nil {
		return resp.StatusCode, nil, nil
	}
	return resp.StatusCode, answer, nil
}
