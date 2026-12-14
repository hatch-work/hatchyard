package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func TestChangesCommands(t *testing.T) {
	g := cliHarness(t)
	ctx := context.Background()
	if _, err := g.CreateApp(ctx, "console", gateway.AppInput{Name: "shop", Recipe: "uptime-kuma", Size: "small"}); err != nil {
		t.Fatal(err)
	}
	dev := model.ChangeActor{Member: "3", Role: model.RoleDeveloper, Email: "dev@example.com"}
	for _, r := range []gateway.ChangeRequest{
		{Kind: model.ChangeKindSettings, App: "shop", Summary: "Raise the upload limit"},
		{Kind: model.ChangeKindRemove, App: "shop", Summary: "Take the shop down"},
	} {
		if _, _, err := g.RequestChange(ctx, dev, "", model.ChangeOperatorClient, r); err != nil {
			t.Fatal(err)
		}
	}
	code, out, errOut := run(t, "changes", "list")
	if code != 0 || !strings.Contains(out, "#1") || !strings.Contains(out, "waiting_approval") || !strings.Contains(out, "Changes wait for approval") {
		t.Fatalf("list: %d %q %q", code, out, errOut)
	}
	code, out, _ = run(t, "changes", "show", "#1")
	if code != 0 || !strings.Contains(out, "Change #1: settings of shop") || !strings.Contains(out, "dev@example.com") || !strings.Contains(out, "opened by dev@example.com") {
		t.Fatalf("show: %d %q", code, out)
	}
	code, out, errOut = run(t, "changes", "approve", "--note", "fine", "1")
	if code != 0 || !strings.Contains(out, "Change #1 is scheduled") {
		t.Fatalf("approve: %d %q %q", code, out, errOut)
	}
	if code, _, errOut := run(t, "changes", "decline", "2"); code != 2 || !strings.Contains(errOut, "--reason") {
		t.Fatalf("decline without a reason: %d %q", code, errOut)
	}
	if code, out, errOut := run(t, "changes", "decline", "--reason", "Not now", "2"); code != 0 || !strings.Contains(out, "declined") {
		t.Fatalf("decline: %d %q %q", code, out, errOut)
	}
	if code, _, errOut := run(t, "changes", "cancel", "2"); code != 1 || !strings.Contains(errOut, "can't be cancelled") {
		t.Fatalf("cancel a declined change: %d %q", code, errOut)
	}
	if code, out, errOut := run(t, "changes", "go-live-now", "1"); code != 0 || !strings.Contains(out, "going_live") {
		t.Fatalf("go live now: %d %q %q", code, out, errOut)
	}
	if code, out, _ := run(t, "changes", "list", "--all"); code != 0 || !strings.Contains(out, "declined") {
		t.Fatalf("list --all: %d %q", code, out)
	}
	if code, _, errOut := run(t, "changes", "show"); code != 2 || !strings.Contains(errOut, "number") {
		t.Fatalf("show without a number: %d %q", code, errOut)
	}
	if code, _, errOut := run(t, "changes", "frob"); code != 2 || !strings.Contains(errOut, "go-live-now") {
		t.Fatalf("unknown subcommand: %d %q", code, errOut)
	}
}
