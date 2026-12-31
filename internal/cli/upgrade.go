package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/ports"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

func init() {
	Register(Command{Name: "upgrade", Summary: "Upgrade a tool (upgrade gitea), re-issue its tokens (upgrade gitea --rotate), or the gateway (upgrade)", Run: runUpgrade})
}

func runUpgrade(args []string, io IO) int {
	fs := newFlagSet("upgrade", io)
	var f installFlags
	f.bind(fs)
	image := fs.String("gateway-image", "", "the gateway image (default "+gatewayImageRepo+":<this version>)")
	rotate := fs.Bool("rotate", false, "issue the tool's tokens again and re-apply every installed tool that uses them")
	rotateAgent := fs.Bool("rotate-agent-key", false, "make a new key for the installer agent; the old one stops working")
	listen := fs.String("listen", "", "IP mode only: local opens the ports on 127.0.0.1 only; public opens them on the server's IP address, without TLS")
	retain := fs.Int("retain-days", 0, fmt.Sprintf("days of MCP tool call records to keep, 1 to %d; saved as audit.retain_days in policy.yaml. Older records are moved to the call archive, as usage metadata only", config.MaxRetainDays))
	visible := fs.Int("visible-days", 0, "days of MCP tool call records the gateway shows, 1 to the days kept; saved as audit.visible_days in policy.yaml. Older records are kept but not shown")
	maxSize := fs.String("max-size", "", "the biggest size an app may be given on this server: small, medium or large; saved as apps.max_size in policy.yaml. Apps already bigger keep running")
	var dnsF dnsFlags
	fs.StringVar(&dnsF.provider, "dns-provider", "", dnsProviderUsage)
	fs.StringVar(&dnsF.tokenFile, "dns-token-file", "", dnsTokenFileUsage)
	fs.BoolVar(&dnsF.renew, "renew-acme-credential", false, renewACMEUsage)
	cookieZoneF := fs.String("cookie-zone", "", cookieZoneUsage)
	privateNet := fs.Bool("private-network", false, privateNetworkUsage)
	dataDisk := fs.String("data-disk", "", "the server's data disk, checked and grown to fill the disk (auto or its path). A server without one moves its data with: sudo hatchyard move-data --data-disk auto")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	zoneF := zoneFlag{value: *cookieZoneF, given: flagGiven(fs, "cookie-zone")}
	if zoneF.given && len(pos) != 0 {
		return fail2(io, "--cookie-zone is for the server's cookie filter: run hatchyard upgrade --cookie-zone <zone>|none without a tool name")
	}
	if (dnsF.given() || dnsF.renew) && len(pos) != 0 {
		return fail2(io, "--dns-provider, --dns-token-file and --renew-acme-credential are for the stack's certificates: run hatchyard upgrade --dns-provider digitalocean --dns-token-file <file>, or hatchyard upgrade --dns-provider console, without a tool name")
	}
	if *listen != "" && len(pos) != 0 {
		return fail2(io, "--listen is for the gateway: run hatchyard upgrade --listen local|public without a tool name")
	}
	if *privateNet && len(pos) != 0 {
		return fail2(io, "--private-network is for the server: run hatchyard upgrade --private-network without a tool name")
	}
	if *dataDisk != "" && len(pos) != 0 {
		return fail2(io, "--data-disk is for the server: run hatchyard upgrade --data-disk auto without a tool name")
	}
	if *rotateAgent && len(pos) != 0 {
		return fail2(io, "--rotate-agent-key is for the gateway: run hatchyard upgrade --rotate-agent-key without a tool name")
	}
	retainSet := flagGiven(fs, "retain-days")
	if retainSet && len(pos) != 0 {
		return fail2(io, "--retain-days is for the gateway: run hatchyard upgrade --retain-days <days> without a tool name")
	}
	if retainSet {
		if err := config.ValidateRetainDays(*retain); err != nil {
			return fail2(io, "--retain-days "+err.Error())
		}
	} else {
		*retain = 0
	}
	visibleSet := flagGiven(fs, "visible-days")
	if visibleSet && len(pos) != 0 {
		return fail2(io, "--visible-days is for the gateway: run hatchyard upgrade --visible-days <days> without a tool name")
	}
	if visibleSet {
		if err := config.ValidateRetainDays(*visible); err != nil {
			return fail2(io, "--visible-days "+err.Error())
		}
		if retainSet {
			if err := config.ValidateVisibleDays(*visible, *retain); err != nil {
				return fail2(io, "--visible-days "+err.Error())
			}
		}
	} else {
		*visible = 0
	}
	maxSizeSet := flagGiven(fs, "max-size")
	if maxSizeSet && len(pos) != 0 {
		return fail2(io, "--max-size is for the gateway: run hatchyard upgrade --max-size small|medium|large without a tool name")
	}
	if maxSizeSet {
		if err := config.ValidateMaxSize(*maxSize); err != nil {
			return fail2(io, "--max-size "+err.Error())
		}
	} else {
		*maxSize = ""
	}
	switch len(pos) {
	case 0:
		if *rotate {
			return fail2(io, "--rotate is for a tool's tokens: name the tool, for example: hatchyard upgrade gitea --rotate")
		}
		return upgradeGateway(io, f, *image, *rotateAgent, *listen, dnsF, zoneF, policyChange{RetainDays: *retain, VisibleDays: *visible, MaxSize: *maxSize}, *dataDisk, *privateNet)
	case 1:
		if *image != "" {
			return fail2(io, "--gateway-image is for upgrading the gateway: run hatchyard upgrade --gateway-image <image> without a tool name")
		}
		if *rotate {
			return rotateBundle(io, f, pos[0])
		}
		return upgradeBundle(io, f, pos[0])
	}
	return fail2(io, "upgrade takes at most one tool name, for example: hatchyard upgrade gitea")
}

