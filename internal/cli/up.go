package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/ports"
	"github.com/hatch-work/hatchyard/internal/setuprecord"
)

// acmeEmailCheck checks an email that up or move gives to Let's Encrypt.
// Only the tests change it (TestMain), so that their me@example.com
// addresses pass; there is no flag or setting for it.
var acmeEmailCheck = config.ValidateACMEEmail

func init() {
	Register(Command{Name: "up", Summary: "Install the stack on this machine", Run: runUp})
}

// gatewayImageRepo is the gateway image without its tag; the tag is the
// binary's version.
const gatewayImageRepo = "ghcr.io/hatch-work/hatchyard"

// gatewayHealthTimeout is how long up waits for the gateway to answer
// (the certificate is usually what takes longest).
const gatewayHealthTimeout = 10 * time.Minute

// upDeps is everything up does to the outside world. Tests replace it.
var upDeps = struct {
	connect          func(kubeconfig string) (*cluster.Kube, string, error)
	ensureK3s        func(ctx context.Context, log func(string)) (string, error)
	applyTraefikACME func(ctx context.Context, k *cluster.Kube, email string, dns *cluster.DNSChallenge, log func(string)) error
	// applyTraefikIPMode keeps k3s's Traefik off ports 80 and 443 (IP mode).
	applyTraefikIPMode func(ctx context.Context, k *cluster.Kube, log func(string)) error
	// applyCookieGuard turns the cookie filter on, checked.
	applyCookieGuard cookieGuardFunc
	// ensurePrivateNetwork is cluster.EnsurePrivateNetwork.
	ensurePrivateNetwork privateNetworkFunc
	// checkLoopback checks that other machines cannot reach this
	// server's 127.0.0.1 ports (IP mode, listen local).
	checkLoopback func(ctx context.Context) error
	gatewayExists func(ctx context.Context, k *cluster.Kube) (bool, error)
	ensureGateway func(ctx context.Context, k *cluster.Kube, o cluster.GatewayOpts) (string, bool, error)
	waitHealthy   func(ctx context.Context, url string, timeout time.Duration) error
	euid          func() int
	bootstrapHash func(ctx context.Context, k *cluster.Kube) (string, error)
	goos          func() string
	// installID asks the gateway at url for its install id (GET /api/install).
	installID func(ctx context.Context, url, key string) (string, error)
	// ensureAgentKey makes the agent's key when the box has none.
	ensureAgentKey func(ctx context.Context, k *cluster.Kube, haveKey, rotate bool) (string, error)
	// agentKeyActive asks the gateway whether the key with this hash is
	// its live agent key.
	agentKeyActive func(ctx context.Context, url, opKey, hash string) (bool, error)
	// host is how the pre-flight check reads this machine.
	host hostInfo
}{
	host: realHost(),
	agentKeyActive: func(ctx context.Context, url, opKey, hash string) (bool, error) {
		return client.New(url, opKey).AgentKeyActive(ctx, hash)
	},
	ensureAgentKey:       cluster.EnsureAgentKey,
	connect:              cluster.Connect,
	ensureK3s:            cluster.EnsureK3s,
	applyTraefikACME:     cluster.ApplyTraefikACME,
	applyTraefikIPMode:   cluster.ApplyTraefikIPMode,
	applyCookieGuard:     cluster.ApplyCookieGuard,
	ensurePrivateNetwork: cluster.EnsurePrivateNetwork,
	checkLoopback:        cluster.CheckLoopbackGuard,
	gatewayExists:        func(ctx context.Context, k *cluster.Kube) (bool, error) { return k.GatewayExists(ctx) },
	ensureGateway:        ensureGatewayAndBuilds,
	waitHealthy:          cluster.WaitHealthy,
	euid:                 os.Geteuid,
	bootstrapHash:        func(ctx context.Context, k *cluster.Kube) (string, error) { return k.BootstrapHash(ctx) },
	goos:                 func() string { return runtime.GOOS },
	installID: func(ctx context.Context, url, key string) (string, error) {
		return client.New(url, key).InstallID(ctx)
	},
}

// errNoRecord is what up says when the cluster already has a gateway this
// machine knows nothing about.
var errNoRecord = errors.New("This cluster already runs a Hatchyard gateway, but this machine has no record of it. " + errNoRecordAdvice)

// errNoRecordAdvice is what to do when this machine has no working
// operator key for the cluster's gateway.
const errNoRecordAdvice = "The operator key cannot be recovered; on a machine that has one, create another with: hatchyard keys create --name operator2 --grant operator"

