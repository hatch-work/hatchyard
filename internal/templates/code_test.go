package templates_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// The port is the first TCP port the last stage EXPOSEs; anything that
// leaves it unknown is refused in a plain sentence that names the input.
func TestExposedPort(t *testing.T) {
	cases := []struct {
		name, dockerfile string
		port             int
		refusal          string // part of it; "" for a port
	}{
		{"one", "FROM x\nEXPOSE 8080\nCMD [\"srv\"]\n", 8080, ""},
		{"tcp written", "FROM x\nEXPOSE 3000/tcp\n", 3000, ""},
		{"lower case", "from x\nexpose 5000\n", 5000, ""},
		{"several lines: the first", "FROM x\nEXPOSE 8080\nEXPOSE 9090\n", 8080, ""},
		{"several on a line: the first", "FROM x\nEXPOSE 8081 9091\n", 8081, ""},
		{"udp skipped", "FROM x\nEXPOSE 5353/udp\nEXPOSE 8080\n", 8080, ""},
		{"udp skipped on a line", "FROM x\nEXPOSE 5353/udp 8443/tcp\n", 8443, ""},
		{"a range: its first", "FROM x\nEXPOSE 8000-8010\n", 8000, ""},
		{"continued line and comments", "# build\nFROM x\nEXPOSE \\\n  # the web port\n  7000\n", 7000, ""},
		{"last stage only", "FROM x AS build\nEXPOSE 9999\nFROM y\nEXPOSE 8080\n", 8080, ""},
		{"inherited from the stage it is built from", "FROM x AS base\nEXPOSE 3000\nFROM base\nCMD [\"srv\"]\n", 3000, ""},
		{"inherited through two stages, any case", "FROM x AS Base\nEXPOSE 3003\nFROM base AS mid\nRUN true\nFROM MID\n", 3003, ""},
		{"FROM with a platform", "FROM --platform=linux/amd64 x AS base\nEXPOSE 3002\nFROM base\n", 3002, ""},
		{"a heredoc body is not instructions", "FROM x\nRUN <<EOF\nEXPOSE 9999\nEOF\nEXPOSE 3000\n", 3000, ""},
		{"a quoted heredoc with tabs", "FROM x\nRUN <<-'EOT'\n\tEXPOSE 9999\n\tEOT\nEXPOSE 3001\n", 3001, ""},
		{"a shift is not a heredoc", "FROM x\nRUN echo $((1<<EOF))\nEXPOSE 3005\n", 3005, ""},
		{"cat<<EOF without a space is not one", "FROM x\nRUN cat<<EOF\nEXPOSE 3006\n", 3006, ""},
		{"only RUN, COPY and ADD start one", "FROM x\nLABEL note=\"a <<EOF\"\nEXPOSE 3007\n", 3007, ""},
		{"a heredoc on a file descriptor", "FROM x\nRUN cat 3<<EOF\nEXPOSE 9999\nEOF\nEXPOSE 3008\n", 3008, ""},
		{"a heredoc body may be long", "FROM x\nRUN <<EOF\n" + strings.Repeat("a", templates.MaxDockerfileLine+1) + "\nEOF\nEXPOSE 3009\n", 3009, ""},
		{"two heredocs on a line", "FROM x\nCOPY <<A <<\"B\" /x/\nEXPOSE 1111\nA\nEXPOSE 2222\nB\nEXPOSE 3004\n", 3004, ""},
		{"empty and comment lines in a continuation", "FROM x\nEXPOSE \\\n\n  # web\n  4000\n", 4000, ""},
		{"the escape directive", "# escape=`\nFROM x\nEXPOSE `\n  5001\n", 5001, ""},
		{"an escape directive after a comment is a comment", "# hi\n# escape=`\nFROM x\nEXPOSE `\n  5002\n", 0, "is not a port"},
		{"only an earlier stage: the default", "FROM x AS build\nEXPOSE 9999\nFROM y\nCMD [\"srv\"]\n", templates.DefaultPort, ""},
		{"none: the default", "FROM x\nCMD [\"srv\"]\n", templates.DefaultPort, ""},
		{"only udp: the default", "FROM x\nEXPOSE 5353/udp\n", templates.DefaultPort, ""},
		{"a variable", "FROM x\nARG PORT=8080\nEXPOSE $PORT\n", 0, "Your Dockerfile's EXPOSE $PORT uses a variable, so the port is not known before the build. Write the port as a number, such as EXPOSE 8080 or give the input port."},
		{"a braced variable", "FROM x\nENV PORT=8080\nEXPOSE ${PORT}/tcp\n", 0, "uses a variable"},
		{"below 1024", "FROM x\nEXPOSE 80\n", 0, "Your Dockerfile EXPOSEs port 80, but apps here never run as root, and only root can listen below 1024."},
		{"not a number", "FROM x\nEXPOSE http\n", 0, "is not a port"},
		{"too big", "FROM x\nEXPOSE 70000\n", 0, "is not a port"},
		{"another protocol", "FROM x\nEXPOSE 8080/sctp\n", 0, "is not a port"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := templates.ExposedPort([]byte(c.dockerfile), "port")
			if c.refusal == "" {
				if err != nil || p != c.port {
					t.Fatalf("port %d, %v; want %d", p, err, c.port)
				}
				return
			}
			var cr *templates.CodeRefusal
			if !errors.As(err, &cr) || !strings.Contains(err.Error(), c.refusal) {
				t.Fatalf("got %d, %v; want a refusal with %q", p, err, c.refusal)
			}
		})
	}
	// Without an input to name, the refusal does not name one.
	if _, err := templates.ExposedPort([]byte("FROM x\nEXPOSE $PORT\n"), ""); err == nil || strings.Contains(err.Error(), "input") {
		t.Fatalf("refusal: %v", err)
	}
}