// upgradeBundle re-applies one bundle when the catalog has a newer revision.
func upgradeBundle(io IO, f installFlags, name string) int {
	return exitCode(io, upgradeOne(installContext, io, f.dir, name))
}

// upgradeOne re-applies one bundle, with its saved settings, when the
// catalog has a newer revision. hatchyard upgrade <tool> and the agent both
// run it; start gives the context the install runs under.
func upgradeOne(start ctxFunc, io IO, dir, name string) error {
	env, err := openInstall(dir)
	if err != nil {
		return err
	}
	if _, ok := env.cfg.Bundles[name]; !ok {
		return fmt.Errorf("%s is not installed. Install it with: hatchyard add %s", name, name)
	}
	m, _, err := env.catalog.Get(name)
	if err != nil {
		return err
	}
	// Whether it is up to date is decided under the installer lock, so it
	// cannot change between the decision and the apply.
	unlock, err := env.hold()
	if err != nil {
		return err
	}
	defer unlock()
	// The saved install may have changed while the lock was taken.
	if err := env.reload(); err != nil {
		return err
	}
	rec, ok := env.cfg.Bundles[name]
	if !ok {
		return fmt.Errorf("%s is not installed. Install it with: hatchyard add %s", name, name)
	}
	newer := bundleNewer(m, rec)
	withdrawn := recipes.FindWithdrawal(m.Withdrawn, rec.Version, rec.Revision)
	if newer {
		ctx, stop := start()
		err := snapshotTool(ctx, dir, name, "pre-upgrade", false, func(s string) { fmt.Fprintln(io.Stdout, s) })
		stop()
		if err != nil {
			return err
		}
	}
	if !newer {
		ctx, stop := start()
		defer stop()
		ops, err := env.installer(io, false)
		if err != nil {
			return err
		}
		now, herr := ops.RenderHash(ctx, name, env.target(rec.Set))
		if herr != nil {
			return fmt.Errorf("could not check whether %s is up to date: %s Nothing was changed. Check that the gateway answers (hatchyard status), then run again: hatchyard upgrade %s", name, sentence(herr), name)
		}
		// No saved hash counts as changed, once.
		if rec.Rendered != "" && now == rec.Rendered {
			fmt.Fprintf(io.Stdout, "%s is already up to date\n", name)
			return nil
		}
		fmt.Fprintf(io.Stdout, "%s: its settings changed; applying them.\n", name)
	}
	ops, err := env.installer(io, true)
	if err != nil {
		return fmt.Errorf("%s Check the kubeconfig at %s, then run again: hatchyard upgrade %s", sentence(err), env.cfg.Kubeconfig, name)
	}
	ctx, stop := start()
	defer stop()
	if err := env.addAndRecord(ctx, ops, m, env.target(rec.Set)); err != nil {
		return err
	}
	if newer {
		fmt.Fprintf(io.Stdout, "%s upgraded to %s (revision %d)\n", name, m.Version, m.Revision)
	} else {
		fmt.Fprintf(io.Stdout, "%s is running with its new settings\n", name)
	}
	if withdrawn != nil {
		fmt.Fprintf(io.Stdout, "%s no longer runs version %s revision %d, which was withdrawn: %s The upgrade alone may not be enough. What to do: %s\n",
			name, withdrawn.Version, withdrawn.Revision, sentenceEnd(withdrawn.Reason), sentenceEnd(withdrawn.Action))
	}
	return nil
}

// bundleNewer reports whether the catalog's manifest m is newer than the
// installed rec, in the catalog's order: version, then revision (the
// update bot starts a new version at revision 1). A record saved without
// its version compares by revision alone.
func bundleNewer(m *bundles.Manifest, rec config.Installed) bool {
	if rec.Version == "" {
		return m.Revision > rec.Revision
	}
	return recipes.CompareRevision(m.Version, m.Revision, rec.Version, rec.Revision) > 0
}

// bundleWithdrawnWarning tells the person that tool name runs a withdrawn
// revision: why, what to do, and the upgrade to take.
func bundleWithdrawnWarning(name string, w *recipes.Withdrawal, m *bundles.Manifest) string {
	return fmt.Sprintf("WARNING: %s runs version %s revision %d, which was withdrawn on %s. Why: %s\nWhat to do: %s\nUpgrade it to version %s revision %d with: hatchyard upgrade %s",
		name, w.Version, w.Revision, w.Date, sentenceEnd(w.Reason), sentenceEnd(w.Action), m.Version, m.Revision, name)
}

