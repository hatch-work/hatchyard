package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

func init() {
	Register(Command{Name: "upgrade", Summary: "Upgrade a tool (upgrade gitea), or the gateway (upgrade)", Run: runUpgrade})
}

func runUpgrade(args []string, io IO) int {
	fs := newFlagSet("upgrade", io)
	var f installFlags
	f.bind(fs)
	image := fs.String("gateway-image", "", "the gateway image (default "+gatewayImageRepo+":<this version>)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	switch len(pos) {
	case 0:
		return upgradeGateway(io, f, *image)
	case 1:
		if *image != "" {
			return fail2(io, "--gateway-image is for upgrading the gateway: run hatchyard upgrade --gateway-image <image> without a tool name")
		}
		return upgradeBundle(io, f, pos[0])
	}
	return fail2(io, "upgrade takes at most one tool name, for example: hatchyard upgrade gitea")
}

// upgradeBundle re-applies one bundle when the catalog has a newer revision.
func upgradeBundle(io IO, f installFlags, name string) int {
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
	if m.Revision <= rec.Revision {
		fmt.Fprintf(io.Stdout, "%s is already up to date\n", name)
		return 0
	}
	ops, err := env.installer(io, true)
	if err != nil {
		return fail(io, fmt.Errorf("%s Check the kubeconfig at %s, then run again: hatchyard upgrade %s", sentence(err), env.cfg.Kubeconfig, name))
	}
	ctx, stop := installContext()
	defer stop()
	if err := env.addAndRecord(ctx, ops, m, env.target(rec.Set)); err != nil {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stdout, "%s upgraded to %s (revision %d)\n", name, m.Version, m.Revision)
	return 0
}

// upgradeGateway re-applies the gateway with this binary's image, waits for
// it, then names the tools that have a newer revision.
func upgradeGateway(io IO, f installFlags, image string) int {
	env, err := openInstall(f.dir)
	if err != nil {
		return fail(io, err)
	}
	image, err = defaultGatewayImage(image)
	if err != nil {
		return fail2(io, err.Error())
	}
	policy, err := os.ReadFile(filepath.Join(env.dir, policyFile))
	if errors.Is(err, os.ErrNotExist) {
		policy, err = yaml.Marshal(config.DefaultPolicy(env.cfg.Email))
	}
	if err != nil {
		return fail(io, fmt.Errorf("could not read %s. Run this as the user who ran hatchyard up (or with sudo).", filepath.Join(env.dir, policyFile)))
	}
	opts := cluster.GatewayOpts{Domain: env.cfg.Domain, Image: image, IngressClass: env.ingressClass(), Policy: policy}
	if !bundles.ValidIngressClass(opts.IngressClass) {
		return fail(io, fmt.Errorf("the ingress class %q saved in %s is not a valid name. Fix ingressClass there (for example: traefik), then run again: hatchyard upgrade", opts.IngressClass, filepath.Join(env.dir, "hatchyard.yaml")))
	}
	if _, err := cluster.GatewayManifests(opts); err != nil {
		return fail2(io, err.Error())
	}
	kube, _, err := installDeps.connect(env.cfg.Kubeconfig)
	if err != nil {
		return fail(io, fmt.Errorf("%s Check the kubeconfig at %s, then run again: hatchyard upgrade", sentence(err), env.cfg.Kubeconfig))
	}

	unlock, err := env.lock()(bundles.InstallLock)
	if err != nil {
		return fail(io, err)
	}
	defer unlock()
	ctx, stop := installContext()
	defer stop()
	log := stepLogger(io.Stderr)
	if env.cfg.Kubeconfig == cluster.K3sKubeconfig {
		log("Refreshing HTTPS settings in Traefik…")
		if err := installDeps.applyTraefikACME(ctx, kube, env.cfg.Email, log); err != nil {
			return fail(io, fmt.Errorf("%s Fix this, then run again: hatchyard upgrade", sentence(err)))
		}
	}
	log("Updating the Hatchyard gateway to " + image + "…")
	// The key is never shown here: the gateway already has an operator key.
	_, created, err := installDeps.ensureGateway(ctx, kube, opts)
	if created {
		return fail(io, errors.New("This was not expected: the gateway had lost the record of its operator key, so a new one was made. It is not shown here. If your saved operator key stops working, on a machine with a working key create another with: hatchyard keys create --name operator2 --grant operator"))
	}
	if err != nil {
		return fail(io, fmt.Errorf("%s Fix this, then run again: hatchyard upgrade", sentence(err)))
	}
	url := env.cfg.Gateway.URL
	log(fmt.Sprintf("Waiting for the gateway to answer at %s (up to %d minutes)…", url, int(gatewayHealthTimeout.Minutes())))
	if err := installDeps.waitHealthy(ctx, url, gatewayHealthTimeout); err != nil {
		return fail(io, fmt.Errorf("%s The gateway was updated but does not answer yet. Wait a few minutes, then check with: hatchyard status", sentence(err)))
	}
	fmt.Fprintf(io.Stdout, "The gateway at %s is running %s.\n", url, image)

	newer := 0
	for _, n := range env.installed() {
		m, _, err := env.catalog.Get(n)
		if err != nil || m.Revision <= env.cfg.Bundles[n].Revision {
			continue
		}
		newer++
		fmt.Fprintf(io.Stdout, "%s has a newer version (%s, revision %d); run: hatchyard upgrade %s\n", n, m.Version, m.Revision, n)
	}
	if newer == 0 {
		fmt.Fprintln(io.Stdout, "All installed tools are up to date.")
	}
	return 0
}
