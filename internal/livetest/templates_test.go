//go:build live

// The templates live test installs two shipped templates on a fresh k3d
// cluster the size of a small server, the way a person does from the
// console, and checks what went wrong on a real 4 CPU server before:
//
//   - every app of both templates reaches Running within its time, and
//     every install request finishes on its first attempt: none fails,
//     none is handed out twice, and nothing is tried again (an app's pod
//     left Pending because the node's CPU was promised twice over, or an
//     app whose building block was not installed before it, both fail
//     here);
//   - the CPU and memory the pods ask for, against what the node has, and
//     each app's time to Running, go in the log and the job summary;
//   - how long a sleeping app takes to answer again after a visit (wake
//     time), over several wakes, as p50, p95 and the longest;
//   - how many ordinary apps fit on the node (fill_test.go): after the
//     wake time it installs light apps one at a time, as the console's app
//     page does, until a pod cannot be placed for want of CPU, memory or
//     pod slots, and projects the count onto a 4 vCPU / 12 GB server.
//     Running out of room is the expected end and does not fail the test.
//
// It goes through the same path as the console: building blocks are not
// installed up front. The test plans each template with the templates
// package, as the console does, records the apps and their values in the
// gateway over its API, and queues each step in the gateway's install
// queue; the installer agent (hatchyard agent, built from this checkout and
// running on this machine as it runs on a box) takes and runs them. The
// console's runner (internal/console/templates_run.go, templates_stack.go,
// templates_blocks.go) is followed step for step: the plan's building
// blocks first, then for an app stack each app in turn; for a template
// built from source its cluster part, its ArgoCD applications, its
// repository with the starter code, and the first build, followed in Gitea
// and ArgoCD with a key made for the install alone. Unlike the console,
// it never tries a step again: a failed step fails the test.
//
// The templates are the Marketing kit (marketing-kit: Ghost, listmonk and
// Umami, each with its own database) and the Web app (web-app-postgres),
// in that order, so the Marketing kit meets a server with no building
// blocks at all.
//
// No app of these two templates may sleep (Ghost is a website, listmonk
// and Umami keep running by their recipes, and an app built from source is
// always on), so the gateway refuses a sleep time for them. For the wake
// time the test installs one more app the way the console's app page does:
// AnythingLLM, the one shipped recipe that may sleep and needs no other
// app. Its sleep is set to 5m, the shortest the gateway takes (PATCH
// /api/apps/{id}). Each round waits until the gateway has put it to sleep
// and its pods are gone, then asks for its address as a browser does,
// once a second, from the first answer (the waker's page) until the app's
// own answer.
//
// Only where k3d differs from a box does the test do more, as the full
// live test does: Traefik counts requests per service (what hatchyard up
// sets on a box), HTTPS uses a test certificate, the stack's names lead to
// Traefik inside the cluster, the node is pointed at the registry once the
// registry is installed, and ArgoCD trusts the test's CA once it is.
//
// It needs Linux, docker, k3d and the internet, and takes about 90
// minutes, the fill's 40 at most included:
//
//	go test -tags live -timeout 175m -run '^TestLiveTemplates$' ./internal/livetest/ -v
//
// When it fails it says which step, then the app records, the install
// requests, the state of the pods and the events of the app namespaces,
// and the end of the agent's log. It shows no pod logs, which could hold
// an app's generated passwords.
//
// HATCHYARD_TEMPLATES_OUT names a folder for the result as JSON
// (templates.json).
package livetest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

const (
	tmplClusterName = "hy-templates"
	// tmplNode is the docker container of the cluster's one node.
	tmplNode = "k3d-" + tmplClusterName + "-server-0"
	// tmplBudget is the whole test's; go test's limit is 175 minutes and
	// the workflow's job stops at 185.
	tmplBudget = 165 * time.Minute

	// The install names, as a person would type them.
	kitInstall = "mk"
	webInstall = "guestbook"
	// The app that sleeps and wakes, and its sleep: the shortest the
	// gateway takes.
	wakeAppName = "wakeprobe"
	wakeRecipe  = "anythingllm"
	wakeSleep   = "5m"
	wakeRounds  = 5

	// The time limits. An app of a stack must run within appLimit of its
	// request being queued; a building block must be installed within
	// blockLimit; the web app's cluster part within clusterLimit, and its
	// first build must run within buildLimit of the push.
	appLimit     = 15 * time.Minute
	blockLimit   = 15 * time.Minute
	clusterLimit = 15 * time.Minute
	buildLimit   = 25 * time.Minute
	// sleepLimit is the sleep time, the sleeper's one-minute tick and the
	// time for the pods to stop; wakeLimit is the longest one wake may
	// take (the gateway gives up on a wake after 10 minutes).
	sleepLimit = 10 * time.Minute
	wakeLimit  = 5 * time.Minute

	// tmplRequestedBy is what the test's requests say queued them.
	tmplRequestedBy = "livetest:templates"
)

// tmplInstallGrants are the grants of a template install's own key, as
// the console gives it (templateInstallGrants in
// internal/console/templates_run.go).
var tmplInstallGrants = []string{"argocd:deploy", "argocd:read", "gitea:read", "gitea:write"}