// rotateBundle issues every setup output of an installed bundle again (the
// old tokens are revoked), then re-applies, in catalog order, each installed
// bundle whose templates read the bundle's shares, so they hold the new
// values, restarting their pods. It runs whatever the revisions are. Once the
// provider's setup has stored the new outputs, the consumers are refreshed
// even if a later provider step fails. When a refresh fails it stops and
// names the bundles still on the old tokens.
func rotateBundle(io IO, f installFlags, name string) int {
	env, err := openInstall(f.dir)
	if err != nil {
		return fail(io, err)
	}
	rec, ok := env.cfg.Bundles[name]
	if !ok {
		return fail(io, fmt.Errorf("%s is not installed. Install it with: hatchyard add %s", name, name))
	}
	m, _, err := env.catalog.Get(name)
	if err != nil {
		return fail(io, err)
	}
	if m.Setup == nil || len(m.Setup.Outputs) == 0 {
		fmt.Fprintf(io.Stdout, "%s has no setup outputs, so there is nothing to rotate\n", name)
		return 0
	}
	if why, ok := setupRunsOnce[name]; ok {
		return fail(io, fmt.Errorf("%s's tokens cannot be rotated: %s. Nothing was changed.", name, why))
	}
	consumers, err := env.catalog.Consumers(name)
	if err != nil {
		return fail(io, err)
	}
	var refresh []string
	for _, c := range consumers {
		if _, ok := env.cfg.Bundles[c]; ok {
			refresh = append(refresh, c)
		}
	}
	ops, err := env.installer(io, true)
	if err != nil {
		return fail(io, fmt.Errorf("%s Check the kubeconfig at %s, then run again: hatchyard upgrade %s --rotate", sentence(err), env.cfg.Kubeconfig, name))
	}
	ctx, stop := installContext()
	defer stop()
	t := env.target(rec.Set)
	t.Rotate = true
	provErr := env.addAndRecord(ctx, ops, m, t)
	if provErr != nil && !bundles.PastSetup(provErr) {
		return fail(io, fmt.Errorf("%s The new tokens were not stored, so nothing was rotated and no tool was refreshed. Fix this, then run again: hatchyard upgrade %s --rotate",
			sentence(provErr), name))
	}
	// From here the old tokens are revoked: the consumers are refreshed even
	// when a later step of the provider failed.
	fmt.Fprintf(io.Stdout, "%s has new tokens; the old ones are revoked\n", name)
	var done []string
	var consErr error
	for i, c := range refresh {
		if err := refreshConsumer(ctx, env, ops, c); err != nil {
			rest := refresh[i:]
			lines := make([]string, len(rest))
			for j, r := range rest {
				lines[j] = fmt.Sprintf("  %s: hatchyard add %s && kubectl -n %s rollout restart deployment,statefulset", r, r, r)
			}
			consErr = fmt.Errorf("refreshing %s failed: %s These tools still use the old, revoked tokens: %s. Fix this, then run for each:\n%s\nor run hatchyard upgrade %s --rotate again, which makes new tokens and refreshes them all.",
				c, sentence(err), strings.Join(rest, ", "), strings.Join(lines, "\n"), name)
			break
		}
		done = append(done, c)
	}
	if len(done) > 0 {
		fmt.Fprintf(io.Stdout, "Refreshed: %s (restarted)\n", strings.Join(done, ", "))
	}
	switch {
	case provErr != nil && consErr != nil:
		return fail(io, fmt.Errorf("%s\nAlso, %s", sentence(provErr), consErr.Error()))
	case provErr != nil:
		return fail(io, fmt.Errorf("%s The new tokens are stored and the tools that use them were refreshed.", sentence(provErr)))
	case consErr != nil:
		return fail(io, fmt.Errorf("%s has new tokens, but %s", name, consErr.Error()))
	}
	return 0
}

// refreshConsumer re-applies an installed bundle with its saved settings,
// restarts its pods so they read the new values, and waits until it answers.
func refreshConsumer(ctx context.Context, env *installEnv, ops bundleOps, name string) error {
	m, _, err := env.catalog.Get(name)
	if err != nil {
		return err
	}
	t := env.target(env.cfg.Bundles[name].Set)
	if err := env.addAndRecord(ctx, ops, m, t); err != nil {
		return err
	}
	if err := ops.Restart(ctx, name); err != nil {
		return err
	}
	return ops.Health(ctx, name, t)
}

// setupRunsOnce names the bundles whose setup job cannot run a second time,
// so their outputs cannot be rotated, with the reason. ArgoCD's setup signs
// in with the initial admin password and then deletes it.
var setupRunsOnce = map[string]string{
	"argocd": "its setup signs in with ArgoCD's first admin password, which is deleted once ArgoCD is installed",
}

