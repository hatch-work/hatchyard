package console

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/mail/mailtest"
)

const (
	outboxTo   = "customer@example.com"
	outboxBody = "Your payment did not go through. Update your card: https://console.example.test/billing?token=secret-test-token"
)

// mailAttempts is the outbox row key's attempts and whether it was sent.
func mailAttempts(t *testing.T, e *testEnv, key string) (int, bool) {
	t.Helper()
	var n int
	var sent bool
	if err := e.store.db.QueryRow(`SELECT attempts, sent_at IS NOT NULL FROM mail_outbox WHERE key = ?`, key).Scan(&n, &sent); err != nil {
		t.Fatal(err)
	}
	return n, sent
}

// openProblem is the open console problem key, if it is open.
func openProblem(t *testing.T, e *testEnv, key string) (consoleProblem, bool) {
	t.Helper()
	ps, err := e.store.OpenProblems()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Key == key {
			return p, true
		}
	}
	return consoleProblem{}, false
}

// problemOpen is whether the console problem key is open.
func problemOpen(t *testing.T, e *testEnv, key string) bool {
	t.Helper()
	_, ok := openProblem(t, e, key)
	return ok
}

func TestOutboxSendsOnceAcrossTwoSweeps(t *testing.T) {
	e, rec := newResetEnv(t)
	for range 2 {
		if err := e.srv.enqueueMail("plan-declined:1", outboxTo, "Your Hatchyard payment didn't go through", outboxBody); err != nil {
			t.Fatal(err)
		}
	}
	if _, sent, err := e.store.MailSentAt("plan-declined:1"); err != nil || sent {
		t.Fatalf("sent before a sweep: %v %v", sent, err)
	}
	e.srv.SweepMail(context.Background())
	e.clock.Advance(time.Minute)
	e.srv.SweepMail(context.Background())
	got := rec.Sent()
	if len(got) != 1 {
		t.Fatalf("sent %d emails, want 1", len(got))
	}
	if got[0].To != outboxTo || got[0].Subject != "Your Hatchyard payment didn't go through" || got[0].Text != outboxBody {
		t.Fatalf("sent %+v", got[0])
	}
	at, sent, err := e.store.MailSentAt("plan-declined:1")
	if err != nil || !sent || !at.Equal(e.clock.Now().Add(-time.Minute)) {
		t.Fatalf("MailSentAt = %v %v %v", at, sent, err)
	}
	if _, sent, err := e.store.MailSentAt("never-queued"); err != nil || sent {
		t.Fatalf("a key never queued: %v %v", sent, err)
	}
	// Queued again after it was sent: still one email.
	if err := e.srv.enqueueMail("plan-declined:1", outboxTo, "again", "again"); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepMail(context.Background())
	if n := len(rec.Sent()); n != 1 {
		t.Fatalf("sent %d emails after queuing a sent key again, want 1", n)
	}
}

// Of two claims of the same try, one wins.
func TestOutboxClaimHasOneWinner(t *testing.T) {
	e, _ := newResetEnv(t)
	if err := e.srv.enqueueMail("k", outboxTo, "Subject", outboxBody); err != nil {
		t.Fatal(err)
	}
	due, err := e.store.DueMail(e.clock.Now(), mailSweepBatch)
	if err != nil || len(due) != 1 {
		t.Fatalf("due %v %v", due, err)
	}
	first, err1 := e.store.ClaimMailTry(due[0].ID, 0, e.clock.Now())
	second, err2 := e.store.ClaimMailTry(due[0].ID, 0, e.clock.Now())
	if err1 != nil || err2 != nil || !first || second {
		t.Fatalf("claims: %v %v (%v %v), want true then false", first, second, err1, err2)
	}
}

// Two sweeps that both read the email as due send it once.
func TestOutboxTwoSweepsRaceSendOnce(t *testing.T) {
	e, rec := newResetEnv(t)
	if err := e.srv.enqueueMail("k", outboxTo, "Subject", outboxBody); err != nil {
		t.Fatal(err)
	}
	// Each sweep waits, after reading, until both have read.
	var read sync.WaitGroup
	read.Add(2)
	e.srv.afterOutboxRead = func() {
		read.Done()
		read.Wait()
	}
	var done sync.WaitGroup
	for range 2 {
		done.Add(1)
		go func() {
			defer done.Done()
			e.srv.SweepMail(context.Background())
		}()
	}
	done.Wait()
	if n := len(rec.Sent()); n != 1 {
		t.Fatalf("two racing sweeps sent %d emails, want 1", n)
	}
	if n, sent := mailAttempts(t, e, "k"); n != 1 || !sent {
		t.Fatalf("attempts %d, sent %v", n, sent)
	}
}