func TestLiveTemplates(t *testing.T) {
	rep := &tmplReport{Commit: os.Getenv("GITHUB_SHA"), Date: time.Now().UTC().Format("2006-01-02")}
	// Not newLive: its summary speaks of pod logs, which this test does not
	// show. The report says which step failed.
	l := &live{t: t}
	t.Cleanup(func() { rep.finish(t, l) })
	if runtime.GOOS != "linux" {
		t.Fatalf("The templates live test runs on Linux only: it trusts its own certificate authority through SSL_CERT_FILE, which Go honours only on Linux. This machine runs %s.", runtime.GOOS)
	}
	for _, tool := range []string{"docker", "k3d"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("The templates live test needs %s on the PATH, and it is not there. Install %s, then run the test again.", tool, tool)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), tmplBudget)
	defer cancel()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	cfgDir := filepath.Join(work, "config")
	bin := filepath.Join(work, "hatchyard")
	kubeconfig := filepath.Join(work, "kubeconfig")
	caFile, certPEM, keyPEM := makeCerts(t, work)
	env := []string{"SSL_CERT_FILE=" + caFile}

	recs, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatalf("The recipes built into this checkout do not load: %v", err)
	}
	tmpls, err := templates.LoadShipped(templatesfs.FS, recs, recipes.BuiltinTypes)
	if err != nil {
		t.Fatalf("The templates built into this checkout do not load: %v", err)
	}
	requires := blockRequires(t)
	for _, n := range []string{"marketing-kit", "web-app-postgres"} {
		if tmpls[n] == nil {
			t.Fatalf("There is no shipped template named %s any more; update this test to the templates in templates/.", n)
		}
	}
	if recs[wakeRecipe] == nil {
		t.Fatalf("There is no shipped recipe named %s any more; this test wakes an app of it. Pick another recipe that may sleep and needs no other app.", wakeRecipe)
	}

	l.step("build the hatchyard program and the gateway image from this checkout", func() {
		buildLiveImages(ctx, t, root, work, bin, caFile)
	})

	var kube kubernetes.Interface
	var dyn dynamic.Interface
	var hk *cluster.Kube
	var tr *tmplRun
	var agent *agentProc
	l.step("create a fresh k3d cluster", func() {
		_ = exec.Command("k3d", "cluster", "delete", tmplClusterName).Run() // a cluster left by an earlier run
		t.Cleanup(func() {
			out, err := exec.Command("k3d", "cluster", "delete", tmplClusterName).CombinedOutput()
			if err != nil {
				t.Errorf("could not delete the k3d cluster %s: %v\n%s", tmplClusterName, err, out)
			}
		})
		run(ctx, t, root, nil, "k3d", "cluster", "create", tmplClusterName, "--port", "443:443@loadbalancer", "--port", "80:80@loadbalancer", "--wait")
		writeFile(t, kubeconfig, run(ctx, t, root, nil, "k3d", "kubeconfig", "get", tmplClusterName))
		run(ctx, t, root, nil, "k3d", "image", "import", liveImage, "-c", tmplClusterName)
		rest, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			t.Fatalf("could not read the k3d kubeconfig: %v", err)
		}
		kube = kubernetes.NewForConfigOrDie(rest)
		dyn = dynamic.NewForConfigOrDie(rest)
		if hk, err = connectCluster(kubeconfig, clusterAnswerLimit); err != nil {
			t.Fatalf("Hatchyard's own cluster client could not connect to the k3d cluster: %v", err)
		}
		// Registered after the cluster's deletion, so it runs before it.
		t.Cleanup(func() {
			if t.Failed() {
				tmplDiagnose(t, l, kube, tr, agent, rep)
			}
		})
		v, err := kube.Discovery().ServerVersion()
		if err != nil {
			t.Fatalf("could not read the cluster's Kubernetes version: %v", err)
		}
		rep.K3s = v.GitVersion
	})

	l.step("let Traefik count requests per service, as hatchyard up sets it on a box (sleeping apps read them)", func() {
		countTraefikRequests(ctx, t, kube, dyn)
	})

	l.step("serve HTTPS with the test certificate and send the stack's names to Traefik inside the cluster", func() {
		useTestCertificate(ctx, t, kube, dyn, certPEM, keyPEM)
		pointNamesAtTraefik(ctx, t, kube)
	})

	l.step("install the gateway (hatchyard up), and no building block", func() {
		upOut := run(ctx, t, work, env, bin, "up",
			"--kubeconfig", kubeconfig,
			"--domain", domain,
			"--email", "live@example.com",
			"--gateway-image", liveImage,
			"--config-dir", cfgDir)
		env = append(env, exportLines(t, upOut)...)
	})

	l.step("start the installer agent (hatchyard agent), as on a box", func() {
		agent = startAgent(t, work, env, bin)
		opKey, err := os.ReadFile(filepath.Join(cfgDir, "operator.key"))
		if err != nil {
			t.Fatalf("up did not save the operator key in %s: %v", cfgDir, err)
		}
		gw := client.New(gatewayURL, strings.TrimSpace(string(opKey)), client.WithHTTPClient(testHTTP(t, caFile, time.Minute)))
		bs, err := gw.ListBundles(ctx)
		if err != nil {
			t.Fatalf("could not list the gateway's building blocks: %v", err)
		}
		// The gateway always lists its own tool groups (apps, builds,
		// kube...); only a block from the marketplace counts as installed.
		var installed []string
		for _, b := range bs {
			if _, err := fs.Stat(bundlesfs.FS, b.Name+"/hatchyard.yaml"); err == nil {
				installed = append(installed, b.Name)
			}
		}
		if len(installed) > 0 {
			t.Fatalf("A fresh server must start with no building blocks, but the gateway lists %s.", strings.Join(installed, ", "))
		}
		tr = &tmplRun{t: t, ctx: ctx, gw: gw, kube: kube, dyn: dyn, hk: hk, caFile: caFile, rep: rep, recs: recs, requires: requires, start: time.Now()}
		// What a box does by itself that k3d does not: the node pulls
		// from the registry once it is there, and ArgoCD trusts the
		// test's CA for Gitea.
		tr.afterBlock = func(b string) {
			switch b {
			case "registry":
				t.Log("The registry is installed: pointing the k3d node at it, as hatchyard add registry does on a box it installed. The node restarts, and every pod with it.")
				pointNodeAtRegistry(ctx, t, kube, hk, tmplNode, work, caFile, cfgDir)
			case "argocd":
				t.Log("ArgoCD is installed: letting it trust the test's CA for Gitea.")
				trustCAInArgo(ctx, t, kube, hk, caFile)
			}
		}
	})

	l.step("install the Marketing kit template (marketing-kit) on a server with no building blocks: every app runs, each request on its first attempt", func() {
		l.onFailure(func() { tr.logStack(kitInstall) })
		tr.installStack(tmpls["marketing-kit"], kitInstall)
		tr.snapshot("after the Marketing kit")
	})

	var webAI *aiClient
	var webPlan *templates.Plan
	l.step("install the Web app template (web-app-postgres): its building blocks first, then its space and database, repository, first build and address", func() {
		webAI, webPlan = tr.installWebApp(tmpls["web-app-postgres"], webInstall)
	})

	l.step("release the Web app twice more, back to back: each new version takes traffic soon after its build, and the namespace quota refuses no pod", func() {
		tr.releaseBackToBack(webAI, webPlan)
	})

	l.step("both templates: every app still runs, no pod waits for room on the node, and every install request ran once and finished the first time", func() {
		tr.checkAllRunning()
		snap := tr.snapshot("after both templates")
		if len(snap.Pending) > 0 {
			t.Fatalf("Pods are waiting for room on the node, so what they run is down:\n%s\nThe pods ask for more CPU or memory than the node has: %s of %s CPU and %s of %s memory are asked for.",
				strings.Join(snap.Pending, "\n"), cores(snap.ReqCPUm+snap.PendCPUm), cores(snap.AllocCPUm), gib(snap.ReqMemB+snap.PendMemB), gib(snap.AllocMemB))
		}
		tr.checkFirstAttempts()
	})

	var wakeApp gateway.App
	l.step(fmt.Sprintf("install %s (%s) the way the console's app page does, and set its sleep to %s", wakeAppName, wakeRecipe, wakeSleep), func() {
		wakeApp = tr.installSingleApp(wakeAppName, wakeRecipe)
		if err := tr.gw.SetAppSleep(ctx, wakeApp.ID, wakeSleep); err != nil {
			t.Fatalf("The gateway did not take the sleep time %s for %s: %v", wakeSleep, wakeAppName, err)
		}
		a, err := tr.gw.App(ctx, wakeApp.ID)
		if err != nil {
			t.Fatalf("could not read %s's record: %v", wakeAppName, err)
		}
		if a.Sleep != wakeSleep {
			t.Fatalf("%s sleeps after %q, not %s (its sleep comes from: %s).", wakeAppName, a.Sleep, wakeSleep, a.SleepSource)
		}
		if len(a.Hosts) == 0 {
			t.Fatalf("%s runs but has no address, so no visit could wake it.", wakeAppName)
		}
		wakeApp = a
	})

	l.step(fmt.Sprintf("wake %s %d times: each time it sleeps, a visit starts it, and the time until its own answer is measured", wakeAppName, wakeRounds), func() {
		rep.WakeApp = wakeAppName + " (" + wakeRecipe + ")"
		hc := testHTTP(t, caFile, 15*time.Second)
		for i := 1; i <= wakeRounds; i++ {
			d := tr.wakeOnce(hc, wakeApp, i)
			rep.Wakes = append(rep.Wakes, d.Seconds())
		}
		p50, p95, top := percentiles(rep.Wakes)
		t.Logf("Wake time over %d wakes: p50 %.1fs, p95 %.1fs, longest %.1fs.", len(rep.Wakes), p50, p95, top)
	})

	l.step(fmt.Sprintf("fill the server: install light apps one at a time until the next one has no room (at most %s), and measure what they ask for and use", fillLimit), func() {
		tr.fill(wakeApp)
	})

	rep.Passed = !t.Failed()
}

// --- building and starting ---

// buildLiveImages builds the hatchyard program and the gateway image, then
// the same image trusting the test's CA, as the full live test does.
func buildLiveImages(ctx context.Context, t *testing.T, root, work, bin, caFile string) {
	t.Helper()
	run(ctx, t, root, nil, "go", "build", "-o", bin, "./cmd/hatchyard")
	run(ctx, t, root, nil, "docker", "build", "-f", "deploy/gateway/Dockerfile", "--build-arg", "VERSION=live", "-t", builtImage, ".")
	caCtx := filepath.Join(work, "ca-image")
	if err := os.MkdirAll(caCtx, 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, caFile, filepath.Join(caCtx, "live-ca.pem"))
	writeFile(t, filepath.Join(caCtx, "Dockerfile"), "FROM "+builtImage+"\nCOPY live-ca.pem /tmp/live-ca.pem\nRUN cat /tmp/live-ca.pem >> /etc/ssl/certs/ca-certificates.crt && rm /tmp/live-ca.pem\n")
	run(ctx, t, caCtx, nil, "docker", "build", "-t", liveImage, ".")
}

