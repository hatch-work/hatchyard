//go:build live

// The gVisor test installs one shipped recipe on a throwaway k3d cluster
// whose app pods run under gVisor, the sandbox every customer pod runs in
// on a shared server (docs/superpowers/specs/2026-12-08-shared-servers-design.md,
// phase 0). Only the recipes that pass it may be offered on shared servers.
//
// How gVisor gets onto k3d: k3s runs its own containerd inside the k3d
// node, so the test mounts the runsc binary, its containerd shim
// (containerd-shim-runsc-v1) and its helper folder (gvisor-bin) into the
// node, and adds a containerd config template that keeps k3s's own config
// ({{ template "base" . }}) and registers the runtime handler runsc. Then
// it creates the RuntimeClass gvisor (handler runsc) and proves a pod in
// it really runs in gVisor: its dmesg is gVisor's.
//
// How the app's pods get onto gVisor, without changing the engine: the
// engine is given the cluster through a wrapper whose Apply sets
// runtimeClassName: gvisor in every pod template it applies into an app
// namespace (app-*): Deployments, StatefulSets, DaemonSets, Argo Rollouts,
// Jobs, CronJobs and bare Pods, the app's and those of the dependencies it
// runs itself. The shared databases (namespace hatchyard-data) stay on
// runc: on a shared server they are ours, not the customer's. A
// ValidatingAdmissionPolicy then refuses any pod in an app namespace that
// is not in the gvisor class, so nothing the wrapper missed can quietly
// start on runc; such a pod shows as a warning event in the result.
//
// The recipe passes when it reaches Running and answers its check as the
// apps smoke test defines it (TestLiveAppsSmoke's install, first-run setup
// and address steps), with every pod of the app under gVisor. The result
// records the time to Running, the app's memory (the pods' working set,
// read from their cgroups on the node) under gVisor and, when there is
// time, under runc after a fresh install without the sandbox, and on a
// failure the pods' states and the namespace's warning events. Pod logs
// are never kept: they may hold secrets.
//
// The first-run setup reaches the app's pod the way the agent does on a
// server: at the pod's address, from the node (port-forward cannot enter
// gVisor's sandbox). The node is a Docker container here, so the test runs
// its own binary as a relay inside the node's network namespace, through
// sudo nsenter (gvisor_dial_test.go).
//
// Run it by hand for one recipe, on Linux with docker, k3d, nsenter and
// sudo without a password, after
// unpacking a gVisor release (runsc, containerd-shim-runsc-v1 and
// gvisor-bin/) into a folder:
//
//	HATCHYARD_GVISOR_RECIPE=postgres HATCHYARD_GVISOR_BIN=/opt/gvisor go test -tags live -timeout 28m -run '^TestLiveGVisorRecipes$' ./internal/livetest/ -v
//
// HATCHYARD_GVISOR_OUT is the folder the result (<recipe>.json) is written
// to. HATCHYARD_GVISOR_RUNC=0 skips the runc comparison.
// HATCHYARD_GVISOR_HTTPS_PORT is the port on 127.0.0.1 the cluster's HTTPS
// is published on (default 18444).
package livetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

const (
	gvClusterName = "hy-gvisor"
	gvNode        = "k3d-" + gvClusterName + "-server-0"
	// gvBudget is the whole test's; the workflow's job stops at 30 minutes
	// and go test's own limit is 28.
	gvBudget = 26 * time.Minute
	// gvRuncRoom is the time the runc comparison needs at least; with less
	// left it is skipped.
	gvRuncRoom = 9 * time.Minute
	// gvClass is the RuntimeClass app pods run in, and gvHandler the
	// containerd runtime it names.
	gvClass   = "gvisor"
	gvHandler = "runsc"
	gvPolicy  = "hatchyard-gvisor-only"
	// gvProbeNS is an app-like namespace the admission policy is tried in.
	gvProbeNS = cluster.AppNamespacePrefix + "gvisor-probe"
	gvCheckNS = "gvisor-check"
	// gvImage is the small image the checks run.
	gvImage = "docker.io/library/busybox:1.37"
	// Where the gVisor files go in the node. /usr/local/bin is on k3s's
	// PATH; the shim's config names runsc by its full path anyway.
	gvNodeBin    = "/usr/local/bin"
	gvNodeConfig = "/etc/hatchyard-gvisor/runsc.toml"
	gvTemplates  = "/var/lib/rancher/k3s/agent/etc/containerd"
)

// gvTemplateV3 is containerd 2's config (k3s from v1.31.6 and v1.32.2):
// k3s's own, plus the runsc runtime.
const gvTemplateV3 = `{{ template "base" . }}

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc]
  runtime_type = "io.containerd.runsc.v1"
  runtime_path = "` + gvNodeBin + `/containerd-shim-runsc-v1"

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc.options]
  TypeUrl = "io.containerd.runsc.v1.options"
  ConfigPath = "` + gvNodeConfig + `"
`