// A console that stopped after claiming a try, before sending, leaves the
// email to the next sweep after the back-off, which sends it once.
func TestOutboxCrashAfterClaimRetriesOnce(t *testing.T) {
	e, rec := newResetEnv(t)
	if err := e.srv.enqueueMail("k", outboxTo, "Subject", outboxBody); err != nil {
		t.Fatal(err)
	}
	due, err := e.store.DueMail(e.clock.Now(), mailSweepBatch)
	if err != nil || len(due) != 1 {
		t.Fatalf("due %v %v", due, err)
	}
	if won, err := e.store.ClaimMailTry(due[0].ID, 0, e.clock.Now()); !won || err != nil {
		t.Fatalf("claim %v %v", won, err)
	}
	e.clock.Advance(4 * time.Minute)
	e.srv.SweepMail(context.Background())
	if len(rec.Sent()) != 0 {
		t.Fatal("sent before the back-off")
	}
	e.clock.Advance(time.Minute)
	e.srv.SweepMail(context.Background())
	e.clock.Advance(time.Hour)
	e.srv.SweepMail(context.Background())
	if n, sent := mailAttempts(t, e, "k"); len(rec.Sent()) != 1 || n != 2 || !sent {
		t.Fatalf("sent %d, attempts %d, marked %v; want 1, 2, true", len(rec.Sent()), n, sent)
	}
}

func TestMailRetryAfter(t *testing.T) {
	for _, c := range []struct {
		attempts int
		want     time.Duration
	}{{0, 0}, {1, 5 * time.Minute}, {2, 10 * time.Minute}, {3, 20 * time.Minute}, {7, 320 * time.Minute}, {8, 6 * time.Hour}, {40, 6 * time.Hour}} {
		if got := mailRetryAfter(c.attempts); got != c.want {
			t.Errorf("mailRetryAfter(%d) = %v, want %v", c.attempts, got, c.want)
		}
	}
}

// failUntilGivenUp sweeps, moving the clock by each back-off, until the
// email key has failed mailGiveUpAttempts times; the recorder must fail.
func failUntilGivenUp(t *testing.T, e *testEnv, key string) {
	t.Helper()
	for {
		n, _ := mailAttempts(t, e, key)
		if n >= mailGiveUpAttempts {
			return
		}
		e.clock.Advance(mailRetryAfter(n))
		e.srv.SweepMail(context.Background())
		if got, _ := mailAttempts(t, e, key); got != n+1 {
			t.Fatalf("after %d failures and the back-off: %d attempts", n, got)
		}
	}
}

func TestOutboxRetriesWithBackoff(t *testing.T) {
	e, rec := newResetEnv(t)
	ctx := context.Background()
	rec.FailWith(errors.New("smtp: refused the recipient: 550 5.1.1 <" + outboxTo + ">: Recipient address rejected"))
	if err := e.srv.enqueueMail("k", outboxTo, "Subject", outboxBody); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepMail(ctx)
	if n, _ := mailAttempts(t, e, "k"); n != 1 {
		t.Fatalf("after the first sweep: %d attempts, want 1", n)
	}
	e.clock.Advance(4 * time.Minute)
	e.srv.SweepMail(ctx)
	if n, _ := mailAttempts(t, e, "k"); n != 1 {
		t.Fatalf("at +4m: %d attempts, want 1 (no try before 5 minutes)", n)
	}
	e.clock.Advance(time.Minute)
	e.srv.SweepMail(ctx)
	if n, _ := mailAttempts(t, e, "k"); n != 2 {
		t.Fatalf("at +5m: %d attempts, want 2", n)
	}
	for n := 2; n < 8; n++ {
		e.clock.Advance(mailRetryAfter(n) - time.Second)
		e.srv.SweepMail(ctx)
		if got, _ := mailAttempts(t, e, "k"); got != n {
			t.Fatalf("tried before its back-off after %d failures", n)
		}
		e.clock.Advance(time.Second)
		e.srv.SweepMail(ctx)
		if got, _ := mailAttempts(t, e, "k"); got != n+1 {
			t.Fatalf("after %d failures: %d attempts, want %d", n, got, n+1)
		}
	}
	if problemOpen(t, e, mailStuckKey) {
		t.Fatal("mail_stuck open before the email was given up")
	}
	logs := e.log.String()
	if strings.Contains(logs, "secret-test-token") || strings.Contains(logs, outboxTo) {
		t.Fatal("the log holds an email's body or address")
	}
	if !strings.Contains(logs, "mail: an email could not be sent") {
		t.Fatal("a failed send was not logged")
	}

	// Mail works again before the email is given up: it is sent.
	rec.FailWith(nil)
	e.clock.Advance(6 * time.Hour)
	e.srv.SweepMail(ctx)
	if n, sent := mailAttempts(t, e, "k"); !sent || n != 9 {
		t.Fatalf("after mail works again: attempts %d, sent %v", n, sent)
	}
	if len(rec.Sent()) != 1 {
		t.Fatalf("sent %d, want 1", len(rec.Sent()))
	}
}

