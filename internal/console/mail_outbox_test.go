package console

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// problemOpen is whether the console problem key is open.
func problemOpen(t *testing.T, e *testEnv, key string) bool {
	t.Helper()
	ps, err := e.store.OpenProblems()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Key == key {
			return true
		}
	}
	return false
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

func TestOutboxRetriesWithBackoff(t *testing.T) {
	e, rec := newResetEnv(t)
	ctx := context.Background()
	rec.FailWith(errors.New("smtp: 451 try again later"))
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
	for n := 2; n < mailStuckAttempts; n++ {
		if problemOpen(t, e, mailStuckKey) {
			t.Fatalf("mail_stuck open after %d failures", n)
		}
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
	if !problemOpen(t, e, mailStuckKey) {
		t.Fatal("mail_stuck is not open after 8 failures")
	}
	if strings.Contains(e.log.String(), "secret-test-token") || strings.Contains(e.log.String(), outboxTo) {
		t.Fatal("the log holds an email's body or address")
	}
	if !strings.Contains(e.log.String(), "mail: an email could not be sent") {
		t.Fatal("a failed send was not logged")
	}

	rec.FailWith(nil)
	e.clock.Advance(6 * time.Hour)
	e.srv.SweepMail(ctx)
	if n, sent := mailAttempts(t, e, "k"); !sent || n != 9 {
		t.Fatalf("after mail works again: attempts %d, sent %v", n, sent)
	}
	if len(rec.Sent()) != 1 {
		t.Fatalf("sent %d, want 1", len(rec.Sent()))
	}
	if problemOpen(t, e, mailStuckKey) {
		t.Fatal("mail_stuck is still open after the email was sent")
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
	if err := e.srv.enqueueMail("k", outboxTo, "Subject", outboxBody); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(59 * time.Minute)
	e.srv.SweepMail(ctx)
	if problemOpen(t, e, mailOffKey) {
		t.Fatal("mail_off open before the email waited an hour")
	}
	e.clock.Advance(2 * time.Minute)
	e.srv.SweepMail(ctx)
	if !problemOpen(t, e, mailOffKey) {
		t.Fatal("mail_off is not open after the email waited an hour")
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