func runUp(args []string, io IO) int {
	if len(args) > 0 && (args[0] == "--docker" || args[0] == "-docker") {
		// The Docker edition: compose, not k3s (docker_up.go).
		return runUpDocker(args[1:], io)
	}
	fs := newFlagSet("up", io)
	domain := fs.String("domain", "", "your domain; the gateway will answer at yard.<domain> (this or --ip is required)")
	ipFlag := fs.String("ip", "", "the server's IP address, for a server with no domain: Hatchyard answers on ports of the server, with no names and no certificates (docs/install.md, IP address only)")
	listen := fs.String("listen", "", "with --ip: local (the default) opens the ports on 127.0.0.1 only; public opens them on the IP address, without TLS")
	email := fs.String("email", "", "your email, for Let's Encrypt certificates and scan alerts (required with --domain)")
	kubeconfig := fs.String("kubeconfig", "", "use the existing cluster in this kubeconfig file instead of installing k3s")
	ingressClass := fs.String("ingress-class", bundles.DefaultIngressClass, "the cluster's ingress class")
	image := fs.String("gateway-image", "", "the gateway image (default "+gatewayImageRepo+":<this version>)")
	dir := fs.String("config-dir", config.Dir(), "where Hatchyard keeps its settings and the operator key")
	rotateAgent := fs.Bool("rotate-agent-key", false, "make a new key for the installer agent; the old one stops working")
	allowUntestedOS := fs.Bool("allow-untested-os", false, "install on a system other than Ubuntu 22.04 or 24.04, which Hatchyard is not tested on")
	retain := fs.Int("retain-days", 0, fmt.Sprintf("days of MCP tool call records to keep, 1 to %d (default %d); saved as audit.retain_days in policy.yaml", config.MaxRetainDays, gateway.DefaultRetainDays))
	visible := fs.Int("visible-days", 0, "days of MCP tool call records the gateway shows, 1 to the days kept (default: all of them); saved as audit.visible_days in policy.yaml")
	maxSize := fs.String("max-size", "", "the biggest size an app may be given on this server: small, medium or large (default large); saved as apps.max_size in policy.yaml")
	dataDisk := fs.String("data-disk", "", dataDiskUsage)
	recoveryKeyF := fs.String("recovery-key-file", "", "with --data-disk: the file holding the recovery key (- reads it from standard input). On a new install it becomes the server's key instead of a new one; to bring a server back from its disk it opens the disk's setup record (asked for on the terminal when left out)")
	var dnsF dnsFlags
	fs.StringVar(&dnsF.provider, "dns-provider", "", dnsProviderUsage)
	fs.StringVar(&dnsF.tokenFile, "dns-token-file", "", dnsTokenFileUsage)
	cookieZoneF := fs.String("cookie-zone", "", cookieZoneUsage)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("up does not take %q; use flags, for example: hatchyard up --domain example.com --email you@example.com", fs.Arg(0)))
	}

	if *recoveryKeyF != "" && *dataDisk == "" {
		return fail2(io, "--recovery-key-file is for a server with a data disk; add --data-disk auto")
	}
	// 0. A data disk that holds a server: start it again, or bring it
	// back on this machine (restore.go). Without --domain and --ip, that
	// is what up --data-disk is for.
	if *dataDisk != "" && *kubeconfig == "" && (*domain == "" || !config.IsIP(*domain)) {
		cfgDir := *dir
		if abs, err := filepath.Abs(cfgDir); err == nil {
			cfgDir = abs
		}
		code, handled := upFromDisk(io, fromDisk{spec: *dataDisk, domain: *domain, ip: *ipFlag, keyFile: *recoveryKeyF, dir: cfgDir, allowUntestedOS: *allowUntestedOS})
		if handled {
			return code
		}
	}
	// A given recovery key is read now, before anything is installed; a
	// restore found below uses the same key.
	var givenKey *setuprecord.Key
	if *recoveryKeyF != "" {
		k, err := readRecoveryKeyFile(*recoveryKeyF)
		if err != nil {
			return fail2(io, sentence(err)+" Nothing was installed.")
		}
		givenKey = &k
	}

	// 1. Check everything that needs no cluster first.
	// A bare IP address given as the domain means IP mode.
	if *domain != "" && config.IsIP(*domain) {
		if *ipFlag != "" {
			return fail2(io, "up takes --domain or --ip, not both")
		}
		fmt.Fprintf(io.Stdout, "%s is an IP address, so Hatchyard runs in IP mode, the same as --ip %s: it answers on ports of this server, with no names and no certificates.\n", *domain, *domain)
		*ipFlag, *domain = *domain, ""
	}
	ipMode := *ipFlag != ""
	switch {
	case ipMode && *domain != "":
		return fail2(io, "up takes --domain or --ip, not both")
	case !ipMode && (*domain == "" || *email == ""):
		return fail2(io, "up needs --domain and --email, for example: hatchyard up --domain example.com --email you@example.com. A server with no domain uses its IP address instead: hatchyard up --ip 203.0.113.10")
	case !ipMode && *listen != "":
		return fail2(io, "--listen is only for a server with no domain: hatchyard up --ip <address> --listen local|public")
	case ipMode && *kubeconfig != "":
		return fail2(io, "IP mode opens its ports on this server, so it runs on this server's own Kubernetes (k3s), not on the cluster in --kubeconfig. Leave out --kubeconfig, or use a domain with --domain.")
	}
	if ipMode {
		ip, err := config.ValidateIP(*ipFlag)
		if err != nil {
			return fail2(io, "--ip: "+err.Error())
		}
		*ipFlag = ip
		if *listen == "" {
			*listen = config.ListenLocal
		}
		if err := config.ValidateListen(*listen); err != nil {
			return fail2(io, "--listen: "+err.Error())
		}
	} else if err := config.ValidateDomain(*domain); err != nil {
		return fail2(io, "--domain: "+err.Error())
	}
	if *email != "" || !ipMode {
		check := config.ValidateEmail
		if !ipMode && *kubeconfig == "" {
			// On k3s, up gives this address to Let's Encrypt (step 5):
			// refuse one it refuses now, before anything is installed.
			check = acmeEmailCheck
		}
		if err := check(*email); err != nil {
			return fail2(io, "--email: "+err.Error())
		}
	}
	if !bundles.ValidIngressClass(*ingressClass) {
		return fail2(io, fmt.Sprintf("--ingress-class %q is not a valid name; use lowercase letters, digits and hyphens, like traefik", *ingressClass))
	}
	img, err := defaultGatewayImage(*image)
	if err != nil {
		return fail2(io, err.Error())
	}
	*image = img
	// Wildcard certificates: checked, and the token file read, before
	// anything is installed. The token itself is never printed.
	certs, err := dnsF.certificates(false)
	if err != nil {
		return fail2(io, err.Error())
	}
	var dns *cluster.DNSChallenge
	if certs != nil {
		switch {
		case ipMode:
			return fail2(io, errDNSInIPMode.Error())
		case *kubeconfig != "":
			return fail2(io, errDNSNeedsK3s.Error())
		}
		if dns, err = cluster.LoadDNSChallenge(certs.DNSProvider, certs.TokenFile); err != nil {
			return fail2(io, "--dns-token-file: "+err.Error())
		}
	}
	zoneSet := flagGiven(fs, "cookie-zone")
	var zone string
	switch {
	case zoneSet && ipMode && *cookieZoneF != config.CookieZoneOff:
		return fail2(io, errCookieZoneInIPMode.Error())
	case zoneSet && *kubeconfig != "" && *cookieZoneF != config.CookieZoneOff:
		return fail2(io, errCookieZoneNeedsK3s.Error())
	case !ipMode:
		if zone, err = cookieZone(*cookieZoneF, zoneSet, "", *domain); err != nil {
			return fail2(io, err.Error())
		}
	}
	retainSet := flagGiven(fs, "retain-days")
	if retainSet {
		if err := config.ValidateRetainDays(*retain); err != nil {
			return fail2(io, "--retain-days "+err.Error())
		}
	}
	maxSizeSet := flagGiven(fs, "max-size")
	if maxSizeSet {
		if err := config.ValidateMaxSize(*maxSize); err != nil {
			return fail2(io, "--max-size "+err.Error())
		}
	}
	defaultPolicy := config.DefaultPolicy(*email)
	if retainSet {
		defaultPolicy.Audit.RetainDays = *retain
	}
	visibleSet := flagGiven(fs, "visible-days")
	if visibleSet {
		if err := config.ValidateVisibleDays(*visible, defaultPolicy.Audit.RetainDays); err != nil {
			return fail2(io, "--visible-days "+err.Error())
		}
		defaultPolicy.Audit.VisibleDays = *visible
	}
	if maxSizeSet {
		defaultPolicy.Apps.MaxSize = *maxSize
	}
	policy, err := yaml.Marshal(defaultPolicy)
	if err != nil {
		return fail(io, fmt.Errorf("could not build the default policy: %v", err))
	}
	opts := cluster.GatewayOpts{Domain: *domain, Image: *image, IngressClass: *ingressClass, Policy: policy, SentryDSN: os.Getenv("HATCHYARD_SENTRY_DSN")}
	if dns != nil {
		opts.Wildcard = *domain
	}
	mode := config.ModeDomain
	if ipMode {
		opts.IP, opts.Listen = *ipFlag, *listen
		mode = config.ModeIP
	}
	if _, err := cluster.GatewayManifests(opts); err != nil {
		return fail2(io, err.Error())
	}
	cfgDir := *dir
	if abs, err := filepath.Abs(cfgDir); err == nil {
		cfgDir = abs
	}

	// This server never accepts SSH passwords, on every run of up, a
	// rerun on a server installed before included (ssh_nopassword.go).
	if note := noSSHPasswordsNote(ensureNoSSHPasswords()); note != "" {
		fmt.Fprintln(io.Stderr, sentenceEnd(note))
	}

	// 2. Already installed?
	in, err := config.LoadInstall(cfgDir)
	if err == nil {
		if retainSet {
			return fail2(io, fmt.Sprintf("Hatchyard is already installed here, so up changes nothing. To change how long tool call records are kept, run: hatchyard upgrade --retain-days %d", *retain))
		}
		if maxSizeSet {
			return fail2(io, fmt.Sprintf("Hatchyard is already installed here, so up changes nothing. To change the biggest size an app may have, run: hatchyard upgrade --max-size %s", *maxSize))
		}
		if visibleSet {
			return fail2(io, fmt.Sprintf("Hatchyard is already installed here, so up changes nothing. To change how many days of tool call records are shown, run: hatchyard upgrade --visible-days %d", *visible))
		}
		if zoneSet {
			return fail2(io, fmt.Sprintf("Hatchyard is already installed here, so up changes nothing. To set the cookie zone, run: hatchyard upgrade --cookie-zone %s", *cookieZoneF))
		}
		if *dataDisk != "" && in.DataDisk == nil {
			return fail2(io, "Hatchyard is already installed here, so up changes nothing. To move the apps' data to the data disk, run: "+moveDataCommand(cfgDir, *dataDisk))
		}
		if in.IPMode() {
			fmt.Fprintf(io.Stdout, "Hatchyard is already installed on %s (IP mode). To bring in a newer version's settings, run: hatchyard upgrade\n", in.IP)
			return 0
		}
		if certs != nil {
			return fail2(io, fmt.Sprintf("Hatchyard is already installed for %s, so up changes nothing. To turn on wildcard certificates, run: hatchyard upgrade --dns-provider %s --dns-token-file %s", in.Domain, certs.DNSProvider, certs.TokenFile))
		}
		fmt.Fprintf(io.Stdout, "Hatchyard is already installed for %s. Building blocks are installed when a setup that needs them is deployed; to add one yourself, run: hatchyard add gitea. To bring in a newer version's settings, run: hatchyard upgrade\n", in.Domain)
		return 0
	}
	if !errors.Is(err, config.ErrNotInstalled) {
		return fail(io, err)
	}
	onK3s := *kubeconfig == ""
	if onK3s && upDeps.goos() != "linux" {
		return fail2(io, "Installing Kubernetes needs Linux. On this machine, pass --kubeconfig for an existing cluster.")
	}
	if err := checkDataDiskFlag(*dataDisk, onK3s); err != nil {
		return fail2(io, err.Error())
	}
	// Before k3s goes on: is this machine big enough, and are its web
	// ports free? With --kubeconfig the cluster is someone else's to size.
	if onK3s {
		p := checkHost(upDeps.host, *allowUntestedOS, ipMode)
		for _, w := range p.warnings {
			fmt.Fprintln(io.Stderr, "Warning: "+w)
		}
		if len(p.problems) > 0 {
			for _, m := range p.problems {
				fmt.Fprintln(io.Stderr, "hatchyard: "+m)
			}
			fmt.Fprintln(io.Stderr, "hatchyard: Nothing was installed.")
			return 1
		}
	}
	ctx, stop := installContext()
	defer stop()
	log := stepLogger(io.Stderr)
	rerun := rerunCommand(fs)

	// A data disk that holds a server's setup record brings that server
	// back, rather than starting a new one over its data. Its record and
	// the recovery key are checked on a read-only look at the disk,
	// before anything on this machine changes.
	restore := fromDisk{spec: *dataDisk, domain: *domain, ip: *ipFlag, key: givenKey, dir: cfgDir, allowUntestedOS: *allowUntestedOS}
	if *dataDisk != "" {
		found, key, err := checkDiskFirst(ctx, io, restore, log)
		if err != nil {
			return fail(io, err)
		}
		if found {
			restore.key, restore.checked = &key, true
		}
	}
	if err := prepareConfigDir(cfgDir); err != nil {
		return fail(io, err)
	}

	// 3a. The data disk, before k3s, so the first volume is made on it.
	var disk *config.DataDisk
	if *dataDisk != "" {
		log("Setting up the data disk; every app's data will live on it…")
		if disk, err = diskDeps.ensure(ctx, *dataDisk, "", log); err != nil {
			return fail(io, fmt.Errorf("%s Nothing else was installed; run again: %s", sentence(err), rerun))
		}
		// A disk that holds a server's setup record brings that server
		// back (checked above, before anything changed).
		h, found, err := recordOnDisk()
		if err != nil {
			return fail(io, fmt.Errorf("%s Nothing else was installed.", sentence(err)))
		}
		if found {
			return restoreOnto(ctx, io, restore, h, disk, log)
		}
	}

	// 3. The cluster: the one named by --kubeconfig, or k3s on this machine.
	path := *kubeconfig
	if onK3s {
		log("Checking for Kubernetes (k3s) on this machine; installing it if needed…")
		p, err := upDeps.ensureK3s(ctx, log)
		if err != nil {
			return fail(io, withNextStep(err, rerun))
		}
		path = p
		// Its API and kubelet ports, closed to other machines (firewall.go).
		if err := closeControlPorts(ctx, io, cfgDir, nil, log); err != nil {
			return fail(io, withNextStep(err, rerun))
		}
	}
	kube, used, err := upDeps.connect(path)
	if err != nil {
		return fail(io, withNextStep(err, rerun))
	}

	// 4. Is there a gateway this machine cannot manage? Check before
	// changing anything in the cluster.
	existed, err := upDeps.gatewayExists(ctx, kube)
	if err != nil {
		return fail(io, fmt.Errorf("%s Check that this kubeconfig can read Deployments in namespace %s, then run again: %s", sentence(err), gatewayNamespace, rerun))
	}
	keyPath := filepath.Join(cfgDir, operatorKeyFile)
	haveKey := fileExists(keyPath)
	// Never reconfigure a gateway this machine cannot manage: a mistaken run
	// from a second machine must not take a working install offline.
	if existed && !haveKey {
		return fail(io, errNoRecord)
	}
	if haveKey {
		if err := checkSavedKey(ctx, kube, keyPath, false, rerun); err != nil {
			return fail(io, err)
		}
	}

	// 5. HTTPS certificates through Let's Encrypt, on k3s's own Traefik.
	// IP mode has no names, so no certificates and no redirect to https,
	// and ports 80 and 443 are left to the self-hoster's own web server:
	// Traefik stays inside the cluster. Its ports on 127.0.0.1 are only
	// private while the server drops outside traffic for 127.0.0.0/8.
	if ipMode && *listen == config.ListenLocal {
		log("Checking that other machines cannot reach this server's 127.0.0.1 ports…")
		if err := upDeps.checkLoopback(ctx); err != nil {
			return fail(io, fmt.Errorf("%s The gateway is not installed yet; fix this, then run again: %s", sentence(err), rerun))
		}
	}
	switch {
	case onK3s && ipMode:
		log("Keeping k3s's Traefik off ports 80 and 443, so your own web server can use them…")
		if err := upDeps.applyTraefikIPMode(ctx, kube, log); err != nil {
			return fail(io, fmt.Errorf("%s The gateway is not installed yet; fix this, then run again: %s", sentence(err), rerun))
		}
	case onK3s:
		if err := upDeps.applyTraefikACME(ctx, kube, *email, dns, log); err != nil {
			return fail(io, fmt.Errorf("%s The gateway is not installed yet; fix this, then run again: %s", sentence(err), rerun))
		}
	}

	// 6. The gateway.
	log("Gateway image: " + opts.Image)
	log("Installing the Hatchyard gateway…")
	key, created, gwErr := upDeps.ensureGateway(ctx, kube, opts)
	url := gatewayURL(*domain)
	if ipMode {
		url = ports.DoorURL(config.BindIP(mode, *ipFlag, *listen), ports.GatewayPort)
	}
	keyPrinted := false
	switch {
	case created && existed:
		// The gateway's database already has an operator key, so the new
		// one would not be accepted. Do not show it.
		return fail(io, errNoRecord)
	case created:
		if err := writeSecretFile(keyPath, key+"\n"); err != nil {
			// The new key is the only one the gateway accepts. Show it
			// rather than lose it, but leave the existing file alone.
			printKey(io, url, key, "")
			if errors.Is(err, os.ErrExist) {
				also := ""
				if gwErr != nil {
					also = " Installing the gateway also failed: " + sentence(gwErr)
				}
				return fail(io, fmt.Errorf("%s already exists, so Hatchyard did not replace it, and the new operator key above was not saved.%s Move the old file somewhere else, save the key above in %s (readable only by %s), then run again: %s", keyPath, also, keyPath, owner(), rerun))
			}
			return fail(io, fmt.Errorf("%s The operator key above was not saved; save it in %s (readable only by %s), then run again: %s", sentence(err), keyPath, owner(), rerun))
		}
		printKey(io, url, key, keyPath)
		keyPrinted = true
		if gwErr != nil {
			return fail(io, fmt.Errorf("%s Keep the operator key above. Fix this, then run the same command again to finish (it will not make a new key): %s", sentence(gwErr), rerun))
		}
	case gwErr != nil:
		return fail(io, fmt.Errorf("%s Fix this, then run again: %s", sentence(gwErr), rerun))
	case !fileExists(keyPath):
		// The gateway's key was made earlier and this machine does not have it.
		return fail(io, errNoRecord)
	default:
		// Resuming an earlier run: the saved key must be this gateway's.
		if err := checkSavedKey(ctx, kube, keyPath, true, rerun); err != nil {
			return fail(io, err)
		}
	}

	// 7. Save the settings before the long wait, so a rerun sees them.
	if err := writeFile0600(filepath.Join(cfgDir, policyFile), policy); err != nil {
		return fail(io, err)
	}
	saved := &config.Install{
		Domain:       *domain,
		Email:        *email,
		Kubeconfig:   used,
		IngressClass: *ingressClass,
		Gateway:      config.GatewayConf{URL: url, Namespace: gatewayNamespace},
		Bundles:      map[string]config.Installed{},
		Certificates: certs,
		CookieZone:   zone,
		DataDisk:     disk,
	}
	if ipMode {
		saved.Mode, saved.IP, saved.Listen = mode, *ipFlag, *listen
	}
	if err := config.SaveInstall(cfgDir, saved); err != nil {
		return fail(io, err)
	}
	// 7b. The agent's own key: the only key that can read the credential
	// values the console pushes for apps.
	agentKeyPath := filepath.Join(cfgDir, agentKeyFile)
	makeAgentKey := func(rotate bool) error {
		agentKey, err := upDeps.ensureAgentKey(ctx, kube, fileExists(agentKeyPath), rotate)
		if agentKey != "" {
			if werr := writeFile0600(agentKeyPath, []byte(agentKey+"\n")); werr != nil {
				return fmt.Errorf("%s The agent key was not saved; run again to make a new one: %s", sentence(werr), rerun)
			}
		}
		if err != nil {
			return fmt.Errorf("%s Then run again: %s", sentence(err), rerun)
		}
		if agentKey != "" {
			log("Made the installer agent's key and saved it in " + agentKeyPath + ".")
		}
		return nil
	}
	if err := makeAgentKey(*rotateAgent); err != nil {
		return fail(io, err)
	}
	// 7c. With a data disk: the recovery key that seals the setup record
	// (given by the console, or made and shown once), and the record.
	if disk != nil {
		if givenKey != nil {
			if err := saveRecoveryKey(cfgDir, *givenKey); err != nil {
				return fail(io, fmt.Errorf("%s Then run again: %s", sentence(err), rerun))
			}
		} else if _, err := ensureRecoveryKey(io, cfgDir); err != nil {
			return fail(io, fmt.Errorf("%s Then run again: %s", sentence(err), rerun))
		}
		refreshSetupRecord(ctx, cfgDir, log)
	}
	if !keyPrinted {
		fmt.Fprintf(io.Stdout, "Gateway: %s\nYour operator key was shown when it was made. It is saved at %s.\n", url, keyPath)
	}
	printNextSteps(io, cfgDir, keyPath, url)
	if ipMode {
		printIPModeAccess(io, saved)
	}
	fmt.Fprintln(io.Stdout, "\n"+agentLine)

	// 8. Wait for the gateway to answer: over HTTPS, or on its port in IP
	// mode (through the port forwarder, on the address it listens on).
	if ipMode {
		log(fmt.Sprintf("Waiting for the gateway to answer at %s (up to %d minutes)…", url, int(gatewayHealthTimeout.Minutes())))
	} else {
		log(fmt.Sprintf("Waiting for the gateway to answer at %s (up to %d minutes; the certificate can take a while)…", url, int(gatewayHealthTimeout.Minutes())))
	}
	if err := upDeps.waitHealthy(ctx, url, gatewayHealthTimeout); err != nil {
		if ipMode {
			return fail(io, fmt.Errorf("%s Hatchyard is installed, but the gateway does not answer on port %d yet. Check that nothing else on this server uses ports %d and %d, and that the port forwarder runs (kubectl -n %s get pods), wait a few minutes, then check with: hatchyard status", sentence(err), ports.GatewayPort, ports.GatewayPort, ports.SetupPort, ports.Namespace))
		}
		return fail(io, fmt.Errorf("%s Hatchyard is installed, but the gateway cannot be reached yet. Point yard.%s at this machine's public IP address, wait a few minutes, then check with: hatchyard status", sentence(err), *domain))
	}
	// 8b. The cookie filter, now that a request through Traefik to the
	// gateway can show that routing still works with it on.
	if onK3s && zone != "" {
		if err := turnCookieGuard(ctx, upDeps.applyCookieGuard, upDeps.waitHealthy, kube, *email, dns, zone, *domain, "", url, log); err != nil {
			return fail(io, fmt.Errorf("%s Hatchyard is installed and the gateway answers. Fix this, then turn the filter on with: hatchyard upgrade", sentence(err)))
		}
		// The filter is on: the gateway reports its zone from now on.
		if err := gatewayCookieZone(ctx, upDeps.ensureGateway, upDeps.waitHealthy, kube, &opts, zone, url, log); err != nil {
			return fail(io, fmt.Errorf("%s The cookie filter is on, but the gateway does not report it yet. Run: hatchyard upgrade", sentence(err)))
		}
	}
	// 8c. The private network: set up on a fresh server, where Traefik
	// restarting harms nothing; on a server that already ran a gateway it
	// is only kept up to date where it is on (privatenet.go).
	if onK3s && !ipMode {
		if err := privateNetwork(ctx, upDeps.ensurePrivateNetwork, kube, *domain, *email, opts.Image, opts.Wildcard, dns, !existed, log); err != nil {
			return fail(io, fmt.Errorf("%s Hatchyard is installed and the gateway answers. Fix this, then run: sudo hatchyard upgrade --private-network", sentence(err)))
		}
	}
	// 9. The gateway must know the agent key saved here; when it says it
	// does not (revoked, or its hash lost), make a new one.
	if raw, err := os.ReadFile(agentKeyPath); err == nil {
		opKey, kerr := operatorKey(cfgDir)
		if kerr == nil {
			active, err := upDeps.agentKeyActive(ctx, url, opKey, gateway.HashKey(strings.TrimSpace(string(raw))))
			switch {
			case err != nil:
				log("Could not ask the gateway about the agent key (" + sentence(err) + "); run hatchyard up --rotate-agent-key if the agent cannot read app credentials.")
			case !active:
				log("The gateway does not know the agent key saved here; making a new one…")
				if err := makeAgentKey(true); err != nil {
					return fail(io, err)
				}
				if err := upDeps.waitHealthy(ctx, url, gatewayHealthTimeout); err != nil {
					return fail(io, fmt.Errorf("%s The gateway is restarting with the new agent key; check with: hatchyard status", sentence(err)))
				}
			}
		}
	}
	saveInstallID(ctx, io, cfgDir, url)
	if disk != nil {
		refreshSetupRecord(ctx, cfgDir, log)
	}
	if ipMode {
		fmt.Fprintf(io.Stdout, "\nThe gateway is up at %s. %s\n", url, ipModeNotYet)
		if saved.ListenPublicly() {
			fmt.Fprintln(io.Stdout, "\n"+publicWarning(saved.IP))
		}
		return 0
	}
	fmt.Fprintf(io.Stdout, "\nThe gateway is up at %s. No building blocks are installed: a setup that needs them installs them when it is deployed. To add one yourself, run: hatchyard add gitea\n", url)
	return 0
}