// blockRequires is each building block's requires, from the bundle
// catalog built into this checkout, as the console reads them.
func blockRequires(t *testing.T) map[string][]string {
	t.Helper()
	cat, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatalf("The bundles built into this checkout do not load: %v", err)
	}
	out := map[string][]string{}
	for _, n := range cat.Names() {
		m, _, err := cat.Get(n)
		if err != nil {
			t.Fatalf("The bundle %s does not load: %v", n, err)
		}
		if len(m.Requires) > 0 {
			out[n] = append([]string(nil), m.Requires...)
		}
	}
	return out
}

// countTraefikRequests turns on Traefik's request counts per service,
// behind the Service traefik-metrics, with the metrics values hatchyard up
// sets on a box (cluster.TraefikACME). Only those: the certificate
// settings would have Traefik ask Let's Encrypt for names it cannot have.
func countTraefikRequests(ctx context.Context, t *testing.T, kube kubernetes.Interface, dyn dynamic.Interface) {
	t.Helper()
	values := "metrics:\n  prometheus:\n    entryPoint: metrics\n    addServicesLabels: true\n    service:\n      enabled: true\n"
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.cattle.io/v1",
		"kind":       "HelmChartConfig",
		"metadata":   map[string]any{"name": "traefik", "namespace": "kube-system"},
		"spec":       map[string]any{"valuesContent": values},
	}}
	gvr := schema.GroupVersionResource{Group: "helm.cattle.io", Version: "v1", Resource: "helmchartconfigs"}
	// k3s registers its Helm kinds a little after the cluster is ready.
	waitFor(ctx, t, 5*time.Minute, "k3s's HelmChartConfig type to exist", func() error {
		_, err := dyn.Resource(gvr).Namespace("kube-system").Create(ctx, obj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	})
	waitFor(ctx, t, 6*time.Minute, "Traefik to restart with its request counts on the Service traefik-metrics", func() error {
		if _, err := kube.CoreV1().Services("kube-system").Get(ctx, "traefik-metrics", metav1.GetOptions{}); err != nil {
			return err
		}
		d, err := kube.AppsV1().Deployments("kube-system").Get(ctx, "traefik", metav1.GetOptions{})
		if err != nil {
			return err
		}
		want := int32(1)
		if d.Spec.Replicas != nil {
			want = *d.Spec.Replicas
		}
		// The Service comes before the Deployment in Helm's order: the
		// new settings are in only once Traefik's own arguments say so.
		args := ""
		for _, c := range d.Spec.Template.Spec.Containers {
			args += strings.Join(c.Args, " ")
		}
		if !strings.Contains(args, "addServicesLabels=true") {
			return errors.New("Traefik does not count per service yet")
		}
		if d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedReplicas != want || d.Status.AvailableReplicas != want || d.Status.Replicas != want {
			return fmt.Errorf("%d of %d Traefik pods updated and %d available", d.Status.UpdatedReplicas, want, d.Status.AvailableReplicas)
		}
		return nil
	})
}

// agentProc is the installer agent, running as on a box. Its output goes
// to a file in the test's folder; the end of it is shown on a failure.
type agentProc struct {
	cmd  *exec.Cmd
	path string
}

func startAgent(t *testing.T, work string, env []string, bin string) *agentProc {
	t.Helper()
	p := filepath.Join(work, "agent.log")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	// Not tied to the test's context: Cleanup stops it, gently first.
	cmd := exec.Command(bin, "agent")
	cmd.Dir = work
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		f.Close()
		t.Fatalf("could not start hatchyard agent: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		f.Close()
	})
	t.Logf("The installer agent runs (pid %d); its log is %s.", cmd.Process.Pid, p)
	return &agentProc{cmd: cmd, path: p}
}