// gvTemplateV2 is the same for containerd 1.7 (older k3s), which reads
// config.toml.tmpl.
const gvTemplateV2 = `{{ template "base" . }}

[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runsc]
  runtime_type = "io.containerd.runsc.v1"
  runtime_path = "` + gvNodeBin + `/containerd-shim-runsc-v1"

[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runsc.options]
  TypeUrl = "io.containerd.runsc.v1.options"
  ConfigPath = "` + gvNodeConfig + `"
`

// gvShimConfig is the runsc shim's own config: which runsc it runs.
const gvShimConfig = `binary_name = "` + gvNodeBin + `/runsc"
`

// gvUIDRe is a pod's UID, the only value from the cluster that goes into a
// command (a file name on the node; never through a shell).
var gvUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// gvisorResult is what the job keeps of one run: the artifact JSON.
type gvisorResult struct {
	Recipe   string `json:"recipe"`
	Version  string `json:"version"`
	Revision int    `json:"revision"`
	Date     string `json:"date"`
	K3s      string `json:"k3s,omitempty"`
	GVisor   string `json:"gvisor,omitempty"`
	Commit   string `json:"commit,omitempty"`
	// Passed: it reached Running and answered its check, every pod under
	// gVisor. SetupFailed: the test stopped before the app was installed,
	// so the run says nothing about the recipe.
	Passed           bool `json:"passed"`
	SetupFailed      bool `json:"setup_failed,omitempty"`
	SecondsToRunning int  `json:"seconds_to_running,omitempty"`
	// The app's pods' working set in MiB, shortly after Running: under
	// gVisor, and under runc after a fresh install (0: not measured).
	MemoryGVisorMiB int    `json:"memory_gvisor_mib,omitempty"`
	MemoryRuncMiB   int    `json:"memory_runc_mib,omitempty"`
	MemoryNote      string `json:"memory_note,omitempty"`
	FailedStep      string `json:"failed_step,omitempty"`
	Reason          string `json:"reason,omitempty"`
	// Cluster is, on a failure, the app's pods' states and the warning
	// events of its namespace. No logs.
	Cluster []string    `json:"cluster,omitempty"`
	Steps   []smokeStep `json:"steps"`
}

