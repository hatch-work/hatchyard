package templates_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// roundTrip sends w through JSON, as the queue does.
func roundTrip(t *testing.T, w *model.TemplateWork) *model.TemplateWork {
	t.Helper()
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var out model.TemplateWork
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

// The plan's cluster steps become the queue payload, and the payload is
// exactly what the template makes again on the box.
func TestPlanWorkIsTheTemplatesWork(t *testing.T) {
	all := []string{"gitea", "registry", "jenkins", "argocd", "rollouts"}
	for _, tc := range []struct {
		tmpl, name string
		extra      map[string][]string
	}{
		{"website", "acme", map[string][]string{"web": {"www.acme.org"}}},
		{"web-app-postgres", "guests", nil},
	} {
		tp := shipped(t)[tc.tmpl]
		p, err := tp.Plan(templates.PlanInput{Name: tc.name, Domain: "d.example", Installed: all, Catalog: catalog(t), ExtraHosts: tc.extra})
		if err != nil {
			t.Fatal(err)
		}
		w, err := templates.PlanWork(p)
		if err != nil {
			t.Fatal(err)
		}
		w = roundTrip(t, w)
		if w.Namespace != "app-"+tc.name || w.Install != tc.name || w.Template != tc.tmpl || !strings.HasPrefix(w.RepoURL, "https://gitea.d.example/yard/") {
			t.Fatalf("%s: work %+v", tc.tmpl, w)
		}
		if len(w.Hosts) != 1 || w.Hosts[0].Component != "web" || w.Hosts[0].Service != tc.name {
			t.Fatalf("%s: hosts %+v", tc.tmpl, w.Hosts)
		}
		if w.Quota.Pods < 2 || w.Quota.CPU == "" || len(w.IngressPorts) != 1 || w.IngressPorts[0] != 8080 {
			t.Fatalf("%s: quota %+v ports %v", tc.tmpl, w.Quota, w.IngressPorts)
		}
		if err := templates.CheckWork(tp, w, "d.example"); err != nil {
			t.Fatalf("%s: the plan's own work is refused: %v", tc.tmpl, err)
		}
		if tc.tmpl == "web-app-postgres" {
			if len(w.Apps) != 1 || w.Apps[0].App != "guests-d-db" || w.Env[0].Env["DATABASE_URL"] != "${dep.db.url}" ||
				w.Env[0].Env["PUBLIC_URL"] != "https://guests.d.example" {
				t.Fatalf("apps %+v env %+v", w.Apps, w.Env)
			}
		}
	}
}

// Anything the template would not make is refused: the payload cannot
// carry its own objects, quota, recipes, settings or hosts.
func TestCheckWorkRefusesTampering(t *testing.T) {
	tp := shipped(t)["web-app-postgres"]
	p, err := tp.Plan(templates.PlanInput{Name: "guests", Domain: "d.example", Installed: []string{"gitea", "jenkins", "argocd", "rollouts"}, Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	good, _ := templates.PlanWork(p)
	for name, change := range map[string]func(w *model.TemplateWork){
		"bigger quota":       func(w *model.TemplateWork) { w.Quota.CPU = "64" },
		"another namespace":  func(w *model.TemplateWork) { w.Namespace = "kube-system" },
		"another recipe":     func(w *model.TemplateWork) { w.Apps[0].Recipe = "uptime-kuma" },
		"a recipe setting":   func(w *model.TemplateWork) { w.Apps[0].Config["database"] = "other" },
		"another app name":   func(w *model.TemplateWork) { w.Apps[0].App = "other-d-db" },
		"an env value":       func(w *model.TemplateWork) { w.Env[0].Env["DATABASE_URL"] = "postgres://evil" },
		"an extra env":       func(w *model.TemplateWork) { w.Env[0].Env["LD_PRELOAD"] = "/x" },
		"a credential":       func(w *model.TemplateWork) { w.Env[0].Creds["X"] = "github.token.token" },
		"the console's host": func(w *model.TemplateWork) { w.Hosts[0].Hosts = []string{"console.d.example"} },
		"another app's host": func(w *model.TemplateWork) { w.Hosts[0].Hosts = []string{"shop.d.example"} },
		"a platform domain":  func(w *model.TemplateWork) { w.Hosts[0].Hosts = append(w.Hosts[0].Hosts, "gitea.d.example") },
		"another service":    func(w *model.TemplateWork) { w.Hosts[0].Service = "gitea-http" },
		"a repo elsewhere":   func(w *model.TemplateWork) { w.RepoURL = "https://evil.example/yard/guests.git" },
		"another template":   func(w *model.TemplateWork) { w.Template = "website" },
		"a reserved name":    func(w *model.TemplateWork) { w.Install = "console"; w.Namespace = "app-console" },
		"no hosts":           func(w *model.TemplateWork) { w.Hosts = nil },
		"another port":       func(w *model.TemplateWork) { w.IngressPorts = []int{22} },
	} {
		w := roundTrip(t, good)
		change(w)
		if err := templates.CheckWork(tp, w, "d.example"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := templates.CheckWork(tp, nil, "d.example"); err == nil {
		t.Error("no work: accepted")
	}
	if err := templates.CheckWork(tp, roundTrip(t, good), ""); err == nil {
		t.Error("no domain: accepted")
	}
	// A domain of the team's own is fine.
	w := roundTrip(t, good)
	w.Hosts[0].Hosts = append(w.Hosts[0].Hosts, "www.guests.org")
	if err := templates.CheckWork(tp, w, "d.example"); err != nil {
		t.Errorf("an own domain: %v", err)
	}
}
