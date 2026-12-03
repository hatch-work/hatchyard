package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

func init() {
	Register(Command{Name: "status", Summary: "Show the installed tools, the gateway and the last calls", Run: runStatus})
}

const (
	// statusBundleWait bounds the health check of one bundle.
	statusBundleWait = 15 * time.Second
	// statusGatewayWait bounds each gateway request.
	statusGatewayWait = 10 * time.Second
	// statusCalls is how many recent calls status shows.
	statusCalls = 5
)

func runStatus(args []string, io IO) int {
	fs := newFlagSet("status", io)
	var f installFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("status does not take %q; run: hatchyard status", fs.Arg(0)))
	}
	env, err := openInstall(f.dir)
	if err != nil {
		return fail(io, err)
	}
	ops, err := env.installer(io, false)
	if err != nil {
		return fail(io, err)
	}
	ctx, stop := installContext()
	defer stop()
	ok := true

	// The tools, checked side by side.
	names := env.installed()
	rows := make([][]string, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		rows[i] = []string{n, env.cfg.Bundles[n].Version, "-", ""}
		m, _, err := env.catalog.Get(n)
		if err != nil {
			rows[i][3] = "this hatchyard does not know this tool; upgrade hatchyard"
			ok = false
			continue
		}
		hs := hosts(m, env.cfg.Domain)
		rows[i][2] = strings.Join(hs, ", ")
		wg.Add(1)
		go func(row []string, host string) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, statusBundleWait)
			defer cancel()
			row[3] = healthWords(ops.Health(c, row[0], env.target(f, nil)), host)
		}(rows[i], hs[0])
	}
	wg.Wait()
	if len(names) == 0 {
		fmt.Fprintln(io.Stdout, "No tools installed yet. Add one with: hatchyard add gitea")
	} else {
		table(io.Stdout, []string{"BUNDLE", "VERSION", "HOST", "HEALTH"}, rows)
		for _, r := range rows {
			if r[3] != "healthy" {
				ok = false
			}
		}
	}

	// The gateway.
	gctx, cancel := context.WithTimeout(ctx, statusGatewayWait)
	gwHealth := "healthy"
	if err := env.gw.Health(gctx); err != nil {
		gwHealth = strings.TrimSuffix(sentence(err), ".")
		ok = false
	}
	cancel()
	fmt.Fprintf(io.Stdout, "\nGateway: %s %s\n\n", env.cfg.Gateway.URL, gwHealth)

	// The last calls.
	cctx, cancel := context.WithTimeout(ctx, statusGatewayWait)
	calls, err := env.gw.Calls(cctx, gateway.CallFilter{Limit: statusCalls})
	cancel()
	switch {
	case err != nil:
		fmt.Fprintf(io.Stdout, "Recent calls could not be read: %s\n", sentence(err))
		ok = false
	case len(calls) == 0:
		fmt.Fprintln(io.Stdout, "No calls yet.")
	default:
		if len(calls) > statusCalls {
			calls = calls[:statusCalls]
		}
		crow := make([][]string, 0, len(calls))
		for _, c := range calls {
			crow = append(crow, []string{when(c.At), c.KeyName, c.Tool, string(c.Status)})
		}
		table(io.Stdout, []string{"TIME", "CLIENT", "TOOL", "RESULT"}, crow)
	}

	if !ok {
		fmt.Fprintln(io.Stdout, "\nSomething is not healthy. If an address does not answer, check that it points at this machine's public IP address, then run: hatchyard status")
		return 1
	}
	return 0
}

// healthWords is a bundle's health in plain words.
func healthWords(err error, host string) string {
	var na *bundles.NotAnsweringError
	switch {
	case err == nil:
		return "healthy"
	case errors.As(err, &na):
		return "does not answer at https://" + na.Host
	case errors.Is(err, context.DeadlineExceeded):
		return "does not answer at https://" + host
	case errors.Is(err, context.Canceled):
		return "not checked (stopped)"
	}
	return strings.TrimSuffix(sentence(err), ".")
}