// tail is the agent's last n lines, redacted.
func (a *agentProc) tail(n int) string {
	if a == nil {
		return ""
	}
	b, err := os.ReadFile(a.path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return redact(strings.Join(lines, "\n"))
}

// --- the console's runner, step for step ---

// tmplRun installs templates the way the console's runner does, through
// the gateway's API and the agent.
type tmplRun struct {
	t      *testing.T
	ctx    context.Context
	gw     *client.Client
	kube   kubernetes.Interface
	dyn    dynamic.Interface
	hk     *cluster.Kube // runs commands in pods; nil where the test has none
	caFile string
	rep    *tmplReport

	recs     map[string]*recipes.Recipe
	requires map[string][]string
	// start is when the installs began: the audit is read from then.
	start time.Time
	// queued are the ids of every request the test queued.
	queued []string
	// afterBlock is the test's own preparation once a building block is
	// installed (k3d only).
	afterBlock func(bundle string)
}

// plan plans the template for the stack as it is now, as the console's
// planTemplate does, and fails on a step that cannot run.
func (r *tmplRun) plan(tp *templates.Template, name string) *templates.Plan {
	t, ctx := r.t, r.ctx
	t.Helper()
	bs, err := r.gw.ListBundles(ctx)
	if err != nil {
		t.Fatalf("could not list the gateway's building blocks: %v", err)
	}
	apps, err := r.gw.ListApps(ctx)
	if err != nil {
		t.Fatalf("could not list the gateway's apps: %v", err)
	}
	pin := templates.PlanInput{Name: name, Domain: domain, Catalog: r.recs, Available: templates.Platform, MaxApps: gateway.DefaultMaxApps, Requires: r.requires}
	for _, b := range bs {
		pin.Installed = append(pin.Installed, b.Name)
	}
	for _, a := range apps {
		pin.Taken.Apps = append(pin.Taken.Apps, a.Name)
		pin.Taken.Hosts = append(pin.Taken.Hosts, a.Hosts...)
	}
	p, err := tp.Plan(pin)
	if err != nil {
		t.Fatalf("The %s template cannot be planned on this server: %v", tp.Name, err)
	}
	for _, st := range p.Steps {
		if st.Blocked != "" {
			t.Fatalf("The %s template's step %q cannot run: %s", tp.Name, st.Title, st.Blocked)
		}
	}
	var words []string
	for _, st := range p.Steps {
		if st.Title != "" {
			words = append(words, "  - "+st.Title)
		}
	}
	t.Logf("The plan for %s (%s):\n%s", name, tp.Name, strings.Join(words, "\n"))
	return p
}

// planBlocks are the building blocks a plan installs first.
func planBlocks(p *templates.Plan) []string {
	var out []string
	for _, st := range p.Steps {
		if st.Kind == templates.StepPlatform {
			out = append(out, st.Bundle)
		}
	}
	return out
}

// queue queues one request and remembers it.
func (r *tmplRun) queue(in gateway.InstallInput, what string) gateway.InstallRequest {
	r.t.Helper()
	in.RequestedBy = tmplRequestedBy
	q, err := r.gw.QueueInstall(r.ctx, in)
	if err != nil {
		r.t.Fatalf("The gateway did not take the request to %s: %v", what, err)
	}
	r.queued = append(r.queued, q.ID)
	r.t.Logf("Queued request %s: %s.", q.ID, what)
	return q
}

// waitRequest waits until the request is done. It fails at once when the
// request fails: the console would offer Try again, and a step that needs
// it is a failure here.
func (r *tmplRun) waitRequest(id, what string, limit time.Duration) {
	t, ctx := r.t, r.ctx
	t.Helper()
	last := ""
	waitFor(ctx, t, limit, what, func() error {
		reqs, err := r.gw.ListInstalls(ctx, 100)
		if err != nil {
			return err
		}
		for _, q := range reqs {
			if q.ID != id {
				continue
			}
			switch q.State {
			case "done":
				return nil
			case "failed":
				t.Fatalf("The request to %s failed on its first attempt. The installer said:\n%s", what, redact(lastLines(q.Message, 20)))
			case "running":
				if q.Progress != "" && q.Progress != last {
					last = q.Progress
					t.Logf("  %s: %s", what, redact(q.Progress))
				}
				return fmt.Errorf("still running (%s)", redact(q.Progress))
			}
			return errors.New("still waiting for the agent to take it")
		}
		return errors.New("the request is not among the queue's latest 100")
	})
}

// installBlock installs one building block the plan found missing, as the
// console's stepBlock does: queued once, and done once the gateway lists
// it with its tools.
func (r *tmplRun) installBlock(b string) {
	t, ctx := r.t, r.ctx
	t.Helper()
	if r.hasBlock(b) {
		t.Logf("%s is already installed.", b)
		return
	}
	start := time.Now()
	q := r.queue(gateway.InstallInput{Kind: "bundle", Action: "add", Bundle: b}, "install the building block "+b)
	r.waitRequest(q.ID, "install the building block "+b, blockLimit)
	waitFor(ctx, t, 3*time.Minute, "the gateway to list "+b+" with its tools", func() error {
		if r.hasBlock(b) {
			return nil
		}
		return errors.New("not listed yet")
	})
	r.ran(b, "building block", start)
	if r.afterBlock != nil {
		r.afterBlock(b)
	}
}

func (r *tmplRun) hasBlock(b string) bool {
	bs, err := r.gw.ListBundles(r.ctx)
	if err != nil {
		return false
	}
	for _, x := range bs {
		if x.Name == b {
			return true
		}
	}
	return false
}

// ran records an app's or a block's time to Running.
func (r *tmplRun) ran(name, what string, since time.Time) {
	d := time.Since(since).Round(time.Second)
	r.rep.Running = append(r.rep.Running, tmplRunning{Name: name, What: what, Seconds: int(d / time.Second)})
	r.t.Logf("%s (%s) runs, %s after it was queued.", name, what, d)
}

// installStack installs an app stack as the console's stackCreate and
// runner do: every app recorded with its values first, then the plan's
// building blocks, then each app in turn, each one running before the
// next is queued.
func (r *tmplRun) installStack(tp *templates.Template, name string) {
	r.t.Helper()
	p := r.plan(tp, name)
	parts := p.StackApps()
	if len(parts) == 0 {
		r.t.Fatalf("The %s template's plan has no apps.", tp.Name)
	}
	ids := map[string]string{} // component -> its app's id
	var apps []gateway.App
	for _, a := range parts {
		app := r.recordStackApp(a, ids)
		ids[a.Component] = app.ID
		apps = append(apps, app)
	}
	for _, b := range planBlocks(p) {
		r.installBlock(b)
	}
	for i, a := range parts {
		r.runApp(apps[i], a.Recipe+", part of "+tp.Title)
	}
}

// recordStackApp records one app of a stack, as the console's
// readStackOrders and recordApp do: the record, its secret settings and
// what its required credentials need. The values are made up here; a
// person types them.
func (r *tmplRun) recordStackApp(a *templates.AppStep, ids map[string]string) gateway.App {
	t, ctx := r.t, r.ctx
	t.Helper()
	rec := r.recs[a.Recipe]
	if rec == nil {
		t.Fatalf("The plan names the recipe %s, which is not shipped.", a.Recipe)
	}
	cfg := map[string]string{}
	for k, v := range a.Config {
		cfg[k] = v
	}
	if err := recipes.CheckInputs(rec, a.Size, cfg); err != nil {
		t.Fatalf("%s: the plan's settings do not fit the recipe: %v", a.App, err)
	}
	var wires []gateway.AppWire
	for _, w := range a.Wires {
		id, ok := ids[w.From]
		if !ok {
			t.Fatalf("%s takes a value from %s, which is not recorded before it.", a.App, w.From)
		}
		wires = append(wires, gateway.AppWire{To: w.To, From: id, Value: w.Value})
	}
	app, err := r.gw.CreateApp(ctx, gateway.AppInput{Name: a.App, Recipe: rec.Name, Size: a.Size, Config: cfg, CreatedBy: tmplRequestedBy, Wires: wires})
	if err != nil {
		t.Fatalf("The gateway did not record the app %s: %v", a.App, err)
	}
	r.pushValues(app, rec, a.WiredSetting, a.WiredNeed)
	return app
}

// pushValues sends an app's secret settings and the fields of the
// credentials it cannot do without, made up, as the console sends a
// person's.
func (r *tmplRun) pushValues(app gateway.App, rec *recipes.Recipe, wiredSetting, wiredNeed func(string) bool) {
	t, ctx := r.t, r.ctx
	t.Helper()
	for _, k := range rec.SecretSettings() {
		if wiredSetting != nil && wiredSetting(k) {
			continue
		}
		v := "Live-" + randomHex(t, 12)
		if err := recipes.CheckSetting(rec, k, v); err != nil {
			t.Fatalf("The made-up value for %s's setting %s does not fit its rules (%v); teach the test a value that does.", rec.Name, k, err)
		}
		if err := r.gw.PutAppCredential(ctx, app.ID, recipes.SettingsNeed+"."+k, []byte(v)); err != nil {
			t.Fatalf("The gateway did not take %s's setting %s: %v", app.Name, k, err)
		}
	}
	for need, fields := range rec.RequiredCredentialFields() {
		if need == recipes.SettingsNeed || (wiredNeed != nil && wiredNeed(need)) {
			continue
		}
		for _, f := range fields {
			if err := r.gw.PutAppCredential(ctx, app.ID, need+"."+f, []byte(fakeValue(f))); err != nil {
				t.Fatalf("The gateway did not take a value for %s's %s.%s: %v", app.Name, need, f, err)
			}
		}
	}
}

// runApp queues one app's install, as the console's stepApp does, and
// waits until its record says it runs.
func (r *tmplRun) runApp(app gateway.App, what string) {
	t, ctx := r.t, r.ctx
	t.Helper()
	start := time.Now()
	q := r.queue(gateway.InstallInput{Kind: "recipe", Action: "add", App: app.ID}, "install the app "+app.Name)
	r.waitRequest(q.ID, "install the app "+app.Name, appLimit)
	left := appLimit - time.Since(start)
	if left < time.Minute {
		left = time.Minute
	}
	waitFor(ctx, t, left, app.Name+"'s record to say it runs", func() error {
		a, err := r.gw.App(ctx, app.ID)
		if err != nil {
			return err
		}
		switch a.State {
		case "running":
			return nil
		case "needs-setup":
			t.Fatalf("%s is installed but waits for a person to finish its setup; this test needs it running.", a.Name)
		case "failed":
			t.Fatalf("%s failed: %s", a.Name, redact(a.Message))
		}
		return fmt.Errorf("it is %s: %s", a.State, redact(a.Message))
	})
	if d := time.Since(start); d > appLimit {
		t.Fatalf("%s took %s to run, more than its %s.", app.Name, d.Round(time.Second), appLimit)
	}
	r.ran(app.Name, what, start)
}

// installSingleApp orders one app the way the console's app page does:
// size small, its values, then its install request.
func (r *tmplRun) installSingleApp(name, recipe string) gateway.App {
	t, ctx := r.t, r.ctx
	t.Helper()
	rec := r.recs[recipe]
	if err := recipes.CheckInputs(rec, "small", map[string]string{}); err != nil {
		t.Fatalf("%s cannot be ordered at size small: %v", recipe, err)
	}
	app, err := r.gw.CreateApp(ctx, gateway.AppInput{Name: name, Recipe: recipe, Size: "small", CreatedBy: tmplRequestedBy})
	if err != nil {
		t.Fatalf("The gateway did not record the app %s: %v", name, err)
	}
	r.pushValues(app, rec, nil, nil)
	r.runApp(app, recipe+", for the wake time")
	a, err := r.gw.App(ctx, app.ID)
	if err != nil {
		t.Fatalf("could not read %s's record: %v", name, err)
	}
	return a
}

// installWebApp installs a template built from source, as the console's
// templateCreate and runner do: the record, the plan's building blocks,
// the cluster part (one template request), the ArgoCD applications, the
// repository with the starter code (whose push starts the build), then the
// wait for the first build to run. Last, the app must answer at its
// address.
func (r *tmplRun) installWebApp(tp *templates.Template, name string) (*aiClient, *templates.Plan) {
	t, ctx := r.t, r.ctx
	t.Helper()
	p := r.plan(tp, name)
	work, err := templates.PlanWork(p)
	if err != nil {
		t.Fatalf("The plan could not be made ready for the workspace: %v", err)
	}
	app, err := r.gw.CreateApp(ctx, gateway.AppInput{Name: name, Template: tp.Name, CreatedBy: tmplRequestedBy})
	if err != nil {
		t.Fatalf("The gateway did not record the install %s: %v", name, err)
	}
	// The template's inputs all have defaults, which the console leaves to
	// the template; it has no credentials.
	for _, b := range planBlocks(p) {
		r.installBlock(b)
	}

	start := time.Now()
	q := r.queue(gateway.InstallInput{Kind: "template", Action: "add", App: app.ID, Template: work}, "prepare "+name+"'s space, its database and its address")
	r.waitRequest(q.ID, "prepare "+name+"'s space, its database and its address", clusterLimit)
	r.ran(name+" (space and database)", tp.Title+": the cluster part", start)

	key := r.installKey(name)
	ai := newAI(t, r.caFile, key)
	for _, st := range p.Steps {
		if st.Kind != templates.StepDeploy {
			continue
		}
		d := st.Deploy
		if _, _, err := ai.call(ctx, "argocd.app_create", map[string]any{"name": d.App, "repo_url": d.RepoURL, "path": d.Path,
			"namespace": d.Namespace, "project": d.Project, "source_repo": d.SourceRepo}); err != nil {
			t.Fatalf("ArgoCD did not take the application %s: %v", d.App, err)
		}
		t.Logf("ArgoCD deploys %s from %s.", d.App, d.RepoURL)
	}
	sha := r.pushStarter(ai, p)
	pushed := time.Now()
	for _, st := range p.Steps {
		if st.Kind != templates.StepBuild {
			continue
		}
		r.waitBuild(ai, p, st.Build, sha)
	}
	for comp, host := range p.Hosts {
		url := "https://" + host + "/"
		for _, c := range tp.Components {
			if c.Name == comp && c.Health != nil && c.Health.Path != "" {
				url = "https://" + host + c.Health.Path
			}
		}
		hc := testHTTP(t, r.caFile, 15*time.Second)
		waitFor(ctx, t, 3*time.Minute, name+"'s "+comp+" to answer at "+url, func() error {
			code, body, err := httpsGet(ctx, hc, url)
			if err != nil {
				return err
			}
			if code != http.StatusOK {
				return fmt.Errorf("it answers %d: %s", code, truncate(body, 200))
			}
			return nil
		})
	}
	r.ran(name, tp.Title+": first build, from the push to its answer", pushed)
	r.ran(name+" (all of it)", tp.Title+": from its cluster part to its answer", start)
	return ai, p
}

// installKey makes the install's own key, as the console's installKey
// does: only the grants its steps need, of the blocks the gateway has.
func (r *tmplRun) installKey(name string) string {
	t, ctx := r.t, r.ctx
	t.Helper()
	bs, err := r.gw.ListBundles(ctx)
	if err != nil {
		t.Fatalf("could not list the gateway's building blocks: %v", err)
	}
	have := map[string]bool{}
	for _, b := range bs {
		for sc := range b.Scopes {
			have[b.Name+":"+sc] = true
		}
	}
	var grants []string
	for _, g := range tmplInstallGrants {
		if have[g] {
			grants = append(grants, g)
		}
	}
	keyName := "tmpl-" + name + "-" + randomHex(t, 3)
	plain, _, err := r.gw.CreateKeyExpiring(ctx, keyName, grants, 2*time.Hour)
	if err != nil {
		t.Fatalf("The gateway did not make the install's key: %v", err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = r.gw.RevokeKey(c, keyName)
	})
	return plain
}

// pushStarter creates the repository and pushes the template's starter
// code with the files Hatchyard adds, as the console's stepRepo does, and
// returns the commit.
func (r *tmplRun) pushStarter(ai *aiClient, p *templates.Plan) string {
	t, ctx := r.t, r.ctx
	t.Helper()
	var rs *templates.RepoStep
	for _, st := range p.Steps {
		if st.Kind == templates.StepRepo {
			rs = st.Repo
		}
	}
	if rs == nil || rs.Starter == "" {
		t.Fatalf("The plan has no repository with starter code.")
	}
	full := rs.Org + "/" + rs.Name
	if _, _, err := ai.call(ctx, "gitea.create_org_repo", map[string]any{"org": rs.Org,
		"body": map[string]any{"name": rs.Name, "private": true, "auto_init": true, "default_branch": "main",
			"description": "Starter code of the " + p.Template + " template (live test)"}}); err != nil {
		t.Fatalf("Gitea did not create the repository %s: %v", full, err)
	}
	files := map[string][]byte{}
	root := path.Join(p.Template, rs.Starter)
	err := fs.WalkDir(templatesfs.FS, root, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(templatesfs.FS, name)
		if err != nil {
			return err
		}
		files[strings.TrimPrefix(name, root+"/")] = data
		return nil
	})
	if err != nil {
		t.Fatalf("could not read the template's starter code: %v", err)
	}
	for name, content := range rs.Files {
		files[name] = []byte(content)
	}
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var changes []map[string]any
	for _, n := range names {
		op := map[string]any{"operation": "create", "path": n, "content": base64.StdEncoding.EncodeToString(files[n])}
		if n == "README.md" {
			// Gitea made one; the starter's replaces it.
			if _, cur, err := ai.call(ctx, "gitea.repo_get_contents", map[string]any{"owner": rs.Org, "repo": rs.Name, "filepath": "README.md", "ref": "main"}); err == nil {
				if sha, ok := cur["sha"].(string); ok {
					op["operation"], op["sha"] = "update", sha
				}
			}
		}
		changes = append(changes, op)
	}
	_, out, err := ai.call(ctx, "gitea.repo_change_files", map[string]any{"owner": rs.Org, "repo": rs.Name,
		"body": map[string]any{"files": changes, "branch": "main", "message": "Starter code from the " + p.Template + " template"}})
	if err != nil {
		t.Fatalf("Gitea did not take the starter code: %v", err)
	}
	c, _ := out["commit"].(map[string]any)
	sha, _ := c["sha"].(string)
	if len(sha) != 40 {
		t.Fatalf("Gitea took the starter code but did not say which commit it made: %s", truncate(fmt.Sprint(out), 300))
	}
	t.Logf("Pushed the starter code to %s as %s; the push starts the build.", full, sha[:12])
	return sha
}

