package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	testCheckinURL     = "https://console.example.com/api/servers/checkin"
	testConsoleInstall = "0123456789abcdef0123456789abcdef"
)

type checkinFake struct {
	now      time.Time
	link     gateway.ConsoleLink
	linkErr  error
	status   int
	postErr  error
	answer   []byte
	links    int
	sent     []sentReport
	checkins []gateway.Checkin
}

func newCheckinFake(t *testing.T) *checkinFake {
	f := &checkinFake{now: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
		link: gateway.ConsoleLink{CheckinURL: testCheckinURL, ConsoleInstall: testConsoleInstall}, status: 204}
	saved := agentCheckinDeps
	t.Cleanup(func() { agentCheckinDeps = saved })
	agentCheckinDeps.now = func() time.Time { return f.now }
	agentCheckinDeps.link = func(_ context.Context, url, key string) (gateway.ConsoleLink, error) {
		f.links++
		if key != fakeOperatorKey || url != "https://yard.box.example.com" {
			return gateway.ConsoleLink{}, fmt.Errorf("asked %s with another key", url)
		}
		return f.link, f.linkErr
	}
	agentCheckinDeps.post = func(_ context.Context, url string, body []byte, sig string) (int, []byte, error) {
		var c gateway.Checkin
		if err := json.Unmarshal(body, &c); err != nil {
			return 0, nil, err
		}
		f.sent = append(f.sent, sentReport{url: url, sig: sig, body: append([]byte(nil), body...)})
		f.checkins = append(f.checkins, c)
		return f.status, f.answer, f.postErr
	}
	return f
}

func checkinAgent() (*agent, *bytes.Buffer) {
	errOut := new(bytes.Buffer)
	return &agent{dir: "", url: "https://yard.box.example.com", key: fakeOperatorKey, installID: testInstallID,
		mu: new(sync.Mutex), out: new(bytes.Buffer), errOut: errOut, log: slog.New(slog.NewTextHandler(errOut, nil))}, errOut
}

// The agent checks in at once, signed with the operator key, with its
// gateway's address, install id and release, then not again until the
// next one is due (5 minutes, give or take 30 seconds).
func TestAgentChecksIn(t *testing.T) {
	f := newCheckinFake(t)
	a, _ := checkinAgent()
	ctx := context.Background()
	a.maybeCheckIn(ctx)
	if len(f.sent) != 1 {
		t.Fatalf("%d check-ins sent, want 1", len(f.sent))
	}
	s, c := f.sent[0], f.checkins[0]
	if s.url != testCheckinURL || !gateway.VerifyCheckin(fakeOperatorKey, s.body, s.sig) {
		t.Fatalf("check-in to %s, signature %q does not verify", s.url, s.sig)
	}
	if gateway.VerifyParkReport(fakeOperatorKey, s.body, s.sig) {
		t.Fatal("the check-in's signature passes as a park report's")
	}
	if c.InstallID != testInstallID || c.ConsoleInstall != testConsoleInstall || c.GatewayURL != "https://yard.box.example.com" ||
		c.Version != Version || !c.At.Equal(f.now) {
		t.Fatalf("check-in %+v", c)
	}
	if strings.Contains(string(s.body), fakeOperatorKey) {
		t.Fatal("the check-in holds the operator key")
	}
	f.now = f.now.Add(4 * time.Minute)
	a.maybeCheckIn(ctx)
	if len(f.sent) != 1 || f.links != 1 {
		t.Fatalf("checked in again before it was due: %d sent, %d link reads", len(f.sent), f.links)
	}
	f.now = f.now.Add(2 * time.Minute)
	a.maybeCheckIn(ctx)
	if len(f.sent) != 2 {
		t.Fatalf("%d check-ins after 6 minutes, want 2", len(f.sent))
	}
}

// No link, or a gateway older than the link, sends nothing and says
// nothing; a link that is not valid is not used.
func TestAgentCheckinNoLink(t *testing.T) {
	f := newCheckinFake(t)
	a, errOut := checkinAgent()
	ctx := context.Background()
	f.link = gateway.ConsoleLink{}
	a.maybeCheckIn(ctx)
	f.link, f.linkErr = gateway.ConsoleLink{}, fmt.Errorf("%w: there is no such route", client.ErrNotFound)
	f.now = f.now.Add(10 * time.Minute)
	a.maybeCheckIn(ctx)
	if len(f.sent) != 0 || errOut.Len() != 0 {
		t.Fatalf("sent %d, said %q", len(f.sent), errOut.String())
	}
	f.link, f.linkErr = gateway.ConsoleLink{CheckinURL: "https://192.0.2.4/api/servers/checkin", ConsoleInstall: testConsoleInstall}, nil
	f.now = f.now.Add(10 * time.Minute)
	a.maybeCheckIn(ctx)
	if len(f.sent) != 0 {
		t.Fatal("a check-in went to an address the gateway would not take")
	}
}

// A check-in that does not get through is tried again after a minute,
// said once, not on every try.
func TestAgentCheckinRetries(t *testing.T) {
	f := newCheckinFake(t)
	a, errOut := checkinAgent()
	ctx := context.Background()
	f.postErr = errors.New("connection refused")
	a.maybeCheckIn(ctx)
	f.now = f.now.Add(30 * time.Second)
	a.maybeCheckIn(ctx)
	if len(f.sent) != 1 {
		t.Fatalf("%d tries within the minute, want 1", len(f.sent))
	}
	f.now = f.now.Add(31 * time.Second)
	f.postErr, f.status = nil, 403
	a.maybeCheckIn(ctx)
	if len(f.sent) != 2 {
		t.Fatalf("%d tries after a minute, want 2", len(f.sent))
	}
	if n := strings.Count(errOut.String(), "could not check in"); n != 1 {
		t.Fatalf("the failure was said %d times:\n%s", n, errOut.String())
	}
	f.now = f.now.Add(61 * time.Second)
	f.status = 204
	a.maybeCheckIn(ctx)
	if len(f.sent) != 3 || !strings.Contains(errOut.String(), "checked in with the console at console.example.com again") {
		t.Fatalf("recovery: %d sent\n%s", len(f.sent), errOut.String())
	}
}