func shippedTemplate(t *testing.T, name string) *templates.Template {
	t.Helper()
	tm := shipped(t)[name]
	if tm == nil {
		t.Fatalf("%s is not shipped", name)
	}
	return tm
}

// The port input wins over EXPOSE; with code that cannot be read before
// the install (a repository it copies), the input is needed.
func TestCodePorts(t *testing.T) {
	app := shippedTemplate(t, "app")
	code := templates.FileMap{"Dockerfile": []byte("FROM x\nEXPOSE 3000\n"), "server.js": nil}
	argCode := templates.FileMap{"Dockerfile": []byte("FROM x\nARG PORT=3000\nEXPOSE $PORT\n")}
	cases := []struct {
		name   string
		code   templates.RepoFiles
		inputs map[string]string
		port   int
		want   string
	}{
		{"from EXPOSE", code, nil, 3000, ""},
		{"no EXPOSE: the default", templates.FileMap{"Dockerfile": []byte("FROM x\nCMD [\"node\", \"server.js\"]\n")}, nil, templates.DefaultPort, ""},
		{"the input wins", code, map[string]string{"port": "8080"}, 8080, ""},
		{"an empty input is left out", code, map[string]string{"port": " "}, 3000, ""},
		{"ARG refused", argCode, nil, 0, "uses a variable"},
		{"ARG with the input", argCode, map[string]string{"port": "3000"}, 3000, ""},
		{"input below 1024", code, map[string]string{"port": "80"}, 0, "The input port must be a number from 1024 to 65535: the port your server listens on."},
		{"input not a number", code, map[string]string{"port": "web"}, 0, "must be a number"},
		{"a copied repository without the input", nil, nil, 0, "The app template copies your repository after the install starts, so it cannot read your Dockerfile's EXPOSE first: give the input port, the port your server listens on."},
		{"a copied repository with the input", nil, map[string]string{"port": "9000"}, 9000, ""},
		{"no Dockerfile", templates.FileMap{"server.js": nil}, nil, 0, "there is none"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ports, err := app.CodePorts(c.code, c.inputs)
			if c.want == "" {
				if err != nil || ports["web"] != c.port || len(ports) != 1 {
					t.Fatalf("ports %v, %v; want web %d", ports, err, c.port)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("ports %v, %v; want %q", ports, err, c.want)
			}
		})
	}
	// A template with a fixed port takes nothing from the code.
	if ports, err := shippedTemplate(t, "website").CodePorts(nil, nil); err != nil || len(ports) != 0 {
		t.Fatalf("website: %v %v", ports, err)
	}
}