func TestLiveGVisorRecipes(t *testing.T) {
	name := strings.TrimSpace(os.Getenv("HATCHYARD_GVISOR_RECIPE"))
	if name == "" {
		t.Skip("set HATCHYARD_GVISOR_RECIPE to the recipe to try under gVisor, such as postgres")
	}
	// The smoke steps' own result file and summary are not wanted here;
	// this test writes its own.
	summaryPath, outDir := os.Getenv("GITHUB_STEP_SUMMARY"), os.Getenv("HATCHYARD_GVISOR_OUT")
	inActions := os.Getenv("GITHUB_ACTIONS") == "true"
	t.Setenv("GITHUB_STEP_SUMMARY", "")
	t.Setenv("HATCHYARD_SMOKE_OUT", "")

	s := &smoke{t: t, cur: -1, result: smokeResult{Recipe: name, Steps: []smokeStep{}}}
	g := &gvisorRun{s: s, res: gvisorResult{Recipe: name, Commit: os.Getenv("GITHUB_SHA"),
		Date: time.Now().UTC().Format("2006-01-02"), SetupFailed: true}}
	t.Cleanup(func() { g.finish(outDir, summaryPath, inActions) })

	if !smokeNameRe.MatchString(name) {
		s.fatalf("HATCHYARD_GVISOR_RECIPE=%q is not a recipe name: lower-case letters, digits and dashes.", name)
	}
	bin := os.Getenv("HATCHYARD_GVISOR_BIN")
	if bin == "" || !filepath.IsAbs(bin) {
		s.fatalf("Set HATCHYARD_GVISOR_BIN to the full path of the folder holding gVisor's runsc, containerd-shim-runsc-v1 and gvisor-bin/ (a gVisor release, unpacked).")
	}
	for _, f := range []string{"runsc", "containerd-shim-runsc-v1", "gvisor-bin"} {
		if _, err := os.Stat(filepath.Join(bin, f)); err != nil {
			s.fatalf("%s is not in HATCHYARD_GVISOR_BIN (%s): %v. Unpack a gVisor release there.", f, bin, err)
		}
	}
	for _, tool := range []string{"docker", "k3d"} {
		if _, err := exec.LookPath(tool); err != nil {
			s.fatalf("The gVisor test needs %s on the PATH, and it is not there. Install %s, then run the test again.", tool, tool)
		}
	}
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		s.fatalf("The recipes built into this checkout do not load: %v", err)
	}
	rec, ok := all[name]
	if !ok {
		s.fatalf("There is no shipped recipe named %s. The shipped recipes are: %s.", name, strings.Join(sortedNames(all), ", "))
	}
	g.res.Version, g.res.Revision = rec.Version, rec.Revision
	if out, err := exec.Command(filepath.Join(bin, "runsc"), "--version").Output(); err == nil {
		g.res.GVisor = strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	}

	ctx, cancel := context.WithTimeout(context.Background(), gvBudget)
	defer cancel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	kubeconfig := filepath.Join(work, "kubeconfig")
	port := os.Getenv("HATCHYARD_GVISOR_HTTPS_PORT")
	if port == "" {
		port = "18444"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1024 || n > 65535 {
		s.fatalf("HATCHYARD_GVISOR_HTTPS_PORT=%q is not a port number from 1024 to 65535.", port)
	}

	var kube kubernetes.Interface
	var hk *cluster.Kube
	var caFile string
	s.step("create the k3d cluster, with gVisor's runsc registered in its containerd", func() string {
		cfg := filepath.Join(work, "gvisor-node")
		if err := os.MkdirAll(cfg, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(cfg, "config-v3.toml.tmpl"), gvTemplateV3)
		writeFile(t, filepath.Join(cfg, "config.toml.tmpl"), gvTemplateV2)
		writeFile(t, filepath.Join(cfg, "runsc.toml"), gvShimConfig)
		_ = exec.Command("k3d", "cluster", "delete", gvClusterName).Run() // a cluster left by an earlier run
		t.Cleanup(func() {
			out, err := exec.Command("k3d", "cluster", "delete", gvClusterName).CombinedOutput()
			if err != nil {
				t.Errorf("could not delete the k3d cluster %s: %v\n%s", gvClusterName, err, out)
			}
		})
		vol := func(from, to string) []string { return []string{"--volume", from + ":" + to + "@server:0"} }
		args := []string{"cluster", "create", gvClusterName, "--port", "127.0.0.1:" + port + ":443@loadbalancer", "--wait"}
		args = append(args, vol(filepath.Join(bin, "runsc"), gvNodeBin+"/runsc")...)
		args = append(args, vol(filepath.Join(bin, "containerd-shim-runsc-v1"), gvNodeBin+"/containerd-shim-runsc-v1")...)
		args = append(args, vol(filepath.Join(bin, "gvisor-bin"), gvNodeBin+"/gvisor-bin")...)
		args = append(args, vol(filepath.Join(cfg, "config-v3.toml.tmpl"), gvTemplates+"/config-v3.toml.tmpl")...)
		args = append(args, vol(filepath.Join(cfg, "config.toml.tmpl"), gvTemplates+"/config.toml.tmpl")...)
		args = append(args, vol(filepath.Join(cfg, "runsc.toml"), gvNodeConfig)...)
		s.cmd(ctx, root, "k3d", args...)
		writeFile(t, kubeconfig, s.cmd(ctx, root, "k3d", "kubeconfig", "get", gvClusterName))
		rest, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			s.fatalf("could not read the k3d kubeconfig: %v", err)
		}
		kube = kubernetes.NewForConfigOrDie(rest)
		if hk, err = connectCluster(kubeconfig, clusterAnswerLimit); err != nil {
			s.fatalf("Hatchyard's own cluster client could not connect to the k3d cluster: %v", err)
		}
		// The first-run setup reaches a pod in gVisor at its address, from
		// inside the node, as the agent does from the server.
		hk.DialPodsWith(nodeDialer(ctx, s))
		v, err := kube.Discovery().ServerVersion()
		if err != nil {
			s.fatalf("could not read the cluster's Kubernetes version: %v", err)
		}
		g.res.K3s = v.GitVersion
		g.kube = kube
		// Registered after the cluster's deletion, so it runs before it.
		t.Cleanup(g.collect)
		var certPEM, keyPEM []byte
		caFile, certPEM, keyPEM = makeCerts(t, work)
		useTestCertificate(ctx, t, kube, dynamic.NewForConfigOrDie(rest), certPEM, keyPEM)
		return "k3s " + v.GitVersion
	})
	s.begin()

	s.step("create the RuntimeClass gvisor, and check a pod in it runs in gVisor", func() string {
		return checkGVisorRuns(ctx, s, kube)
	})
	s.step("refuse any pod in an app namespace that is not in the gvisor class (admission policy)", func() string {
		return denyRuncPods(ctx, s, kube)
	})

	tree := recipeTree(all, rec)
	if needsRollouts(tree) {
		s.step("install Argo Rollouts, which a blue/green upgrade needs", func() string {
			installRollouts(ctx, s, hk, kubeconfig)
			return "from the rollouts bundle's pinned chart and values; the controller runs on runc"
		})
	}

	hc := smokeHTTP(t, caFile, port)
	ph := s.newPhase(ctx, hk, recipesfs.FS, nil, nil, work, "gvisor")
	ph.eng.Cluster = &gvisorCluster{Kube: hk}
	ph.eng.MaxWait = 12 * time.Minute
	manual := rec.Bootstrap != nil && rec.Bootstrap.Manual

	var app gateway.App
	var res engine.Result
	g.res.SetupFailed = false
	s.step(fmt.Sprintf("install %s %s (revision %d) under gVisor at size small with fake credentials, and wait until it is healthy", rec.Name, rec.Version, rec.Revision), func() string {
		app = ph.create(ctx, rec)
		g.ns = app.Namespace
		start := time.Now()
		var err error
		res, err = ph.request(ctx, app.ID, "add", false)
		if err != nil {
			s.fatalf("The install failed: %v", err)
		}
		note := ph.checkInstalled(ctx, rec, app, res)
		g.res.SecondsToRunning = int(time.Since(start).Round(time.Second) / time.Second)
		return note
	})

	switch {
	case rec.Bootstrap == nil:
		s.skip("run its first-run setup (bootstrap)", "the recipe has no first-run setup")
	case manual:
		s.step("its first-run setup is done by hand: record it as done and publish with an upgrade", func() string {
			res = ph.publishManual(ctx, rec, app)
			return "a person makes the admin on a real box; the test records the setup as done, and the app gets its address"
		})
	default:
		s.step("its first-run setup (bootstrap) made the admin and kept its outputs", func() string {
			return ph.checkBootstrap(ctx, rec, app)
		})
	}

	if len(res.Hosts) == 0 {
		s.skip("it answers at its address through Traefik", "the app has no public address; it is reached inside the cluster only")
	} else {
		s.step("it answers at its address through Traefik", func() string {
			return checkAddress(ctx, s, hc, rec, res.Hosts)
		})
	}

	s.step("every pod of the app runs in the gvisor class", func() string {
		return allInGVisor(ctx, s, kube, app.Namespace)
	})
	g.passed = true

	var mib int
	s.step("measure the app's memory under gVisor", func() string {
		var note string
		mib, note = steadyMemory(ctx, kube, app.Namespace)
		g.res.MemoryGVisorMiB = mib
		if note != "" {
			g.res.MemoryNote = "gVisor: " + note
			return note
		}
		return fmt.Sprintf("%d MiB working set", mib)
	})

	switch {
	case os.Getenv("HATCHYARD_GVISOR_RUNC") == "0":
		g.memNote("runc: not measured (HATCHYARD_GVISOR_RUNC=0)")
	case mib == 0:
		g.memNote("runc: not measured, since the gVisor reading is missing")
	default:
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < gvRuncRoom {
			g.memNote(fmt.Sprintf("runc: not measured, only %s of the test's time was left", time.Until(dl).Round(time.Second)))
			break
		}
		runc, why := g.runcMemory(ctx, ph, hk, work, rec, app.ID)
		g.res.MemoryRuncMiB = runc
		if why != "" {
			g.memNote("runc: " + why)
		}
	}
}