// waitBuild follows the first build as the console's stepBuild does: the
// commit's build status in Gitea, then ArgoCD running that commit,
// Healthy and Synced. A failed build or audit fails at once.
func (r *tmplRun) waitBuild(ai *aiClient, p *templates.Plan, b *templates.BuildStep, sha string) {
	t, ctx := r.t, r.ctx
	t.Helper()
	owner, repo, _ := strings.Cut(b.Repo, "/")
	app := b.App
	for _, st := range p.Steps {
		if st.Kind == templates.StepDeploy && st.Deploy.Component == b.Component {
			app = st.Deploy.App
		}
	}
	built := false
	last := ""
	waitFor(ctx, t, buildLimit, "the first build of "+b.Component+" to run in "+app, func() error {
		sleep(ctx, 7*time.Second) // waitFor looks every 3s; the build takes minutes
		if !built {
			_, out, err := ai.call(ctx, "gitea.repo_get_combined_status_by_ref", map[string]any{"owner": owner, "repo": repo, "ref": sha})
			if err != nil {
				return err
			}
			audit, auditWhy := commitStatus(out, "hatchyard/audit")
			build, buildWhy := commitStatus(out, "hatchyard/build-"+b.Component)
			if build == "" {
				build, buildWhy = commitStatus(out, "hatchyard/build")
			}
			if build+buildWhy != last {
				last = build + buildWhy
				t.Logf("  build of %s: %s %s", b.Component, build, buildWhy)
			}
			switch {
			case audit == "failure" || audit == "error":
				t.Fatalf("The security check of %s failed: %s", b.Repo, auditWhy)
			case build == "failure" || build == "error":
				t.Fatalf("The first build of %s failed: %s", b.Repo, buildWhy)
			case build == "success":
				built = true
			default:
				return fmt.Errorf("the build is %q", build)
			}
		}
		_, out, err := ai.call(ctx, "argocd.app_get", map[string]any{"name": app})
		if err != nil {
			return err
		}
		meta, _ := out["metadata"].(map[string]any)
		notes, _ := meta["annotations"].(map[string]any)
		status, _ := out["status"].(map[string]any)
		health, _ := status["health"].(map[string]any)
		syncSt, _ := status["sync"].(map[string]any)
		h, _ := health["status"].(string)
		sy, _ := syncSt["status"].(string)
		deployed, _ := notes["hatchyard.dev/deployed-sha"].(string)
		if deployed == sha && h == "Healthy" && sy == "Synced" {
			return nil
		}
		return fmt.Errorf("ArgoCD runs %q, %s and %s", deployed, h, sy)
	})
}

