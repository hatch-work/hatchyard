package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/engine"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

const (
	moveTo   = "new.example.com"
	moveAddr = "203.0.113.10"
)

// fakeMove replaces moveDeps and the rest of what move touches.
type fakeMove struct {
	dns       map[string][]string
	hosts     []cluster.IngressHost
	apps      []gateway.App
	listURLs  []string
	argoMoves [][2]string
	argoErr   error
	runner    *fakeRunner
	restarted []string
}

func moveFakes(t *testing.T) (*fakeInstall, *fakeMove) {
	t.Helper()
	f := installFakes(t)
	m := &fakeMove{dns: map[string][]string{}}
	for _, n := range []string{"yard.example.com", "yard." + moveTo, gateway.SetupHost(moveTo), "gitea." + moveTo, "argocd." + moveTo,
		"site." + moveTo, moveWildcardLabel + "." + moveTo} {
		m.dns[n] = []string{moveAddr}
	}
	saved := moveDeps
	t.Cleanup(func() { moveDeps = saved })
	moveDeps.lookupHost = func(ctx context.Context, host string) ([]string, error) {
		if a, ok := m.dns[host]; ok {
			return a, nil
		}
		return nil, errors.New("no such host")
	}
	moveDeps.nodeIPs = func(ctx context.Context, k *cluster.Kube) ([]string, error) { return []string{"10.0.0.5"}, nil }
	moveDeps.ingressHosts = func(ctx context.Context, k *cluster.Kube) ([]cluster.IngressHost, error) {
		return slices.Clone(m.hosts), nil
	}
	moveDeps.moveArgoRepos = func(ctx context.Context, k *cluster.Kube, from, to string) ([]string, error) {
		m.argoMoves = append(m.argoMoves, [2]string{from, to})
		return []string{"application shop"}, m.argoErr
	}
	moveDeps.gatewayImage = func(ctx context.Context, k *cluster.Kube) (string, error) {
		return "ghcr.io/hatch-work/hatchyard:v0.2.0", nil
	}
	moveDeps.listApps = func(ctx context.Context, url, key string) ([]gateway.App, error) {
		m.listURLs = append(m.listURLs, url)
		return m.apps, nil
	}
	m.runner = &fakeRunner{res: engine.Result{URLs: []string{"https://status." + moveTo}}}
	savedRunner := newRecipeRunner
	t.Cleanup(func() { newRecipeRunner = savedRunner })
	newRecipeRunner = func(cfg *config.Install, opKey, agentKey string, log func(string)) (recipeRunner, error) {
		if cfg.Domain != moveTo || cfg.Gateway.URL != "https://yard."+moveTo {
			t.Errorf("the engine was built for %s at %s", cfg.Domain, cfg.Gateway.URL)
		}
		m.runner.log = log
		return &moveRunner{f: m}, nil
	}
	savedWaker := newAppWaker
	t.Cleanup(func() { newAppWaker = savedWaker })
	newAppWaker = func(url, key string) appWaker { return moveWaker{m} }
	savedAgent := agentDeps
	t.Cleanup(func() { agentDeps = savedAgent })
	agentDeps.unitPath = filepath.Join(t.TempDir(), "hatchyard-agent.service")
	if err := os.WriteFile(agentDeps.unitPath, []byte("[Unit]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agentDeps.systemctl = func(args ...string) error {
		m.restarted = append(m.restarted, strings.Join(args, " "))
		return nil
	}
	return f, m
}

// moveRunner is the fake engine: it records the request and, like a real
// deploy, serves the app's names under the new domain.
type moveRunner struct{ f *fakeMove }

func (r *moveRunner) Run(ctx context.Context, req gateway.InstallRequest) (engine.Result, error) {
	res, err := r.f.runner.Run(ctx, req)
	if err == nil {
		for i, h := range r.f.hosts {
			if h.Namespace == "app-status" {
				r.f.hosts[i].Host = "status." + moveTo
			}
		}
	}
	return res, err
}

func (r *moveRunner) RunTemplate(ctx context.Context, req gateway.InstallRequest) (engine.Result, error) {
	return engine.Result{}, errors.New("not used")
}

type moveWaker struct{ f *fakeMove }

func (w moveWaker) App(ctx context.Context, id string) (gateway.App, error) {
	return gateway.App{ID: id, State: "running"}, nil
}
func (w moveWaker) WakeApp(ctx context.Context, id string) error { return nil }

// moveInstall writes an install on example.com with gitea and argocd, an
// app, a template install and the agent key.
func moveInstall(t *testing.T, f *fakeInstall, m *fakeMove) string {
	t.Helper()
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{
		"gitea":  {Version: "1.22.6", Revision: 3, Rendered: "old-gitea"},
		"argocd": {Version: "3.1.0", Revision: 6, Rendered: "old-argocd"},
	})
	if err := os.WriteFile(filepath.Join(dir, agentKeyFile), []byte(fakeAgentKeyVal+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.ops.rendered = map[string]string{"gitea": "new-gitea", "argocd": "new-argocd"}
	m.hosts = []cluster.IngressHost{
		{Namespace: "hatchyard", Name: "hatchyard", Host: "yard.example.com"},
		{Namespace: "gitea", Name: "gitea-gitea", Host: "gitea.example.com"},
		{Namespace: "app-status", Name: "status", Host: "status.example.com"},
		{Namespace: "app-blog", Name: "blog", Host: "blog.example.com"},
		{Namespace: "app-shop", Name: "shop", Host: "www.shop.example.org"},
		{Namespace: "other", Name: "x", Host: "x.example.com"},
	}
	m.apps = []gateway.App{
		{ID: testAppID, Name: "status", Recipe: "uptime-kuma", Namespace: "app-status", State: "running", Placed: true},
		{ID: "11111111111111111111111111111111", Name: "blog", Template: "web-app", Namespace: "app-blog", State: "running", Placed: true},
		{ID: "22222222222222222222222222222222", Name: "shop", Recipe: "x", Namespace: "app-shop", State: "running", Placed: true, ExtraHosts: []string{"www.shop.example.org"}},
	}
	return dir
}

func TestMoveStartRefuses(t *testing.T) {
	domain := &config.Install{Domain: "example.com"}
	moving := &config.Install{Domain: moveTo, MovingFrom: "example.com"}
	ip := &config.Install{Mode: config.ModeIP, IP: moveAddr}
	viaConsole := &config.Install{Domain: "example.com", Certificates: &config.Certificates{DNSProvider: config.DNSProviderConsole}}
	for name, tc := range map[string]struct {
		cfg      *config.Install
		to, want string
		usage    bool
	}{
		"no domain":               {domain, "", "move needs the new domain", true},
		"an IP address":           {domain, "203.0.113.20", "is an IP address", true},
		"not a domain":            {domain, "Bad.Example.com", "--domain:", true},
		"the same domain":         {domain, "example.com", "already uses example.com", true},
		"IP mode":                 {ip, moveTo, "IP mode", false},
		"another domain mid-move": {moving, "other.example.com", "A move from example.com to new.example.com is not finished. Finish it first with: sudo hatchyard move --domain new.example.com", false},
		"back mid-move":           {moving, "example.com", "is not finished", false},
		"console certificates":    {viaConsole, moveTo, "Turn them off first with: sudo hatchyard upgrade --dns-provider none", false},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := moveStart(tc.cfg, tc.to)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			var u usageError
			if errors.As(err, &u) != tc.usage {
				t.Fatalf("usage error %v, want %v", errors.As(err, &u), tc.usage)
			}
		})
	}
	if from, err := moveStart(domain, moveTo); err != nil || from != "example.com" {
		t.Fatalf("fresh move from %q (%v)", from, err)
	}
	if from, err := moveStart(moving, moveTo); err != nil || from != "example.com" {
		t.Fatalf("resumed move from %q (%v)", from, err)
	}
}

