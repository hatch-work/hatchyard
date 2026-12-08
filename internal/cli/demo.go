package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

func init() {
	Register(Command{Name: "demo", Summary: "Get the stack ready for the demo site of docs/demo.md: its namespace, ArgoCD project and address", Run: runDemo})
}

// argoBundle is ArgoCD; after every add and upgrade its default project is
// closed (cluster.FenceArgoDefault).
const argoBundle = "argocd"

// fenceArgo moves ArgoCD's applications out of the default project, then
// closes it, saying what it moved.
func (e *installEnv) fenceArgo(ctx context.Context) error {
	if e.out == nil {
		e.out = io.Discard
	}
	kube, _, err := installDeps.connect(e.cfg.Kubeconfig)
	if err != nil {
		return err
	}
	return installDeps.fenceArgo(ctx, kube, e.cfg.Domain, stepLogger(e.out))
}

// runDemo makes what the demo site needs besides its repository and
// application (cluster.SetUpDemo). It is opt-in: a stack that never runs
// the demo has no project that takes yard/site.
func runDemo(args []string, io IO) int {
	fs := newFlagSet("demo", io)
	var f installFlags
	f.bind(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 0 {
		return fail2(io, "demo takes no names: hatchyard demo")
	}
	return exitCode(io, setUpDemo(installContext, io, f.dir))
}

func setUpDemo(start ctxFunc, io IO, dir string) error {
	env, err := openInstall(dir)
	if err != nil {
		return err
	}
	if env.cfg.IPMode() {
		return errIPModeNotYet("The demo site")
	}
	if _, ok := env.cfg.Bundles[argoBundle]; !ok {
		return errors.New("the demo deploys with ArgoCD, which is not installed. Install it first: hatchyard add argocd")
	}
	if env.cfg.Domain == "" {
		return errors.New("this stack has no domain, so the demo site has no address. Set one with hatchyard up --domain")
	}
	kube, _, err := installDeps.connect(env.cfg.Kubeconfig)
	if err != nil {
		return fmt.Errorf("%s Check the kubeconfig at %s, then run again: hatchyard demo", sentence(err), env.cfg.Kubeconfig)
	}
	ctx, stop := start()
	defer stop()
	if err := installDeps.setUpDemo(ctx, kube, env.cfg.Domain); err != nil {
		return fmt.Errorf("%s It is safe to run hatchyard demo again.", sentence(err))
	}
	fmt.Fprintf(io.Stdout, "Ready for the demo: ArgoCD project %s takes the repository yard/site into the namespace %s, and https://%s will show the site once it is deployed.\n",
		cluster.DemoProject, cluster.DemoNamespace, cluster.DemoHost(env.cfg.Domain))
	return nil
}
