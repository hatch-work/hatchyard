package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/ports"
)

func init() {
	Register(Command{Name: "ports", Summary: "IP mode's port forwarder, run inside the cluster by hatchyard up: ports serve --bind 127.0.0.1 --table <file>", Run: runPorts})
}

func runPorts(args []string, io IO) int {
	if len(args) == 0 || args[0] != "serve" {
		return fail2(io, "ports takes one command: hatchyard ports serve --bind <address> --table <file>")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runPortsServe(ctx, args[1:], io)
}

// runPortsServe is ports serve with a caller-controlled lifetime (tests).
func runPortsServe(ctx context.Context, args []string, io IO) int {
	fs := newFlagSet("ports serve", io)
	bind := fs.String("bind", "127.0.0.1", "the one address the ports open on: 127.0.0.1, or the server's own IP address; never 0.0.0.0")
	table := fs.String("table", "", "the port table file (required)")
	poll := fs.Duration("poll", ports.DefaultPoll, "how often the table is read again")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("ports serve does not take %q; use flags: hatchyard ports serve --bind 127.0.0.1 --table <file>", fs.Arg(0)))
	}
	addr, err := ports.CheckBind(*bind)
	if err != nil {
		return fail2(io, "--bind: "+err.Error())
	}
	if *table == "" {
		return fail2(io, "ports serve needs --table <file>")
	}
	if *poll < 100*time.Millisecond {
		return fail2(io, "--poll must be at least 100ms")
	}
	f := &ports.Forwarder{
		Bind: addr, TablePath: *table, Poll: *poll,
		Log: func(s string) { fmt.Fprintln(io.Stderr, "hatchyard ports: "+s) },
	}
	fmt.Fprintf(io.Stderr, "hatchyard ports: serving the table %s on %s\n", *table, addr)
	if err := f.Run(ctx); err != nil {
		return fail(io, err)
	}
	return 0
}
