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
	"github.com/hatch-work/hatchyard/internal/ports"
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
	if env.cfg.ListenPublicly() {
		fmt.Fprintln(io.Stdout, publicWarning(env.cfg.IP)+"\n")
	}
	if env.cfg.MovingFrom != "" {
		fmt.Fprintf(io.Stdout, "The move from %s to %s is not finished. Finish it with: %s\n\n", env.cfg.MovingFrom, env.cfg.Domain, moveCommand(env.cfg.Domain))
	}
	ok := true
	unreachable := false // a tool or the gateway does not answer
	if line, well := dataDiskLine(env.cfg); line != "" {
		fmt.Fprintln(io.Stdout, line+"\n")
		ok = ok && well
	}
	if line, well := setupRecordLine(env.dir, env.cfg); line != "" {
		fmt.Fprintln(io.Stdout, line+"\n")
		ok = ok && well
	}
	if line, well := firewallLine(ctx, env.dir, env.cfg); line != "" {
		fmt.Fprintln(io.Stdout, line+"\n")
		ok = ok && well
	}
	if line := unfinishedMoveLine(env.dir); line != "" {
		fmt.Fprintln(io.Stdout, line+"\n")
		ok = false
	}

	// The tools, checked side by side.
	names := env.installed()
	rows := make([][]string, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		rows[i] = []string{n, env.cfg.Bundles[n].Version, "-", ""}
		m, _, err := env.catalog.Get(n)
		if err != nil {
			rows[i][3] = "this hatchyard does not know this tool; upgrade hatchyard"
			continue
		}
		hs := hosts(m, env.cfg.Domain)
		rows[i][2] = strings.Join(hs, ", ")
		if len(hs) == 0 {
			rows[i][2], hs = "inside the cluster", []string{""}
		}
		wg.Add(1)
		go func(row []string, host string) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, statusBundleWait)
			defer cancel()
			row[3] = healthWords(ops.Health(c, row[0], env.target(nil)), host)
		}(rows[i], hs[0])
	}
	wg.Wait()
	for _, r := range rows {
		if r[3] != "healthy" {
			ok, unreachable = false, true
		}
	}
	// A recorded bundle whose tools the gateway lacks, for example after an
	// add that stopped before its last step. When the gateway cannot list
	// them, the gateway line below says why.
	if len(names) > 0 {
		lctx, cancel := context.WithTimeout(ctx, statusGatewayWait)
		registered, err := env.gw.ListBundles(lctx)
		cancel()
		if err == nil {
			have := map[string]bool{}
			for _, b := range registered {
				have[b.Name] = true
			}
			for _, r := range rows {
				if _, _, err := env.catalog.Get(r[0]); err != nil || have[r[0]] {
					continue
				}
				note := "tools not registered yet — run: hatchyard add " + r[0]
				if r[3] == "healthy" {
					r[3] = note
				} else {
					r[3] += "; " + note
				}
				ok = false
			}
		}
	}
	switch {
	case len(names) == 0 && env.cfg.IPMode():
		fmt.Fprintln(io.Stdout, "IP mode on "+env.cfg.IP+". "+ipModeNotYet)
	case len(names) == 0:
		fmt.Fprintln(io.Stdout, "No tools installed yet. Add one with: hatchyard add gitea")
	default:
		table(io.Stdout, []string{"BUILDING BLOCK", "VERSION", "HOST", "HEALTH"}, rows)
	}

	// The gateway.
	gctx, cancel := context.WithTimeout(ctx, statusGatewayWait)
	gwHealth := "healthy"
	if err := env.gw.Health(gctx); err != nil {
		gwHealth = strings.TrimSuffix(sentence(err), ".")
		ok, unreachable = false, true
	}
	cancel()
	fmt.Fprintf(io.Stdout, "\nGateway: %s %s\n\n", env.cfg.Gateway.URL, gwHealth)

	// The last calls.
	cctx, cancel := context.WithTimeout(ctx, statusGatewayWait)
	calls, callsErr := env.gw.Calls(cctx, gateway.CallFilter{Limit: statusCalls})
	cancel()
	switch {
	case callsErr != nil:
		fmt.Fprintln(io.Stdout, "Recent calls: not available.")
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
		fmt.Fprintln(io.Stdout)
		switch {
		case unreachable && env.cfg.IPMode():
			fmt.Fprintf(io.Stdout, "The gateway does not answer at %s. Check that the port forwarder runs (kubectl -n %s get pods) and that nothing else on this server uses ports %d and %d, wait a few minutes, then run: hatchyard status\n", env.cfg.Gateway.URL, ports.Namespace, ports.GatewayPort, ports.SetupPort)
		case unreachable:
			fmt.Fprintf(io.Stdout, "Something does not answer. Check that its address (and yard.%s for the gateway) points at this machine's public IP address in DNS, wait a few minutes, then run: hatchyard status\n", env.cfg.Domain)
		}
		if callsErr != nil {
			fmt.Fprintf(io.Stdout, "the gateway could not list recent calls: %s Try again in a minute: hatchyard status\n", sentence(callsErr))
		}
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