// gvisorRun is one run of the gVisor test.
type gvisorRun struct {
	s      *smoke
	res    gvisorResult
	kube   kubernetes.Interface
	ns     string // the app's namespace, once it is installed
	passed bool
}

func (g *gvisorRun) memNote(n string) {
	if g.res.MemoryNote != "" {
		g.res.MemoryNote += "; "
	}
	g.res.MemoryNote += n
}

// runcMemory removes the app, lifts the admission policy and installs it
// again without gVisor, as a box without the sandbox runs it, and reads
// its memory the same way. Nothing here fails the test: the comparison is
// a measurement, the gVisor result is already decided.
func (g *gvisorRun) runcMemory(ctx context.Context, gvPh *phase, hk *cluster.Kube, work string, rec *recipes.Recipe, id string) (int, string) {
	t := g.s.t
	t.Log("==== runc comparison: remove the app and its data, then install it again without gVisor")
	if _, err := tryRequest(ctx, gvPh, id, "remove", true); err != nil {
		return 0, fmt.Sprintf("not measured, removing the gVisor install failed: %v", err)
	}
	if err := waitGone(ctx, g.kube, g.ns, 4*time.Minute); err != nil {
		return 0, "not measured: " + err.Error()
	}
	if err := g.kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, gvPolicy, metav1.DeleteOptions{}); err != nil {
		return 0, fmt.Sprintf("not measured, the admission policy could not be lifted: %v", err)
	}
	if err := waitPolicy(ctx, g.kube, false, time.Minute); err != nil {
		return 0, "not measured: " + err.Error()
	}
	ph := g.s.newPhase(ctx, hk, recipesfs.FS, nil, nil, work, "runc")
	ph.eng.Cluster = &quietCluster{Kube: hk}
	ph.eng.MaxWait = 8 * time.Minute
	app, err := ph.g.CreateApp(ctx, smokeOperator, gateway.AppInput{Name: rec.Name, Recipe: rec.Name, Size: "small", CreatedBy: "gvisor-test"})
	if err != nil {
		return 0, fmt.Sprintf("not measured, the gateway did not record the app: %v", err)
	}
	for need, fields := range rec.RequiredCredentialFields() {
		for _, f := range fields {
			if err := ph.g.PutAppCredential(ctx, smokeOperator, app.ID, need+"."+f, []byte(fakeValue(f))); err != nil {
				return 0, fmt.Sprintf("not measured, the gateway did not take a fake credential: %v", err)
			}
		}
	}
	start := time.Now()
	if _, err := tryRequest(ctx, ph, app.ID, "add", false); err != nil {
		return 0, fmt.Sprintf("not measured, the install on runc failed: %v", truncate(redact(err.Error()), 300))
	}
	t.Logf("==== runc comparison: healthy on runc after %s", time.Since(start).Round(time.Second))
	mib, note := steadyMemory(ctx, g.kube, app.Namespace)
	return mib, note
}

