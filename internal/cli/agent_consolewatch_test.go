package cli

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestConsoleHealthURL(t *testing.T) {
	for in, want := range map[string]string{
		testCheckinURL:                         "https://console.example.com/healthz",
		"https://console.example.com:8443/x":   "https://console.example.com:8443/healthz",
		"http://console.example.com/api":       "",
		"https://user:pw@console.example.com/": "",
		"":                                     "",
		"not a url":                            "",
	} {
		if got := consoleHealthURL(in); got != want {
			t.Errorf("consoleHealthURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// Down once at the fifth miss in a row, never again while down, back once.
func TestConsoleWatchStep(t *testing.T) {
	var w consoleWatch
	var said []int
	for _, ok := range []bool{false, false, false, false, true, false, false, false, false, false, false, false, true, true} {
		if s := w.step(ok); s != consoleSaysNothing {
			said = append(said, s)
		}
	}
	if len(said) != 2 || said[0] != consoleSaysDown || said[1] != consoleSaysBack {
		t.Fatalf("said %v, want [down back]", said)
	}
}

// The probe asks only the console's /healthz, with nothing of the server,
// and logs one Error when it is down and one line when it is back.
func TestAgentProbesTheConsole(t *testing.T) {
	saved := consoleWatchDeps
	t.Cleanup(func() { consoleWatchDeps = saved })
	var asked []string
	status, fail := http.StatusOK, error(nil)
	consoleWatchDeps.get = func(_ context.Context, u string) (int, error) {
		asked = append(asked, u)
		return status, fail
	}
	a, errOut := checkinAgent()
	var w consoleWatch
	ctx := context.Background()

	// No console link yet: nothing is asked.
	a.probeConsole(ctx, &w)
	if len(asked) != 0 {
		t.Fatalf("asked %v with no link", asked)
	}
	a.consoleLink.set(testCheckinURL)
	a.probeConsole(ctx, &w)
	if len(asked) != 1 || asked[0] != "https://console.example.com/healthz" {
		t.Fatalf("asked %v", asked)
	}

	fail = errors.New("connection refused")
	for i := 0; i < consoleDownAfter+3; i++ {
		a.probeConsole(ctx, &w)
	}
	status = http.StatusBadGateway
	fail = nil
	a.probeConsole(ctx, &w)
	if n := strings.Count(errOut.String(), "level=ERROR"); n != 1 {
		t.Fatalf("%d errors:\n%s", n, errOut.String())
	}
	if !strings.Contains(errOut.String(), "the console at console.example.com has not answered for 5 minutes") {
		t.Fatalf("log:\n%s", errOut.String())
	}
	status = http.StatusOK
	a.probeConsole(ctx, &w)
	a.probeConsole(ctx, &w)
	if n := strings.Count(errOut.String(), "answers again"); n != 1 {
		t.Fatalf("said back %d times:\n%s", n, errOut.String())
	}
	if strings.Contains(errOut.String(), fakeOperatorKey) {
		t.Fatal("the key reached the log")
	}

	// The link removed: the count starts again.
	fail = errors.New("down")
	for i := 0; i < consoleDownAfter-1; i++ {
		a.probeConsole(ctx, &w)
	}
	a.consoleLink.set("")
	a.probeConsole(ctx, &w)
	a.consoleLink.set(testCheckinURL)
	a.probeConsole(ctx, &w)
	if n := strings.Count(errOut.String(), "level=ERROR"); n != 1 {
		t.Fatalf("a removed link did not start the count again: %d errors", n)
	}
}

// A check-in that reads the link hands it to the watch; one with no link
// clears it.
func TestCheckinSetsTheConsoleLink(t *testing.T) {
	f := newCheckinFake(t)
	a, _ := checkinAgent()
	a.maybeCheckIn(context.Background())
	if got := a.consoleLink.get(); got != testCheckinURL {
		t.Fatalf("link %q", got)
	}
	f.link.CheckinURL = ""
	a.checkin.next = f.now
	a.maybeCheckIn(context.Background())
	if got := a.consoleLink.get(); got != "" {
		t.Fatalf("link %q after it was removed", got)
	}
}

// The watch runs on its own clock, stops when its context ends, and
// probes once per tick.
func TestWatchConsoleRunsAndStops(t *testing.T) {
	saved := consoleWatchDeps
	t.Cleanup(func() { consoleWatchDeps = saved })
	ticks := make(chan time.Time)
	consoleWatchDeps.ticker = func(d time.Duration) (<-chan time.Time, func()) {
		if d != consoleProbeEvery {
			t.Errorf("ticker %s", d)
		}
		return ticks, func() {}
	}
	asked := make(chan string, 4)
	consoleWatchDeps.get = func(_ context.Context, u string) (int, error) {
		asked <- u
		return http.StatusOK, nil
	}
	a, _ := checkinAgent()
	a.consoleLink.set(testCheckinURL)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.watchConsole(ctx); close(done) }()
	ticks <- time.Now()
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("no probe after a tick")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the watch did not stop")
	}
}
