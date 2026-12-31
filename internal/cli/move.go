package cli

// hatchyard move: move an installed server to a new domain. Everything that
// carries the domain is applied again under the new one, through the same
// code as hatchyard upgrade and the agent: the gateway (its Ingress, its
// certificate and the domain it knows), each building block, ArgoCD's
// repository addresses, the demo site and every app. The old names stop
// answering. The move is noted in hatchyard.yaml (movingFrom) before
// anything changes, so running the same command again finishes a move that
// stopped part way.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

func init() {
	Register(Command{Name: "move", Summary: "Move this server to a new domain: move --domain new.example.com", Run: runMove})
}

// moveWildcardLabel is the name under the new domain that move looks up to
// check the wildcard record apps are named under. Nothing is served there.
const moveWildcardLabel = "hatchyard-wildcard-check"

// moveDeps is what move does to the outside world beyond installDeps.
// Tests replace it.
var moveDeps = struct {
	lookupHost    func(ctx context.Context, host string) ([]string, error)
	nodeIPs       func(ctx context.Context, k *cluster.Kube) ([]string, error)
	ingressHosts  func(ctx context.Context, k *cluster.Kube) ([]cluster.IngressHost, error)
	moveArgoRepos func(ctx context.Context, k *cluster.Kube, from, to string) ([]string, error)
	gatewayImage  func(ctx context.Context, k *cluster.Kube) (string, error)
	listApps      func(ctx context.Context, url, key string) ([]gateway.App, error)
}{
	lookupHost:   net.DefaultResolver.LookupHost,
	nodeIPs:      func(ctx context.Context, k *cluster.Kube) ([]string, error) { return k.NodeIPs(ctx) },
	ingressHosts: func(ctx context.Context, k *cluster.Kube) ([]cluster.IngressHost, error) { return k.IngressHosts(ctx) },
	moveArgoRepos: func(ctx context.Context, k *cluster.Kube, from, to string) ([]string, error) {
		return k.MoveArgoRepos(ctx, from, to)
	},
	gatewayImage: func(ctx context.Context, k *cluster.Kube) (string, error) { return k.GatewayImage(ctx) },
	listApps: func(ctx context.Context, url, key string) ([]gateway.App, error) {
		return client.New(url, key).ListApps(ctx)
	},
}

func runMove(args []string, io IO) int {
	fs := newFlagSet("move", io)
	var f installFlags
	f.bind(fs)
	domain := fs.String("domain", "", "the new domain; the gateway will answer at yard.<domain>")
	email := fs.String("email", "", "a new email for Let's Encrypt certificates (default: the one saved)")
	cookieZoneF := fs.String("cookie-zone", "", cookieZoneUsage+" (default: the one saved, which must fit the new domain)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("move does not take %q; use flags, for example: sudo hatchyard move --domain new.example.com", fs.Arg(0)))
	}
	return exitCode(io, moveServer(installContext, io, f.dir, *domain, *email, zoneFlag{value: *cookieZoneF, given: flagGiven(fs, "cookie-zone")}))
}

// moveCommand is the command that starts, or finishes, a move to domain.
func moveCommand(domain string) string { return "sudo hatchyard move --domain " + domain }