// tryRequest queues a recipe request and runs it, as phase.request does,
// returning every error instead of failing the test.
func tryRequest(ctx context.Context, p *phase, appID, action string, purge bool) (engine.Result, error) {
	queued, err := p.g.QueueInstall(ctx, smokeOperator, gateway.InstallInput{Kind: "recipe", Action: action, App: appID, Purge: purge, RequestedBy: "gvisor-test"})
	if err != nil {
		return engine.Result{}, err
	}
	req, ok, err := p.g.NextInstall(ctx, smokeAgent, 10*time.Second)
	if err != nil || !ok || req.ID != queued.ID {
		return engine.Result{}, fmt.Errorf("the agent's side did not get the %s request (got %q, %v, %v)", action, req.ID, ok, err)
	}
	res, runErr := p.eng.Run(ctx, req)
	u := gateway.InstallUpdate{State: "done"}
	if runErr != nil {
		u = gateway.InstallUpdate{State: "failed", Message: runErr.Error()}
	}
	_, _ = p.g.ReportInstall(ctx, smokeAgent, req.ID, u)
	return res, runErr
}

func waitGone(ctx context.Context, kube kubernetes.Interface, ns string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		_, err := kube.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("the namespace %s was still there after %s", ns, timeout)
		}
		sleep(ctx, 3*time.Second)
	}
}

// quietCluster is the cluster as the engine sees it, with the pods' logs
// left out: a failed start's error carries a log tail, and logs may hold
// secrets.
type quietCluster struct{ *cluster.Kube }

func (c *quietCluster) AppLogTail(context.Context, string, string, int) string {
	return "(the gVisor test leaves pod logs out; see the pod states and events)"
}

// gvisorCluster is quietCluster that also puts every pod the engine
// applies into an app namespace in the gvisor RuntimeClass.
type gvisorCluster struct{ *cluster.Kube }

func (c *gvisorCluster) AppLogTail(ctx context.Context, ns, app string, lines int) string {
	return (&quietCluster{c.Kube}).AppLogTail(ctx, ns, app, lines)
}

func (c *gvisorCluster) Apply(ctx context.Context, ns string, manifests []byte) error {
	if !strings.HasPrefix(ns, cluster.AppNamespacePrefix) {
		return c.Kube.Apply(ctx, ns, manifests)
	}
	out, err := withRuntimeClass(manifests, gvClass)
	if err != nil {
		return err
	}
	return c.Kube.Apply(ctx, ns, out)
}

// withRuntimeClass sets spec.runtimeClassName in every pod template of the
// manifests, read the way cluster.Kube.Apply reads them, and writes each
// document back as JSON (which is YAML).
func withRuntimeClass(manifests []byte, class string) ([]byte, error) {
	dec := k8syaml.NewYAMLOrJSONDecoder(strings.NewReader(string(manifests)), 4096)
	var docs []string
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("the gVisor test could not read the manifests: %v", err)
		}
		if len(doc) == 0 {
			continue
		}
		if spec := podSpecOf(doc); spec != nil {
			spec["runtimeClassName"] = class
		}
		b, err := json.Marshal(doc)
		if err != nil {
			return nil, err
		}
		docs = append(docs, string(b))
	}
	return []byte(strings.Join(docs, "\n---\n") + "\n"), nil
}

// podSpecOf is the pod spec inside a workload object, or nil when it has
// none.
func podSpecOf(doc map[string]any) map[string]any {
	get := func(m map[string]any, keys ...string) map[string]any {
		for _, k := range keys {
			next, _ := m[k].(map[string]any)
			if next == nil {
				return nil
			}
			m = next
		}
		return m
	}
	switch kind, _ := doc["kind"].(string); kind {
	case "Pod":
		return get(doc, "spec")
	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "Rollout":
		return get(doc, "spec", "template", "spec")
	case "CronJob":
		return get(doc, "spec", "jobTemplate", "spec", "template", "spec")
	}
	return nil
}