// upgradeGateway re-applies the gateway with this binary's image, waits for
// it, then names the tools that have a newer revision.
func upgradeGateway(io IO, f installFlags, image string, rotateAgent bool, listen string, dnsF dnsFlags, zoneF zoneFlag, change policyChange, dataDisk string, privateNet bool) int {
	env, err := openInstall(f.dir)
	if err != nil {
		return fail(io, err)
	}
	ipMode := env.cfg.IPMode()
	onK3s := env.cfg.Kubeconfig == cluster.K3sKubeconfig
	if dataDisk != "" {
		// Checked before anything changes; the disk itself is looked at
		// once the lock is held.
		if err := checkDataDiskFlag(dataDisk, onK3s); err != nil {
			return fail2(io, err.Error())
		}
		if env.cfg.DataDisk == nil {
			return fail2(io, "This server's apps keep their data on the root disk, so upgrade changes nothing for --data-disk. Moving the data to the disk stops every app for a few minutes; do it with: "+moveDataCommand(env.dir, dataDisk))
		}
	}
	// Wildcard certificates: the flags change the saved settings; without
	// them the saved ones stay. The token file is read (and checked) on
	// every upgrade, before anything changes.
	certs := env.cfg.Certificates
	if dnsF.given() {
		if certs, err = dnsF.certificates(true); err != nil {
			return fail2(io, err.Error())
		}
		switch {
		case certs != nil && ipMode:
			return fail2(io, errDNSInIPMode.Error())
		case certs != nil && !onK3s:
			return fail2(io, errDNSNeedsK3s.Error())
		}
	}
	viaConsole := certs != nil && certs.DNSProvider == config.DNSProviderConsole
	if dnsF.renew && !viaConsole {
		return fail2(io, errRenewNeedsConsole.Error())
	}
	var dns *cluster.DNSChallenge
	if dnsF.given() && certs != nil && config.DNSProviderTakesToken(certs.DNSProvider) {
		if dns, err = cluster.LoadDNSChallenge(certs.DNSProvider, certs.TokenFile); err != nil {
			return fail2(io, "--dns-token-file: "+err.Error())
		}
	} else if dns, err = loadDNSChallenge(certs); err != nil {
		return fail(io, err)
	}
	// switchCerts is whether this run saves new certificate settings.
	switchCerts := dnsF.given()
	// The cookie zone: the flag changes the saved one; without it the saved
	// one stays, checked against the domain.
	zone := env.cfg.CookieZone
	switch {
	case zoneF.given && zoneF.value != config.CookieZoneOff && ipMode:
		return fail2(io, errCookieZoneInIPMode.Error())
	case zoneF.given && zoneF.value != config.CookieZoneOff && !onK3s:
		return fail2(io, errCookieZoneNeedsK3s.Error())
	case !ipMode:
		if zone, err = cookieZone(zoneF.value, zoneF.given, env.cfg.CookieZone, env.cfg.Domain); err != nil {
			return fail2(io, err.Error())
		}
	}
	switch {
	case privateNet && ipMode:
		return fail2(io, errPrivateNetworkIPMode.Error())
	case privateNet && !onK3s:
		return fail2(io, errPrivateNetworkNeedsK3s.Error())
	}
	switch {
	case listen != "" && !ipMode:
		return fail2(io, "--listen is only for a server in IP mode; this one has the domain "+env.cfg.Domain)
	case listen != "":
		if err := config.ValidateListen(listen); err != nil {
			return fail2(io, "--listen: "+err.Error())
		}
	case ipMode:
		listen = env.cfg.Listen
		if listen == "" {
			listen = config.ListenLocal
		}
	}
	image, err = defaultGatewayImage(image)
	if err != nil {
		return fail2(io, err.Error())
	}
	// --retain-days, --visible-days and --max-size: the new policy, saved
	// below once the lock is held. oldRetain is what the gateway keeps now.
	oldRetain, oldVisible, oldMax := env.policy.Audit.RetainDays, env.policy.VisibleDays(), env.policy.MaxSize()
	policy, newPolicy, err := gatewayPolicy(env, change)
	if err != nil {
		return fail(io, err)
	}
	opts, err := gatewayOpts(env, image, listen, dns != nil, policy)
	if err != nil {
		return fail(io, err)
	}
	// HATCHYARD_SENTRY_DSN set means use it ("" turns reporting off); unset
	// keeps what the running gateway has, read below.
	var dsnSet bool
	opts.SentryDSN, dsnSet = os.LookupEnv("HATCHYARD_SENTRY_DSN")
	if _, err := cluster.GatewayManifests(opts); err != nil {
		return fail2(io, err.Error())
	}
	kube, _, err := installDeps.connect(env.cfg.Kubeconfig)
	if err != nil {
		return fail(io, fmt.Errorf("%s Check the kubeconfig at %s, then run again: hatchyard upgrade", sentence(err), env.cfg.Kubeconfig))
	}

	lockedUnlock, err := env.lock()(bundles.InstallLock)
	if err != nil {
		return fail(io, err)
	}
	unlock := sync.OnceFunc(lockedUnlock)
	defer unlock()
	ctx, stop := installContext()
	defer stop()
	if !dsnSet {
		cur, err := installDeps.gatewaySentryDSN(ctx, kube)
		if err != nil {
			return fail(io, fmt.Errorf("%s Then run again: hatchyard upgrade", sentence(err)))
		}
		opts.SentryDSN = cur
		if _, err := cluster.GatewayManifests(opts); err != nil {
			return fail2(io, err.Error())
		}
	}
	log := stepLogger(io.Stderr)
	if viaConsole && onK3s && !ipMode {
		// The console's credential, checked (and got when the cluster has
		// none) before anything changes.
		cred, err := consoleACME(ctx, env, kube, dnsF.given(), dnsF.renew, log)
		switch {
		case errors.Is(err, errGatewayTooOld) && switchCerts && !dnsF.renew:
			// The gateway is updated below; the switch waits for the next
			// run, with the certificates as they were.
			log(sentence(err) + " This upgrade updates it with the certificate settings as they are; then turn the console's certificates on with: sudo hatchyard upgrade --dns-provider console")
			switchCerts = false
			certs = env.cfg.Certificates
			if dns, err = loadDNSChallenge(certs); err != nil {
				return fail(io, err)
			}
			opts.Wildcard = ""
			if dns != nil {
				opts.Wildcard = env.cfg.Domain
			}
		case errors.Is(err, errGatewayTooOld):
			return fail(io, fmt.Errorf("%s Update it first with: sudo hatchyard upgrade, then run this again.", sentence(err)))
		case err != nil:
			return fail(io, fmt.Errorf("%s Nothing was changed on this server.", sentence(err)))
		default:
			dns.Console = cred
		}
	}
	if ipMode && listen == config.ListenLocal {
		log("Checking that other machines cannot reach this server's 127.0.0.1 ports…")
		if err := installDeps.checkLoopback(ctx); err != nil {
			return fail(io, fmt.Errorf("%s The gateway was not changed; fix this, then run again: hatchyard upgrade", sentence(err)))
		}
	}
	// k3s's API and kubelet ports, closed to other machines (firewall.go).
	if onK3s {
		if err := closeControlPorts(ctx, io, env.dir, env.cfg, log); err != nil {
			return fail(io, fmt.Errorf("%s The gateway was not changed; fix this, then run again: hatchyard upgrade", sentence(err)))
		}
	}
	// The data disk: checked, set up again where something drifted, and
	// grown to fill a disk made bigger, before the gateway changes.
	if env.cfg.DataDisk != nil {
		d, err := upgradeDataDisk(ctx, env.cfg, env.dir, dataDisk, log)
		if err != nil {
			return fail(io, fmt.Errorf("%s The gateway was not changed; fix this, then run again: hatchyard upgrade", sentence(err)))
		}
		if d != nil && *d != *env.cfg.DataDisk {
			env.cfg.DataDisk = d
			if err := config.SaveInstall(env.dir, env.cfg); err != nil {
				return fail(io, err)
			}
		}
	}
	if newPolicy {
		// Saved first, like the certificates below: a run that stops part
		// way is finished by a plain hatchyard upgrade.
		if err := writeFile0600(filepath.Join(env.dir, policyFile), policy); err != nil {
			return fail(io, fmt.Errorf("%s Nothing was changed. Then run again.", sentence(err)))
		}
		if retain := change.RetainDays; retain > 0 && retain != oldRetain {
			log(fmt.Sprintf("Tool call records are kept %d days (audit.retain_days in %s).", retain, filepath.Join(env.dir, policyFile)))
			if retain < oldRetain {
				fmt.Fprintf(io.Stdout, "Tool call records older than %d days will be moved to the call archive, as usage metadata only, and deleted from the database.\n", retain)
			}
		}
		if days := change.VisibleDays; days > 0 && days != oldVisible {
			log(fmt.Sprintf("Tool call records are shown for %d days (audit.visible_days in %s); older ones are kept but not shown.", days, filepath.Join(env.dir, policyFile)))
		}
		if size := change.MaxSize; size != "" && size != oldMax {
			log(fmt.Sprintf("Apps may be up to size %s (apps.max_size in %s).", size, filepath.Join(env.dir, policyFile)))
			if config.SizeRank(size) < config.SizeRank(oldMax) {
				fmt.Fprintf(io.Stdout, "Apps already bigger than %s keep running at their size; new apps and bigger sizes are refused.\n", size)
			}
		}
	}
	if switchCerts {
		// Saved first, so a run that stops part way is finished by a plain
		// hatchyard upgrade, and the agent's next deploy uses it.
		was := env.cfg.Certificates
		env.cfg.Certificates = certs
		if err := config.SaveInstall(env.dir, env.cfg); err != nil {
			return fail(io, fmt.Errorf("%s Nothing was changed. Then run again.", sentence(err)))
		}
		switch {
		case viaConsole && was != nil && was.DNSProvider == config.DNSProviderConsole:
			log("Wildcard certificates stay on, through the console's DNS.")
		case viaConsole:
			log("Wildcard certificates are on: names under " + env.cfg.Domain + " share one certificate, through the console's DNS. Traefik restarts once to take the new settings; certificates it has already keep working until the shared one is issued.")
		case certs != nil:
			log("Wildcard certificates are on: names under " + env.cfg.Domain + " share one certificate, from " + certs.DNSProvider + " DNS.")
		default:
			log("Wildcard certificates are off: each name gets its own certificate again.")
		}
	}
	if zone != env.cfg.CookieZone {
		// Saved first too: a later upgrade turns the filter on, or off.
		env.cfg.CookieZone = zone
		if err := config.SaveInstall(env.dir, env.cfg); err != nil {
			return fail(io, fmt.Errorf("%s Nothing was changed. Then run again.", sentence(err)))
		}
	}
	switch {
	case ipMode && onK3s:
		// IP mode has no certificates, and ports 80 and 443 are the
		// self-hoster's: Traefik stays inside the cluster.
		log("Keeping k3s's Traefik off ports 80 and 443, so your own web server can use them…")
		if err := installDeps.applyTraefikIPMode(ctx, kube, log); err != nil {
			return fail(io, fmt.Errorf("%s The gateway was not changed; fix this, then run again: hatchyard upgrade", sentence(err)))
		}
	case ipMode:
	case onK3s:
		if err := installDeps.applyTraefikACME(ctx, kube, env.cfg.Email, dns, log); err != nil {
			return fail(io, fmt.Errorf("%s Fix this, then run again: hatchyard upgrade", sentence(err)))
		}
	}
	if onK3s && !ipMode {
		// The cookie zone the gateway reports: the one in force now. It
		// changes below only if the filter's step changes it.
		if z, err := installDeps.cookieZoneInForce(ctx, kube); err == nil {
			opts.CookieZone = z
		}
	}
	log("Gateway image: " + image)
	log("Updating the Hatchyard gateway…")
	// The key is never shown here: the gateway already has an operator key.
	_, created, err := installDeps.ensureGateway(ctx, kube, opts)
	if created {
		return fail(io, errors.New("This was not expected: the gateway had lost the record of its operator key, so a new one was made. It is not shown here. If your saved operator key stops working, on a machine with a working key create another with: hatchyard keys create --name operator2 --grant operator"))
	}
	if err != nil {
		return fail(io, fmt.Errorf("%s Fix this, then run again: hatchyard upgrade", sentence(err)))
	}
	url := env.cfg.Gateway.URL
	if ipMode {
		// The local door's address, which moves with the listen choice.
		url = ports.DoorURL(config.BindIP(config.ModeIP, env.cfg.IP, listen), ports.GatewayPort)
		if url != env.cfg.Gateway.URL || listen != env.cfg.Listen {
			env.cfg.Listen, env.cfg.Gateway.URL = listen, url
			if err := config.SaveInstall(env.dir, env.cfg); err != nil {
				return fail(io, fmt.Errorf("%s The gateway now listens on %s; set listen: %s and gateway url: %s in %s, then run: hatchyard status", sentence(err), config.BindIP(config.ModeIP, env.cfg.IP, listen), listen, url, filepath.Join(env.dir, "hatchyard.yaml")))
			}
		}
	}
	log(fmt.Sprintf("Waiting for the gateway to answer at %s (up to %d minutes)…", url, int(gatewayHealthTimeout.Minutes())))
	if err := installDeps.waitHealthy(ctx, url, gatewayHealthTimeout); err != nil {
		return fail(io, fmt.Errorf("%s The gateway was updated but does not answer yet. Wait a few minutes, then check with: hatchyard status", sentence(err)))
	}
	fmt.Fprintf(io.Stdout, "The gateway at %s is running %s.\n", url, image)
	if onK3s && !ipMode {
		// The cookie filter, once the gateway answers: that request through
		// Traefik is the check that routing still works with it on.
		gerr := turnCookieGuard(ctx, installDeps.applyCookieGuard, installDeps.waitHealthy, kube, env.cfg.Email, dns, zone, env.cfg.Domain, env.cfg.MovingFrom, url, log)
		if inForce, ok := cookieZoneAfter(ctx, kube, zone, gerr); ok {
			if err := gatewayCookieZone(ctx, installDeps.ensureGateway, installDeps.waitHealthy, kube, &opts, inForce, url, log); err != nil {
				if gerr == nil {
					return fail(io, fmt.Errorf("%s The cookie filter is set, but the gateway does not report it yet. Run again: hatchyard upgrade", sentence(err)))
				}
				log("The gateway could not be given the cookie zone in force: " + sentence(err))
			}
		}
		if gerr != nil {
			return fail(io, fmt.Errorf("%s The gateway was updated. Fix this, then run again: hatchyard upgrade", sentence(gerr)))
		}
		// The private network: added only with --private-network, which
		// restarts Traefik; kept up to date where it is on (privatenet.go).
		if err := privateNetwork(ctx, installDeps.ensurePrivateNetwork, kube, env.cfg.Domain, env.cfg.Email, opts.Image, opts.Wildcard, dns, privateNet, log); err != nil {
			rerun := "hatchyard upgrade"
			if privateNet {
				rerun += " --private-network"
			}
			return fail(io, fmt.Errorf("%s The gateway was updated. Fix this, then run again: %s", sentence(err), rerun))
		}
	}
	if env.cfg.ListenPublicly() {
		fmt.Fprintln(io.Stdout, publicWarning(env.cfg.IP))
	}
	if err := ensureAgentKeyOnUpgrade(ctx, env, kube, url, rotateAgent, log); err != nil {
		return fail(io, err)
	}

	// The agent takes the installer lock for each install, so let it go:
	// the restart takes it again, waiting for an install the agent started.
	unlock()
	// Then the building blocks, now that the platform runs: each one with
	// a newer version, one at a time, as hatchyard upgrade <block> does.
	upgradeBlocksAfterPlatform(io, env.dir)
	// Run by hand, the upgrade also brings an older server's program
	// layout and agent unit up to date. Run by the agent, it cannot: the
	// agent's service may not write /etc or /usr/local/bin.
	unitChanged := false
	if !upgradeStartedByAgent() {
		migrateProgramLayout(io)
		unitChanged = refreshAgentUnit(io)
		// A server with a data disk set up before the setup record
		// existed gets its recovery key now, shown once.
		if env.cfg.DataDisk != nil {
			if _, err := ensureRecoveryKey(io, env.dir); err != nil {
				log("Could not make the recovery key: " + sentence(err))
			}
		}
	}
	if env.cfg.DataDisk != nil {
		refreshSetupRecord(ctx, env.dir, log)
	}
	restartAgentAfterUpgrade(io, env.dir, log, unitChanged)
	return 0
}

