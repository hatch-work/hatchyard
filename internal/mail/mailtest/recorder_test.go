package mailtest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/mail/mailtest"
)

func TestRecorder(t *testing.T) {
	var r mailtest.Recorder
	var s mail.Sender = &r
	if err := s.Send(context.Background(), mail.Message{To: "a@example.com", Subject: "s", Text: "t"}); err != nil {
		t.Fatal(err)
	}
	if got := r.Sent(); len(got) != 1 || got[0].To != "a@example.com" {
		t.Fatalf("sent %+v", got)
	}
	r.FailWith(errors.New("down"))
	if err := s.Send(context.Background(), mail.Message{}); err == nil {
		t.Fatal("want failure")
	}
	r.Reset()
	if len(r.Sent()) != 0 {
		t.Fatal("not reset")
	}
}