// checkGVisorRuns creates the RuntimeClass and runs one pod in it: dmesg
// inside gVisor prints gVisor's own boot lines, never the host kernel's.
func checkGVisorRuns(ctx context.Context, s *smoke, kube kubernetes.Interface) string {
	rc := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: gvClass}, Handler: gvHandler}
	if _, err := kube.NodeV1().RuntimeClasses().Create(ctx, rc, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		s.fatalf("could not create the RuntimeClass %s: %v", gvClass, err)
	}
	if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gvCheckNS}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		s.fatalf("could not create the namespace %s: %v", gvCheckNS, err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "dmesg", Namespace: gvCheckNS},
		Spec: corev1.PodSpec{
			RuntimeClassName: ptr(gvClass),
			RestartPolicy:    corev1.RestartPolicyNever,
			Containers:       []corev1.Container{{Name: "dmesg", Image: gvImage, Command: []string{"dmesg"}}},
		},
	}
	if _, err := kube.CoreV1().Pods(gvCheckNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		s.fatalf("could not start the gVisor check pod: %v", err)
	}
	var phase corev1.PodPhase
	deadline := time.Now().Add(4 * time.Minute)
	for {
		p, err := kube.CoreV1().Pods(gvCheckNS).Get(ctx, "dmesg", metav1.GetOptions{})
		if err == nil {
			phase = p.Status.Phase
			if phase == corev1.PodSucceeded || phase == corev1.PodFailed {
				break
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			s.fatalf("The gVisor check pod did not finish in 4 minutes (it is %s), so runsc does not work on this cluster. What the cluster says: %s",
				phase, strings.Join(namespaceStory(context.Background(), kube, gvCheckNS), " / "))
		}
		sleep(ctx, 3*time.Second)
	}
	if phase != corev1.PodSucceeded {
		s.fatalf("The gVisor check pod failed, so runsc does not work on this cluster. What the cluster says: %s",
			strings.Join(namespaceStory(context.Background(), kube, gvCheckNS), " / "))
	}
	// The check pod is ours and prints only dmesg; its log is safe to read.
	out, err := kube.CoreV1().Pods(gvCheckNS).GetLogs("dmesg", &corev1.PodLogOptions{}).DoRaw(ctx)
	if err != nil {
		s.fatalf("could not read the gVisor check pod's output: %v", err)
	}
	if !strings.Contains(string(out), "gVisor") {
		s.fatalf("The pod in the gvisor class ran, but not in gVisor: its dmesg does not mention gVisor:\n%s", truncate(string(out), 500))
	}
	return "dmesg in the pod: " + strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
}

// denyRuncPods sets up the admission policy, then proves it: a pod outside
// the gvisor class is refused in an app namespace, one inside is not.
func denyRuncPods(ctx context.Context, s *smoke, kube kubernetes.Interface) string {
	fail := admissionv1.Fail
	policy := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: gvPolicy},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionv1.RuleWithOperations{
						Operations: []admissionv1.OperationType{admissionv1.Create},
						Rule:       admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
					},
				}},
			},
			MatchConditions: []admissionv1.MatchCondition{{
				Name:       "app-namespace",
				Expression: fmt.Sprintf("request.namespace.startsWith(%q)", cluster.AppNamespacePrefix),
			}},
			Validations: []admissionv1.Validation{{
				Expression: fmt.Sprintf("has(object.spec.runtimeClassName) && object.spec.runtimeClassName == %q", gvClass),
				Message:    "a pod in an app namespace must run in the gvisor RuntimeClass (the gVisor test's policy)",
				Reason:     ptr(metav1.StatusReasonForbidden),
			}},
		},
	}
	if _, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, policy, metav1.CreateOptions{}); err != nil {
		s.fatalf("could not create the admission policy %s: %v", gvPolicy, err)
	}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: gvPolicy},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        gvPolicy,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	if _, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		s.fatalf("could not bind the admission policy %s: %v", gvPolicy, err)
	}
	if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gvProbeNS}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		s.fatalf("could not create the namespace %s: %v", gvProbeNS, err)
	}
	if err := waitPolicy(ctx, kube, true, 2*time.Minute); err != nil {
		s.fatalf("%v", err)
	}
	if err := probePod(ctx, kube, true); err != nil {
		s.fatalf("The admission policy refuses a pod in the gvisor class too: %v", err)
	}
	return "a pod without runtimeClassName gvisor is refused in app-* namespaces; tried with a dry run in " + gvProbeNS
}

// waitPolicy waits until a runc pod in the probe namespace is refused
// (deny) or let through (!deny).
func waitPolicy(ctx context.Context, kube kubernetes.Interface, deny bool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := probePod(ctx, kube, false)
		if deny && err != nil && strings.Contains(err.Error(), gvPolicy) {
			return nil
		}
		if !deny && err == nil {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if deny {
				return fmt.Errorf("the admission policy %s did not refuse a runc pod within %s (last answer: %v)", gvPolicy, timeout, err)
			}
			return fmt.Errorf("a runc pod was still refused %s after the admission policy was lifted: %v", timeout, err)
		}
		sleep(ctx, 2*time.Second)
	}
}

// probePod creates a pod in the probe namespace as a dry run: nothing is
// made, but admission runs.
func probePod(ctx context.Context, kube kubernetes.Interface, inGVisor bool) error {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "probe-", Namespace: gvProbeNS},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "probe", Image: gvImage}}},
	}
	if inGVisor {
		pod.Spec.RuntimeClassName = ptr(gvClass)
	}
	_, err := kube.CoreV1().Pods(gvProbeNS).Create(ctx, pod, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	return err
}

