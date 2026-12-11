package console

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// The email outbox (mail_outbox). Console code queues an email under a key
// with enqueueMail; SweepMail sends what is due and retries failures with
// back-off. The unique key means the same email is queued once, however
// often it is asked for, and a sweep claims a row before sending it, so two
// sweeps never send it twice. Delivery is at least once: a crash, or a
// database that refuses the "sent" mark, between the mail server taking the
// email and the mark can send it again after the back-off. An email that
// failed mailGiveUpAttempts times is given up (its attempts stay at that
// count with sent_at NULL) and never tried again; problemMailStuck counts
// those for 7 days. Bodies, links and addresses are never logged.

const (
	// mailSweepBatch is the most emails one sweep sends.
	mailSweepBatch = 50
	// mailRetryFirst is the wait after the first failure; each later
	// failure doubles it, up to mailRetryMost.
	mailRetryFirst = 5 * time.Minute
	mailRetryMost  = 6 * time.Hour
	// mailGiveUpAttempts is how many failed tries give an email up.
	mailGiveUpAttempts = 12
	// mailStuckFor is how long after the last give-up problemMailStuck
	// stays open.
	mailStuckFor = 7 * 24 * time.Hour
)

// markSentWaits are the pauses between tries of marking a sent email sent.
var markSentWaits = []time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second}

// The keys and words of the outbox's own console problems.
const (
	mailOffKey    = "mail_off"
	mailStuckKey  = "mail_stuck"
	mailOffDetail = "Emails are waiting because mail is not set up. Set the HATCHYARD_CONSOLE_SMTP_* settings and restart the console; the waiting emails are sent then."
)

// mailStuckDetail is problemMailStuck's words for n emails given up.
func mailStuckDetail(n int) string {
	return fmt.Sprintf("%s in the last 7 days: the console tried each %d times and stopped. Check the mail server and the HATCHYARD_CONSOLE_SMTP_* settings.",
		plural(n, "email was not sent", "emails were not sent"), mailGiveUpAttempts)
}

// mailRetryAfter is how long after its last try an email that failed
// attempts times waits: 5 minutes × 2^(attempts−1), at most 6 hours.
func mailRetryAfter(attempts int) time.Duration {
	if attempts <= 0 {
		return 0
	}
	d := mailRetryFirst
	for i := 1; i < attempts; i++ {
		d *= 2
		if d >= mailRetryMost {
			return mailRetryMost
		}
	}
	return d
}

// outboxMail is one unsent email in the outbox.
type outboxMail struct {
	ID        int64
	Key       string
	To        string
	Subject   string
	Body      string
	Attempts  int
	CreatedAt time.Time
}

// EnqueueMail queues an email under key; a key already queued, sent or not,
// is left as it is.
func (s *Store) EnqueueMail(key, to, subject, body string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO mail_outbox (key, to_addr, subject, body, created_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(key) DO NOTHING`, key, to, subject, body, ts(at))
	return err
}

// MailSentAt is when the email key was sent; false when it was not (yet), or
// was never queued.
func (s *Store) MailSentAt(key string) (time.Time, bool, error) {
	var sent sql.NullString
	err := s.db.QueryRow(`SELECT sent_at FROM mail_outbox WHERE key = ?`, key).Scan(&sent)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !sent.Valid) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return parseTS(sent.String), true, nil
}

// DueMail lists at most limit unsent emails due a try at now, oldest first:
// never tried, or tried fewer than mailGiveUpAttempts times and past the
// back-off of their last try.
func (s *Store) DueMail(now time.Time, limit int) ([]outboxMail, error) {
	// The back-off by attempts, as a CASE of cutoffs: stored times compare
	// as text.
	var when strings.Builder
	args := []any{mailGiveUpAttempts}
	for a := 1; a < mailGiveUpAttempts; a++ {
		when.WriteString(" WHEN ? THEN ?")
		args = append(args, a, ts(now.Add(-mailRetryAfter(a))))
	}
	args = append(args, limit)
	rows, err := s.db.Query(`SELECT id, key, to_addr, subject, body, attempts, created_at FROM mail_outbox
WHERE sent_at IS NULL AND attempts < ?
  AND (last_try_at IS NULL OR last_try_at <= CASE attempts`+when.String()+` END)
ORDER BY created_at, id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []outboxMail
	for rows.Next() {
		var m outboxMail
		var created string
		if err := rows.Scan(&m.ID, &m.Key, &m.To, &m.Subject, &m.Body, &m.Attempts, &created); err != nil {
			return nil, err
		}
		m.CreatedAt = parseTS(created)
		out = append(out, m)
	}
	return out, rows.Err()
}

// WaitingMail is how many unsent emails are still to be tried.
func (s *Store) WaitingMail() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mail_outbox WHERE sent_at IS NULL AND attempts < ?`, mailGiveUpAttempts).Scan(&n)
	return n, err
}

// GivenUpMail is how many emails were given up after since.
func (s *Store) GivenUpMail(since time.Time) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mail_outbox WHERE sent_at IS NULL AND attempts >= ? AND last_try_at > ?`,
		mailGiveUpAttempts, ts(since)).Scan(&n)
	return n, err
}