// The app templates build the team's own Dockerfile, as one service on a
// port from the code, checked by TCP, never as root.
func TestAppTemplatesParse(t *testing.T) {
	for _, name := range []string{"app", "app-postgres"} {
		tm := shippedTemplate(t, name)
		if !tm.OwnDockerfile() || !tm.TakesOwnRepo() || tm.Source.Starter != "" || tm.Source.StaticSite != nil || tm.KindName() != templates.KindTemplate {
			t.Errorf("%s: source %+v", name, tm.Source)
		}
		built := tm.BuiltComponents()
		if len(built) != 1 {
			t.Fatalf("%s: %d built components", name, len(built))
		}
		c := built[0]
		if !c.Expose.FromCode() || c.Expose.PortInput != "port" || c.Health == nil || !c.Health.TCP || c.Run == nil || c.Run.User == nil || *c.Run.User == 0 || c.Run.ReadOnlyRoot {
			t.Errorf("%s: component %+v expose %+v health %+v run %+v", name, c, c.Expose, c.Health, c.Run)
		}
		if !slices.Equal(tm.InputOrder, []string{"port"}) || tm.Inputs["port"].Default == nil || *tm.Inputs["port"].Default != "" {
			t.Errorf("%s: inputs %v", name, tm.Inputs)
		}
		if !strings.Contains(tm.UseWhen, "Dockerfile") {
			t.Errorf("%s: use_when %q", name, tm.UseWhen)
		}
	}
	if len(shippedTemplate(t, "app").Components) != 1 {
		t.Error("app has more than its one service")
	}
	if c := shippedTemplate(t, "app-postgres").Components[0]; c.Recipe != "postgres" {
		t.Errorf("app-postgres's first component is %+v", c)
	}
	// The website points a server app to app.
	if site := shippedTemplate(t, "website"); site.Source.StaticSite.ServerTemplate != "app" {
		t.Errorf("website's server_template is %s", site.Source.StaticSite.ServerTemplate)
	}
}

// A template's building block must run as a user that is not root: one
// with run.user 0, or none, is refused, since the install's namespace
// enforces pod security restricted.
func TestCheckCatalogRefusesRootRecipes(t *testing.T) {
	tm := shippedTemplate(t, "app-postgres")
	for _, user := range []*int64{nil, new(int64)} {
		cat := catalog(t)
		pg := *cat["postgres"]
		pg.Run.User = user
		cat["postgres"] = &pg
		vs := templates.CheckCatalog(tm, cat)
		if !strings.Contains(fmt.Sprint(vs), "component db uses recipe postgres, which may run as root (its run.user is 0 or not set)") {
			t.Errorf("user %v: %v", user, vs)
		}
	}
	if vs := templates.CheckCatalog(tm, catalog(t)); len(vs) != 0 {
		t.Fatalf("shipped: %v", vs)
	}
}

// A template offers only listed recipes as building blocks: one that says
// listed: false is refused.
func TestCheckCatalogRefusesUnlistedRecipes(t *testing.T) {
	tm := shippedTemplate(t, "app-postgres")
	cat := catalog(t)
	pg := *cat["postgres"]
	no := false
	pg.Listed = &no
	cat["postgres"] = &pg
	if vs := templates.CheckCatalog(tm, cat); !strings.Contains(fmt.Sprint(vs), "component db uses recipe postgres, which is not offered in the catalog (listed: false)") {
		t.Errorf("unlisted: %v", vs)
	}
}