// blockUpgradeFile, in the config folder, is what the last platform
// upgrade did to each building block with a newer version
// ([]gateway.BlockUpgrade as JSON). The installer agent removes it before
// it runs an upgrade request's hatchyard upgrade and reads it after, to
// report each block's outcome with the request.
const blockUpgradeFile = "upgrade-blocks.json"

// upgradeBlocksAfterPlatform upgrades, after the platform itself was
// upgraded and answers, each installed building block whose shipped
// version is newer than the one it runs: one at a time, those it requires
// first, each with the same steps as hatchyard upgrade <block> (a
// snapshot, then the new version with its saved settings). A block that
// fails is reported, here and in blockUpgradeFile, and keeps its old
// version; it does not undo the platform upgrade or stop the others. A
// block already on its shipped version is left alone, so running the
// upgrade again changes nothing more. A block on a withdrawn version with
// nothing newer is warned about.
func upgradeBlocksAfterPlatform(io IO, dir string) {
	results := []gateway.BlockUpgrade{}
	defer func() {
		b, _ := json.Marshal(results)
		if err := writeFile0600(filepath.Join(dir, blockUpgradeFile), append(b, '\n')); err != nil {
			fmt.Fprintf(io.Stderr, "Could not save what the upgrade did to the building blocks in %s: %s\n", filepath.Join(dir, blockUpgradeFile), sentence(err))
		}
	}()
	env, err := openInstall(dir)
	if err != nil {
		fmt.Fprintf(io.Stdout, "The building blocks were not checked for newer versions: %s Upgrade each one with: hatchyard upgrade <name>\n", sentence(err))
		return
	}
	type due struct {
		name     string
		from, to string
	}
	var todo []due
	for _, n := range blockOrder(env) {
		m, _, err := env.catalog.Get(n)
		if err != nil {
			continue
		}
		rec := env.cfg.Bundles[n]
		if !bundleNewer(m, rec) {
			if w := recipes.FindWithdrawal(m.Withdrawn, rec.Version, rec.Revision); w != nil {
				fmt.Fprintln(io.Stdout, bundleWithdrawnWarning(n, w, m))
			}
			continue
		}
		todo = append(todo, due{n, versionText(rec.Version, rec.Revision), versionText(m.Version, m.Revision)})
	}
	if len(todo) == 0 {
		fmt.Fprintln(io.Stdout, "All installed building blocks are up to date.")
		return
	}
	var failed []string
	for i, d := range todo {
		fmt.Fprintf(io.Stdout, "Upgrading building block %s from %s to %s (%d of %d)…\n", d.name, d.from, d.to, i+1, len(todo))
		r := gateway.BlockUpgrade{Bundle: d.name, From: d.from, To: d.to, State: "upgraded"}
		if err := upgradeOne(installContext, io, dir, d.name); err != nil {
			r.State = "failed"
			r.Message = fmt.Sprintf("%s It keeps running %s. Fix the cause, then run: hatchyard upgrade %s", sentence(err), d.from, d.name)
			failed = append(failed, d.name)
			fmt.Fprintf(io.Stderr, "Building block %s was not upgraded: %s\n", d.name, r.Message)
		}
		results = append(results, r)
	}
	if len(failed) > 0 {
		fmt.Fprintf(io.Stdout, "Hatchyard itself was upgraded, but these building blocks were not: %s. Each keeps its old version; see above why, then run hatchyard upgrade <name> for each.\n", strings.Join(failed, ", "))
	} else {
		fmt.Fprintf(io.Stdout, "Upgraded %d building block(s).\n", len(todo))
	}
}