// ClaimMailTry counts a try of the unsent email id at at, if it has still
// been tried attempts times; false when another sweep tried it first.
func (s *Store) ClaimMailTry(id int64, attempts int, at time.Time) (bool, error) {
	res, err := s.db.Exec(`UPDATE mail_outbox SET attempts = attempts + 1, last_try_at = ?
WHERE id = ? AND attempts = ? AND sent_at IS NULL`, ts(at), id, attempts)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MarkMailSent records that the email id was sent at at.
func (s *Store) MarkMailSent(id int64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE mail_outbox SET sent_at = ? WHERE id = ? AND sent_at IS NULL`, ts(at), id)
	return err
}

// enqueueMail queues an email to one address; the same key twice is one
// email. SweepMail sends it.
func (s *Server) enqueueMail(key, to, subject, body string) error {
	return s.store.EnqueueMail(key, to, subject, body, s.now())
}

// SweepMail sends the outbox's due emails, oldest first, at most
// mailSweepBatch, and opens or clears the outbox's problems. Without mail
// set up it sends nothing, and problemMailOff is open while any email waits.
func (s *Server) SweepMail(ctx context.Context) {
	now := s.now()
	if s.mail == nil {
		n, err := s.store.WaitingMail()
		if err != nil {
			s.log.ErrorContext(ctx, "mail: the outbox could not be read", "err", err)
			return
		}
		s.setProblem(ctx, mailOffKey, problemMailOff, n > 0, mailOffDetail, now)
		return
	}
	s.setProblem(ctx, mailOffKey, problemMailOff, false, "", now)

	due, err := s.store.DueMail(now, mailSweepBatch)
	if err != nil {
		s.log.ErrorContext(ctx, "mail: the outbox could not be read", "err", err)
		return
	}
	if s.afterOutboxRead != nil {
		s.afterOutboxRead()
	}
	for _, m := range due {
		if ctx.Err() != nil {
			return
		}
		won, err := s.store.ClaimMailTry(m.ID, m.Attempts, now)
		if err != nil {
			s.log.ErrorContext(ctx, "mail: an email's try could not be recorded, so it was not sent", "mail_key", m.Key, "err", err)
			continue
		}
		if !won {
			continue // another sweep took it
		}
		attempts := m.Attempts + 1
		sctx, cancel := context.WithTimeout(ctx, mail.DefaultTimeout)
		err = s.mail.Send(sctx, mail.Message{To: m.To, Subject: m.Subject, Text: m.Body})
		cancel()
		if err != nil {
			// The mail package keeps bodies and passwords out of its errors,
			// but a refusal can quote the recipient's address.
			if attempts >= mailGiveUpAttempts {
				s.log.WarnContext(ctx, "mail: an email could not be sent and is given up",
					"mail_key", m.Key, "attempts", attempts, "err", obs.HidePII(err.Error()))
			} else {
				s.log.WarnContext(ctx, "mail: an email could not be sent; it is tried again later",
					"mail_key", m.Key, "attempts", attempts, "retry_in", mailRetryAfter(attempts).String(), "err", obs.HidePII(err.Error()))
			}
			continue
		}
		s.markSent(ctx, m, now)
	}
	n, err := s.store.GivenUpMail(now.Add(-mailStuckFor))
	if err != nil {
		s.log.ErrorContext(ctx, "mail: the given-up emails could not be counted", "err", err)
		return
	}
	s.setProblem(ctx, mailStuckKey, problemMailStuck, n > 0, mailStuckDetail(n), now)
}

// markSent marks the sent email m sent, trying again after each of
// markSentWaits. When every try fails the email is sent again after its
// back-off: at least once.
func (s *Server) markSent(ctx context.Context, m outboxMail, now time.Time) {
	err := s.store.MarkMailSent(m.ID, now)
retry:
	for i := 0; err != nil && i < len(markSentWaits); i++ {
		select {
		case <-ctx.Done():
			break retry
		case <-time.After(markSentWaits[i]):
			err = s.store.MarkMailSent(m.ID, now)
		}
	}
	if err != nil {
		s.log.ErrorContext(ctx, "mail: an email was sent but could not be marked sent; it may be sent again", "mail_key", m.Key, "err", err)
	}
}

// setProblem opens the console problem key (with kind and detail) when open
// is true, and clears it otherwise. An open problem's detail is brought up
// to date.
func (s *Server) setProblem(ctx context.Context, key, kind string, open bool, detail string, now time.Time) {
	var err error
	if open {
		err = s.store.OpenProblem(key, kind, 0, detail, now)
		if err == nil {
			err = s.store.SetProblemDetail(key, detail)
		}
	} else {
		err = s.store.ClearProblem(key, now)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "a console problem could not be recorded", "problem_key", key, "open", open, "err", err)
	}
}