// After 12 failed tries an email is given up: never tried again, counted by
// mail_stuck, which clears 7 days after the last give-up.
func TestOutboxGivesUpAfter12Tries(t *testing.T) {
	e, rec := newResetEnv(t)
	ctx := context.Background()
	rec.FailWith(errors.New("smtp: 550 mailbox unavailable"))
	if err := e.srv.enqueueMail("a", outboxTo, "Subject", outboxBody); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepMail(ctx)
	failUntilGivenUp(t, e, "a")
	p, ok := openProblem(t, e, mailStuckKey)
	if !ok || p.Kind != problemMailStuck || !strings.Contains(p.Detail, "1 email was not sent") {
		t.Fatalf("after the give-up: %+v open %v", p, ok)
	}
	if problemLabels[problemMailStuck] != "Some emails could not be sent" {
		t.Fatalf("label %q", problemLabels[problemMailStuck])
	}
	// Never tried again, even once mail works.
	rec.FailWith(nil)
	e.clock.Advance(24 * time.Hour)
	e.srv.SweepMail(ctx)
	if n, sent := mailAttempts(t, e, "a"); n != mailGiveUpAttempts || sent || len(rec.Sent()) != 0 {
		t.Fatalf("a given-up email: attempts %d, sent %v, %d sent", n, sent, len(rec.Sent()))
	}
	// A second give-up three days later: the count follows, and the 7 days
	// run from it.
	rec.FailWith(errors.New("smtp: 550 mailbox unavailable"))
	e.clock.Advance(2 * 24 * time.Hour)
	if err := e.srv.enqueueMail("b", outboxTo, "Subject", outboxBody); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepMail(ctx)
	failUntilGivenUp(t, e, "b")
	if p, _ := openProblem(t, e, mailStuckKey); !strings.Contains(p.Detail, "2 emails were not sent") {
		t.Fatalf("after two give-ups: %q", p.Detail)
	}
	var last string
	if err := e.store.db.QueryRow(`SELECT last_try_at FROM mail_outbox WHERE key = 'b'`).Scan(&last); err != nil {
		t.Fatal(err)
	}
	lastGiveUp := parseTS(last)
	e.clock.Advance(lastGiveUp.Add(mailStuckFor - time.Minute).Sub(e.clock.Now()))
	e.srv.SweepMail(ctx)
	if p, ok := openProblem(t, e, mailStuckKey); !ok || !strings.Contains(p.Detail, "1 email was not sent") {
		t.Fatalf("a minute before 7 days after the last give-up: %+v %v", p, ok)
	}
	e.clock.Advance(time.Minute)
	e.srv.SweepMail(ctx)
	if problemOpen(t, e, mailStuckKey) {
		t.Fatal("mail_stuck is still open 7 days after the last give-up")
	}
}

func TestOutboxSweepSendsAtMost50OldestFirst(t *testing.T) {
	e, rec := newResetEnv(t)
	for i := range 60 {
		if err := e.srv.enqueueMail(fmt.Sprintf("bulk:%02d", i), outboxTo, fmt.Sprintf("Subject %02d", i), "Body"); err != nil {
			t.Fatal(err)
		}
		e.clock.Advance(time.Second)
	}
	e.srv.SweepMail(context.Background())
	got := rec.Sent()
	if len(got) != mailSweepBatch || got[0].Subject != "Subject 00" || got[49].Subject != "Subject 49" {
		t.Fatalf("the first sweep sent %d, first %q", len(got), got[0].Subject)
	}
	e.srv.SweepMail(context.Background())
	if n := len(rec.Sent()); n != 60 {
		t.Fatalf("after two sweeps: %d sent, want 60", n)
	}
}

func TestOutboxWithoutMailRaisesMailOff(t *testing.T) {
	e := newEnv(t, "")
	if e.srv.mail != nil {
		t.Fatal("the test console has mail set up")
	}
	ctx := context.Background()
	e.srv.SweepMail(ctx)
	if problemOpen(t, e, mailOffKey) {
		t.Fatal("mail_off open with no email waiting")
	}
	if err := e.srv.enqueueMail("k", outboxTo, "Subject", outboxBody); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepMail(ctx)
	if !problemOpen(t, e, mailOffKey) {
		t.Fatal("mail_off is not open on the sweep after an email was queued")
	}
	if n, sent := mailAttempts(t, e, "k"); n != 0 || sent {
		t.Fatalf("without mail: attempts %d, sent %v", n, sent)
	}
	// Mail set up (the console restarted with SMTP): the email goes out and
	// the problem clears.
	rec := &mailtest.Recorder{}
	e.srv.mail = rec
	e.srv.SweepMail(ctx)
	if len(rec.Sent()) != 1 || problemOpen(t, e, mailOffKey) {
		t.Fatalf("with mail: sent %d, mail_off open %v", len(rec.Sent()), problemOpen(t, e, mailOffKey))
	}
}