func TestParseOwnDockerfileRules(t *testing.T) {
	doc := func(source, expose string) string {
		return "template: 1\nname: own\ntitle: Own\nsummary: An app.\nneeds_platform: [gitea, registry, argocd, rollouts]\n" + source +
			"\ninputs:\n  port: { default: \"\" }\n  key: { secret: true }\ncomponents:\n  - name: web\n    build: { from: source }\n    expose: " + expose + "\n"
	}
	own := "source: { own_repo: true, own_dockerfile: true }"
	cases := map[string]struct{ src, want string }{
		"valid":                       {doc(own, "{ port_input: port }"), ""},
		"valid without an input":      {doc(own, "{}"), ""},
		"valid with a fixed port":     {doc(own, "{ port: 8080 }"), ""},
		"port from code needs it":     {doc("source: { starter: starter }", "{}"), "only a template whose source says own_dockerfile"},
		"port_input unknown":          {doc(own, "{ port_input: nope }"), "port_input must name"},
		"port_input secret":           {doc(own, "{ port_input: key }"), "port_input must name"},
		"port_input with a port":      {doc(own, "{ port: 8080, port_input: port }"), "goes with expose.port left out"},
		"own_dockerfile needs own":    {doc("source: { own_dockerfile: true }", "{}"), "goes with own_repo"},
		"own_dockerfile no starter":   {doc("source: { starter: starter, own_repo: true, own_dockerfile: true }", "{}"), "has no starter code"},
		"own_dockerfile not a site":   {doc("source: { own_repo: true, own_dockerfile: true, static_site: { server_template: app } }", "{}"), "not a static_site"},
		"own_repo still needs a base": {doc("source: { own_repo: true, git: \"https://github.com/example/site\", ref: \""+strings.Repeat("a", 40)+"\" }", "{ port: 8080 }"), "own_repo needs starter"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := templates.Parse("own/template.yaml", []byte(c.src), recipes.BuiltinTypes)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("%v, want %q", err, c.want)
			}
		})
	}
	health := map[string]string{
		"{ tcp: true }":              "",
		"{ path: /healthz }":         "",
		"{ tcp: true, path: /x }":    "a path or tcp, not both",
		"{ path: healthz }":          "must start with /",
		"{ tcp: false }":             "must start with /",
		"{ tcp: true, path: \"\" }":  "",
		"{ path: /x, tcp: false }":   "",
		"{ tcp: true, extra: true }": "extra",
	}
	for h, want := range health {
		src := doc(own, "{ port: 8080 }") + "    health: " + h + "\n"
		_, err := templates.Parse("own/template.yaml", []byte(src), recipes.BuiltinTypes)
		switch {
		case want == "" && err != nil:
			t.Errorf("health %s refused: %v", h, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("health %s: %v, want %q", h, err, want)
		}
	}
}

// planApp plans an install acme of name with code that EXPOSEs port.
func planApp(t *testing.T, name string, port int) (*templates.Template, *templates.Plan) {
	t.Helper()
	tm := shippedTemplate(t, name)
	p, err := tm.Plan(templates.PlanInput{Name: "acme", Domain: "example.com", Catalog: catalog(t), Upload: true, Ports: map[string]int{"web": port}})
	if err != nil {
		t.Fatal(err)
	}
	return tm, p
}

func planStep(p *templates.Plan, kind templates.StepKind) *templates.Step {
	for i := range p.Steps {
		if p.Steps[i].Kind == kind {
			return &p.Steps[i]
		}
	}
	return nil
}

