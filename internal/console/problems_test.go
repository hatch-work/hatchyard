package console

import (
	"context"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestOpenProblemOnceAndReopen(t *testing.T) {
	e := newEnv(t, "")
	t0 := e.clock.Now()
	if err := e.store.OpenProblem("k", problemDeleteBlocked, 0, "first", t0); err != nil {
		t.Fatal(err)
	}
	// Open again while open: no change.
	if err := e.store.OpenProblem("k", problemHoldIncomplete, 0, "second", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ps, err := e.store.OpenProblems()
	if err != nil || len(ps) != 1 || ps[0].Kind != problemDeleteBlocked || ps[0].Detail != "first" || !ps[0].OpenedAt.Equal(t0) || ps[0].TeamID != 0 {
		t.Fatalf("open problems %+v %v", ps, err)
	}
	if err := e.store.ClearProblem("k", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if ps, _ := e.store.OpenProblems(); len(ps) != 0 {
		t.Fatalf("cleared but still open: %+v", ps)
	}
	// Cleared, then opened: a new episode.
	acct := e.addAccount("buyer@example.test", "a long test password", false)
	team := teamOf(t, e, acct)
	if err := e.store.OpenProblem("k", problemHoldIncomplete, team, "third", t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	ps, _ = e.store.OpenProblems()
	if len(ps) != 1 || ps[0].Kind != problemHoldIncomplete || ps[0].Detail != "third" || ps[0].TeamID != team || !ps[0].OpenedAt.Equal(t0.Add(3*time.Hour)) {
		t.Fatalf("reopened %+v", ps)
	}
	// Clearing a key that is not open is no error.
	if err := e.store.ClearProblem("never-opened", t0); err != nil {
		t.Fatal(err)
	}
}

func TestEveryProblemKindHasALabel(t *testing.T) {
	for _, k := range []string{problemPaidOrderRetrying, problemPaidOrderSlow, problemPaidUnplaced, problemStripeVersion,
		problemPlanUnknown, problemPriceMismatch, problemCheckoutMismatch, problemHoldIncomplete, problemDeleteBlocked,
		problemMailOff, problemMailStuck, problemExtraServer, problemPaidTwice, problemPlanUnpaid, problemPlanEnded, problemTemplateAppNotOurs, problemBlockUpgrade, problemDiskKept} {
		if _, ok := problemLabels[k]; !ok {
			t.Errorf("problem kind %q has no label", k)
		}
	}
}

func TestConsoleProblemsOnHealthAndAlertOnce(t *testing.T) {
	e, a := healthEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	acct := e.addAccount("buyer@example.test", "a long test password", false)
	team, err := e.store.Team(teamOf(t, e, acct))
	if err != nil {
		t.Fatal(err)
	}
	if body := a.do("GET", "/admin/health", nil).Body.String(); !strings.Contains(body, "Problems the console found") || !strings.Contains(body, "The console has no open problems.") {
		t.Fatal("the Health page lacks the empty console problems section")
	}
	if err := e.store.OpenProblem("hold:7", problemHoldIncomplete, team.ID, "An app built from the team's code could not be stopped.", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	rec := a.do("GET", "/admin/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health: %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{problemLabels[problemHoldIncomplete], team.Name, "An app built from the team&#39;s code could not be stopped."} {
		if !strings.Contains(body, want) {
			t.Errorf("the Health page lacks %q", want)
		}
	}
	if strings.Contains(body, "The console has no open problems.") {
		t.Error("the Health page says no problems while one is open")
	}

	ctx := context.Background()
	e.srv.sweepHealthOnce(ctx, e.clock.Now())
	e.srv.sweepHealthOnce(ctx, e.clock.Now().Add(5*time.Minute))
	if c.n() != 1 || c.keys[0] != "console:hold:7" {
		t.Fatalf("alerts %v %v, want one keyed console:hold:7", c.msgs, c.keys)
	}

	if err := e.store.ClearProblem("hold:7", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if body := a.do("GET", "/admin/health", nil).Body.String(); strings.Contains(body, problemLabels[problemHoldIncomplete]) {
		t.Error("a cleared problem is still on the Health page")
	}
	// Cleared, swept, then open again: a new episode alerts again.
	e.srv.sweepHealthOnce(ctx, e.clock.Now().Add(10*time.Minute))
	if err := e.store.OpenProblem("hold:7", problemHoldIncomplete, team.ID, "again", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.srv.sweepHealthOnce(ctx, e.clock.Now().Add(15*time.Minute))
	if c.n() != 2 {
		t.Fatalf("alerts after the problem came back: %d, want 2", c.n())
	}
}

// When the console's problems cannot be read, the page says so and the
// sweep neither clears nor raises their episodes.
func TestConsoleProblemsUnreadable(t *testing.T) {
	e, a := healthEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	if err := e.store.OpenProblem("mail_off", problemMailOff, 0, mailOffDetail, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	e.srv.sweepHealthOnce(ctx, e.clock.Now())
	if c.n() != 1 {
		t.Fatalf("alerts %d, want 1", c.n())
	}
	if _, err := e.store.db.Exec(`ALTER TABLE console_problems RENAME TO console_problems_gone`); err != nil {
		t.Fatal(err)
	}
	if body := a.do("GET", "/admin/health", nil).Body.String(); !strings.Contains(body, "Could not read the console's own problems") {
		t.Error("the Health page does not say the console's problems could not be read")
	}
	e.srv.sweepHealthOnce(ctx, e.clock.Now().Add(5*time.Minute))
	if _, err := e.store.db.Exec(`ALTER TABLE console_problems_gone RENAME TO console_problems`); err != nil {
		t.Fatal(err)
	}
	e.srv.sweepHealthOnce(ctx, e.clock.Now().Add(10*time.Minute))
	if c.n() != 1 {
		t.Fatalf("an unreadable sweep restarted the episode: %d alerts, want 1", c.n())
	}
}

func TestServerNetworkProblemLabels(t *testing.T) {
	for kind, want := range map[string]string{
		"server_down":          "Server not answering",
		"server_ports_open":    "Internal ports open to the internet",
		"server_cert_expiring": "Certificate close to expiring or not valid",
		"server_address":       "Address does not point at the server",
	} {
		if got := problemLabel(kind); got != want {
			t.Errorf("label of %s = %q, want %q", kind, got, want)
		}
	}
	for _, k := range []string{problemServerDown, problemServerPorts, problemServerCert, problemServerAddress} {
		if _, ok := problemLabels[k]; !ok {
			t.Errorf("problem kind %q has no label", k)
		}
	}
}

func TestDataDiskProblemLabels(t *testing.T) {
	for kind, want := range map[string]string{
		model.ProblemDataDiskMissing: "Data disk missing",
		model.ProblemDataDiskFull:    "Data disk nearly full",
	} {
		if got := problemLabel(kind); got != want {
			t.Errorf("label of %s = %q, want %q", kind, got, want)
		}
	}
}
