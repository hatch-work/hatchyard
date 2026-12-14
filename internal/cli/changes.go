package cli

// hatchyard changes: the change queue from the box, acting as the
// operator. Needs the operator key, like keys and apps.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func init() {
	Register(Command{Name: "changes", Summary: "The change queue: changes list|show|approve|decline|cancel|go-live-now", Run: runChanges})
}

const changesSubs = "list, show, approve, decline, cancel or go-live-now"

func runChanges(args []string, io IO) int {
	if len(args) == 0 {
		return fail2(io, "changes needs a subcommand: "+changesSubs)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return changesList(rest, io)
	case "show":
		return changesShow(rest, io)
	case "approve", "decline", "cancel", "go-live-now":
		return changesDecide(client.ChangeDecision(sub), rest, io)
	}
	return fail2(io, fmt.Sprintf("%q is not a changes subcommand; use %s", sub, changesSubs))
}

func changesList(args []string, io IO) int {
	fs := newFlagSet("changes list", io)
	var gf gatewayFlags
	gf.bind(fs)
	app := fs.String("app", "", "only this app's changes")
	all := fs.Bool("all", false, "every change, not only those still open")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	list, err := c.ListChanges(context.Background(), *app, *all, model.MaxChangeList)
	if err != nil {
		return fail(io, err)
	}
	rows := make([][]string, 0, len(list.Changes))
	for _, ch := range list.Changes {
		rows = append(rows, []string{"#" + strconv.FormatInt(ch.Number, 10), ch.AppName, string(ch.Kind), string(ch.State), whenOr(ch.GoesLiveAt, "-"), cut(ch.Summary, 60)})
	}
	if len(rows) == 0 {
		fmt.Fprintln(io.Stdout, "No changes.")
	} else {
		table(io.Stdout, []string{"CHANGE", "APP", "KIND", "STATE", "GOES LIVE", "SUMMARY"}, rows)
	}
	if list.FreezeNow != nil {
		fmt.Fprintf(io.Stdout, "A freeze is on (%s to %s): nothing goes live.\n", list.FreezeNow.From, list.FreezeNow.To)
	}
	fmt.Fprintln(io.Stdout, list.Note)
	return 0
}

// cut is s cut to n runes, with an ellipsis when cut.
func cut(s string, n int) string {
	r := []rune(strings.ReplaceAll(s, "\n", " "))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n-1]) + "…"
}

// changeArg is the one change number args name.
func changeArg(fs interface {
	NArg() int
	Arg(int) string
}) (int64, bool) {
	if fs.NArg() != 1 {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(fs.Arg(0), "#"), 10, 64)
	return n, err == nil && n > 0
}

func changesShow(args []string, io IO) int {
	fs := newFlagSet("changes show", io)
	var gf gatewayFlags
	gf.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	n, ok := changeArg(fs)
	if !ok {
		return fail2(io, "changes show needs the change's number")
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	v, err := c.GetChange(context.Background(), n)
	if err != nil {
		return fail(io, err)
	}
	ch := v.Change
	who := ch.RequestedBy.Email
	if who == "" {
		who = actorWords(ch.RequestedBy)
	}
	fmt.Fprintf(io.Stdout, "Change #%d: %s of %s\n", ch.Number, ch.Kind, ch.AppName)
	fmt.Fprintf(io.Stdout, "State: %s. %s\n", ch.State, ch.StateReason)
	fmt.Fprintf(io.Stdout, "Asked by: %s, %s\n", who, whenOr(ch.OpenedAt, "-"))
	fmt.Fprintf(io.Stdout, "Summary: %s\n", ch.Summary)
	if ch.Commit != "" {
		fmt.Fprintf(io.Stdout, "Commit: %s %s\n", ch.Commit, ch.Ref)
	}
	if !ch.GoesLiveAt.IsZero() {
		fmt.Fprintf(io.Stdout, "Goes live: %s\n", whenOr(ch.GoesLiveAt, "-"))
	}
	fmt.Fprintln(io.Stdout, "History:")
	for _, e := range v.Events {
		line := "  " + whenOr(e.At, "-") + "  " + string(e.What)
		if e.Actor != nil {
			line += " by " + actorWords(*e.Actor)
		}
		if e.Detail != "" {
			line += ": " + e.Detail
		}
		fmt.Fprintln(io.Stdout, line)
	}
	return 0
}

// actorWords names who did something.
func actorWords(a model.ChangeActor) string {
	switch {
	case a.Operator:
		return "the operator"
	case a.Email != "":
		return a.Email
	case a.Key != "":
		return "the key " + a.Key
	case a.Member != "":
		return "member " + a.Member
	}
	return "someone unknown"
}

func changesDecide(d client.ChangeDecision, args []string, io IO) int {
	fs := newFlagSet("changes "+string(d), io)
	var gf gatewayFlags
	gf.bind(fs)
	var text *string
	switch d {
	case client.ChangeApprove:
		text = fs.String("note", "", "why, for the history")
	case client.ChangeDecline:
		text = fs.String("reason", "", "why, for whoever asked (required)")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	n, ok := changeArg(fs)
	if !ok {
		return fail2(io, "changes "+string(d)+" needs the change's number")
	}
	if d == client.ChangeDecline && strings.TrimSpace(*text) == "" {
		return fail2(io, "changes decline needs --reason: whoever asked reads it")
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	t := ""
	if text != nil {
		t = *text
	}
	ch, err := c.DecideChange(context.Background(), n, d, gateway.ChangeActing{Operator: true}, t)
	if err != nil {
		return fail(io, fmt.Errorf("%s", client.RefusalText(err)))
	}
	fmt.Fprintf(io.Stdout, "Change #%d is %s. %s\n", ch.Number, ch.State, ch.StateReason)
	return 0
}