// The app is one service on the code's port at HTTPS acme.<domain>,
// checked by TCP, never root, reading the team's own variables.
func TestPlanApp(t *testing.T) {
	_, p := planApp(t, "app", 3000)
	if p.Hosts["web"] != "acme.example.com" {
		t.Fatalf("hosts %v", p.Hosts)
	}
	ns := planStep(p, templates.StepNamespace).Namespace
	if !slices.Equal(ns.IngressPorts, []int{3000}) {
		t.Fatalf("ingress ports %v", ns.IngressPorts)
	}
	rs := planStep(p, templates.StepRepo).Repo
	if rs.Starter != "" || rs.Git != "" || rs.Name != "acme" {
		t.Fatalf("repo %+v", rs)
	}
	for f := range rs.Files {
		if templates.IsDockerfile(f) || slices.Contains(templates.BuildFiles, f) {
			t.Errorf("the plan adds %s", f)
		}
	}
	rollout := rs.Files["deploy/"+templates.RolloutFile]
	for _, want := range []string{"containerPort: 3000", "tcpSocket:", "port: http", "runAsUser: 10001", "runAsNonRoot: true",
		"readOnlyRootFilesystem: false", "allowPrivilegeEscalation: false", "name: web-env", "name: web-vars"} {
		if !strings.Contains(rollout, want) {
			t.Errorf("the rollout lacks %q:\n%s", want, rollout)
		}
	}
	if strings.Contains(rollout, "httpGet") {
		t.Errorf("the rollout checks HTTP:\n%s", rollout)
	}
	if !strings.Contains(p.Done, "Your app from your Dockerfile is live at https://acme.example.com.") {
		t.Errorf("done: %s", p.Done)
	}
	env := planStep(p, templates.StepComponents).Components.Env
	// PORT tells the app the port it is served on, in the template's own env.
	if len(env) != 1 || env[0].Env["PUBLIC_URL"] != "https://acme.example.com" || env[0].Env[templates.PortEnv] != "3000" {
		t.Errorf("env %+v", env)
	}
	// A preview, planned without code, sets no port.
	pv, err := shippedTemplate(t, "app").Plan(templates.PlanInput{Name: "acme", Domain: "example.com", Catalog: catalog(t), Preview: true})
	if err != nil {
		t.Fatal(err)
	}
	if e := planStep(pv, templates.StepComponents).Components.Env; len(e) != 1 || e[0].Env[templates.PortEnv] != "" {
		t.Errorf("preview env %+v", e)
	}
}

// A template that builds the team's own Dockerfile cannot wire PORT: the
// install sets it to the port the app is served on.
func TestParsePortWiringRefused(t *testing.T) {
	src, err := templatesfs.FS.ReadFile("app/template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	y := strings.Replace(string(src), "wiring:\n", "wiring:\n  web.env.PORT: \"3000\"\n", 1)
	if y == string(src) {
		t.Fatal("no wiring block")
	}
	if _, err := templates.Parse("app/template.yaml", []byte(y), recipes.BuiltinTypes); err == nil || !strings.Contains(err.Error(), "Hatchyard sets PORT to the port web is served on") {
		t.Fatalf("parse: %v", err)
	}
}

// The database option is the postgres building block, wired to the app
// through DATABASE_URL, a recorded wire.
func TestPlanAppPostgres(t *testing.T) {
	tm, p := planApp(t, "app-postgres", 8080)
	cs := planStep(p, templates.StepComponents).Components
	if len(cs.Apps) != 1 || cs.Apps[0].Recipe != "postgres" || cs.Apps[0].Component != "db" || cs.Apps[0].Config["database"] != "app" {
		t.Fatalf("apps %+v", cs.Apps)
	}
	if len(cs.Env) != 1 || cs.Env[0].Secret != "web-env" || cs.Env[0].Env["DATABASE_URL"] != "${dep.db.url}" {
		t.Fatalf("env %+v", cs.Env)
	}
	if cs.Env[0].Env[templates.PortEnv] != "8080" {
		t.Fatalf("PORT %q", cs.Env[0].Env[templates.PortEnv])
	}
	// PORT is the template's: the team's Environment cannot set it.
	if got := tm.WiredEnvNames("web"); !slices.Equal(got, []string{"DATABASE_URL", "PORT", "PUBLIC_URL"}) {
		t.Fatalf("wired names %v", got)
	}
}

// Without code, or without its port, an app is not planned; a preview of
// the form is, with the port unknown.
func TestPlanAppNeedsCode(t *testing.T) {
	tm := shippedTemplate(t, "app")
	in := templates.PlanInput{Name: "acme", Domain: "example.com", Catalog: catalog(t)}
	_, err := tm.Plan(in)
	if err == nil || err.Error() != "The app template builds your own code: send its files, or give source_repo, the https address of its public Git repository." {
		t.Fatalf("no code: %v", err)
	}
	in.Upload = true
	if _, err := tm.Plan(in); err == nil || !strings.Contains(err.Error(), "port") {
		t.Fatalf("no port: %v", err)
	}
	in.Ports = map[string]int{"web": 80}
	if _, err := tm.Plan(in); err == nil {
		t.Fatal("port 80 planned")
	}
	in = templates.PlanInput{Name: "acme", Domain: "example.com", Catalog: catalog(t), Preview: true}
	p, err := tm.Plan(in)
	if err != nil || p.Hosts["web"] != "acme.example.com" {
		t.Fatalf("preview: %v %v", p, err)
	}
	in = templates.PlanInput{Name: "acme", Domain: "example.com", Catalog: catalog(t), SourceRepo: "https://github.com/example/app", Ports: map[string]int{"web": 9000}}
	if _, err := tm.Plan(in); err != nil {
		t.Fatalf("source_repo: %v", err)
	}
}