func TestCheckMoveDNS(t *testing.T) {
	dns := map[string][]string{"yard." + moveTo: {moveAddr}, "gitea." + moveTo: {"198.51.100.7"}}
	lookup := func(ctx context.Context, h string) ([]string, error) {
		if a, ok := dns[h]; ok {
			return a, nil
		}
		return nil, errors.New("no such host")
	}
	names := moveNames(moveTo, []string{"gitea." + moveTo}, false)
	if want := []string{"yard." + moveTo, gateway.SetupHost(moveTo), "gitea." + moveTo, moveWildcardLabel + "." + moveTo}; !slices.Equal(names, want) {
		t.Fatalf("names %v", names)
	}
	err := checkMoveDNS(context.Background(), lookup, moveTo, names, []string{"10.0.0.5", moveAddr})
	if err == nil {
		t.Fatal("refused nothing")
	}
	msg := err.Error()
	for _, want := range []string{
		"nothing was changed", "pointing at " + moveAddr,
		gateway.SetupHost(moveTo) + ": " + gateway.SetupHost(moveTo) + " does not resolve yet",
		"gitea." + moveTo + " points at 198.51.100.7, which is not this server",
		"*." + moveTo + " (the wildcard record",
		"run again: sudo hatchyard move --domain " + moveTo,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "yard."+moveTo+": ") {
		t.Errorf("yard, which points here, was named:\n%s", msg)
	}
	dns[gateway.SetupHost(moveTo)], dns["gitea."+moveTo], dns[moveWildcardLabel+"."+moveTo] = []string{"10.0.0.5"}, []string{moveAddr}, []string{moveAddr}
	if err := checkMoveDNS(context.Background(), lookup, moveTo, names, []string{"10.0.0.5", moveAddr}); err != nil {
		t.Fatal(err)
	}
}