// commitStatus is one commit status context's state and description.
func commitStatus(out map[string]any, context string) (string, string) {
	list, _ := out["statuses"].([]any)
	for _, x := range list {
		st, _ := x.(map[string]any)
		if c, _ := st["context"].(string); c == context {
			state, _ := st["status"].(string)
			if state == "" {
				state, _ = st["state"].(string)
			}
			desc, _ := st["description"].(string)
			return state, desc
		}
	}
	return "", ""
}

// checkAllRunning fails unless every app the gateway knows runs.
func (r *tmplRun) checkAllRunning() {
	t, ctx := r.t, r.ctx
	t.Helper()
	apps, err := r.gw.ListApps(ctx)
	if err != nil {
		t.Fatalf("could not list the gateway's apps: %v", err)
	}
	var bad []string
	for _, a := range apps {
		t.Logf("app %s (%s%s): %s %s", a.Name, a.Recipe, a.Template, a.State, redact(a.Message))
		if a.Template == "" && a.State != "running" {
			bad = append(bad, fmt.Sprintf("%s is %s: %s", a.Name, a.State, redact(a.Message)))
		}
	}
	if len(bad) > 0 {
		t.Fatalf("Not every app runs after both templates:\n%s", strings.Join(bad, "\n"))
	}
}

// checkFirstAttempts fails unless every install request since the start
// finished the first time: none failed, the agent was handed each one
// once, and no lease ran out (which hands a request out again).
func (r *tmplRun) checkFirstAttempts() {
	t, ctx := r.t, r.ctx
	t.Helper()
	reqs, err := r.gw.ListInstalls(ctx, 100)
	if err != nil {
		t.Fatalf("could not list the install requests: %v", err)
	}
	opKey := ""
	mine := map[string]bool{}
	for _, id := range r.queued {
		mine[id] = true
	}
	var bad []string
	for _, q := range reqs {
		if q.CreatedAt.Before(r.start) {
			continue
		}
		if mine[q.ID] {
			opKey = q.KeyName
		}
		if q.State != "done" {
			bad = append(bad, fmt.Sprintf("request %s (%s %s%s) is %s: %s", q.ID, q.Action, q.Bundle, q.App, q.State, redact(lastLines(q.Message, 3))))
		}
		if !mine[q.ID] {
			bad = append(bad, fmt.Sprintf("request %s (%s %s%s) was queued by %s, not by the test: something tried again", q.ID, q.Action, q.Bundle, q.App, q.RequestedBy))
		}
	}
	if opKey == "" {
		t.Fatalf("None of the test's %d requests is among the queue's latest 100.", len(r.queued))
	}
	calls, err := r.gw.Calls(ctx, gateway.CallFilter{KeyName: opKey, Since: r.start, Limit: 1000})
	if err != nil {
		t.Fatalf("could not read the gateway's activity: %v", err)
	}
	handed := map[string]int{}
	for _, c := range calls {
		switch c.Tool {
		case "installs.expire":
			bad = append(bad, "a request's lease ran out and it was handed out again: "+c.ArgsSummary)
		case "installs.next":
			for _, id := range r.queued {
				if strings.Contains(c.ArgsSummary, `"id":"`+id+`"`) {
					handed[id]++
				}
			}
		}
	}
	for _, id := range r.queued {
		if handed[id] > 1 {
			bad = append(bad, fmt.Sprintf("request %s was handed to the agent %d times", id, handed[id]))
		}
	}
	if len(bad) > 0 {
		t.Fatalf("Not every install request finished on its first attempt:\n%s", strings.Join(bad, "\n"))
	}
	t.Logf("All %d install requests finished on their first attempt.", len(r.queued))
}

// logStack logs the records of a stack's apps, for a failure.
func (r *tmplRun) logStack(install string) {
	apps, err := r.gw.ListApps(context.Background())
	if err != nil {
		return
	}
	for _, a := range apps {
		if strings.HasPrefix(a.Name, install+"-") {
			r.t.Logf("---- app %s (%s %s): %s: %s", a.Name, a.Recipe, a.RecipeVersion, a.State, redact(a.Message))
		}
	}
}

// --- wake time ---

// wakeOnce waits until the app sleeps and its pods are gone, then asks
// for its address as a browser does, once a second, and returns the time
// from the first request to the app's own answer. The first answer must
// be the waker's page.
func (r *tmplRun) wakeOnce(hc *http.Client, app gateway.App, round int) time.Duration {
	t, ctx := r.t, r.ctx
	t.Helper()
	asleep := time.Now()
	r.waitAsleep(app, fmt.Sprintf("round %d", round))
	t.Logf("Round %d: %s sleeps (%s after the last visit) and its pods are gone.", round, app.Name, time.Since(asleep).Round(time.Second))
	url := "https://" + app.Hosts[0] + "/"
	start := time.Now()
	for i := 0; ; i++ {
		code, waker, err := wakeGet(ctx, hc, url)
		switch {
		case i == 0 && !waker:
			why := fmt.Sprintf("answered %d", code)
			if err != nil {
				why = err.Error()
			}
			t.Fatalf("While %s slept, its address did not answer with the waker's page (it %s): a visit could not wake it.", app.Name, why)
		case err == nil && !waker && code < 500:
			d := time.Since(start)
			t.Logf("Round %d: %s answered %d %.1fs after the first visit.", round, app.Name, code, d.Seconds())
			waitFor(ctx, t, 2*time.Minute, app.Name+"'s record to say it runs again", func() error {
				a, err := r.gw.App(ctx, app.ID)
				if err != nil {
					return err
				}
				if a.State != "running" {
					return fmt.Errorf("it is %s", a.State)
				}
				return nil
			})
			return d
		}
		if time.Since(start) > wakeLimit {
			t.Fatalf("%s did not answer within %s of a visit while asleep (last: %d, %v).", app.Name, wakeLimit, code, err)
		}
		sleep(ctx, time.Second)
	}
}

// wakeGet asks for url as a browser does and says whether the answer is
// the waker's (503 with Retry-After, the "Starting" page).
func wakeGet(ctx context.Context, hc *http.Client, url string) (int, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, false, err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := hc.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	waker := resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "" &&
		(bytes.Contains(body, []byte("<title>Starting ")) || bytes.Contains(body, []byte("is starting")))
	return resp.StatusCode, waker, nil
}