// ipModeNotYet says what IP mode does not do yet (step 1 of
// docs/specs/notes/ip-mode.md: the gateway and the setup proxy only).
const ipModeNotYet = "Building blocks (Gitea, Jenkins, ArgoCD...), apps and templates are not yet in IP mode; that is coming next. For now they need a domain."

// errIPModeNotYet refuses what IP mode cannot do yet, rather than half do it.
func errIPModeNotYet(what string) error {
	return fmt.Errorf("%s is not yet in IP mode; it is coming next. This server runs in IP mode (no domain), and for now building blocks, apps and templates need a domain.", what)
}

// publicWarning is printed by up and by every status while IP mode listens
// on the server's IP address.
func publicWarning(ip string) string {
	return "WARNING: Hatchyard listens on " + ip + " without TLS. Anything sent to it, including your operator and client keys, MCP tokens and app setup pages, can be read by anyone on the network between you and the server. Put a reverse proxy with TLS in front (docs/install.md, IP address only), and go back to 127.0.0.1 with: hatchyard upgrade --listen local"
}

// printIPModeAccess says how to reach IP mode's ports.
func printIPModeAccess(io IO, in *config.Install) {
	bind := in.BindIP()
	fmt.Fprintf(io.Stdout, "\nIP mode: the gateway answers on port %d and app setup pages on port %d, plain http, at %s.\n", ports.GatewayPort, ports.SetupPort, bind)
	if !in.ListenPublicly() {
		fmt.Fprintln(io.Stdout, "They answer only on this server. From your computer, reach them through SSH:")
		fmt.Fprintf(io.Stdout, "  ssh -L %d:127.0.0.1:%d -L %d:127.0.0.1:%d <you>@%s\n", ports.GatewayPort, ports.GatewayPort, ports.SetupPort, ports.SetupPort, in.IP)
		fmt.Fprintln(io.Stdout, "or put a reverse proxy with TLS (nginx, Caddy) on this server in front of them; docs/install.md shows both.")
		return
	}
	fmt.Fprintln(io.Stdout, "\n"+publicWarning(in.IP))
}