func TestAppsToMove(t *testing.T) {
	hosts := []cluster.IngressHost{
		{Namespace: "app-a", Host: "a.example.com"},
		{Namespace: "app-b", Host: "b." + moveTo},
		{Namespace: "app-t", Host: "t.example.com"},
		{Namespace: "app-r", Host: "r.example.com"},
		{Namespace: "app-own", Host: "www.example.org"},
	}
	apps := []gateway.App{
		{Name: "a", Namespace: "app-a", State: "sleeping"},
		{Name: "b", Namespace: "app-b", State: "running"},
		{Name: "t", Namespace: "app-t", Template: "web-app"},
		{Name: "r", Namespace: "app-r", State: "removing"},
		{Name: "own", Namespace: "app-own", State: "running"},
		{Name: "private", Namespace: "app-private", State: "needs-setup"},
	}
	move, tmpl := appsToMove(apps, hosts, "example.com", moveTo)
	if len(move) != 1 || move[0].Name != "a" || !slices.Equal(tmpl, []string{"t"}) {
		t.Fatalf("move %v templates %v", move, tmpl)
	}
	if got := oldHosts(hosts, "example.com", moveTo, map[string]bool{"app-t": true}); !slices.Equal(got, []string{"a.example.com (namespace app-a)", "r.example.com (namespace app-r)"}) {
		t.Fatalf("old hosts %v", got)
	}
}

func TestExtraHostConflicts(t *testing.T) {
	apps := []gateway.App{{Name: "shop", ExtraHosts: []string{"www.shop.example.org"}}, {Name: "blog", ExtraHosts: []string{"blog." + moveTo}}}
	err := extraHostConflicts(apps, moveTo)
	if err == nil || !strings.Contains(err.Error(), "blog uses blog."+moveTo) || strings.Contains(err.Error(), "shop") {
		t.Fatalf("err %v", err)
	}
	if err := extraHostConflicts(apps[:1], moveTo); err != nil {
		t.Fatal(err)
	}
}