// allInGVisor checks every pod of the app is running in the gvisor class.
func allInGVisor(ctx context.Context, s *smoke, kube kubernetes.Interface, ns string) string {
	pods, err := kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		s.fatalf("could not list the app's pods: %v", err)
	}
	n := 0
	for _, p := range pods.Items {
		if p.Status.Phase != corev1.PodRunning {
			continue
		}
		if p.Spec.RuntimeClassName == nil || *p.Spec.RuntimeClassName != gvClass {
			s.fatalf("The pod %s runs outside gVisor (runtimeClassName is not %s).", p.Name, gvClass)
		}
		n++
	}
	if n == 0 {
		s.fatalf("The app has no running pod in %s.", ns)
	}
	return fmt.Sprintf("%d running pods, all in the %s class", n, gvClass)
}

// steadyMemory waits for the app to settle, then reads the working set of
// each of its running pods from the pod's cgroup on the node three times,
// 10 seconds apart, and returns the highest total in MiB. The working set
// is what the kubelet counts: memory in use less the page cache it could
// drop (memory.current less inactive_file). Under gVisor the pod's cgroup
// holds the whole sandbox, so the figure includes gVisor's own cost. A
// reason comes back instead when it could not be read.
func steadyMemory(ctx context.Context, kube kubernetes.Interface, ns string) (int, string) {
	sleep(ctx, 30*time.Second)
	var best int64
	for i := 0; i < 3; i++ {
		if i > 0 {
			sleep(ctx, 10*time.Second)
		}
		pods, err := kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			return 0, fmt.Sprintf("not measured, the pods could not be listed: %v", err)
		}
		var total int64
		for _, p := range pods.Items {
			if p.Status.Phase != corev1.PodRunning {
				continue
			}
			ws, err := podWorkingSet(ctx, string(p.UID))
			if err != nil {
				return 0, fmt.Sprintf("not measured, pod %s: %v", p.Name, err)
			}
			total += ws
		}
		best = max(best, total)
	}
	if best == 0 {
		return 0, "not measured, no running pod"
	}
	return int((best + (1 << 20) - 1) >> 20), ""
}

// podWorkingSet reads one pod's working set from its cgroup (v2) on the
// k3d node: kubepods/<qos>/pod<uid> with the cgroupfs driver, or
// kubepods-<qos>-pod<uid>.slice with systemd's.
func podWorkingSet(ctx context.Context, uid string) (int64, error) {
	if !gvUIDRe.MatchString(uid) {
		return 0, fmt.Errorf("%q is not a pod UID", uid)
	}
	out, err := docker(ctx, "exec", gvNode, "find", "/sys/fs/cgroup", "-maxdepth", "5", "-type", "d",
		"(", "-name", "pod"+uid, "-o", "-name", "*pod"+strings.ReplaceAll(uid, "-", "_")+".slice", ")")
	if err != nil {
		return 0, err
	}
	dir := ""
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "/sys/fs/cgroup/") && (dir == "" || len(l) < len(dir)) {
			dir = l
		}
	}
	if dir == "" {
		return 0, errors.New("its cgroup was not found on the node")
	}
	cur, err := docker(ctx, "exec", gvNode, "cat", dir+"/memory.current")
	if err != nil {
		return 0, fmt.Errorf("no memory.current (cgroup v1?): %v", err)
	}
	used, err := strconv.ParseInt(strings.TrimSpace(cur), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("memory.current is not a number: %q", truncate(cur, 50))
	}
	stat, err := docker(ctx, "exec", gvNode, "cat", dir+"/memory.stat")
	if err != nil {
		return 0, err
	}
	for _, l := range strings.Split(stat, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "inactive_file" {
			if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				used -= n
			}
		}
	}
	return max(used, 0), nil
}

// namespaceStory is what the cluster says about a namespace, without logs:
// each pod's phase and its containers' waiting or ended states, then the
// newest warning events.
func namespaceStory(ctx context.Context, kube kubernetes.Interface, ns string) []string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var out []string
	if pods, err := kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for _, p := range pods.Items {
			line := fmt.Sprintf("pod %s: %s", p.Name, p.Status.Phase)
			if p.Spec.RuntimeClassName != nil {
				line += " (class " + *p.Spec.RuntimeClassName + ")"
			}
			for _, c := range append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
				switch {
				case c.State.Waiting != nil:
					line += fmt.Sprintf("; %s waiting: %s %s", c.Name, c.State.Waiting.Reason, truncate(c.State.Waiting.Message, 200))
				case c.State.Terminated != nil:
					line += fmt.Sprintf("; %s ended: exit %d %s", c.Name, c.State.Terminated.ExitCode, c.State.Terminated.Reason)
				}
				if lt := c.LastTerminationState.Terminated; lt != nil {
					line += fmt.Sprintf("; %s last ended: exit %d %s (%d restarts)", c.Name, lt.ExitCode, lt.Reason, c.RestartCount)
				}
			}
			out = append(out, line)
		}
	}
	if evs, err := kube.CoreV1().Events(ns).List(ctx, metav1.ListOptions{FieldSelector: "type=Warning"}); err == nil {
		items := evs.Items
		when := func(e corev1.Event) time.Time {
			if !e.LastTimestamp.IsZero() {
				return e.LastTimestamp.Time
			}
			return e.EventTime.Time
		}
		sort.Slice(items, func(i, j int) bool { return when(items[i]).After(when(items[j])) })
		for i, e := range items {
			if i == 15 {
				break
			}
			out = append(out, fmt.Sprintf("event %s/%s: %s: %s (x%d)", e.InvolvedObject.Kind, e.InvolvedObject.Name, e.Reason, truncate(e.Message, 300), max(e.Count, 1)))
		}
	}
	for i := range out {
		out[i] = redact(out[i])
	}
	return out
}

