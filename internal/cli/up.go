package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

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
	applyTraefikACME func(ctx context.Context, k *cluster.Kube, email string, log func(string)) error
	gatewayExists    func(ctx context.Context, k *cluster.Kube) (bool, error)
	ensureGateway    func(ctx context.Context, k *cluster.Kube, o cluster.GatewayOpts) (string, bool, error)
	waitHealthy      func(ctx context.Context, url string, timeout time.Duration) error
	euid             func() int
	bootstrapHash    func(ctx context.Context, k *cluster.Kube) (string, error)
	goos             func() string
	// installID asks the gateway at url for its install id (GET /api/install).
	installID func(ctx context.Context, url, key string) (string, error)
	// ensureAgentKey makes the agent's key when the box has none.
	ensureAgentKey func(ctx context.Context, k *cluster.Kube, haveKey, rotate bool) (string, error)
	// agentKeyActive asks the gateway whether the key with this hash is
	// its live agent key.
	agentKeyActive func(ctx context.Context, url, opKey, hash string) (bool, error)
}{
	agentKeyActive: func(ctx context.Context, url, opKey, hash string) (bool, error) {
		return client.New(url, opKey).AgentKeyActive(ctx, hash)
	},
	ensureAgentKey:   cluster.EnsureAgentKey,
	connect:          cluster.Connect,
	ensureK3s:        cluster.EnsureK3s,
	applyTraefikACME: cluster.ApplyTraefikACME,
	gatewayExists:    func(ctx context.Context, k *cluster.Kube) (bool, error) { return k.GatewayExists(ctx) },
	ensureGateway:    cluster.EnsureGateway,
	waitHealthy:      cluster.WaitHealthy,
	euid:             os.Geteuid,
	bootstrapHash:    func(ctx context.Context, k *cluster.Kube) (string, error) { return k.BootstrapHash(ctx) },
	goos:             func() string { return runtime.GOOS },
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
	fs := newFlagSet("up", io)
	domain := fs.String("domain", "", "your domain, or the server's IP address if you have none; the gateway will answer at yard.<domain> (required)")
	email := fs.String("email", "", "your email, for Let's Encrypt certificates and scan alerts (required)")
	kubeconfig := fs.String("kubeconfig", "", "use the existing cluster in this kubeconfig file instead of installing k3s")
	ingressClass := fs.String("ingress-class", bundles.DefaultIngressClass, "the cluster's ingress class")
	image := fs.String("gateway-image", "", "the gateway image (default "+gatewayImageRepo+":<this version>)")
	dir := fs.String("config-dir", config.Dir(), "where Hatchyard keeps its settings and the operator key")
	rotateAgent := fs.Bool("rotate-agent-key", false, "make a new key for the installer agent; the old one stops working")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("up does not take %q; use flags, for example: hatchyard up --domain example.com --email you@example.com", fs.Arg(0)))
	}

	// 1. Check everything that needs no cluster first.
	if *domain == "" || *email == "" {
		return fail2(io, "up needs --domain and --email, for example: hatchyard up --domain example.com --email you@example.com")
	}
	// A server with no domain: its IP address works through sslip.io, which
	// gives it names and real certificates.
	if d, ok := config.IPDomain(*domain); ok {
		fmt.Fprintf(io.Stdout, "%s is an IP address, so Hatchyard uses %s: names under it point at this server, and certificates are issued for them as for any domain.\n", *domain, d)
		*domain = d
	}
	if err := config.ValidateDomain(*domain); err != nil {
		return fail2(io, "--domain: "+err.Error())
	}
	if err := config.ValidateEmail(*email); err != nil {
		return fail2(io, "--email: "+err.Error())
	}
	if !bundles.ValidIngressClass(*ingressClass) {
		return fail2(io, fmt.Sprintf("--ingress-class %q is not a valid name; use lowercase letters, digits and hyphens, like traefik", *ingressClass))
	}
	img, err := defaultGatewayImage(*image)
	if err != nil {
		return fail2(io, err.Error())
	}
	*image = img
	policy, err := yaml.Marshal(config.DefaultPolicy(*email))
	if err != nil {
		return fail(io, fmt.Errorf("could not build the default policy: %v", err))
	}
	opts := cluster.GatewayOpts{Domain: *domain, Image: *image, IngressClass: *ingressClass, Policy: policy, SentryDSN: os.Getenv("HATCHYARD_SENTRY_DSN")}
	if _, err := cluster.GatewayManifests(opts); err != nil {
		return fail2(io, err.Error())
	}
	cfgDir := *dir
	if abs, err := filepath.Abs(cfgDir); err == nil {
		cfgDir = abs
	}

	// 2. Already installed?
	in, err := config.LoadInstall(cfgDir)
	if err == nil {
		fmt.Fprintf(io.Stdout, "Hatchyard is already installed for %s. To add tools, run: hatchyard add gitea. To bring in a newer version's settings, run: hatchyard upgrade\n", in.Domain)
		return 0
	}
	if !errors.Is(err, config.ErrNotInstalled) {
		return fail(io, err)
	}
	onK3s := *kubeconfig == ""
	if onK3s && upDeps.goos() != "linux" {
		return fail2(io, "Installing Kubernetes needs Linux. On this machine, pass --kubeconfig for an existing cluster.")
	}
	if err := prepareConfigDir(cfgDir); err != nil {
		return fail(io, err)
	}

	ctx, stop := installContext()
	defer stop()
	log := stepLogger(io.Stderr)
	rerun := rerunCommand(fs)

	// 3. The cluster: the one named by --kubeconfig, or k3s on this machine.
	path := *kubeconfig
	if onK3s {
		log("Checking for Kubernetes (k3s) on this machine; installing it if needed…")
		p, err := upDeps.ensureK3s(ctx, log)
		if err != nil {
			return fail(io, withNextStep(err, rerun))
		}
		path = p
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
	if onK3s {
		if err := upDeps.applyTraefikACME(ctx, kube, *email, log); err != nil {
			return fail(io, fmt.Errorf("%s The gateway is not installed yet; fix this, then run again: %s", sentence(err), rerun))
		}
	}

	// 6. The gateway.
	log("Gateway image: " + opts.Image)
	log("Installing the Hatchyard gateway…")
	key, created, gwErr := upDeps.ensureGateway(ctx, kube, opts)
	url := gatewayURL(*domain)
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
	if err := config.SaveInstall(cfgDir, &config.Install{
		Domain:       *domain,
		Email:        *email,
		Kubeconfig:   used,
		IngressClass: *ingressClass,
		Gateway:      config.GatewayConf{URL: url, Namespace: gatewayNamespace},
		Bundles:      map[string]config.Installed{},
	}); err != nil {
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
	if !keyPrinted {
		fmt.Fprintf(io.Stdout, "Gateway: %s\nYour operator key was shown when it was made. It is saved at %s.\n", url, keyPath)
	}
	printNextSteps(io, cfgDir, keyPath, url)
	fmt.Fprintln(io.Stdout, "\n"+agentLine)

	// 8. Wait for the gateway to answer over HTTPS.
	log(fmt.Sprintf("Waiting for the gateway to answer at %s (up to %d minutes; the certificate can take a while)…", url, int(gatewayHealthTimeout.Minutes())))
	if err := upDeps.waitHealthy(ctx, url, gatewayHealthTimeout); err != nil {
		return fail(io, fmt.Errorf("%s Hatchyard is installed, but the gateway cannot be reached yet. Point yard.%s at this machine's public IP address, wait a few minutes, then check with: hatchyard status", sentence(err), *domain))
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
	fmt.Fprintf(io.Stdout, "\nThe gateway is up at %s. To add your first tool, run: hatchyard add gitea\n", url)
	return 0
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

// rerunCommand is the up command as the person typed it: --domain and
// --email first, then any other flag they set.
func rerunCommand(fs *flag.FlagSet) string {
	parts := []string{"hatchyard up"}
	for _, name := range []string{"domain", "email"} {
		parts = append(parts, "--"+name+" "+shellWord(fs.Lookup(name).Value.String()))
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name != "domain" && f.Name != "email" {
			parts = append(parts, "--"+f.Name+" "+shellWord(f.Value.String()))
		}
	})
	return strings.Join(parts, " ")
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
