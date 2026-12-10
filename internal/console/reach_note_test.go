package console

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// A workspace whose address answers 404 for two reads gets one plain
// admin line that says what to do, not the same status twice.
func TestReachNoteNotFoundIsPlainAndOnce(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r := httptest.NewRequest("GET", "/installs/x", nil)
	n := s.reachNoteOf(r, &Install{ID: "x"}, client.ErrNotFound, client.ErrNotFound)
	if strings.Contains(n.Detail, "status 404") {
		t.Errorf("detail shows a raw status: %q", n.Detail)
	}
	if strings.Count(n.Detail, "answers as a gateway") != 1 {
		t.Errorf("detail should name the problem once: %q", n.Detail)
	}
	if !strings.Contains(n.Detail, "This workspace moved") {
		t.Errorf("detail should say how to fix it: %q", n.Detail)
	}
	if n.Text != settingUpProblem || n.NeedsInput {
		t.Errorf("customer line changed: %+v", n)
	}
}