// The agent builds the work again with the port the request carries:
// any port an app may listen on for a component whose port comes from
// the code, nothing below 1024, and no other change.
func TestWorkCarriesTheCodePort(t *testing.T) {
	tm, p := planApp(t, "app-postgres", 3000)
	w, err := templates.PlanWork(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := templates.CheckWork(tm, w, "example.com"); err != nil {
		t.Fatalf("the plan's own work refused: %v", err)
	}
	low := *w
	low.IngressPorts = []int{80}
	if err := templates.CheckWork(tm, &low, "example.com"); err == nil {
		t.Fatal("port 80 taken")
	}
	two := *w
	two.IngressPorts = []int{3000, 4000}
	if err := templates.CheckWork(tm, &two, "example.com"); err == nil {
		t.Fatal("an extra port taken")
	}
	none := *w
	none.IngressPorts = nil
	if err := templates.CheckWork(tm, &none, "example.com"); err == nil {
		t.Fatal("no port taken")
	}
	// A fixed port stays the template's.
	site := shippedTemplate(t, "website")
	sp, err := site.Plan(templates.PlanInput{Name: "acme", Domain: "example.com", Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	sw, _ := templates.PlanWork(sp)
	sw.IngressPorts = []int{9000}
	if err := templates.CheckWork(site, sw, "example.com"); err == nil {
		t.Fatal("the website's port changed")
	}
}

// A copied or uploaded repository gets only Hatchyard's files: never
// build files, and code without a Dockerfile is refused.
// FileMap reads exact paths; Misnamed finds a top-level name in another
// case, the same one every time.
func TestFileMapExactAndMisnamed(t *testing.T) {
	m := templates.FileMap{"Dockerfile": []byte("exact"), "dockerfile": []byte("lower"), "DOCKERFILE": []byte("upper"), "sub/dockerfile": nil}
	for range 20 {
		if d, _ := m.Read("Dockerfile"); string(d) != "exact" {
			t.Fatalf("read %q", d)
		}
		if n, _ := m.Misnamed("Dockerfile"); n != "DOCKERFILE" {
			t.Fatalf("misnamed %q", n)
		}
	}
	if ok, _ := (templates.FileMap{"dockerfile": nil}).Has("Dockerfile"); ok {
		t.Fatal("Has matched another case")
	}
	if n, _ := (templates.FileMap{"Dockerfile": nil, "sub/dockerfile": nil}).Misnamed("Dockerfile"); n != "" {
		t.Fatalf("misnamed %q", n)
	}
}

func TestImportFilesOwnDockerfile(t *testing.T) {
	rs := &templates.RepoStep{Import: "https://github.com/example/app", Files: map[string]string{"deploy/rollout.yaml": "r"}}
	has := func(paths ...string) func(string) (bool, error) {
		return func(p string) (bool, error) { return slices.Contains(paths, p), nil }
	}
	got, err := templates.ImportFiles(templatesfs.FS, "app", rs, has("Dockerfile"))
	if err != nil || len(got) != 1 || got[0].Path != "deploy/rollout.yaml" {
		t.Fatalf("got %v %v", got, err)
	}
	_, err = templates.ImportFiles(fstest.MapFS{}, "app", rs, has("server.js"))
	var cr *templates.CodeRefusal
	if !errors.As(err, &cr) || err.Error() != templates.NeedsDockerfileText {
		t.Fatalf("no Dockerfile: %v", err)
	}
}