// percentiles are the nearest-rank p50 and p95, and the largest, of xs.
func percentiles(xs []float64) (p50, p95, top float64) {
	if len(xs) == 0 {
		return 0, 0, 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	rank := func(q float64) float64 {
		i := int(math.Ceil(q*float64(len(s)))) - 1
		return s[max(0, min(i, len(s)-1))]
	}
	return rank(0.50), rank(0.95), s[len(s)-1]
}

// --- CPU and memory ---

// tmplSnapshot is what the pods ask for against what the node has.
type tmplSnapshot struct {
	When string `json:"when"`
	// AllocCPUm and AllocMemB are the nodes' allocatable CPU (millicores)
	// and memory (bytes).
	AllocCPUm int64 `json:"allocatable_cpu_m"`
	AllocMemB int64 `json:"allocatable_memory_bytes"`
	// ReqCPUm and ReqMemB are the requests of the pods placed on a node;
	// PendCPUm and PendMemB those of the pods waiting for one.
	ReqCPUm  int64 `json:"requested_cpu_m"`
	ReqMemB  int64 `json:"requested_memory_bytes"`
	PendCPUm int64 `json:"pending_cpu_m"`
	PendMemB int64 `json:"pending_memory_bytes"`
	// Pending says, per waiting pod, why it waits.
	Pending     []string    `json:"pending,omitempty"`
	Namespaces  []tmplNSUse `json:"namespaces"`
	PodsRunning int         `json:"pods"`
}

// tmplNSUse is one namespace's requests.
type tmplNSUse struct {
	Namespace string `json:"namespace"`
	Pods      int    `json:"pods"`
	CPUm      int64  `json:"cpu_m"`
	MemB      int64  `json:"memory_bytes"`
}

// snapshot reads the node and the pods' requests, logs them and keeps
// them for the summary.
func (r *tmplRun) snapshot(when string) tmplSnapshot {
	s, err := takeSnapshot(r.ctx, r.kube, when)
	if err != nil {
		r.t.Fatalf("could not read the cluster's CPU and memory: %v", err)
	}
	r.rep.Resources = append(r.rep.Resources, s)
	r.t.Logf("CPU and memory %s:\n%s", when, s.text())
	return s
}

func takeSnapshot(ctx context.Context, kube kubernetes.Interface, when string) (tmplSnapshot, error) {
	s := tmplSnapshot{When: when}
	nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	for _, n := range nodes.Items {
		s.AllocCPUm += n.Status.Allocatable.Cpu().MilliValue()
		s.AllocMemB += n.Status.Allocatable.Memory().Value()
	}
	pods, err := kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	byNS := map[string]*tmplNSUse{}
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		cpu, mem := podRequests(p)
		if p.Spec.NodeName == "" {
			s.PendCPUm += cpu
			s.PendMemB += mem
			why := "not placed on a node yet"
			for _, c := range p.Status.Conditions {
				if c.Type == corev1.PodScheduled && c.Status != corev1.ConditionTrue && c.Message != "" {
					why = c.Reason + ": " + c.Message
				}
			}
			s.Pending = append(s.Pending, fmt.Sprintf("%s/%s asks for %s CPU and %s: %s", p.Namespace, p.Name, cores(cpu), gib(mem), why))
			continue
		}
		s.ReqCPUm += cpu
		s.ReqMemB += mem
		s.PodsRunning++
		u := byNS[p.Namespace]
		if u == nil {
			u = &tmplNSUse{Namespace: p.Namespace}
			byNS[p.Namespace] = u
		}
		u.Pods++
		u.CPUm += cpu
		u.MemB += mem
	}
	for _, u := range byNS {
		s.Namespaces = append(s.Namespaces, *u)
	}
	sort.Slice(s.Namespaces, func(i, j int) bool {
		if s.Namespaces[i].CPUm != s.Namespaces[j].CPUm {
			return s.Namespaces[i].CPUm > s.Namespaces[j].CPUm
		}
		return s.Namespaces[i].Namespace < s.Namespaces[j].Namespace
	})
	sort.Strings(s.Pending)
	return s, nil
}

// podRequests is what a pod asks the scheduler for: the larger of its
// containers' sum and its largest init container, plus its overhead.
func podRequests(p corev1.Pod) (cpuM, memB int64) {
	var cpu, mem, initCPU, initMem int64
	for _, c := range p.Spec.Containers {
		cpu += c.Resources.Requests.Cpu().MilliValue()
		mem += c.Resources.Requests.Memory().Value()
	}
	for _, c := range p.Spec.InitContainers {
		initCPU = max(initCPU, c.Resources.Requests.Cpu().MilliValue())
		initMem = max(initMem, c.Resources.Requests.Memory().Value())
	}
	cpu, mem = max(cpu, initCPU), max(mem, initMem)
	if o := p.Spec.Overhead; o != nil {
		if q, ok := o[corev1.ResourceCPU]; ok {
			cpu += q.MilliValue()
		}
		if q, ok := o[corev1.ResourceMemory]; ok {
			mem += q.Value()
		}
	}
	return cpu, mem
}

func cores(m int64) string { return fmt.Sprintf("%.2f", float64(m)/1000) }

func gib(b int64) string { return fmt.Sprintf("%.2f GiB", float64(b)/float64(1<<30)) }

func pct(part, whole int64) string {
	if whole <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", 100*float64(part)/float64(whole))
}

// text is the snapshot as lines for the log.
func (s tmplSnapshot) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "  node allocatable: %s CPU, %s\n", cores(s.AllocCPUm), gib(s.AllocMemB))
	fmt.Fprintf(&b, "  asked for by the %d placed pods: %s CPU (%s), %s (%s)\n", s.PodsRunning, cores(s.ReqCPUm), pct(s.ReqCPUm, s.AllocCPUm), gib(s.ReqMemB), pct(s.ReqMemB, s.AllocMemB))
	fmt.Fprintf(&b, "  asked for by pods waiting for room: %s CPU, %s\n", cores(s.PendCPUm), gib(s.PendMemB))
	for _, u := range s.Namespaces {
		fmt.Fprintf(&b, "    %-28s %2d pods  %s CPU  %s\n", u.Namespace, u.Pods, cores(u.CPUm), gib(u.MemB))
	}
	for _, p := range s.Pending {
		fmt.Fprintf(&b, "  waiting: %s\n", p)
	}
	return b.String()
}

// --- the report ---

// tmplReport is what the run keeps: the job summary, and as JSON.
type tmplReport struct {
	Date      string         `json:"date"`
	Commit    string         `json:"commit,omitempty"`
	K3s       string         `json:"k3s,omitempty"`
	Passed    bool           `json:"passed"`
	FailedAt  string         `json:"failed_at,omitempty"`
	Running   []tmplRunning  `json:"time_to_running"`
	Resources []tmplSnapshot `json:"resources"`
	WakeApp   string         `json:"wake_app,omitempty"`
	Wakes     []float64      `json:"wake_seconds"`
	Fill      *tmplFill      `json:"fill,omitempty"`
}

// tmplRunning is one app's (or block's) time to Running.
type tmplRunning struct {
	Name    string `json:"name"`
	What    string `json:"what"`
	Seconds int    `json:"seconds"`
}

// finish writes the report to the log, the job summary and
// $HATCHYARD_TEMPLATES_OUT/templates.json.
func (rep *tmplReport) finish(t *testing.T, l *live) {
	rep.Passed = !t.Failed()
	if !rep.Passed {
		rep.FailedAt = l.where()
	}
	md := rep.markdown()
	t.Log("\n" + md)
	if !rep.Passed && os.Getenv("GITHUB_ACTIONS") == "true" {
		esc := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
		fmt.Printf("::error title=Templates live test failed::%s\n", esc.Replace("The templates live test failed at "+rep.FailedAt+". The reason is in the test log at the line \"==== FAILED\"."))
	}
	if p := os.Getenv("GITHUB_STEP_SUMMARY"); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
			fmt.Fprintln(f, md)
			f.Close()
		}
	}
	if dir := os.Getenv("HATCHYARD_TEMPLATES_OUT"); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Logf("could not make %s: %v", dir, err)
			return
		}
		b, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(filepath.Join(dir, "templates.json"), append(b, '\n'), 0o644); err != nil {
			t.Logf("could not write the result: %v", err)
		}
	}
}