// moveStart decides where a move to the domain to starts from: the saved
// domain, or, while a move is not finished, the domain it started from.
// It refuses a move that cannot or need not be made.
func moveStart(cfg *config.Install, to string) (from string, err error) {
	switch {
	case to == "":
		return "", usageError("move needs the new domain, for example: " + moveCommand("new.example.com"))
	case config.IsIP(to):
		return "", usageError(fmt.Sprintf("%s is an IP address. Move a server to a domain, for example: %s", to, moveCommand("new.example.com")))
	}
	if err := config.ValidateDomain(to); err != nil {
		return "", usageError("--domain: " + err.Error())
	}
	if cfg.IPMode() {
		return "", errors.New("This server runs in IP mode, with no domain, and moving it to a domain is not supported yet. Nothing was changed.")
	}
	if cfg.MovingFrom != "" {
		if to != cfg.Domain {
			return "", fmt.Errorf("A move from %s to %s is not finished. Finish it first with: %s. Then you can move the server again. Nothing was changed.", cfg.MovingFrom, cfg.Domain, moveCommand(cfg.Domain))
		}
		return cfg.MovingFrom, nil
	}
	if to == cfg.Domain {
		return "", usageError(fmt.Sprintf("This server already uses %s, so there is nothing to move.", to))
	}
	// The console answers certificate challenges only for the server's
	// workspace address, its domain now: never for another one.
	if c := cfg.Certificates; c != nil && c.DNSProvider == config.DNSProviderConsole {
		return "", fmt.Errorf("Wildcard certificates on this server go through the console, which answers certificate challenges only for its workspace address %s, not for %s. Turn them off first with: sudo hatchyard upgrade --dns-provider none. Then move the server, and turn them on again with your own DNS token (--dns-provider digitalocean --dns-token-file <file>). Nothing was changed.", cfg.Domain, to)
	}
	return cfg.Domain, nil
}