// blockOrder is the installed building blocks, each after the installed
// ones it requires, otherwise by name.
func blockOrder(env *installEnv) []string {
	names := env.installed()
	var out []string
	placed := map[string]bool{}
	visiting := map[string]bool{}
	var visit func(n string)
	visit = func(n string) {
		if placed[n] || visiting[n] {
			return
		}
		visiting[n] = true
		if m, _, err := env.catalog.Get(n); err == nil {
			reqs := append([]string(nil), m.Requires...)
			sort.Strings(reqs)
			for _, r := range reqs {
				if _, ok := env.cfg.Bundles[r]; ok {
					visit(r)
				}
			}
		}
		placed[n] = true
		out = append(out, n)
	}
	for _, n := range names {
		visit(n)
	}
	return out
}

// versionText is a version and revision as people read them.
func versionText(version string, revision int) string {
	if version == "" {
		return fmt.Sprintf("revision %d", revision)
	}
	return fmt.Sprintf("%s revision %d", version, revision)
}

// policyChange is what a run changes in policy.yaml: audit.retain_days
// when RetainDays is above 0, apps.max_size when MaxSize is set.
type policyChange struct {
	RetainDays  int
	VisibleDays int
	MaxSize     string
}

// gatewayPolicy is the policy the gateway gets: policy.yaml as it is, or
// the default policy when there is no file yet. With a change to a value
// other than the saved one (env.policy), it is the file with the new
// values instead, the rest of the file and its comments kept, and changed
// is true. upgrade and the agent's policy requests share it.
func gatewayPolicy(env *installEnv, change policyChange) (policy []byte, changed bool, err error) {
	path := filepath.Join(env.dir, policyFile)
	policy, err = os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		policy, err = yaml.Marshal(config.DefaultPolicy(env.cfg.Email))
	}
	if err != nil {
		return nil, false, fmt.Errorf("could not read %s. Run this as the user who ran hatchyard up (or with sudo).", path)
	}
	// Only the values that differ from the saved ones are written, all
	// together, so retain_days and visible_days may go down (or up) in
	// one change. A saved max_size of large and none at all mean the same.
	var c config.PolicyChange
	if change.RetainDays > 0 && change.RetainDays != env.policy.Audit.RetainDays {
		c.RetainDays = change.RetainDays
	}
	if change.VisibleDays > 0 && change.VisibleDays != env.policy.Audit.VisibleDays {
		c.VisibleDays = change.VisibleDays
	}
	if change.MaxSize != "" && change.MaxSize != env.policy.MaxSize() {
		c.MaxSize = change.MaxSize
	}
	if c == (config.PolicyChange{}) {
		return policy, false, nil
	}
	// Records cannot be shown longer than they are kept: say which
	// setting to change, rather than that the file is wrong. visible_days
	// not set at all follows retain_days.
	retain, visible := env.policy.Audit.RetainDays, env.policy.Audit.VisibleDays
	if c.RetainDays > 0 {
		retain = c.RetainDays
	}
	if c.VisibleDays > 0 {
		visible = c.VisibleDays
	}
	if visible > retain {
		return nil, false, fmt.Errorf("Tool call records would be shown for %d days but kept only %d. Set the days shown (visible days) to %d or fewer in the same change, or keep more days. Nothing was changed.", visible, retain, retain)
	}
	if policy, err = config.WithChange(policy, c); err != nil {
		return nil, false, fmt.Errorf("%s Fix %s, then run again.", sentence(err), path)
	}
	return policy, true, nil
}

