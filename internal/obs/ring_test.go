package obs

import (
	"bytes"
	"fmt"
	"log/slog"
	"testing"
)

func TestRingKeepsLast100Errors(t *testing.T) {
	logger, shutdown := Setup(Options{Component: "console", Version: "v1", Out: &bytes.Buffer{}})
	defer shutdown()

	for i := range 150 {
		logger.Error(fmt.Sprintf("e%d", i), slog.String("password", "p"))
		logger.Info("info line")
	}
	got := Recent()
	if len(got) != 100 {
		t.Fatalf("Recent() has %d records, want 100", len(got))
	}
	if got[0].Message != "e149" || got[99].Message != "e50" {
		t.Fatalf("order: first %q last %q, want e149 then e50", got[0].Message, got[99].Message)
	}
	for _, r := range got {
		if r.Message == "info line" {
			t.Fatal("an Info record was kept")
		}
		if r.Component != "console" {
			t.Fatalf("Component = %q", r.Component)
		}
	}
	if got[0].Attrs["password"] != hiddenText {
		t.Fatalf("ring attr password = %q, want hidden", got[0].Attrs["password"])
	}

	// Recent returns a copy.
	got[0].Attrs["password"] = "changed"
	if Recent()[0].Attrs["password"] != hiddenText {
		t.Fatal("Recent() shares its maps with the ring")
	}
}