// underDomain reports whether host is domain or a name under it.
func underDomain(host, domain string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// oldName reports whether host is a name under the old domain from that
// has not moved to to yet. When to is under from (example.com to
// new.example.com), the names under to are the new ones.
func oldName(host, from, to string) bool {
	return underDomain(host, from) && !(underDomain(to, from) && underDomain(host, to))
}

// hostConflicts refuses a move to a domain whose names this cluster
// already serves for something else: Hatchyard would then own them.
func hostConflicts(hosts []cluster.IngressHost, from, to string) error {
	var problems []string
	for _, h := range hosts {
		if underDomain(h.Host, to) && !oldName(h.Host, from, to) {
			problems = append(problems, fmt.Sprintf("%s (namespace %s)", h.Host, h.Namespace))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("This server already serves names under %s: %s. Hatchyard keeps the names under its domain for itself, so choose another domain, or take those names off first. Nothing was changed.",
		to, strings.Join(problems, ", "))
}

// moveNames are the names under the new domain that must point at this
// server: the gateway's, the setup pages', each building block's, the demo
// site's, and one under the wildcard that apps are named under.
func moveNames(to string, blockHosts []string, demo bool) []string {
	names := []string{"yard." + to, gateway.SetupHost(to)}
	names = append(names, blockHosts...)
	if demo {
		names = append(names, cluster.DemoHost(to))
	}
	return append(names, moveWildcardLabel+"."+to)
}

// checkMoveDNS looks up each name and refuses unless every one points at
// one of server, the addresses of this server. The error says which records
// to add, and where they must point.
func checkMoveDNS(ctx context.Context, lookup func(context.Context, string) ([]string, error), to string, names, server []string) error {
	var problems []string
	for _, n := range names {
		record := n
		if strings.HasPrefix(n, moveWildcardLabel+".") {
			record = "*." + to + " (the wildcard record apps get their names under)"
		}
		addrs, err := lookup(ctx, n)
		if err != nil || len(addrs) == 0 {
			problems = append(problems, fmt.Sprintf("  %s: %s does not resolve yet", record, n))
			continue
		}
		if !slices.ContainsFunc(addrs, func(a string) bool { return slices.Contains(server, a) }) {
			problems = append(problems, fmt.Sprintf("  %s: %s points at %s, which is not this server", record, n, strings.Join(addrs, ", ")))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	where := "this server's public address"
	if a := publicAddr(server); a != "" {
		where = a
	}
	return fmt.Errorf("The new names do not point at this server yet, so nothing was changed. In DNS, add or fix these records (type A, or AAAA for an IPv6 address), pointing at %s:\n%s\nDNS changes can take a few minutes to be seen. Then run again: %s",
		where, strings.Join(problems, "\n"), moveCommand(to))
}

// publicAddr is the first address in addrs that is not private, loopback or
// link-local, else the first, else "".
func publicAddr(addrs []string) string {
	for _, a := range addrs {
		ip := net.ParseIP(a)
		if ip != nil && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
			return a
		}
	}
	if len(addrs) > 0 {
		return addrs[0]
	}
	return ""
}

// serverAddrs are this server's addresses: those the gateway's current name
// points at, which reach it today, and those of the cluster's nodes.
func serverAddrs(ctx context.Context, from string, nodes []string) []string {
	var out []string
	if addrs, err := moveDeps.lookupHost(ctx, "yard."+from); err == nil {
		out = append(out, addrs...)
	}
	for _, n := range nodes {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// extraHostConflicts refuses a move to a domain that an app already uses as
// a domain of its own: Hatchyard would then own that name.
func extraHostConflicts(apps []gateway.App, to string) error {
	var problems []string
	for _, a := range apps {
		for _, h := range a.ExtraHosts {
			if underDomain(h, to) {
				problems = append(problems, fmt.Sprintf("%s uses %s", a.Name, h))
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("Apps on this server already use names under %s as domains of their own (%s), and Hatchyard keeps the names under its domain for itself. Remove those domains from the apps first, or choose another domain. Nothing was changed.",
		to, strings.Join(problems, "; "))
}

// appsToMove picks the apps whose namespace still serves a name under the
// old domain from. Recipe apps are deployed again; template installs are
// returned by name, since their plan comes from the console.
func appsToMove(apps []gateway.App, hosts []cluster.IngressHost, from, to string) (move []gateway.App, templates []string) {
	old := map[string]bool{}
	for _, h := range hosts {
		if oldName(h.Host, from, to) {
			old[h.Namespace] = true
		}
	}
	for _, a := range apps {
		if !old[a.Namespace] || a.State == "removed" || a.State == "removing" {
			continue
		}
		if a.Template != "" {
			templates = append(templates, a.Name)
			continue
		}
		move = append(move, a)
	}
	sort.Slice(move, func(i, j int) bool { return move[i].Name < move[j].Name })
	sort.Strings(templates)
	return move, templates
}

// oldHosts lists, as "<host> (namespace <ns>)", every name still served
// under the old domain outside the namespaces in skip.
func oldHosts(hosts []cluster.IngressHost, from, to string, skip map[string]bool) []string {
	var out []string
	for _, h := range hosts {
		if oldName(h.Host, from, to) && !skip[h.Namespace] {
			out = append(out, fmt.Sprintf("%s (namespace %s)", h.Host, h.Namespace))
		}
	}
	sort.Strings(out)
	return out
}

// hasDemo reports whether the demo site is served under domain.
func hasDemo(hosts []cluster.IngressHost, domain string) bool {
	for _, h := range hosts {
		if h.Namespace == cluster.DemoNamespace && h.Host == cluster.DemoHost(domain) {
			return true
		}
	}
	return false
}

func moveServer(start ctxFunc, io IO, dir, to, email string, zoneF zoneFlag) error {
	env, err := openInstall(dir)
	if err != nil {
		return err
	}
	if _, err := moveStart(env.cfg, to); err != nil {
		return err
	}
	if email != "" {
		if err := config.ValidateEmail(email); err != nil {
			return usageError("--email: " + err.Error())
		}
	}
	if env.cfg.Kubeconfig == cluster.K3sKubeconfig {
		// On k3s, move gives the email to Let's Encrypt for the new
		// domain: refuse one it refuses now, before anything changes.
		if email != "" {
			if err := acmeEmailCheck(email); err != nil {
				return usageError("--email: " + err.Error())
			}
		} else if err := acmeEmailCheck(env.cfg.Email); err != nil {
			return usageError("the saved email: " + err.Error() + ". Give a new one with --email")
		}
	}
	// The cookie zone must fit the new domain: the flag's, or the saved one.
	zone, err := cookieZone(zoneF.value, zoneF.given, env.cfg.CookieZone, to)
	if err != nil {
		return err
	}
	if zone != "" && env.cfg.Kubeconfig != cluster.K3sKubeconfig {
		return usageError(errCookieZoneNeedsK3s.Error())
	}
	key, err := operatorKey(env.dir)
	if err != nil {
		return err
	}
	log := stepLogger(io.Stderr)
	rerun := moveCommand(to)
	ctx, stop := start()
	defer stop()

	// 1. Checks; nothing changes until they pass.
	kube, _, err := installDeps.connect(env.cfg.Kubeconfig)
	if err != nil {
		return fmt.Errorf("%s Check the kubeconfig at %s, then run again: %s", sentence(err), env.cfg.Kubeconfig, rerun)
	}
	unlock, err := env.hold()
	if err != nil {
		return err
	}
	defer unlock()
	if err := env.reload(); err != nil {
		return err
	}
	from, err := moveStart(env.cfg, to)
	if err != nil {
		return err
	}
	resume := env.cfg.MovingFrom != ""
	if resume {
		fmt.Fprintf(io.Stdout, "Finishing the move from %s to %s.\n", from, to)
	}
	hostsNow, err := moveDeps.ingressHosts(ctx, kube)
	if err != nil {
		return fmt.Errorf("%s Nothing was changed. Then run again: %s", sentence(err), rerun)
	}
	demo := hasDemo(hostsNow, from) || hasDemo(hostsNow, to)
	var blockHosts []string
	var unknown []string
	for _, n := range env.installed() {
		m, _, err := env.catalog.Get(n)
		if err != nil {
			unknown = append(unknown, n)
			continue
		}
		blockHosts = append(blockHosts, hosts(m, to)...)
	}
	nodes, err := moveDeps.nodeIPs(ctx, kube)
	if err != nil {
		return fmt.Errorf("%s Nothing was changed. Then run again: %s", sentence(err), rerun)
	}
	log("Checking that the new names point at this server…")
	if err := checkMoveDNS(ctx, moveDeps.lookupHost, to, moveNames(to, blockHosts, demo), serverAddrs(ctx, from, nodes)); err != nil {
		return err
	}
	if !resume {
		// The gateway still answers at its old address.
		apps, err := moveDeps.listApps(ctx, env.cfg.Gateway.URL, key)
		if err != nil {
			return fmt.Errorf("could not read this server's apps from the gateway at %s: %s Nothing was changed. Check that the gateway answers (hatchyard status), then run again: %s", env.cfg.Gateway.URL, sentence(err), rerun)
		}
		if err := extraHostConflicts(apps, to); err != nil {
			return err
		}
		if err := hostConflicts(hostsNow, from, to); err != nil {
			return err
		}
	}
	policy, err := os.ReadFile(filepath.Join(env.dir, policyFile))
	if errors.Is(err, os.ErrNotExist) {
		policy, err = yaml.Marshal(config.DefaultPolicy(env.cfg.Email))
	}
	if err != nil {
		return fmt.Errorf("could not read %s. Run this as the user who ran hatchyard up (or with sudo).", filepath.Join(env.dir, policyFile))
	}
	image, err := moveDeps.gatewayImage(ctx, kube)
	if err != nil {
		return fmt.Errorf("%s Nothing was changed. Then run again: %s", sentence(err), rerun)
	}
	if image == "" {
		if image, err = defaultGatewayImage(""); err != nil {
			return usageError(err.Error())
		}
	}
	dsn, err := installDeps.gatewaySentryDSN(ctx, kube)
	if err != nil {
		return fmt.Errorf("%s Nothing was changed. Then run again: %s", sentence(err), rerun)
	}
	opts := cluster.GatewayOpts{Domain: to, Image: image, IngressClass: env.ingressClass(), Policy: policy, SentryDSN: dsn}
	// Wildcard certificates stay on across the move, for the new domain:
	// the DNS token must be able to write records in its zone.
	dns, err := loadDNSChallenge(env.cfg.Certificates)
	if err != nil {
		return fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	if dns != nil {
		opts.Wildcard = to
	}
	if _, err := cluster.GatewayManifests(opts); err != nil {
		return usageError(err.Error())
	}

	// 2. Note the move before changing anything, so a run that stops part
	// way is finished by running the same command again.
	env.cfg.MovingFrom, env.cfg.Domain, env.cfg.Gateway.URL = from, to, gatewayURL(to)
	env.cfg.CookieZone = zone
	if email != "" {
		env.cfg.Email = email
	}
	if err := config.SaveInstall(env.dir, env.cfg); err != nil {
		return fmt.Errorf("%s Nothing was changed. Then run again: %s", sentence(err), rerun)
	}
	if !resume {
		log(fmt.Sprintf("Moving this server from %s to %s. If this stops part way, run the same command again to finish.", from, to))
	}
	url := env.cfg.Gateway.URL

	// 3. Certificates and the gateway.
	if env.cfg.Kubeconfig == cluster.K3sKubeconfig {
		if err := installDeps.applyTraefikACME(ctx, kube, env.cfg.Email, dns, log); err != nil {
			return fmt.Errorf("%s The move is not finished; fix this, then run again: %s", sentence(err), rerun)
		}
	}
	if env.cfg.Kubeconfig == cluster.K3sKubeconfig {
		// The cookie zone the gateway reports: the one in force now, until
		// the filter's step below changes it.
		if z, err := installDeps.cookieZoneInForce(ctx, kube); err == nil {
			opts.CookieZone = z
		}
	}
	log("Moving the gateway to yard." + to + "…")
	_, created, err := installDeps.ensureGateway(ctx, kube, opts)
	if created {
		return errors.New("This was not expected: the gateway had lost the record of its operator key, so a new one was made. It is not shown here. If your saved operator key stops working, on a machine with a working key create another with: hatchyard keys create --name operator2 --grant operator")
	}
	if err != nil {
		return fmt.Errorf("%s The move is not finished; fix this, then run again: %s", sentence(err), rerun)
	}
	log(fmt.Sprintf("Waiting for the gateway to answer at %s (up to %d minutes; the new certificate can take a while)…", url, int(gatewayHealthTimeout.Minutes())))
	if err := installDeps.waitHealthy(ctx, url, gatewayHealthTimeout); err != nil {
		return fmt.Errorf("%s The gateway was moved but does not answer at its new address yet. Check that yard.%s points at this server, wait a few minutes, then run again: %s", sentence(err), to, rerun)
	}
	// The cookie filter for the new domain, checked through the gateway's
	// new address.
	if env.cfg.Kubeconfig == cluster.K3sKubeconfig {
		gerr := turnCookieGuard(ctx, installDeps.applyCookieGuard, installDeps.waitHealthy, kube, env.cfg.Email, dns, zone, to, from, url, log)
		if inForce, ok := cookieZoneAfter(ctx, kube, zone, gerr); ok {
			if err := gatewayCookieZone(ctx, installDeps.ensureGateway, installDeps.waitHealthy, kube, &opts, inForce, url, log); err != nil {
				if gerr == nil {
					return fmt.Errorf("%s The move is not finished; fix this, then run again: %s", sentence(err), rerun)
				}
				log("The gateway could not be given the cookie zone in force: " + sentence(err))
			}
		}
		if gerr != nil {
			return fmt.Errorf("%s The move is not finished; fix this, then run again: %s", sentence(gerr), rerun)
		}
	}

	// 4. Building blocks, in catalog order, through the same path as
	// hatchyard upgrade. One whose render already has the new domain is
	// done.
	var failed []string
	env.gw = installDeps.newGateway(url, key)
	if len(env.cfg.Bundles) > 0 {
		ops, err := env.installer(io, true)
		if err != nil {
			return fmt.Errorf("%s The move is not finished. Check the kubeconfig at %s, then run again: %s", sentence(err), env.cfg.Kubeconfig, rerun)
		}
		for _, n := range env.catalog.Names() {
			rec, ok := env.cfg.Bundles[n]
			if !ok {
				continue
			}
			m, _, err := env.catalog.Get(n)
			if err != nil {
				continue
			}
			t := env.target(rec.Set)
			if now, err := ops.RenderHash(ctx, n, t); err == nil && rec.Rendered != "" && now == rec.Rendered {
				log(n + " already uses the new domain.")
				continue
			}
			if bundleNewer(m, rec) {
				log(fmt.Sprintf("%s also moves to the version this hatchyard has (%s, revision %d); backing it up first.", n, m.Version, m.Revision))
				if err := snapshotTool(ctx, env.dir, n, "pre-upgrade", false, func(s string) { fmt.Fprintln(io.Stdout, s) }); err != nil {
					failed = append(failed, fmt.Sprintf("%s: %s", n, sentence(err)))
					continue
				}
			}
			log("Moving " + n + " to the new domain…")
			if err := env.addAndRecord(ctx, ops, m, t); err != nil {
				failed = append(failed, fmt.Sprintf("%s: %s", n, sentence(err)))
				continue
			}
			for _, h := range hosts(m, to) {
				fmt.Fprintf(io.Stdout, "%s now answers at https://%s\n", n, h)
			}
		}
	}

	// 5. ArgoCD reads the repositories at Gitea's new name.
	if _, ok := env.cfg.Bundles[argoBundle]; ok {
		changed, err := moveDeps.moveArgoRepos(ctx, kube, "https://gitea."+from+"/", "https://gitea."+to+"/")
		for _, c := range changed {
			log("ArgoCD " + c + " now reads its repository at gitea." + to + ".")
		}
		if err != nil {
			failed = append(failed, "ArgoCD: "+sentence(err))
		}
	}

	// 6. The demo site.
	if demo {
		if err := installDeps.setUpDemo(ctx, kube, to); err != nil {
			failed = append(failed, "the demo site: "+sentence(err))
		} else {
			fmt.Fprintf(io.Stdout, "The demo site now answers at https://%s\n", cluster.DemoHost(to))
		}
	}

	// 7. Apps: each one still served under the old domain is deployed
	// again, by the same engine the agent runs.
	apps, err := moveDeps.listApps(ctx, url, key)
	if err != nil {
		return fmt.Errorf("could not read this server's apps from the gateway: %s The move is not finished; run again: %s", sentence(err), rerun)
	}
	hostsNow, err = moveDeps.ingressHosts(ctx, kube)
	if err != nil {
		return fmt.Errorf("%s The move is not finished; run again: %s", sentence(err), rerun)
	}
	toMove, templates := appsToMove(apps, hostsNow, from, to)
	if len(toMove) > 0 {
		failed = append(failed, moveApps(ctx, io, env, key, url, toMove)...)
	}

	// 8. What still has the old domain.
	if len(failed) > 0 {
		return fmt.Errorf("The move to %s is not finished. These did not move:\n  %s\nFix this, then run again: %s", to, strings.Join(failed, "\n  "), rerun)
	}
	env.cfg.MovingFrom = ""
	if err := config.SaveInstall(env.dir, env.cfg); err != nil {
		return fmt.Errorf("Everything moved to %s, but %s Run again to finish: %s", to, sentence(err), rerun)
	}
	restartAgent(io, log)
	// Template installs are named on their own; what else is left was
	// not made by Hatchyard.
	tmplNS := map[string]bool{}
	for _, a := range apps {
		if a.Template != "" {
			tmplNS[a.Namespace] = true
		}
	}
	var left []string
	if after, err := moveDeps.ingressHosts(ctx, kube); err == nil {
		left = oldHosts(after, from, to, tmplNS)
	}
	_, gitea := env.cfg.Bundles["gitea"]
	printMoved(io, to, url, gitea, templates, unknown, left)
	return nil
}

// moveApps deploys each app again under the new domain and returns what
// failed. The agent's key reads the apps' values, as when the agent runs.
func moveApps(ctx context.Context, io IO, env *installEnv, key, url string, apps []gateway.App) []string {
	ak := agentKey(env.dir)
	if ak == "" {
		return []string{fmt.Sprintf("the apps (%s): this server has no agent key (%s), which deploying an app needs. Run hatchyard upgrade to make one", appNames(apps), filepath.Join(env.dir, agentKeyFile))}
	}
	// The engine scrubs what it writes; the keys are taken out here too.
	scrub := func(s string) string {
		return cluster.ScrubLog(strings.ReplaceAll(strings.ReplaceAll(s, key, "[redacted]"), ak, "[redacted]"))
	}
	out := func(s string) { fmt.Fprintln(io.Stdout, scrub(s)) }
	runner, err := newRecipeRunner(env.cfg, key, ak, out)
	if err != nil {
		return []string{fmt.Sprintf("the apps (%s): %s", appNames(apps), sentence(err))}
	}
	var failed []string
	for _, a := range apps {
		fmt.Fprintf(io.Stderr, "Moving the app %s to the new domain…\n", a.Name)
		_ = wakeApp(ctx, newAppWaker(url, key), a.ID, out)
		res, err := runner.Run(ctx, gateway.InstallRequest{Kind: "recipe", Action: "upgrade", App: a.ID})
		if err != nil {
			failed = append(failed, fmt.Sprintf("the app %s: %s", a.Name, scrub(sentence(err))))
			continue
		}
		if len(res.URLs) > 0 {
			fmt.Fprintf(io.Stdout, "%s now answers at %s\n", a.Name, strings.Join(res.URLs, ", "))
		}
	}
	return failed
}

func appNames(apps []gateway.App) string {
	names := make([]string, len(apps))
	for i, a := range apps {
		names[i] = a.Name
	}
	return strings.Join(names, ", ")
}

// restartAgent restarts the installer agent's service, if this server runs
// one, so it talks to the gateway at its new address.
func restartAgent(io IO, log func(string)) {
	if !fileExists(agentDeps.unitPath) {
		fmt.Fprintln(io.Stdout, "If you run hatchyard agent yourself, restart it: it reads the gateway's address when it starts.")
		return
	}
	if err := agentDeps.systemctl("restart", agentUnitName); err != nil {
		fmt.Fprintf(io.Stdout, "The installer agent could not be restarted (%s). Restart it, so it uses the new address: sudo systemctl restart %s\n", sentence(err), agentUnitName)
		return
	}
	log("Restarted the installer agent, so it uses the new address.")
}

// printMoved says what moved, what the person must change, and what is
// left on the old domain.
func printMoved(io IO, to, url string, gitea bool, templates, unknown, left []string) {
	w := io.Stdout
	fmt.Fprintf(w, "\nThis server now uses %s. The gateway answers at %s.\n", to, url)
	fmt.Fprintln(w, "The old addresses no longer answer. Change the address in:")
	fmt.Fprintf(w, "  - every AI client: the new MCP address is %s/mcp (the keys stay the same)\n", url)
	fmt.Fprintf(w, "  - your shell, if it sets HATCHYARD_GATEWAY: export HATCHYARD_GATEWAY=%s\n", url)
	fmt.Fprintf(w, "  - the Hatchyard console, if this server is connected to one: its address is now %s\n", url)
	if gitea {
		fmt.Fprintf(w, "  - Git checkouts of Gitea repositories: git remote set-url origin https://gitea.%s/<owner>/<repo>.git\n", to)
	}
	if len(templates) > 0 {
		fmt.Fprintf(w, "These template installs still answer at their old names, because their plan comes from the console: %s. Deploy each again from the console once it shows the new address.\n", strings.Join(templates, ", "))
	}
	if len(unknown) > 0 {
		fmt.Fprintf(w, "This hatchyard does not know these recorded tools, so they were not moved: %s. Update hatchyard, then run: hatchyard upgrade <tool>\n", strings.Join(unknown, ", "))
	}
	if len(left) > 0 {
		fmt.Fprintf(w, "These names still use the old domain; Hatchyard did not make them, so change them yourself:\n  %s\n", strings.Join(left, "\n  "))
	}
}