// agentLine is how up tells the person about the installer agent. Up does
// not install it on its own (ruling C3).
const agentLine = "To let the console install tools on this box, run: sudo hatchyard agent install"

// saveInstallID asks the gateway for its install id and saves it in the
// install config, for the agent. It never stops up: the agent fetches the
// id itself when it is missing.
func saveInstallID(ctx context.Context, io IO, dir, url string) {
	err := func() error {
		key, err := operatorKey(dir)
		if err != nil {
			return err
		}
		id, err := upDeps.installID(ctx, url, key)
		if err != nil {
			return err
		}
		in, err := config.LoadInstall(dir)
		if err != nil {
			return err
		}
		in.Gateway.InstallID = id
		return config.SaveInstall(dir, in)
	}()
	if err != nil {
		fmt.Fprintf(io.Stderr, "Could not save the gateway's install id yet (%s); hatchyard agent fetches it when it starts.\n", strings.TrimSuffix(sentence(err), "."))
	}
}

// checkSavedKey makes sure the operator key saved at keyPath belongs to
// this cluster's gateway, by comparing its hash with the bootstrap
// Secret's. With no bootstrap Secret yet there is nothing to compare,
// which is only acceptable before the gateway is made (requireHash false).
// The saved key is never shown.
func checkSavedKey(ctx context.Context, kube *cluster.Kube, keyPath string, requireHash bool, rerun string) error {
	want, err := upDeps.bootstrapHash(ctx, kube)
	if err != nil {
		return fmt.Errorf("%s Check that this kubeconfig can read Secrets in namespace %s, then run again: %s", sentence(err), gatewayNamespace, rerun)
	}
	if want == "" && !requireHash {
		return nil
	}
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("could not read %s. Run hatchyard as root (sudo), then run again: %s", keyPath, rerun)
	}
	if want == "" || sha256Hex(strings.TrimSpace(string(raw))) != want {
		return fmt.Errorf("%s holds an operator key for a different Hatchyard install, so it was left alone. %s", keyPath, errNoRecordAdvice)
	}
	return nil
}

