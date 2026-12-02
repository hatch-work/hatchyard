package cli

import (
	"context"
	"fmt"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func init() {
	Register(Command{Name: "logs", Summary: "Show the audit log: logs --client claude --since 1h", Run: runLogs})
}

func runLogs(args []string, io IO) int {
	fs := newFlagSet("logs", io)
	var gf gatewayFlags
	gf.bind(fs)
	clientName := fs.String("client", "", "only calls made with this key")
	since := fs.String("since", "", "only calls after this: a duration like 1h, or a time like 2026-01-31T12:00:00Z")
	limit := fs.Int("limit", 50, "how many rows at most")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	from, err := parseSince(*since)
	if err != nil {
		return fail(io, err)
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	calls, err := c.Calls(context.Background(), gateway.CallFilter{KeyName: *clientName, Since: from, Limit: *limit})
	if err != nil {
		return fail(io, err)
	}
	rows := make([][]string, 0, len(calls))
	for _, call := range calls {
		rows = append(rows, []string{when(call.At), call.KeyName, call.Tool, string(call.Status), fmt.Sprintf("%d ms", call.DurationMS), call.Error})
	}
	table(io.Stdout, []string{"WHEN", "CLIENT", "TOOL", "STATUS", "TOOK", "NOTE"}, rows)
	return 0
}