func (rep *tmplReport) markdown() string {
	var b strings.Builder
	result := "passed"
	if !rep.Passed {
		result = "FAILED at " + strings.ReplaceAll(rep.FailedAt, "|", "/")
	}
	fmt.Fprintf(&b, "### Templates live test: %s\n\n", result)
	fmt.Fprintf(&b, "Marketing kit and Web app on a fresh k3d cluster (k3s %s), building blocks installed on demand.\n\n", rep.K3s)
	b.WriteString("#### Time to Running\n\n| App | What | Time |\n|---|---|---|\n")
	if len(rep.Running) == 0 {
		b.WriteString("| - | nothing ran | - |\n")
	}
	for _, r := range rep.Running {
		fmt.Fprintf(&b, "| %s | %s | %s |\n", r.Name, r.What, (time.Duration(r.Seconds) * time.Second).String())
	}
	b.WriteString("\n#### CPU and memory asked for, against the node\n\n")
	if len(rep.Resources) == 0 {
		b.WriteString("Not read: the test stopped before.\n")
	}
	for _, s := range rep.Resources {
		fmt.Fprintf(&b, "**%s**\n\n| | CPU | Memory |\n|---|---|---|\n", s.When)
		fmt.Fprintf(&b, "| Node allocatable | %s | %s |\n", cores(s.AllocCPUm), gib(s.AllocMemB))
		fmt.Fprintf(&b, "| Asked for by %d placed pods | %s (%s) | %s (%s) |\n", s.PodsRunning, cores(s.ReqCPUm), pct(s.ReqCPUm, s.AllocCPUm), gib(s.ReqMemB), pct(s.ReqMemB, s.AllocMemB))
		fmt.Fprintf(&b, "| Asked for by pods waiting for room | %s | %s |\n\n", cores(s.PendCPUm), gib(s.PendMemB))
		b.WriteString("<details><summary>By namespace</summary>\n\n| Namespace | Pods | CPU | Memory |\n|---|---|---|---|\n")
		for _, u := range s.Namespaces {
			fmt.Fprintf(&b, "| %s | %d | %s | %s |\n", u.Namespace, u.Pods, cores(u.CPUm), gib(u.MemB))
		}
		b.WriteString("\n</details>\n\n")
		for _, p := range s.Pending {
			fmt.Fprintf(&b, "- Waiting: %s\n", strings.ReplaceAll(p, "|", "/"))
		}
		if len(s.Pending) > 0 {
			b.WriteString("\n")
		}
	}
	b.WriteString("#### Wake time\n\n")
	if len(rep.Wakes) == 0 {
		b.WriteString("Not measured: the test stopped before.\n")
		return b.String()
	}
	p50, p95, top := percentiles(rep.Wakes)
	var each []string
	for _, w := range rep.Wakes {
		each = append(each, fmt.Sprintf("%.1fs", w))
	}
	fmt.Fprintf(&b, "%s, asleep after %s without a visit; from the first request (the waker's page) to the app's own answer, %d wakes.\n\n", rep.WakeApp, wakeSleep, len(rep.Wakes))
	fmt.Fprintf(&b, "| p50 | p95 | Longest |\n|---|---|---|\n| %.1fs | %.1fs | %.1fs |\n\nEach: %s\n", p50, p95, top, strings.Join(each, ", "))
	if rep.Fill != nil {
		b.WriteString("\n" + rep.Fill.markdown())
	}
	return b.String()
}

// --- a failure ---

// tmplDiagnose shows why the test failed, without secrets: the step, the
// app records and install requests, the pods that are not running well,
// every pod and event of the app namespaces, the warning events, and the
// end of the agent's log. No pod logs: an app's could hold its passwords.
func tmplDiagnose(t *testing.T, l *live, kube kubernetes.Interface, r *tmplRun, agent *agentProc, rep *tmplReport) {
	t.Logf("==== FAILED at %s. What the stack looked like:", l.where())
	for _, f := range l.extra {
		f()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if s, err := takeSnapshot(ctx, kube, "at the failure"); err == nil {
		rep.Resources = append(rep.Resources, s)
		t.Logf("---- CPU and memory at the failure:\n%s", s.text())
	}
	if r != nil {
		if apps, err := r.gw.ListApps(ctx); err == nil {
			t.Log("---- app records:")
			for _, a := range apps {
				t.Logf("app %s (%s%s %s) in %s: %s: %s", a.Name, a.Recipe, a.Template, a.RecipeVersion, a.Namespace, a.State, redact(a.Message))
			}
		}
		if reqs, err := r.gw.ListInstalls(ctx, 50); err == nil {
			t.Log("---- install requests, newest first:")
			for _, q := range reqs {
				t.Logf("request %s: %s %s %s%s: %s %s\n%s", q.ID, q.Kind, q.Action, q.Bundle, q.App, q.State, redact(q.Progress), indent(redact(lastLines(q.Message, 12))))
			}
		}
		// Counts only. An app that gets no database connection
		// crash-loops, and its log is not shown here (it may hold secrets).
		r.logSharedPG(ctx, "at the failure")
	}
	pods, err := kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err == nil {
		t.Log("---- pods of the app namespaces, and every pod elsewhere that is not running well:")
		for _, p := range pods.Items {
			if !appNamespace(p.Namespace) && podHealthy(p) {
				continue
			}
			t.Log(podLine(p))
		}
	}
	events, err := kube.CoreV1().Events("").List(ctx, metav1.ListOptions{})
	if err == nil {
		when := func(e corev1.Event) time.Time {
			if !e.LastTimestamp.IsZero() {
				return e.LastTimestamp.Time
			}
			return e.EventTime.Time
		}
		var keep []corev1.Event
		for _, e := range events.Items {
			if appNamespace(e.Namespace) || e.Type == corev1.EventTypeWarning {
				keep = append(keep, e)
			}
		}
		sort.Slice(keep, func(i, j int) bool { return when(keep[i]).Before(when(keep[j])) })
		if len(keep) > 120 {
			keep = keep[len(keep)-120:]
		}
		t.Logf("---- the last %d events of the app namespaces, and warnings elsewhere:", len(keep))
		for _, e := range keep {
			t.Logf("%s %s %s %s/%s %s: %s (x%d)", when(e).UTC().Format("15:04:05"), e.Type, e.Reason, e.InvolvedObject.Namespace, e.InvolvedObject.Kind, e.InvolvedObject.Name, redact(e.Message), e.Count)
		}
	}
	if tail := agent.tail(80); tail != "" {
		t.Logf("---- the end of the installer agent's log:\n%s", tail)
	}
}

// appNamespace reports whether ns holds apps: an app's own, or the shared
// databases'.
func appNamespace(ns string) bool {
	return strings.HasPrefix(ns, "app-") || ns == "hatchyard-data"
}

func podHealthy(p corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded {
		return true
	}
	if p.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, cs := range p.Status.ContainerStatuses {
		if !cs.Ready {
			return false
		}
	}
	return true
}

// podLine is a pod's state in one line: phase, why it is not placed, and
// each container's state. It names no value of the pod's.
func podLine(p corev1.Pod) string {
	var parts []string
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status != corev1.ConditionTrue {
			parts = append(parts, "not placed: "+c.Reason+" "+c.Message)
		}
	}
	all := append(append([]corev1.ContainerStatus(nil), p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...)
	for _, cs := range all {
		s := fmt.Sprintf("%s ready=%v restarts=%d", cs.Name, cs.Ready, cs.RestartCount)
		if w := cs.State.Waiting; w != nil {
			s += " waiting: " + w.Reason
		}
		if term := cs.State.Terminated; term != nil {
			s += fmt.Sprintf(" exited: %d %s", term.ExitCode, term.Reason)
		}
		if term := cs.LastTerminationState.Terminated; term != nil {
			s += fmt.Sprintf(" last exit: %d %s", term.ExitCode, term.Reason)
		}
		parts = append(parts, s)
	}
	cpu, mem := podRequests(p)
	return fmt.Sprintf("pod %s/%s %s (asks %s CPU, %s): %s", p.Namespace, p.Name, p.Status.Phase, cores(cpu), gib(mem), redact(strings.Join(parts, "; ")))
}

func indent(s string) string {
	if s == "" {
		return ""
	}
	return "    " + strings.ReplaceAll(s, "\n", "\n    ")
}