// rerunCommand is the up command as the person typed it: --domain (or
// --ip) and --email first, then any other flag they set.
func rerunCommand(fs *flag.FlagSet) string {
	parts := []string{"hatchyard up"}
	first := []string{"domain", "ip", "email"}
	for _, name := range first {
		if v := fs.Lookup(name).Value.String(); v != "" {
			parts = append(parts, "--"+name+" "+shellWord(v))
		}
	}
	fs.Visit(func(f *flag.Flag) {
		if !slices.Contains(first, f.Name) {
			parts = append(parts, "--"+f.Name+" "+shellWord(f.Value.String()))
		}
	})
	return strings.Join(parts, " ")
}

// flagGiven reports whether the flag name was on the command line.
func flagGiven(fs *flag.FlagSet, name string) bool {
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == name })
	return given
}

// shellWord quotes s for a POSIX shell when it needs quoting.
func shellWord(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"$`\\|&;<>()*?[]{}~#!") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// printKey shows the operator key on stdout. It is the only place the key
// is ever written for a person to read. keyPath is empty when the key could
// not be saved.
func printKey(io IO, url, key, keyPath string) {
	fmt.Fprintf(io.Stdout, "Gateway: %s\nOperator key: %s\n\n", url, key)
	if keyPath != "" {
		fmt.Fprintf(io.Stdout, "This key is shown once. It is also saved, readable only by %s, at %s.\n", owner(), keyPath)
	} else {
		fmt.Fprintln(io.Stdout, "This key is shown once. Copy it somewhere safe now.")
	}
}

// printNextSteps tells the person how later commands find the gateway and
// the key.
func printNextSteps(io IO, dir, keyPath, url string) {
	fmt.Fprintf(io.Stdout, "\nLater hatchyard commands read the operator key from %s.\n", keyPath)
	fmt.Fprintln(io.Stdout, "Before running them, run this in your shell:")
	if dir != systemConfigDir {
		// add, remove, status and upgrade look in the folder; keys and
		// logs read the key file.
		fmt.Fprintf(io.Stdout, "  export HATCHYARD_CONFIG_DIR=%s\n", shellWord(dir))
		fmt.Fprintf(io.Stdout, "  export HATCHYARD_OPERATOR_KEY_FILE=%s\n", keyPath)
	}
	fmt.Fprintf(io.Stdout, "  export HATCHYARD_GATEWAY=%s\n", url)
}

// owner names who can read the files up writes.
func owner() string {
	if upDeps.euid() == 0 {
		return "root"
	}
	return "you"
}
