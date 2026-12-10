package engine

import (
	"context"
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// umamiAnswers are Umami's answers to its first-run setup.
func umamiAnswers() map[string]cluster.AppAnswer {
	return map[string]cluster.AppAnswer{
		"POST /api/auth/login":  {Status: 200, Body: []byte(`{"token":"t0k","user":{"id":"u1"}}`)},
		"POST /api/me/password": {Status: 200, Body: []byte(`{"id":"u1"}`)},
	}
}

// install records nothing: it queues app's install and runs it.
func (b *box) install(app gateway.App) error {
	b.t.Helper()
	q, err := b.gw.g.QueueInstall(context.Background(), "ops", gateway.InstallInput{Kind: "recipe", Action: "add", App: app.ID})
	if err != nil {
		b.t.Fatal(err)
	}
	return b.run(q)
}

// served adds the hosts app now serves to the fake cluster's Ingresses, in
// the app's namespace, as applying its Ingress does.
func (b *box) served(app gateway.App) {
	for _, h := range b.app(app.ID).Hosts {
		b.c.hosts = append(b.c.hosts, cluster.IngressHost{Namespace: app.Namespace, Name: app.Name, Host: h})
	}
}

// Two Umamis in one workspace (a team's second site's analytics): the
// second gets an address of its own instead of failing on stats., both
// install, and an upgrade keeps each address.
func TestSecondAppOfARecipeGetsItsOwnAddress(t *testing.T) {
	ctx := context.Background()
	b := newBox(t)
	b.c.answers = umamiAnswers()
	// The gateway reads the cluster's Ingresses as the real one does.
	b.gw.g.SetHostsInUse(func(context.Context) ([]string, error) {
		var out []string
		for _, h := range b.c.hosts {
			out = append(out, h.Host)
		}
		return out, nil
	})

	first, err := b.gw.g.CreateApp(ctx, "ops", gateway.AppInput{Name: "stats", Recipe: "umami"})
	if err != nil {
		t.Fatal(err)
	}
	// Recorded before the first is deployed: the records alone say
	// stats.example.com is the first one's.
	second, err := b.gw.g.CreateApp(ctx, "ops", gateway.AppInput{Name: "shop-stats", Recipe: "umami"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Prefixes["http"] != "stats" || second.Prefixes["http"] != "shop-stats" {
		t.Fatalf("prefixes %v and %v, want stats and shop-stats", first.Prefixes, second.Prefixes)
	}

	if err := b.install(first); err != nil {
		t.Fatalf("first install: %v\n%s", err, b.logs)
	}
	b.served(first)
	if err := b.install(second); err != nil {
		t.Fatalf("second install: %v\n%s", err, b.logs)
	}
	b.served(second)
	if h := b.app(first.ID).Hosts; !slices.Equal(h, []string{"stats.example.com"}) {
		t.Fatalf("first hosts %v", h)
	}
	if h := b.app(second.ID).Hosts; !slices.Equal(h, []string{"shop-stats.example.com"}) {
		t.Fatalf("second hosts %v", h)
	}

	// A third, recorded once both run: the cluster's Ingresses and the
	// records both say which names are taken.
	third, err := b.gw.g.CreateApp(ctx, "ops", gateway.AppInput{Name: "blog-stats", Recipe: "umami", Prefixes: map[string]string{"http": "shop-stats"}})
	if err != nil {
		t.Fatal(err)
	}
	if third.Prefixes["http"] != "blog-stats" {
		t.Fatalf("third prefixes %v: a taken wish must not be kept", third.Prefixes)
	}
	if err := b.install(third); err != nil {
		t.Fatalf("third install: %v\n%s", err, b.logs)
	}

	// Hatchyard is updated and the second is upgraded: its address stays.
	b.carry(withRevision(t, "umami", first.RecipeRevision+1))
	b.gw.g.SetHostsInUse(nil)
	u, err := b.gw.g.UpgradeApp(ctx, "ops", second.ID, gateway.AppUpgradeInput{})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.run(u.Request); err != nil {
		t.Fatalf("upgrade: %v\n%s", err, b.logs)
	}
	a := b.app(second.ID)
	if a.RecipeRevision != first.RecipeRevision+1 || !slices.Equal(a.Hosts, []string{"shop-stats.example.com"}) || a.Prefixes["http"] != "shop-stats" {
		t.Fatalf("after the upgrade: revision %d, hosts %v, prefixes %v", a.RecipeRevision, a.Hosts, a.Prefixes)
	}
	// And a plain redeploy of the same record.
	q, _ := b.gw.g.QueueInstall(ctx, "ops", gateway.InstallInput{Kind: "recipe", Action: "upgrade", App: second.ID})
	if err := b.run(q); err != nil {
		t.Fatalf("redeploy: %v\n%s", err, b.logs)
	}
	if h := b.app(second.ID).Hosts; !slices.Equal(h, []string{"shop-stats.example.com"}) {
		t.Fatalf("hosts after the redeploy %v", h)
	}
}