func TestMoveMovesEverything(t *testing.T) {
	f, m := moveFakes(t)
	dir := moveInstall(t, f, m)
	code, out, errOut := run(t, "move", "--domain", moveTo, "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	assertNoKey(t, out, errOut)
	if strings.Contains(out+errOut, fakeAgentKeyVal) {
		t.Fatal("the agent key was printed")
	}
	o := f.gatewayOpts
	if f.ensureCalls != 1 || o.Domain != moveTo || o.Image != "ghcr.io/hatch-work/hatchyard:v0.2.0" {
		t.Fatalf("gateway opts %+v (%d calls)", o, f.ensureCalls)
	}
	if f.waitedFor != "https://yard."+moveTo {
		t.Fatalf("waited for %q", f.waitedFor)
	}
	if got := strings.Join(f.ops.calls, ","); got != "add argocd,add gitea" {
		t.Fatalf("bundle calls %q", got)
	}
	for _, tg := range f.ops.targets {
		if tg.Domain != moveTo {
			t.Fatalf("a building block was applied for %s", tg.Domain)
		}
	}
	if f.gw.url != "https://yard."+moveTo {
		t.Fatalf("building blocks talked to the gateway at %s", f.gw.url)
	}
	if len(m.argoMoves) != 1 || m.argoMoves[0] != [2]string{"https://gitea.example.com/", "https://gitea." + moveTo + "/"} {
		t.Fatalf("argo moves %v", m.argoMoves)
	}
	if len(m.runner.got) != 1 || m.runner.got[0].App != testAppID || m.runner.got[0].Action != "upgrade" || m.runner.got[0].Kind != "recipe" {
		t.Fatalf("app requests %+v", m.runner.got)
	}
	if !slices.Equal(m.listURLs, []string{"https://yard.example.com", "https://yard." + moveTo}) {
		t.Fatalf("apps read from %v", m.listURLs)
	}
	if !slices.Equal(m.restarted, []string{"restart " + agentUnitName}) {
		t.Fatalf("systemctl %v", m.restarted)
	}
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if in.Domain != moveTo || in.MovingFrom != "" || in.Gateway.URL != "https://yard."+moveTo {
		t.Fatalf("saved %+v", in)
	}
	if in.Bundles["gitea"].Rendered != "new-gitea" {
		t.Fatalf("gitea record %+v", in.Bundles["gitea"])
	}
	for _, want := range []string{
		"the new MCP address is https://yard." + moveTo + "/mcp",
		"status now answers at https://status." + moveTo,
		"These template installs still answer at their old names, because their plan comes from the console: blog.",
		"x.example.com (namespace other)",
		"git remote set-url origin https://gitea." + moveTo + "/",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "blog.example.com (namespace") {
		t.Errorf("the template install's name was listed as not Hatchyard's:\n%s", out)
	}
}

// A move that stops part way: the note stays, and the same command
// finishes it, skipping what already moved.
func TestMoveFinishesOnRerun(t *testing.T) {
	f, m := moveFakes(t)
	dir := moveInstall(t, f, m)
	f.ops.addErrs = map[string]error{"argocd": errors.New("ArgoCD did not start")}
	code, out, errOut := run(t, "move", "--domain", moveTo, "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "The move to "+moveTo+" is not finished") || !strings.Contains(errOut, "argocd: ArgoCD did not start") ||
		!strings.Contains(errOut, "run again: sudo hatchyard move --domain "+moveTo) {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if in.Domain != moveTo || in.MovingFrom != "example.com" || in.Gateway.URL != "https://yard."+moveTo {
		t.Fatalf("saved %+v", in)
	}
	if len(m.restarted) != 0 {
		t.Fatal("the agent was restarted before the move finished")
	}
	// Status says the move is not finished.
	if _, sout, _ := run(t, "status", "--config-dir", dir); !strings.Contains(sout, "The move from example.com to "+moveTo+" is not finished. Finish it with: sudo hatchyard move --domain "+moveTo) {
		t.Fatalf("status %q", sout)
	}
	// Another domain is refused until it is finished.
	if code, _, errOut := run(t, "move", "--domain", "other.example.com", "--config-dir", dir); code != 1 || !strings.Contains(errOut, "is not finished") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}

	f.ops.addErrs = nil
	f.ops.calls = nil
	m.runner.got = nil
	code, out, errOut = run(t, "move", "--domain", moveTo, "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "Finishing the move from example.com to "+moveTo) {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if got := strings.Join(f.ops.calls, ","); got != "add argocd" {
		t.Fatalf("second run applied %q", got)
	}
	if !strings.Contains(errOut, "gitea already uses the new domain.") {
		t.Fatalf("stderr %q", errOut)
	}
	if len(m.runner.got) != 0 {
		t.Fatalf("the app, already moved, was deployed again: %+v", m.runner.got)
	}
	if in, _ := config.LoadInstall(dir); in.MovingFrom != "" || in.Domain != moveTo {
		t.Fatalf("saved %+v", in)
	}
}

func TestMoveRefusesBeforeChanging(t *testing.T) {
	for name, tc := range map[string]struct {
		prep func(*fakeMove)
		want string
	}{
		"DNS not set": {func(m *fakeMove) { delete(m.dns, "yard."+moveTo) }, "yard." + moveTo + ": yard." + moveTo + " does not resolve yet"},
		"no wildcard": {func(m *fakeMove) { delete(m.dns, moveWildcardLabel+"."+moveTo) }, "*." + moveTo},
		"own domain under the new one": {func(m *fakeMove) {
			m.apps[2].ExtraHosts = []string{"shop." + moveTo}
		}, "shop uses shop." + moveTo},
	} {
		t.Run(name, func(t *testing.T) {
			f, m := moveFakes(t)
			dir := moveInstall(t, f, m)
			tc.prep(m)
			code, out, errOut := run(t, "move", "--domain", moveTo, "--config-dir", dir)
			if code != 1 || !strings.Contains(errOut, tc.want) || !strings.Contains(errOut, "othing was changed") {
				t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
			}
			if f.ensureCalls != 0 || len(f.ops.calls) != 0 || len(f.traefikMail) != 0 {
				t.Fatalf("changed the cluster: %d %v %v", f.ensureCalls, f.ops.calls, f.traefikMail)
			}
			if in, _ := config.LoadInstall(dir); in.Domain != "example.com" || in.MovingFrom != "" {
				t.Fatalf("saved %+v", in)
			}
		})
	}
}

func TestMoveUsage(t *testing.T) {
	f, m := moveFakes(t)
	dir := moveInstall(t, f, m)
	for _, args := range [][]string{{"move"}, {"move", "--domain", "example.com"}, {"move", "--domain", moveTo, "--email", "not an email"}, {"move", "extra"}} {
		code, _, errOut := run(t, append(args, "--config-dir", dir)...)
		if code != 2 || f.ensureCalls != 0 {
			t.Fatalf("%v: exit %d stderr %q", args, code, errOut)
		}
	}
}

func TestHostConflicts(t *testing.T) {
	hosts := []cluster.IngressHost{
		{Namespace: "app-a", Host: "a.example.com"},
		{Namespace: "web", Host: "www." + moveTo},
	}
	// example.com to new.example.com: www.new.example.com is someone else's.
	err := hostConflicts(hosts, "example.com", moveTo)
	if err == nil || !strings.Contains(err.Error(), "www."+moveTo+" (namespace web)") || strings.Contains(err.Error(), "a.example.com") {
		t.Fatalf("err %v", err)
	}
	// new.example.com back to example.com: names under the old domain are
	// not in the way, other names under example.com are.
	back := []cluster.IngressHost{{Namespace: "app-a", Host: "a." + moveTo}, {Namespace: "web", Host: "www.example.com"}}
	err = hostConflicts(back, moveTo, "example.com")
	if err == nil || !strings.Contains(err.Error(), "www.example.com") || strings.Contains(err.Error(), "a."+moveTo) {
		t.Fatalf("err %v", err)
	}
	if err := hostConflicts(hosts[:1], "example.com", moveTo); err != nil {
		t.Fatal(err)
	}
	if oldName("a."+moveTo, "example.com", moveTo) || !oldName("a.example.com", "example.com", moveTo) || !oldName("a."+moveTo, moveTo, "example.com") {
		t.Fatal("oldName")
	}
}

// move on k3s gives the email to Let's Encrypt for the new domain: an
// address it refuses, given or saved, stops the move before it changes
// anything.
func TestMoveRefusesEmailLetsEncryptRefuses(t *testing.T) {
	acmeEmailCheck = realACMEEmailCheck
	t.Cleanup(func() { acmeEmailCheck = config.ValidateEmail })
	for name, args := range map[string][]string{
		"given": {"--email", "ops@example.org"},
		"saved": nil,
	} {
		t.Run(name, func(t *testing.T) {
			f, m := moveFakes(t)
			dir := moveInstall(t, f, m)
			in, err := config.LoadInstall(dir)
			if err != nil {
				t.Fatal(err)
			}
			in.Kubeconfig = cluster.K3sKubeconfig // its saved email is me@example.com
			if err := config.SaveInstall(dir, in); err != nil {
				t.Fatal(err)
			}
			code, out, errOut := run(t, append([]string{"move", "--domain", moveTo, "--config-dir", dir}, args...)...)
			if code == 0 || !strings.Contains(errOut, "Let's Encrypt refuses") {
				t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
			}
			if f.ensureCalls != 0 || len(f.ops.calls) != 0 || len(f.traefikMail) != 0 {
				t.Fatalf("changed the cluster: %d %v %v", f.ensureCalls, f.ops.calls, f.traefikMail)
			}
			if in, _ := config.LoadInstall(dir); in.Domain != "example.com" || in.MovingFrom != "" {
				t.Fatalf("saved %+v", in)
			}
		})
	}
}
