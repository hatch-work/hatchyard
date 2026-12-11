package console

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/hatch-work/hatchyard/internal/mail"
)

// The email outbox (mail_outbox). Console code queues an email under a key
// with enqueueMail; SweepMail sends what is due and retries failures with
// back-off. The unique key means the same email is queued, and sent, once,
// however often it is asked for. Bodies, links and addresses are never
// logged.

const (
	// mailSweepBatch is the most emails one sweep sends.
	mailSweepBatch = 50
	// mailRetryFirst is the wait after the first failure; each later
	// failure doubles it, up to mailRetryMost.
	mailRetryFirst = 5 * time.Minute
	mailRetryMost  = 6 * time.Hour
	// mailStuckAttempts is how many failed sends of one email open
	// problemMailStuck.
	mailStuckAttempts = 8
	// mailOffAfter is how long an email may wait while mail is not set up
	// before problemMailOff opens.
	mailOffAfter = time.Hour
)

// The keys and words of the outbox's own console problems. The words name
// no count: an open problem keeps the words it opened with.
const (
	mailOffKey      = "mail_off"
	mailStuckKey    = "mail_stuck"
	mailOffDetail   = "Emails have waited more than an hour because mail is not set up. Set the HATCHYARD_CONSOLE_SMTP_* settings and restart the console; the waiting emails are sent then."
	mailStuckDetail = "An email has failed to send 8 times. Check the mail server and the HATCHYARD_CONSOLE_SMTP_* settings; the console keeps trying it every 6 hours."
)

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
	LastTry   *time.Time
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

// UnsentMail lists the unsent emails, oldest first.
func (s *Store) UnsentMail() ([]outboxMail, error) {
	rows, err := s.db.Query(`SELECT id, key, to_addr, subject, body, attempts, last_try_at, created_at FROM mail_outbox
WHERE sent_at IS NULL ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []outboxMail
	for rows.Next() {
		var m outboxMail
		var last sql.NullString
		var created string
		if err := rows.Scan(&m.ID, &m.Key, &m.To, &m.Subject, &m.Body, &m.Attempts, &last, &created); err != nil {
			return nil, err
		}
		m.LastTry = timeOrNil(last)
		m.CreatedAt = parseTS(created)
		out = append(out, m)
	}
	return out, rows.Err()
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
// set up it sends nothing, and problemMailOff opens once an email has
// waited mailOffAfter.
func (s *Server) SweepMail(ctx context.Context) {
	now := s.now()
	unsent, err := s.store.UnsentMail()
	if err != nil {
		s.log.ErrorContext(ctx, "mail: the outbox could not be read", "err", err)
		return
	}
	if s.mail == nil {
		s.noteMailOff(ctx, unsent, now)
		return
	}
	s.setProblem(ctx, mailOffKey, problemMailOff, false, "", now)

	stuck := 0
	tries := 0
	for _, m := range unsent {
		if ctx.Err() != nil {
			return
		}
		due := m.LastTry == nil || !now.Before(m.LastTry.Add(mailRetryAfter(m.Attempts)))
		if !due || tries >= mailSweepBatch {
			if m.Attempts >= mailStuckAttempts {
				stuck++
			}
			continue
		}
		tries++
		won, err := s.store.ClaimMailTry(m.ID, m.Attempts, now)
		if err != nil {
			s.log.ErrorContext(ctx, "mail: an email's try could not be recorded, so it was not sent", "mail_key", m.Key, "err", err)
			if m.Attempts >= mailStuckAttempts {
				stuck++
			}
			continue
		}
		if !won {
			continue
		}
		attempts := m.Attempts + 1
		sctx, cancel := context.WithTimeout(ctx, mail.DefaultTimeout)
		err = s.mail.Send(sctx, mail.Message{To: m.To, Subject: m.Subject, Text: m.Body})
		cancel()
		if err != nil {
			// The mail package keeps bodies and passwords out of its errors.
			s.log.WarnContext(ctx, "mail: an email could not be sent; it is tried again later",
				"mail_key", m.Key, "attempts", attempts, "retry_in", mailRetryAfter(attempts).String(), "err", err)
			if attempts >= mailStuckAttempts {
				stuck++
			}
			continue
		}
		if err := s.store.MarkMailSent(m.ID, now); err != nil {
			// It may be sent again after the back-off: better twice than never.
			s.log.ErrorContext(ctx, "mail: an email was sent but could not be marked sent", "mail_key", m.Key, "err", err)
		}
	}
	s.setProblem(ctx, mailStuckKey, problemMailStuck, stuck > 0, mailStuckDetail, now)
}

// noteMailOff opens problemMailOff when an unsent email has waited
// mailOffAfter with mail not set up, and clears it otherwise.
func (s *Server) noteMailOff(ctx context.Context, unsent []outboxMail, now time.Time) {
	waiting := 0
	for _, m := range unsent {
		if now.Sub(m.CreatedAt) >= mailOffAfter {
			waiting++
		}
	}
	s.setProblem(ctx, mailOffKey, problemMailOff, waiting > 0, mailOffDetail, now)
}

// setProblem opens the console problem key (with kind and detail) when open
// is true, and clears it otherwise.
func (s *Server) setProblem(ctx context.Context, key, kind string, open bool, detail string, now time.Time) {
	var err error
	if open {
		err = s.store.OpenProblem(key, kind, 0, detail, now)
	} else {
		err = s.store.ClearProblem(key, now)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "a console problem could not be recorded", "problem_key", key, "open", open, "err", err)
	}
}
