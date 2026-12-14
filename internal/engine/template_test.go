package engine

import (
	"context"
	"io/fs"
	"path"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/podsecurity"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// projectFake is the fake cluster with ArgoCD projects.
type projectFake struct {
	*fakeCluster
	projects map[string]map[string]any
	deleted  []string
	stopped  []string
}

func (p *projectFake) ApplyAppProject(ctx context.Context, appID string, obj map[string]any) error {
	p.note("project")
	if p.projects == nil {
		p.projects = map[string]map[string]any{}
	}
	p.projects[obj["metadata"].(map[string]any)["name"].(string)] = obj
	return nil
}

func (p *projectFake) DeleteAppProject(ctx context.Context, name, appID string) error {
	p.deleted = append(p.deleted, name)
	return nil
}

func (p *projectFake) StopWorkloads(ctx context.Context, ns, appID string) error {
	p.stopped = append(p.stopped, ns)
	return nil
}

const titleValue = "The guest book of Acme"

func templateHarness(t *testing.T, tmpl, name string) (harness, *projectFake, gateway.InstallRequest) {
	t.Helper()
	h, pf, req, _ := templateHarnessPlan(t, tmpl, name)
	return h, pf, req
}

// templateHarnessPlan is templateHarness with the plan too. A template
// that builds the team's own Dockerfile is planned as from an upload, on
// the default port.
func templateHarnessPlan(t *testing.T, tmpl, name string) (harness, *projectFake, gateway.InstallRequest, *templates.Plan) {
	t.Helper()
	app := gateway.App{ID: appID, Name: name, Template: tmpl, Namespace: "app-" + name, State: "new", Config: map[string]string{}}
	h := newHarness(t, app)
	h.g.secrets = gateway.AppSecrets{HashKey: "private-hash-key-of-the-install", Creds: map[string]map[string]string{
		"input": {"site_title": titleValue}}, Generated: map[string]string{}}
	pf := &projectFake{fakeCluster: h.c}
	h.e.Cluster = pf
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := templates.LoadShipped(templatesfs.FS, all, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	in := templates.PlanInput{Name: name, Domain: "example.com", Installed: []string{"gitea", "jenkins", "argocd", "rollouts"}, Catalog: all}
	if tm := ts[tmpl]; tm.OwnDockerfile() {
		in.Upload, in.Ports = true, map[string]int{}
		for _, c := range tm.BuiltComponents() {
			in.Ports[c.Name] = templates.DefaultPort
		}
	}
	p, err := ts[tmpl].Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	w, err := templates.PlanWork(p)
	if err != nil {
		t.Fatal(err)
	}
	return h, pf, gateway.InstallRequest{ID: "r1", Kind: "template", Action: "add", App: appID, Template: w}, p
}

// A namespace held at baseline (a running pod does not meet restricted)
// is logged, and the install goes on.
func TestTemplateInstallLogsAHeldNamespace(t *testing.T) {
	h, _, req := templateHarness(t, "website", "acme")
	h.c.nsHeld = "namespace app-acme keeps pod security baseline enforced"
	if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(h.logs.String(), h.c.nsHeld) {
		t.Fatalf("logs:\n%s", h.logs)
	}
}

// Every pod a template install runs meets pod security restricted, which
// its namespace enforces: the building blocks it pulls in, their setup
// jobs, and the deploy files Hatchyard writes for its built components.
func TestTemplatePodsAreRestricted(t *testing.T) {
	names, err := fs.Glob(templatesfs.FS, "*/template.yaml")
	if err != nil || len(names) == 0 {
		t.Fatalf("templates: %v", err)
	}
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := templates.LoadShipped(templatesfs.FS, all, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range names {
		tmpl := path.Dir(f)
		if ts[tmpl].KindName() != templates.KindTemplate {
			continue // an app stack: each of its apps installs as an app, in its own namespace
		}
		t.Run(tmpl, func(t *testing.T) {
			h, _, req, p := templateHarnessPlan(t, tmpl, "acme")
			if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err != nil {
				t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
			}
			if l := h.c.nsLabels["app-acme"]; l["pod-security.kubernetes.io/enforce"] != podsecurity.RestrictedLevel {
				t.Fatalf("namespace labels %v", l)
			}
			pods := 0
			check := func(where string, d map[string]any) {
				spec := podsecurity.PodSpec(d)
				if spec == nil {
					return
				}
				pods++
				for _, msg := range podsecurity.Restricted(spec) {
					t.Errorf("%s %v: %s", where, podsecurity.Nested(d, "metadata", "name"), msg)
				}
			}
			for _, a := range h.c.applies {
				for _, d := range a.docs {
					check("applied", d)
				}
			}
			for _, s := range p.Steps {
				if s.Repo == nil {
					continue
				}
				for name, body := range s.Repo.Files {
					var d map[string]any
					if err := yaml.Unmarshal([]byte(body), &d); err != nil {
						continue // kustomization and other files that are not one object
					}
					check(name, d)
				}
			}
			if pods == 0 {
				t.Fatal("no pods checked")
			}
		})
	}
}

func TestTemplateInstallOnTheBox(t *testing.T) {
	h, pf, req := templateHarness(t, "web-app-postgres", "guests")
	h.c.hosts = []cluster.IngressHost{{Namespace: "gitea", Name: "gitea", Host: "gitea.example.com"}}
	res, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS)
	if err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	if strings.Join(res.URLs, ",") != "https://guests.example.com" {
		t.Fatalf("urls %v", res.URLs)
	}
	// The namespace first, through its own path, then the project.
	if h.c.calls[0] != "namespace app-guests" || h.c.nsAppID != appID {
		t.Fatalf("calls %v", h.c.calls)
	}
	if l := h.c.nsLabels["app-guests"]; l["pod-security.kubernetes.io/enforce"] != "restricted" || l["hatchyard.dev/app"] != "guests" {
		t.Fatalf("namespace labels %v", l)
	}
	proj := pf.projects["app-guests"]
	spec, _ := proj["spec"].(map[string]any)
	if proj == nil || spec["sourceRepos"].([]any)[0] != "https://gitea.example.com/yard/guests.git" {
		t.Fatalf("project %v", proj)
	}
	if dest := spec["destinations"].([]any)[0].(map[string]any); dest["namespace"] != "app-guests" {
		t.Fatalf("destination %v", dest)
	}
	// Everything else lands in the install's namespace, with its id.
	kinds := map[string]bool{}
	var envSecret map[string]any
	for _, a := range h.c.applies {
		if a.ns != "app-guests" {
			t.Fatalf("applied into %s", a.ns)
		}
		for _, d := range a.docs {
			md := d["metadata"].(map[string]any)
			if d["kind"] == "Namespace" {
				t.Fatal("a Namespace went through Apply")
			}
			if md["labels"].(map[string]any)[cluster.AppIDLabel] != appID {
				t.Fatalf("%s %s has no app id", d["kind"], md["name"])
			}
			kinds[d["kind"].(string)+"/"+md["name"].(string)] = true
			if d["kind"] == "Secret" && md["name"] == "web-env" {
				envSecret = d
			}
		}
	}
	for _, want := range []string{"ResourceQuota/hatchyard", "LimitRange/hatchyard", "NetworkPolicy/hatchyard-template",
		"Deployment/guests-d-db", "Secret/web-env", "Ingress/guests"} {
		if !kinds[want] {
			t.Errorf("no %s among %v", want, kinds)
		}
	}
	// The env Secret has the references resolved on the box: the
	// database's address with its generated password, the input, the URL.
	data := envSecret["stringData"].(map[string]any)
	pw := h.g.generated["guests-d-db.password"]
	if pw == "" || !strings.Contains(data["DATABASE_URL"].(string), pw) || data["SITE_TITLE"] != titleValue || data["PUBLIC_URL"] != "https://guests.example.com" {
		t.Fatalf("env %v (generated %v)", data, h.g.generated)
	}
	// No value in the logs.
	if strings.Contains(h.logs.String(), pw) || strings.Contains(h.logs.String(), titleValue) {
		t.Fatalf("a value is in the logs:\n%s", h.logs)
	}
	last := h.g.reports[len(h.g.reports)-1]
	if last.State != "running" || strings.Join(last.Hosts, ",") != "guests.example.com" {
		t.Fatalf("report %+v", last)
	}

	// Again: safe, the same password, nothing new.
	before := pw
	h.g.secrets.Generated = h.g.generated
	if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err != nil {
		t.Fatal(err)
	}
	if h.g.generated["guests-d-db.password"] != before {
		t.Fatal("the password changed on a retry")
	}
}

func TestTemplateInstallRefusals(t *testing.T) {
	// A host another app serves.
	h, _, req := templateHarness(t, "website", "acme")
	h.c.hosts = []cluster.IngressHost{{Namespace: "app-blog", Name: "blog", Host: "acme.example.com"}}
	if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err == nil || !strings.Contains(err.Error(), "acme.example.com") {
		t.Fatalf("a taken host: %v", err)
	}
	if len(h.c.applies) != 0 || h.c.nsLabels != nil {
		t.Fatal("something was applied before the host check")
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "failed" {
		t.Fatalf("report %+v", last)
	}

	// Work the template would not make.
	h, _, req = templateHarness(t, "website", "acme")
	req.Template.Quota.CPU = "64"
	if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err == nil || !strings.Contains(err.Error(), "not what template") {
		t.Fatalf("tampered: %v", err)
	}
	if len(h.c.applies) != 0 {
		t.Fatal("tampered work was applied")
	}

	// A plan for another install.
	h, _, req = templateHarness(t, "website", "acme")
	req.Template.Install = "other"
	if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err == nil {
		t.Fatal("another install's plan ran")
	}

	// A recipe app is not a template install.
	h, _, req = templateHarness(t, "website", "acme")
	a := h.g.apps[appID]
	a.Template = ""
	h.g.apps[appID] = a
	if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err == nil {
		t.Fatal("ran on a recipe app")
	}
}

func TestTemplateRemove(t *testing.T) {
	h, pf, req := templateHarness(t, "website", "acme")
	req.Action, req.Template, req.Purge = "remove", nil, true
	if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err != nil {
		t.Fatal(err)
	}
	if len(pf.deleted) != 1 || pf.deleted[0] != "app-acme" || !h.c.purged || h.c.removed[0] != "app-acme/"+appID {
		t.Fatalf("deleted %v removed %v purged %v", pf.deleted, h.c.removed, h.c.purged)
	}
	if len(pf.stopped) != 0 {
		t.Fatalf("stopped %v with purge: the namespace goes whole", pf.stopped)
	}
}

// A removal that keeps the data stops what runs in the namespace, the
// team's own workloads included; its volumes stay.
func TestTemplateRemoveKeepingData(t *testing.T) {
	h, pf, req := templateHarness(t, "website", "acme")
	req.Action, req.Template, req.Purge = "remove", nil, false
	if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err != nil {
		t.Fatal(err)
	}
	if len(pf.stopped) != 1 || pf.stopped[0] != "app-acme" || h.c.purged {
		t.Fatalf("stopped %v purged %v", pf.stopped, h.c.purged)
	}
}
