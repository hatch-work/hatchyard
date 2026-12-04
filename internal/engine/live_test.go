//go:build live

// The live deploy test installs uptime-kuma on a real cluster through the
// engine and an in-process gateway, checks it stays private (no Ingress)
// until its setup is confirmed, reaches it through a port-forward stream,
// checks a publish is refused while its setup page is open, records the
// setup as done and upgrades it to its public address, removes it keeping
// its volume, and purges it. It needs a cluster you can throw apps at (k3s or k3d with Traefik and local-path storage):
//
//	HATCHYARD_LIVE_KUBECONFIG=~/.kube/config HATCHYARD_LIVE_DOMAIN=127.0.0.1.sslip.io \
//	  go test -tags live -timeout 20m ./internal/engine/ -run TestLive -v
//
// Without HATCHYARD_LIVE_KUBECONFIG it skips.
package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// inProcess is the engine's gateway over a gateway in this process.
type inProcess struct{ g *gateway.Gateway }

func (p inProcess) App(ctx context.Context, id string) (gateway.App, error) {
	return p.g.GetApp(ctx, id)
}
func (p inProcess) AppSecrets(ctx context.Context, id string) (gateway.AppSecrets, error) {
	return p.g.AppSecretsFor(ctx, "live-agent", id)
}
func (p inProcess) PutAppGenerated(ctx context.Context, id, name string, v []byte) error {
	return p.g.PutAppGenerated(ctx, "live-agent", id, name, v)
}
func (p inProcess) PutAppOutput(ctx context.Context, id, name string, v []byte) error {
	return p.g.PutAppOutput(ctx, "live-agent", id, name, v)
}
func (p inProcess) ReportApp(ctx context.Context, id string, st gateway.AppStatus) (gateway.App, error) {
	return p.g.ReportApp(ctx, "live-agent", id, st)
}

func TestLiveUptimeKuma(t *testing.T) {
	kubeconfig := os.Getenv("HATCHYARD_LIVE_KUBECONFIG")
	if kubeconfig == "" {
		t.Skip("set HATCHYARD_LIVE_KUBECONFIG to a cluster to install uptime-kuma on")
	}
	domain := os.Getenv("HATCHYARD_LIVE_DOMAIN")
	if domain == "" {
		domain = "127.0.0.1.sslip.io"
	}
	kube, _, err := cluster.Connect(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sec, err := gateway.NewSecrets(st, []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(st, gateway.Options{Secrets: sec})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	name := "live-kuma"
	app, err := g.CreateApp(ctx, "live", gateway.AppInput{Name: name, Recipe: "uptime-kuma", Size: "small"})
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{Cluster: kube, Gateway: inProcess{g}, Recipes: recipesfs.FS, Domain: domain, Log: func(s string) { t.Log(s) }}
	t.Cleanup(func() { _, _ = kube.RemoveApp(context.Background(), app.Namespace, app.ID, true, time.Now()) })

	req := gateway.InstallRequest{ID: "live-1", Kind: "recipe", Action: "add", App: app.ID, Recipe: app.Recipe + "@" + app.RecipeVersion}
	res, err := e.Run(ctx, req)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	// Uptime Kuma is set up by hand: it stays private until published.
	if len(res.URLs) != 0 {
		t.Fatalf("urls before publish %v", res.URLs)
	}
	if got, _ := g.GetApp(ctx, app.ID); got.State != "needs-setup" {
		t.Fatalf("state %q: %s", got.State, got.Message)
	}
	hosts, err := kube.IngressHosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hosts {
		if h.Namespace == app.Namespace {
			t.Fatalf("the private app has an Ingress for %s", h.Host)
		}
	}
	// The engine reaches it in the cluster all the same.
	ans, err := kube.AppRequest(ctx, app.Namespace, app.ID, name, 3001, cluster.HTTPCall{Method: "GET", Path: "/"}, 1<<16)
	if err != nil || ans.Status >= 400 {
		t.Fatalf("in-cluster request: %d %v", ans.Status, err)
	}
	// Publishing while its setup page is open is refused: nobody made the
	// admin, and the app stays private.
	req.ID, req.Action = "live-1b", "publish"
	if _, err := e.Run(ctx, req); err == nil || !strings.Contains(err.Error(), "no admin was made") {
		t.Fatalf("publish before setup: %v", err)
	}
	if hosts, _ := kube.IngressHosts(ctx); len(hosts) > 0 {
		for _, h := range hosts {
			if h.Namespace == app.Namespace {
				t.Fatalf("published before setup: %s", h.Host)
			}
		}
	}
	// A person's setup cannot be scripted here, so the test records the
	// confirmation the publish would have kept, and upgrades.
	if err := g.PutAppGenerated(ctx, "live", app.ID, name+"."+recipes.SetupConfirmed, []byte("live test")); err != nil {
		t.Fatal(err)
	}
	req.ID, req.Action = "live-1c", "upgrade"
	res, err = e.Run(ctx, req)
	if err != nil {
		t.Fatalf("upgrade after setup: %v", err)
	}
	if len(res.URLs) != 1 || res.URLs[0] != "https://status."+domain {
		t.Fatalf("urls %v", res.URLs)
	}
	got, _ := g.GetApp(ctx, app.ID)
	if got.State != "running" {
		t.Fatalf("state %q: %s", got.State, got.Message)
	}

	// Upgrade: render and apply again.
	req.ID, req.Action = "live-2", "upgrade"
	if _, err := e.Run(ctx, req); err != nil {
		t.Fatalf("upgrade: %v", err)
	}

	// Remove keeps the volume, marked with its day.
	req.ID, req.Action = "live-3", "remove"
	if _, err := e.Run(ctx, req); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if ok, _, _ := kube.AppReady(ctx, app.Namespace, name, "Deployment"); ok {
		t.Fatal("the deployment is still there")
	}
	// Purge.
	req.ID, req.Purge = "live-4", true
	if _, err := e.Run(ctx, req); err != nil {
		t.Fatalf("purge: %v", err)
	}
}