// gatewayOpts is the gateway's settings from the saved install, with the
// given image, IP mode listen choice, wildcard certificates and policy. The
// Sentry DSN is left for the caller.
func gatewayOpts(env *installEnv, image, listen string, wildcard bool, policy []byte) (cluster.GatewayOpts, error) {
	opts := cluster.GatewayOpts{Domain: env.cfg.Domain, Image: image, IngressClass: env.ingressClass(), Policy: policy}
	if env.cfg.IPMode() {
		opts.IP, opts.Listen = env.cfg.IP, listen
	}
	if wildcard {
		opts.Wildcard = env.cfg.Domain
	}
	if !bundles.ValidIngressClass(opts.IngressClass) {
		return opts, fmt.Errorf("the ingress class %q saved in %s is not a valid name. Fix ingressClass there (for example: traefik), then run again: hatchyard upgrade", opts.IngressClass, filepath.Join(env.dir, "hatchyard.yaml"))
	}
	return opts, nil
}

// ensureAgentKeyOnUpgrade gives an install made before the agent key existed
// its key, and makes a new one when asked or when the gateway says the saved
// key is not live. The key is saved 0600 and never printed.
func ensureAgentKeyOnUpgrade(ctx context.Context, env *installEnv, kube *cluster.Kube, url string, rotate bool, log func(string)) error {
	path := filepath.Join(env.dir, agentKeyFile)
	const retry = "Then run again: hatchyard upgrade"
	mint := func(rotate bool) error {
		key, err := upDeps.ensureAgentKey(ctx, kube, fileExists(path), rotate)
		if key != "" {
			if werr := writeFile0600(path, []byte(key+"\n")); werr != nil {
				return fmt.Errorf("%s The agent key was not saved; run again to make a new one: hatchyard upgrade --rotate-agent-key", sentence(werr))
			}
			log("Made the installer agent's key and saved it in " + path + ".")
		}
		if err != nil {
			return fmt.Errorf("%s %s", sentence(err), retry)
		}
		if key == "" {
			return nil
		}
		if err := installDeps.waitHealthy(ctx, url, gatewayHealthTimeout); err != nil {
			return fmt.Errorf("%s The gateway is restarting with the new agent key; check with: hatchyard status", sentence(err))
		}
		return nil
	}
	if rotate || !fileExists(path) {
		return mint(rotate)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("could not read %s. Run this as the user who ran hatchyard up (or with sudo).", path)
	}
	opKey, err := operatorKey(env.dir)
	if err != nil {
		return nil
	}
	active, err := upDeps.agentKeyActive(ctx, url, opKey, gateway.HashKey(strings.TrimSpace(string(raw))))
	switch {
	case err != nil:
		log("Could not ask the gateway about the agent key (" + sentence(err) + "); run hatchyard upgrade --rotate-agent-key if the agent cannot read app credentials.")
	case !active:
		log("The gateway does not know the agent key saved here; making a new one…")
		return mint(true)
	}
	return nil
}
