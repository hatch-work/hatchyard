// Package mailtest has test helpers for internal/mail: an in-memory Sender
// for other packages' tests, and a fake SMTP server in server.go.
package mailtest

import (
	"context"
	"sync"

	"github.com/hatch-work/hatchyard/internal/mail"
)

// Recorder is a mail.Sender that keeps what it is given.
type Recorder struct {
	mu   sync.Mutex
	sent []mail.Message
	err  error
}

var _ mail.Sender = (*Recorder)(nil)

// Send records m, or returns the error set with FailWith.
func (r *Recorder) Send(_ context.Context, m mail.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.sent = append(r.sent, m)
	return nil
}

// FailWith makes later sends return err (nil to stop failing).
func (r *Recorder) FailWith(err error) {
	r.mu.Lock()
	r.err = err
	r.mu.Unlock()
}

// Sent returns a copy of the recorded messages, oldest first.
func (r *Recorder) Sent() []mail.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]mail.Message(nil), r.sent...)
}

// Reset forgets the recorded messages.
func (r *Recorder) Reset() {
	r.mu.Lock()
	r.sent = nil
	r.mu.Unlock()
}