// collect keeps, on a failure, what the cluster says about the app's
// namespace (or the gVisor check's, before the app exists), while the
// cluster is still there.
func (g *gvisorRun) collect() {
	if !g.s.t.Failed() || g.passed || g.kube == nil {
		return
	}
	ns := g.ns
	if ns == "" {
		ns = gvCheckNS
	}
	g.res.Cluster = namespaceStory(context.Background(), g.kube, ns)
	g.s.t.Logf("==== FAILED at %s. What the cluster says about %s (no logs):", g.s.where(), ns)
	for _, l := range g.res.Cluster {
		g.s.t.Logf("---- %s", l)
	}
}

// finish writes the result: the JSON file, the job summary and, on a
// failure, an annotation.
func (g *gvisorRun) finish(outDir, summaryPath string, inActions bool) {
	s, r := g.s, &g.res
	t := s.t
	if t.Skipped() {
		return
	}
	r.Passed = g.passed
	r.Steps = s.result.Steps
	r.Reason = s.result.Reason
	if s.cur >= 0 && s.result.Steps[s.cur].Result == "running" {
		s.result.Steps[s.cur].Result = "failed"
		r.FailedStep = s.result.Steps[s.cur].Name
	} else if t.Failed() && !g.passed {
		r.FailedStep = s.where()
	}
	if r.Reason == "" && !r.Passed {
		r.Reason = "see the test log at the line \"FAIL\""
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	t.Logf("gVisor result:\n%s", b)
	if outDir != "" && smokeNameRe.MatchString(r.Recipe) {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Errorf("could not make the folder for the result: %v", err)
		} else if err := os.WriteFile(filepath.Join(outDir, r.Recipe+".json"), append(b, '\n'), 0o644); err != nil {
			t.Errorf("could not write the result: %v", err)
		}
	}
	verdict := "passed under gVisor"
	switch {
	case r.SetupFailed:
		verdict = "not tried: the test's own setup failed, so this says nothing about the recipe"
	case !r.Passed:
		verdict = "FAILED under gVisor"
	}
	if !r.Passed && inActions {
		esc := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
		fmt.Printf("::error title=gVisor test of %s::%s at %s. %s\n", esc.Replace(r.Recipe), esc.Replace(verdict), esc.Replace(r.FailedStep), esc.Replace(truncate(r.Reason, 1000)))
	}
	if summaryPath == "" {
		return
	}
	cell := strings.NewReplacer("|", "\\|", "\r", " ", "\n", " ")
	var sb strings.Builder
	fmt.Fprintf(&sb, "### gVisor test of %s %s (revision %d): %s\n\n", r.Recipe, r.Version, r.Revision, verdict)
	fmt.Fprintf(&sb, "| Date | k3s | gVisor | Seconds to Running | Memory gVisor | Memory runc |\n|---|---|---|---|---|---|\n| %s | %s | %s | %d | %d MiB | %d MiB |\n\n",
		r.Date, cell.Replace(r.K3s), cell.Replace(r.GVisor), r.SecondsToRunning, r.MemoryGVisorMiB, r.MemoryRuncMiB)
	if r.MemoryNote != "" {
		fmt.Fprintf(&sb, "Memory: %s\n\n", cell.Replace(r.MemoryNote))
	}
	if r.Reason != "" {
		fmt.Fprintf(&sb, "**Why it failed:** %s\n\n", cell.Replace(truncate(r.Reason, 1500)))
	}
	for _, l := range r.Cluster {
		fmt.Fprintf(&sb, "- %s\n", cell.Replace(l))
	}
	sb.WriteString("\n| Step | Result | Seconds | Note |\n|---|---|---|---|\n")
	for i, st := range r.Steps {
		fmt.Fprintf(&sb, "| %d. %s | %s | %d | %s |\n", i+1, cell.Replace(st.Name), st.Result, st.Seconds, cell.Replace(truncate(st.Note, 300)))
	}
	sb.WriteString("\n")
	if f, err := os.OpenFile(summaryPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
		f.WriteString(sb.String())
		f.Close()
	}
}
