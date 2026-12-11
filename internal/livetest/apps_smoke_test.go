//go:build live

// The apps smoke test installs one shipped recipe for real on a throwaway
// k3d cluster and takes it through its life (section 5 of
// docs/specs/2026-12-08-hatchyard-catalog.md, the smoke job): install at
// size small with fake credentials, wait for it to be healthy, check its
// first-run setup (bootstrap), check it answers at its address through
// Traefik, upgrade it, back it up and restore it, remove it and delete its
// data, and last install the recipe's previous released revision and
// upgrade it to this one. The dependencies it requires install with it, as
// they do on a box.
//
// An install goes the way the console's does, in this process: the app
// record and its credentials in a gateway (with its own store), a {kind:
// recipe} request queued and handed out the way the agent takes it, then
// run by the engine the agent runs (internal/engine) against the cluster.
// Backups use the real backup runner (internal/backup): the app's own dump
// and restore commands, and the I/O pods for volumes, with the app stopped
// while its files go back. Only restic's bucket is replaced, by a store in
// this process, since CI has no S3 bucket; nothing leaves the runner.
//
// It records the result (date, passed, k3s version, seconds, peak memory)
// as JSON in $HATCHYARD_SMOKE_OUT/<recipe>.json and, in GitHub Actions, in
// the job summary. It needs Linux or macOS, docker, k3d and the internet
// (images, the Argo Rollouts chart for an app that upgrades blue/green).
// Run it by hand for one recipe:
//
//	HATCHYARD_SMOKE_RECIPE=postgres go test -tags live -timeout 28m -run '^TestLiveAppsSmoke$' ./internal/livetest/ -v
//
// HATCHYARD_SMOKE_BASE names the git commit whose history holds the
// release tags the previous revision is read from (a pull request's base);
// without it, HEAD's. The previous revision is the newest one a release (a
// vX.Y.Z tag) shipped; with none, the last step is skipped.
// HATCHYARD_SMOKE_HTTPS_PORT is the port on 127.0.0.1 the cluster's HTTPS
// is published on (default 18443).
package livetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/backup"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/catalog"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

const (
	smokeClusterName = "hy-smoke"
	// smokeBudget is the whole test's; the workflow's job stops at 30
	// minutes and go test's own limit is 28.
	smokeBudget = 26 * time.Minute
	// The key names the in-process gateway records calls under: the
	// console's (operator) and the agent's.
	smokeOperator = "smoke-console"
	smokeAgent    = "smoke-agent"
	// smokeEndpoint stands for the S3 endpoint backups would write to;
	// smokeEndpointIP is what it "resolves" to. Neither is ever dialled:
	// restic's side runs in this process.
	smokeEndpoint   = "backup.example.test"
	smokeEndpointIP = "203.0.113.10"
)

var smokeNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,40}$`)

// smokeRefRe is a git commit or ref a person or the workflow may name as
// HATCHYARD_SMOKE_BASE; it cannot start with a dash, so it is never read
// as an option.
var smokeRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)

func TestLiveAppsSmoke(t *testing.T) {
	name := strings.TrimSpace(os.Getenv("HATCHYARD_SMOKE_RECIPE"))
	if name == "" {
		t.Skip("set HATCHYARD_SMOKE_RECIPE to the recipe to smoke-test, such as postgres")
	}
	s := newSmoke(t, name)
	if !smokeNameRe.MatchString(name) {
		s.fatalf("HATCHYARD_SMOKE_RECIPE=%q is not a recipe name: lower-case letters, digits and dashes.", name)
	}
	for _, tool := range []string{"docker", "k3d", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			s.fatalf("The smoke test needs %s on the PATH, and it is not there. Install %s, then run the test again.", tool, tool)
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
	s.result.Version, s.result.Revision = rec.Version, rec.Revision

	ctx, cancel := context.WithTimeout(context.Background(), smokeBudget)
	defer cancel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	kubeconfig := filepath.Join(work, "kubeconfig")
	port := os.Getenv("HATCHYARD_SMOKE_HTTPS_PORT")
	if port == "" {
		port = "18443"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1024 || n > 65535 {
		s.fatalf("HATCHYARD_SMOKE_HTTPS_PORT=%q is not a port number from 1024 to 65535.", port)
	}

	var kube kubernetes.Interface
	var dyn dynamic.Interface
	var hk *cluster.Kube
	var caFile string
	s.step("create the k3d cluster", func() string {
		_ = exec.Command("k3d", "cluster", "delete", smokeClusterName).Run() // a cluster left by an earlier run
		t.Cleanup(func() {
			out, err := exec.Command("k3d", "cluster", "delete", smokeClusterName).CombinedOutput()
			if err != nil {
				t.Errorf("could not delete the k3d cluster %s: %v\n%s", smokeClusterName, err, out)
			}
		})
		s.cmd(ctx, root, "k3d", "cluster", "create", smokeClusterName, "--port", "127.0.0.1:"+port+":443@loadbalancer", "--wait")
		writeFile(t, kubeconfig, s.cmd(ctx, root, "k3d", "kubeconfig", "get", smokeClusterName))
		rest, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			s.fatalf("could not read the k3d kubeconfig: %v", err)
		}
		kube = kubernetes.NewForConfigOrDie(rest)
		dyn = dynamic.NewForConfigOrDie(rest)
		if hk, err = connectCluster(kubeconfig, clusterAnswerLimit); err != nil {
			s.fatalf("Hatchyard's own cluster client could not connect to the k3d cluster: %v", err)
		}
		// Registered after the cluster's deletion, so it runs before it.
		t.Cleanup(func() {
			if t.Failed() {
				s.diagnose(kube)
			}
		})
		v, err := kube.Discovery().ServerVersion()
		if err != nil {
			s.fatalf("could not read the cluster's Kubernetes version: %v", err)
		}
		s.result.Smoke.K3s = v.GitVersion
		s.watchMemory(dyn)
		// HTTPS with a test certificate, as in the live test: Traefik's
		// default certificate is the test's.
		var certPEM, keyPEM []byte
		caFile, certPEM, keyPEM = makeCerts(t, work)
		useTestCertificate(ctx, t, kube, dyn, certPEM, keyPEM)
		return "k3s " + v.GitVersion
	})
	s.begin()

	tree := recipeTree(all, rec)
	if needsRollouts(tree) {
		s.step("install Argo Rollouts, which a blue/green upgrade needs", func() string {
			installRollouts(ctx, s, hk, kubeconfig)
			return "from the rollouts bundle's pinned chart and values"
		})
	}

	var runner *backup.Runner
	s.step("set up backups, with a store in this process in place of the S3 bucket", func() string {
		runner = smokeBackups(ctx, s, hk, work)
		return "the real backup runner; restic's bucket is in memory"
	})

	hc := smokeHTTP(t, caFile, port)
	sb := &smokeSnapshots{runner: runner, fsys: recipesfs.FS}
	ph := s.newPhase(ctx, hk, recipesfs.FS, nil, sb, work, "fresh")
	manual := rec.Bootstrap != nil && rec.Bootstrap.Manual

	var app gateway.App
	var res engine.Result
	s.step(fmt.Sprintf("install %s %s (revision %d) at size small with fake credentials, and wait until it is healthy", rec.Name, rec.Version, rec.Revision), func() string {
		app = ph.create(ctx, rec)
		var err error
		res, err = ph.request(ctx, app.ID, "add", false)
		if err != nil {
			s.fatalf("The install failed: %v", err)
		}
		return ph.checkInstalled(ctx, rec, app, res)
	})

	switch {
	case rec.Bootstrap == nil:
		s.skip("run its first-run setup (bootstrap)", "the recipe has no first-run setup")
	case manual:
		s.step("its first-run setup is done by hand: record it as done and publish with an upgrade", func() string {
			res = ph.publishManual(ctx, rec, app)
			return "a person makes the admin on a real box; the smoke records the setup as done, and the app gets its address"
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

	s.step("upgrade it in place (render and apply again, backing it up first)", func() string {
		before := sb.count()
		if _, err := ph.request(ctx, app.ID, "upgrade", false); err != nil {
			s.fatalf("The upgrade failed: %v", err)
		}
		ph.wantState(ctx, app.ID, "running")
		return fmt.Sprintf("running; %d backups taken first", sb.count()-before)
	})

	items, err := backup.AppItems(app, all)
	if err != nil {
		s.fatalf("could not list what is backed up for %s: %v", app.Name, err)
	}
	if len(items) == 0 {
		s.skip("back it up and restore it", "the app and what it requires keep no data")
	} else {
		s.step("back it up and restore it, then wait until it is healthy again", func() string {
			note := backupAndRestore(ctx, s, runner, items)
			waitWorkloads(ctx, s, hk, app.Namespace, appWorkloads(all, rec, app))
			if len(res.Hosts) > 0 {
				checkAddress(ctx, s, hc, rec, res.Hosts)
			}
			return note
		})
	}

	s.step("remove it, keeping its data", func() string {
		if _, err := ph.request(ctx, app.ID, "remove", false); err != nil {
			s.fatalf("The removal failed: %v", err)
		}
		a := ph.wantState(ctx, app.ID, "removed")
		if ok, _, _ := hk.AppReady(ctx, app.Namespace, app.Name, "Deployment"); ok {
			s.fatalf("%s's deployment is still there after the removal.", app.Name)
		}
		if anyData(tree) && !a.DataKept {
			s.fatalf("%s keeps data, but the removal says none was kept: %s", app.Name, a.Message)
		}
		return a.Message
	})

	s.step("delete its data (remove with purge)", func() string {
		if _, err := ph.request(ctx, app.ID, "remove", true); err != nil {
			s.fatalf("The purge failed: %v", err)
		}
		ph.wantState(ctx, app.ID, "removed")
		waitNamespaceGone(ctx, s, kube, app.Namespace)
		return "the namespace " + app.Namespace + " is gone"
	})

	prev, from, why, lookupErr := previousRevision(ctx, root, rec)
	if lookupErr != nil {
		// Not knowing is not the same as having none: a skip here would
		// hide every upgrade from then on.
		s.step("find the previous released revision", func() string {
			s.fatalf("Could not find the previous released revision: %v.", lookupErr)
			return ""
		})
	} else if prev == nil {
		s.skip("install the previous released revision and upgrade it to this one", why)
	} else {
		s.step(fmt.Sprintf("install the previous released revision (%s, released in %s) and upgrade it to %s revision %d", why, from, rec.Version, rec.Revision), func() string {
			return upgradeFromPrevious(ctx, s, hk, kube, sb, work, rec, all, prev, from)
		})
	}
}

// smoke tracks the steps and the result of one smoke run.
type smoke struct {
	t      *testing.T
	result smokeResult
	cur    int // index of the current step in result.Steps, or -1
	start  time.Time
	// extra explain a failure, before the cluster's state is shown. They
	// must not fail the test themselves.
	extra []func()

	memMu   sync.Mutex
	peak    int64
	samples int
	stopMem func()
}

// smokeResult is what the job keeps of one run: the artifact JSON.
type smokeResult struct {
	Recipe   string `json:"recipe"`
	Version  string `json:"version"`
	Revision int    `json:"revision"`
	// Smoke is the record the catalog shows (catalog.Smoke).
	Smoke catalog.Smoke `json:"smoke"`
	// Commit is the commit tested, in GitHub Actions.
	Commit     string      `json:"commit,omitempty"`
	FailedStep string      `json:"failed_step,omitempty"`
	Reason     string      `json:"reason,omitempty"`
	Steps      []smokeStep `json:"steps"`
}

type smokeStep struct {
	Name    string `json:"name"`
	Result  string `json:"result"` // passed, failed or skipped
	Seconds int    `json:"seconds"`
	Note    string `json:"note,omitempty"`
}

func newSmoke(t *testing.T, recipe string) *smoke {
	s := &smoke{t: t, cur: -1, result: smokeResult{Recipe: recipe, Commit: os.Getenv("GITHUB_SHA"), Steps: []smokeStep{}}}
	s.result.Smoke.Date = time.Now().UTC().Format("2006-01-02")
	t.Cleanup(s.finish)
	return s
}

// begin starts the clock the result's seconds count from: after the
// cluster exists.
func (s *smoke) begin() { s.start = time.Now() }

func (s *smoke) step(name string, fn func() string) {
	s.result.Steps = append(s.result.Steps, smokeStep{Name: name, Result: "running"})
	s.cur = len(s.result.Steps) - 1
	s.extra = nil
	n := s.cur + 1
	s.t.Logf("==== STEP %d: %s", n, name)
	start := time.Now()
	note := fn()
	st := &s.result.Steps[s.cur]
	st.Result, st.Seconds, st.Note = "passed", int(time.Since(start).Round(time.Second)/time.Second), redact(note)
	s.cur = -1
	s.t.Logf("==== STEP %d passed in %s", n, time.Since(start).Round(time.Second))
}

func (s *smoke) skip(name, why string) {
	s.result.Steps = append(s.result.Steps, smokeStep{Name: name, Result: "skipped", Note: why})
	s.t.Logf("==== STEP %d skipped: %s (%s)", len(s.result.Steps), name, why)
}

// onFailure adds an explanation for when the current step fails.
func (s *smoke) onFailure(f func()) { s.extra = append(s.extra, f) }

// fatalf records the reason for the result and fails the test.
func (s *smoke) fatalf(format string, args ...any) {
	s.t.Helper()
	msg := redact(fmt.Sprintf(format, args...))
	if s.result.Reason == "" {
		s.result.Reason = msg
	}
	s.t.Fatal(msg)
}

func (s *smoke) where() string {
	if s.cur < 0 {
		if n := len(s.result.Steps); n > 0 {
			return fmt.Sprintf("the checks after step %d (%s)", n, s.result.Steps[n-1].Name)
		}
		return "the checks before the first step"
	}
	return fmt.Sprintf("step %d (%s)", s.cur+1, s.result.Steps[s.cur].Name)
}

// diagnose shows why the current step failed: its own explanations, then
// the cluster's state.
func (s *smoke) diagnose(kube kubernetes.Interface) {
	s.t.Logf("==== FAILED at %s. What the cluster looked like:", s.where())
	for _, f := range s.extra {
		f()
	}
	describeCluster(s.t, kube)
}

// cmd runs a program and returns its stdout, failing the test with its
// output when it fails.
func (s *smoke) cmd(ctx context.Context, dir, name string, args ...string) string {
	s.t.Helper()
	s.t.Logf("running: %s %s", name, strings.Join(args, " "))
	c := exec.CommandContext(ctx, name, args...)
	c.Dir = dir
	var stdout, stderr strings.Builder
	c.Stdout, c.Stderr = &stdout, &stderr
	start := time.Now()
	if err := c.Run(); err != nil {
		why := ""
		if ctx.Err() != nil {
			why = fmt.Sprintf(" The smoke test's time (%s) ran out.", smokeBudget)
		}
		s.fatalf("%s %s failed after %s: %v.%s\nstdout:\n%s\nstderr:\n%s", name, strings.Join(args, " "), time.Since(start).Round(time.Second), err, why, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// finish writes the result: the test log, the JSON file, and in GitHub
// Actions an error annotation and the job summary.
func (s *smoke) finish() {
	if s.stopMem != nil {
		s.stopMem()
	}
	r := &s.result
	r.Smoke.Passed = !s.t.Failed() && !s.t.Skipped()
	if !s.start.IsZero() {
		r.Smoke.Seconds = int(time.Since(s.start).Round(time.Second) / time.Second)
	}
	s.memMu.Lock()
	if s.samples > 0 {
		r.Smoke.PeakMemory = fmt.Sprintf("%dMi", (s.peak+(1<<20)-1)>>20)
	}
	s.memMu.Unlock()
	if s.cur >= 0 && s.result.Steps[s.cur].Result == "running" {
		s.result.Steps[s.cur].Result = "failed"
		r.FailedStep = s.result.Steps[s.cur].Name
	}
	if s.t.Skipped() {
		return
	}
	if !r.Smoke.Passed && r.FailedStep == "" {
		r.FailedStep = s.where()
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	s.t.Logf("smoke result:\n%s", b)
	if dir := os.Getenv("HATCHYARD_SMOKE_OUT"); dir != "" && smokeNameRe.MatchString(r.Recipe) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			s.t.Errorf("could not make the folder for the smoke result: %v", err)
		} else if err := os.WriteFile(filepath.Join(dir, r.Recipe+".json"), append(b, '\n'), 0o644); err != nil {
			s.t.Errorf("could not write the smoke result: %v", err)
		}
	}
	if !r.Smoke.Passed {
		msg := fmt.Sprintf("The smoke test of %s failed at %s.", r.Recipe, s.where())
		if r.Reason != "" {
			msg += " " + r.Reason
		}
		msg += " The test log shows the line \"==== FAILED\", followed by the pods that were not ready, their logs and the cluster's warning events."
		s.t.Log(msg)
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			esc := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
			fmt.Printf("::error title=Smoke test of %s failed::%s\n", esc.Replace(r.Recipe), esc.Replace(msg))
		}
	}
	if p := os.Getenv("GITHUB_STEP_SUMMARY"); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
			f.WriteString(s.summary())
			f.Close()
		}
	}
}

// summary is the result as Markdown, for the job summary.
func (s *smoke) summary() string {
	r := s.result
	cell := strings.NewReplacer("|", "\\|", "\r", " ", "\n", " ")
	var b strings.Builder
	verdict := "passed"
	if !r.Smoke.Passed {
		verdict = "FAILED"
	}
	fmt.Fprintf(&b, "### Smoke test of %s %s (revision %d): %s\n\n", r.Recipe, r.Version, r.Revision, verdict)
	peak := r.Smoke.PeakMemory
	if peak == "" {
		peak = "not measured (the cluster's metrics gave no reading)"
	}
	fmt.Fprintf(&b, "| Date | k3s | Seconds | Peak memory |\n|---|---|---|---|\n| %s | %s | %d | %s |\n\n", r.Smoke.Date, cell.Replace(r.Smoke.K3s), r.Smoke.Seconds, cell.Replace(peak))
	if r.Reason != "" {
		fmt.Fprintf(&b, "**Why it failed:** %s\n\n", cell.Replace(truncate(r.Reason, 1500)))
	}
	b.WriteString("| Step | Result | Seconds | Note |\n|---|---|---|---|\n")
	for i, st := range r.Steps {
		fmt.Fprintf(&b, "| %d. %s | %s | %d | %s |\n", i+1, cell.Replace(st.Name), st.Result, st.Seconds, cell.Replace(truncate(st.Note, 300)))
	}
	b.WriteString("\n")
	return b.String()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// watchMemory reads the memory of every app pod (namespaces app-*) from
// the cluster's metrics every 10 seconds and keeps the highest total. The
// metrics server samples every 15 seconds or so, so a short spike can be
// missed; the figure is a floor, not an exact peak.
func (s *smoke) watchMemory(dyn dynamic.Interface) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	gvr := schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}
	go func() {
		defer wg.Done()
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			lctx, lcancel := context.WithTimeout(ctx, 20*time.Second)
			list, err := dyn.Resource(gvr).Namespace("").List(lctx, metav1.ListOptions{})
			lcancel()
			if err == nil {
				var total int64
				for _, p := range list.Items {
					if !strings.HasPrefix(p.GetNamespace(), cluster.AppNamespacePrefix) {
						continue
					}
					cs, _ := p.Object["containers"].([]any)
					for _, c := range cs {
						m, _ := c.(map[string]any)
						usage, _ := m["usage"].(map[string]any)
						if v, ok := usage["memory"].(string); ok {
							if q, err := resource.ParseQuantity(v); err == nil {
								total += q.Value()
							}
						}
					}
				}
				s.memMu.Lock()
				if total > 0 {
					s.samples++
				}
				if total > s.peak {
					s.peak = total
				}
				s.memMu.Unlock()
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	// Stopped before the cluster is deleted, and again (a no-op) when the
	// result is written.
	s.stopMem = sync.OnceFunc(func() { cancel(); wg.Wait() })
	s.t.Cleanup(s.stopMem)
}

func sortedNames(all map[string]*recipes.Recipe) []string {
	out := make([]string, 0, len(all))
	for n := range all {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// recipeTree is the recipe and every recipe it requires, down the chain.
func recipeTree(all map[string]*recipes.Recipe, rec *recipes.Recipe) []*recipes.Recipe {
	out := []*recipes.Recipe{rec}
	for _, q := range rec.Requires {
		if dep, ok := all[q.Recipe]; ok {
			out = append(out, recipeTree(all, dep)...)
		}
	}
	return out
}

func needsRollouts(tree []*recipes.Recipe) bool {
	for _, r := range tree {
		if r.Strategy() == "bluegreen" {
			return true
		}
	}
	return false
}

func anyData(tree []*recipes.Recipe) bool {
	for _, r := range tree {
		if r.HasData() {
			return true
		}
	}
	return false
}

// appWorkloads are the workloads of an installed app: its own, then
// those of each dependency it runs itself. A dependency met by a database
// on the server's shared instance has no workload in the app's namespace.
func appWorkloads(all map[string]*recipes.Recipe, rec *recipes.Recipe, app gateway.App) []string {
	shared := map[string]bool{}
	for _, d := range app.Dependencies {
		if d.Shared {
			shared[d.As] = true
		}
	}
	out := []string{app.Name}
	for _, q := range rec.Requires {
		if dep, ok := all[q.Recipe]; ok && !shared[q.As] {
			out = append(out, workloads(all, dep, recipes.DependencyApp(app.Name, q.As))...)
		}
	}
	return out
}

// workloads are the names of the app's workloads: the app's own, then its
// dependencies', as the engine names them.
func workloads(all map[string]*recipes.Recipe, rec *recipes.Recipe, name string) []string {
	out := []string{name}
	for _, q := range rec.Requires {
		if dep, ok := all[q.Recipe]; ok {
			out = append(out, workloads(all, dep, recipes.DependencyApp(name, q.As))...)
		}
	}
	return out
}

// installRollouts installs Argo Rollouts the way hatchyard add rollouts
// installs its chart: the bundle's pinned chart and values, through
// Hatchyard's own Helm client, into the bundle's namespace.
func installRollouts(ctx context.Context, s *smoke, hk *cluster.Kube, kubeconfig string) {
	cat, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		s.fatalf("the bundles built into this checkout do not load: %v", err)
	}
	m, files, err := cat.Get("rollouts")
	if err != nil {
		s.fatalf("%v", err)
	}
	h := m.Install.Helm
	if h == nil {
		s.fatalf("the rollouts bundle has no Helm chart")
	}
	values, err := fs.ReadFile(files, h.Values)
	if err != nil {
		s.fatalf("could not read the rollouts bundle's values: %v", err)
	}
	if bytes.Contains(values, []byte("{{")) {
		s.fatalf("the rollouts bundle's values are a template now; this test installs them as they are, so it needs the bundle installer instead")
	}
	if err := hk.EnsureNamespace(ctx, m.Name); err != nil {
		s.fatalf("could not make the namespace %s: %v", m.Name, err)
	}
	helm, err := cluster.NewHelm(kubeconfig)
	if err != nil {
		s.fatalf("could not set up Helm: %v", err)
	}
	if err := helm.UpgradeInstall(ctx, m.Name, m.Name, *h, values, 6*time.Minute); err != nil {
		s.fatalf("Argo Rollouts did not install: %v", err)
	}
}

// phase is one gateway, as the console's, with the engine the agent
// runs.
type phase struct {
	s   *smoke
	g   *gateway.Gateway
	gw  *smokeGateway
	eng *engine.Engine
	// st and sec are the gateway's store and secret store, kept for a
	// restart with a newer catalog (carry).
	st  *store.Store
	sec *gateway.Secrets
}

// newPhase opens a gateway with its own store whose recipe catalog is
// gwFS, and an engine whose catalog is engFS (nil: the same).
func (s *smoke) newPhase(ctx context.Context, hk *cluster.Kube, gwFS, engFS fs.FS, snaps engine.Snapshotter, work, label string) *phase {
	dir := filepath.Join(work, "gateway-"+label)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "gw.db"))
	if err != nil {
		s.fatalf("could not open the gateway's store: %v", err)
	}
	s.t.Cleanup(func() { st.Close() })
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		s.t.Fatal(err)
	}
	sec, err := gateway.NewSecrets(st, key)
	if err != nil {
		s.fatalf("could not open the gateway's secret store: %v", err)
	}
	g, err := gateway.New(st, gateway.Options{Secrets: sec, RecipeFS: gwFS, Domain: domain})
	if err != nil {
		s.fatalf("could not start the gateway: %v", err)
	}
	if engFS == nil {
		engFS = gwFS
	}
	gw := &smokeGateway{g: g}
	eng := &engine.Engine{Cluster: hk, Gateway: gw, Recipes: engFS, Domain: domain, Snapshots: snaps,
		Log: func(line string) { s.t.Log(redact(line)) }}
	return &phase{s: s, g: g, gw: gw, eng: eng, st: st, sec: sec}
}

// carry restarts the gateway over its own store, and points the engine,
// at fsys as the catalog built into both: what updating Hatchyard on a
// box does.
func (p *phase) carry(fsys fs.FS) {
	g, err := gateway.New(p.st, gateway.Options{Secrets: p.sec, RecipeFS: fsys, Domain: domain})
	if err != nil {
		p.s.fatalf("could not start the gateway again with the newer catalog: %v", err)
	}
	p.g, p.gw.g, p.eng.Recipes = g, g, fsys
}

// create records the app as the console does, with a fake value for
// every credential and secret setting it must have.
func (p *phase) create(ctx context.Context, rec *recipes.Recipe) gateway.App {
	s := p.s
	app, err := p.g.CreateApp(ctx, smokeOperator, gateway.AppInput{Name: rec.Name, Recipe: rec.Name, Size: "small", CreatedBy: "smoke"})
	if err != nil {
		s.fatalf("The gateway did not record the app: %v", err)
	}
	s.onFailure(func() { p.logApp(app.ID) })
	for need, fields := range rec.RequiredCredentialFields() {
		for _, f := range fields {
			if err := p.g.PutAppCredential(ctx, smokeOperator, app.ID, need+"."+f, []byte(fakeValue(f))); err != nil {
				s.fatalf("The gateway did not take the fake value for %s.%s: %v", need, f, err)
			}
		}
	}
	return app
}

// fakeValue is a made-up credential value: never a real one.
func fakeValue(field string) string {
	switch field {
	case "host":
		return "smtp.example.com"
	case "port":
		return "587"
	case "from":
		return "smoke@example.com"
	case "username", "user":
		return "smoke"
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "fake-" + field + "-for-the-smoke-test-" + hex.EncodeToString(b)
}

func (p *phase) logApp(id string) {
	a, err := p.g.GetApp(context.Background(), id)
	if err != nil {
		p.s.t.Logf("could not read the app record: %v", err)
		return
	}
	p.s.t.Logf("---- app %s (%s %s): state %s: %s", a.Name, a.Recipe, a.RecipeVersion, a.State, redact(a.Message))
}

// request queues a recipe request as the console does, then runs it
// (runQueued).
func (p *phase) request(ctx context.Context, appID, action string, purge bool) (engine.Result, error) {
	queued, err := p.g.QueueInstall(ctx, smokeOperator, gateway.InstallInput{Kind: "recipe", Action: action, App: appID, Purge: purge, RequestedBy: "smoke"})
	if err != nil {
		p.s.fatalf("The gateway refused the %s request: %v", action, err)
	}
	return p.runQueued(ctx, queued)
}

// upgradeApp asks for the upgrade to the newer revision the gateway
// carries, as the console's Upgrade does, then runs it (runQueued).
func (p *phase) upgradeApp(ctx context.Context, appID string) (gateway.AppUpgrade, error) {
	u, err := p.g.UpgradeApp(ctx, smokeOperator, appID, gateway.AppUpgradeInput{RequestedBy: "smoke"})
	if err != nil {
		p.s.fatalf("The gateway refused the upgrade: %v", err)
	}
	_, err = p.runQueued(ctx, u.Request)
	return u, err
}

// runQueued takes the queued request as the agent does, runs it with the
// engine and reports how it went.
func (p *phase) runQueued(ctx context.Context, queued gateway.InstallRequest) (engine.Result, error) {
	s, action := p.s, queued.Action
	req, ok, err := p.g.NextInstall(ctx, smokeAgent, 10*time.Second)
	if err != nil || !ok || req.ID != queued.ID {
		s.fatalf("The agent's side did not get the %s request from the gateway's queue (got %q, %v, %v).", action, req.ID, ok, err)
	}
	res, runErr := p.eng.Run(ctx, req)
	u := gateway.InstallUpdate{State: "done"}
	if runErr != nil {
		u = gateway.InstallUpdate{State: "failed", Message: runErr.Error()}
	}
	if _, err := p.g.ReportInstall(ctx, smokeAgent, req.ID, u); err != nil {
		s.t.Logf("could not report the request's end to the gateway: %v", err)
	}
	return res, runErr
}

// wantState fails unless the app record is in state want.
func (p *phase) wantState(ctx context.Context, id, want string) gateway.App {
	a, err := p.g.GetApp(ctx, id)
	if err != nil {
		p.s.fatalf("could not read the app record: %v", err)
	}
	if a.State != want {
		p.s.fatalf("%s is %s, not %s: %s", a.Name, a.State, want, a.Message)
	}
	return a
}

// checkInstalled checks the state an install leaves: running, or private
// and waiting for a person when the setup is done by hand.
func (p *phase) checkInstalled(ctx context.Context, rec *recipes.Recipe, app gateway.App, res engine.Result) string {
	if rec.Bootstrap != nil && rec.Bootstrap.Manual {
		p.wantState(ctx, app.ID, "needs-setup")
		if !res.Private {
			p.s.fatalf("%s's setup is done by hand, but the install did not leave it private.", app.Name)
		}
		p.noIngress(ctx, app)
		return "running and private, waiting for a person to make its admin"
	}
	a := p.wantState(ctx, app.ID, "running")
	if len(a.Hosts) > 0 {
		return "running at " + strings.Join(a.Hosts, ", ")
	}
	return "running"
}

func (p *phase) noIngress(ctx context.Context, app gateway.App) {
	hosts, err := p.eng.Cluster.IngressHosts(ctx)
	if err != nil {
		p.s.fatalf("could not list the cluster's Ingresses: %v", err)
	}
	for _, h := range hosts {
		if h.Namespace == app.Namespace {
			p.s.fatalf("%s is still private, but has an Ingress for %s.", app.Name, h.Host)
		}
	}
}

// checkBootstrap checks the outputs of the automatic first-run setup are
// kept in the gateway, which the engine requires before it gives the app
// its address.
func (p *phase) checkBootstrap(ctx context.Context, rec *recipes.Recipe, app gateway.App) string {
	sec, err := p.g.AppSecretsFor(ctx, smokeAgent, app.ID)
	if err != nil {
		p.s.fatalf("could not read the app's values from the gateway: %v", err)
	}
	var missing []string
	for _, o := range rec.Bootstrap.OutputNames() {
		if sec.Outputs[app.Name+"."+o] == "" {
			missing = append(missing, o)
		}
	}
	if len(missing) > 0 {
		p.s.fatalf("The first-run setup did not keep %s in the gateway.", strings.Join(missing, ", "))
	}
	return "kept " + strings.Join(rec.Bootstrap.OutputNames(), ", ")
}

// publishManual records a manual setup as done, as a publish would have
// after a person made the admin, and upgrades: the app gets its address.
func (p *phase) publishManual(ctx context.Context, rec *recipes.Recipe, app gateway.App) engine.Result {
	if err := p.g.PutAppGenerated(ctx, smokeAgent, app.ID, app.Name+"."+recipes.SetupConfirmed, []byte("smoke test")); err != nil {
		p.s.fatalf("could not record the setup as done: %v", err)
	}
	res, err := p.request(ctx, app.ID, "upgrade", false)
	if err != nil {
		p.s.fatalf("The upgrade after the setup failed: %v", err)
	}
	p.wantState(ctx, app.ID, "running")
	if len(rec.Hosts) > 0 && len(res.Hosts) == 0 {
		p.s.fatalf("%s's setup is done, but it got no address.", app.Name)
	}
	return res
}

// smokeHTTP is an HTTP client that trusts the test's CA and sends every
// request to the cluster's HTTPS port on 127.0.0.1, whatever the name:
// no DNS is needed.
func smokeHTTP(t *testing.T, caFile, port string) *http.Client {
	hc := testHTTP(t, caFile, 20*time.Second)
	tr := hc.Transport.(*http.Transport)
	var d net.Dialer
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}
	return hc
}

// checkAddress waits until each host answers through Traefik over HTTPS:
// the app's health path when its health check is HTTP, otherwise /. Any
// answer under 500 that is not Traefik's own 404 counts.
func checkAddress(ctx context.Context, s *smoke, hc *http.Client, rec *recipes.Recipe, hosts []string) string {
	p := "/"
	if rec.Health.HTTP != nil && rec.Health.HTTP.Path != "" {
		p = rec.Health.HTTP.Path
	}
	var notes []string
	for _, h := range hosts {
		url := "https://" + h + p
		var code int
		waitFor(ctx, s.t, 4*time.Minute, url+" to answer", func() error {
			c, body, err := httpsGet(ctx, hc, url)
			if err != nil {
				return err
			}
			if c == http.StatusNotFound && strings.Contains(body, "404 page not found") {
				return errors.New("Traefik has no route for it yet (404 page not found)")
			}
			if c >= 500 {
				return fmt.Errorf("it answers %d: %s", c, truncate(strings.TrimSpace(body), 300))
			}
			code = c
			return nil
		})
		notes = append(notes, fmt.Sprintf("%s answers %d", url, code))
	}
	return strings.Join(notes, "; ")
}

// waitWorkloads waits until each workload (a Deployment, or a Rollout for
// a blue/green app) is ready.
func waitWorkloads(ctx context.Context, s *smoke, hk *cluster.Kube, ns string, names []string) {
	for _, n := range names {
		waitFor(ctx, s.t, 6*time.Minute, n+" to be ready again", func() error {
			ok, msg, err := hk.AppReady(ctx, ns, n, "Deployment")
			if err != nil {
				ok, msg, err = hk.AppReady(ctx, ns, n, "Rollout")
			}
			if err != nil {
				return err
			}
			if !ok {
				return errors.New(msg)
			}
			return nil
		})
	}
}

func waitNamespaceGone(ctx context.Context, s *smoke, kube kubernetes.Interface, ns string) {
	waitFor(ctx, s.t, 4*time.Minute, "namespace "+ns+" to be deleted", func() error {
		_, err := kube.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		return errors.New("it is still there")
	})
}

// backupAndRestore backs each item up and restores it from that snapshot,
// through the backup runner.
func backupAndRestore(ctx context.Context, s *smoke, runner *backup.Runner, items []backup.Item) string {
	var notes []string
	for _, it := range items {
		snap, err := runner.Backup(ctx, it, "manual")
		if err != nil {
			s.fatalf("The backup of %s (%s) failed: %v", it.Title, it.How(), err)
		}
		if snap.Bytes == 0 {
			s.fatalf("The backup of %s (%s) is empty.", it.Title, it.How())
		}
		if !it.Restorable() {
			notes = append(notes, fmt.Sprintf("%s: %s, %d bytes; Hatchyard cannot put it back by itself", it.Title, it.How(), snap.Bytes))
			continue
		}
		if _, err := runner.Restore(ctx, it, snap.ID, backup.Source{}); err != nil {
			s.fatalf("The restore of %s (%s) failed: %v", it.Title, it.How(), err)
		}
		notes = append(notes, fmt.Sprintf("%s: %s, %d bytes, restored", it.Title, it.How(), snap.Bytes))
	}
	return strings.Join(notes, "; ")
}

// releasesBeforeSharedDatabases are the releases whose gateway gave every
// app an instance of its own of each database it requires.
var releasesBeforeSharedDatabases = []string{"v0.1.0", "v0.2.0"}

func prevBeforeSharedDatabases(tag string) bool {
	return slices.Contains(releasesBeforeSharedDatabases, tag)
}

// upgradeFromPrevious installs the previous revision with a gateway and
// engine that carry it, then restarts both with this revision built in and
// upgrades the app to it through the gateway's upgrade, as a box does once
// its hatchyard carries the new recipe. A released revision that does not
// install is a fact of the past: when its install ends in the gateway's
// failed state, the upgrade must fix it (previousInstall).
func upgradeFromPrevious(ctx context.Context, s *smoke, hk *cluster.Kube, kube kubernetes.Interface, sb *smokeSnapshots, work string, rec *recipes.Recipe, all map[string]*recipes.Recipe, prevFS fs.FS, relTag string) string {
	prevAll, err := recipes.LoadAll(prevFS, recipes.BuiltinTypes)
	if err != nil {
		s.fatalf("the previous revision does not load: %v", err)
	}
	prev := prevAll[rec.Name]
	ph := s.newPhase(ctx, hk, prevFS, nil, sb, work, "previous")
	app := ph.create(ctx, prev)
	if prevBeforeSharedDatabases(relTag) {
		// The release that shipped this revision had no shared databases:
		// its gateway gave the app an instance of its own of each recipe
		// it requires, and the upgrade keeps that.
		if err := ph.st.ClearAppDependencies(app.ID); err != nil {
			s.fatalf("could not record %s as an app of %s: %v", app.Name, relTag, err)
		}
		app.Dependencies = nil
	}
	res, err := ph.request(ctx, app.ID, "add", false)
	state := ""
	if err != nil {
		if a, gerr := ph.g.GetApp(ctx, app.ID); gerr == nil {
			state = a.State
		}
	}
	broken, why := previousInstall(err, state, ctx.Err())
	if why != nil {
		s.fatalf("The install of the previous revision failed: %v", why)
	}
	manual := rec.Bootstrap != nil && rec.Bootstrap.Manual
	if broken {
		s.t.Logf("the released revision %s revision %d does not install (known); checking that upgrading fixes it. Its install said: %v", prev.Version, prev.Revision, redact(err.Error()))
	} else {
		ph.checkInstalled(ctx, prev, app, res)
		if prev.Bootstrap != nil && prev.Bootstrap.Manual {
			ph.publishManual(ctx, prev, app)
		}
	}
	// The box now carries this revision.
	ph.carry(recipesfs.FS)
	digest, err := recipes.Digest(recipesfs.FS, rec.Name)
	if err != nil {
		s.fatalf("could not read this revision's digest: %v", err)
	}
	before := sb.count()
	u, err := ph.upgradeApp(ctx, app.ID)
	if err != nil {
		s.fatalf("The upgrade from the previous revision failed: %v", err)
	}
	if u.To.SHA256 != digest {
		s.fatalf("The gateway upgraded to %s revision %d, not this revision.", u.To.Version, u.To.Revision)
	}
	a, err := ph.g.GetApp(ctx, app.ID)
	if err != nil {
		s.fatalf("could not read the app record: %v", err)
	}
	if !slices.Contains(statesAfterUpgrade(broken, manual), a.State) {
		s.fatalf("%s is %s after the upgrade, not %s: %s", a.Name, a.State, strings.Join(statesAfterUpgrade(broken, manual), " or "), a.Message)
	}
	if a.RecipeSHA256 != digest || a.RecipeRevision != rec.Revision || a.UpgradeTo != nil {
		s.fatalf("The upgrade ran, but the record says %s revision %d, not %s revision %d.", a.RecipeVersion, a.RecipeRevision, rec.Version, rec.Revision)
	}
	taken := sb.count() - before
	waitWorkloads(ctx, s, hk, app.Namespace, appWorkloads(all, rec, app))
	if _, err := ph.request(ctx, app.ID, "remove", true); err != nil {
		s.fatalf("The purge after the upgrade failed: %v", err)
	}
	waitNamespaceGone(ctx, s, kube, app.Namespace)
	from := fmt.Sprintf("%s revision %d", prev.Version, prev.Revision)
	if broken {
		from += " (released, and it does not install: the upgrade fixed it)"
	}
	return fmt.Sprintf("%s to %s revision %d: %s; %d backups taken first; then removed with its data", from, rec.Version, rec.Revision, a.State, taken)
}

// previousRevision finds the recipe's previous revision: the newest one a
// release shipped (a vX.Y.Z tag in the history of HATCHYARD_SMOKE_BASE,
// default HEAD) whose version or revision differs from this one. Revisions
// that only ever sat on main between releases are passed over: no box ran
// them, so no box upgrades from them. It returns the shipped catalog with
// that file in its place, the tag, and a few words: what it found, or why
// there is none. It returns an error when it cannot tell.
func previousRevision(ctx context.Context, root string, rec *recipes.Recipe) (fs.FS, string, string, error) {
	base := strings.TrimSpace(os.Getenv("HATCHYARD_SMOKE_BASE"))
	if base == "" {
		base = "HEAD"
	}
	if !smokeRefRe.MatchString(base) {
		return nil, "", "", fmt.Errorf("HATCHYARD_SMOKE_BASE=%q is not a git commit or ref", base)
	}
	file := path.Join("recipes", rec.Name, recipes.FileName)
	rel, err := previousReleased(ctx, root, base, file, rec.Version, rec.Revision)
	if err != nil {
		return nil, "", "", err
	}
	if rel == nil {
		return nil, "", fmt.Sprintf("no released revision before this one (no release tag vX.Y.Z in the history of %s ships an earlier revision of %s)", base, rec.Name), nil
	}
	data := rel.Data
	what := fmt.Sprintf("%s revision %d", rel.Version, rel.Revision)
	fsys, err := withRecipe(recipesfs.FS, rec.Name, data)
	if err != nil {
		return nil, "", "", fmt.Errorf("could not build the catalog with the previous revision: %v", err)
	}
	_, loadErr := recipes.LoadAll(fsys, recipes.BuiltinTypes)
	if loadErr != nil {
		// Checks added since often refuse an old revision for its
		// marketplace fields alone (a headline, use_when), which change
		// nothing on the cluster. Those fields are taken from this
		// revision; what runs stays the previous revision's.
		cur, err := fs.ReadFile(recipesfs.FS, path.Join(rec.Name, recipes.FileName))
		if err != nil {
			return nil, "", "", fmt.Errorf("could not read this revision: %v", err)
		}
		merged, err := withListingOf(data, cur)
		if err == nil {
			fsys, err = withRecipe(recipesfs.FS, rec.Name, merged)
		}
		if err == nil {
			_, err = recipes.LoadAll(fsys, recipes.BuiltinTypes)
		}
		if err != nil {
			return nil, "", fmt.Sprintf("the previous revision (%s, released in %s) does not load with this Hatchyard: %v", what, rel.Tag, loadErr), nil
		}
		what += ", with this revision's marketplace fields"
	}
	return fsys, rel.Tag, what, nil
}

// listingKeys are the recipe's top-level fields the marketplace shows and
// the update bot reads; none changes what runs on the cluster.
var listingKeys = map[string]bool{"title": true, "summary": true, "headline": true, "search_terms": true, "use_when": true,
	"tags": true, "category": true, "homepage": true, "license": true, "maintainers": true, "listing": true, "update": true}

// withListingOf is the recipe prev with its listing fields replaced by
// cur's: removed when cur has none, added when only cur has them.
func withListingOf(prev, cur []byte) ([]byte, error) {
	var p, c yaml.Node
	if err := yaml.Unmarshal(prev, &p); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(cur, &c); err != nil {
		return nil, err
	}
	if len(p.Content) != 1 || len(c.Content) != 1 || p.Content[0].Kind != yaml.MappingNode || c.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("a recipe is not a YAML mapping")
	}
	pm, cm := p.Content[0], c.Content[0]
	var kept []*yaml.Node
	for i := 0; i+1 < len(pm.Content); i += 2 {
		if !listingKeys[pm.Content[i].Value] {
			kept = append(kept, pm.Content[i], pm.Content[i+1])
		}
	}
	for i := 0; i+1 < len(cm.Content); i += 2 {
		if listingKeys[cm.Content[i].Value] {
			kept = append(kept, cm.Content[i], cm.Content[i+1])
		}
	}
	pm.Content = kept
	return yaml.Marshal(&p)
}

// withRecipe is a copy of fsys with <name>/recipe.yaml replaced by data.
func withRecipe(fsys fs.FS, name string, data []byte) (fs.FS, error) {
	m := fstest.MapFS{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		m[p] = &fstest.MapFile{Data: b, Mode: 0o644}
		return nil
	})
	if err != nil {
		return nil, err
	}
	m[path.Join(name, recipes.FileName)] = &fstest.MapFile{Data: data, Mode: 0o644}
	return m, nil
}

// smokeGateway is the engine's gateway over the in-process gateway, with
// the agent's key name.
type smokeGateway struct {
	g *gateway.Gateway
}

func (p *smokeGateway) App(ctx context.Context, id string) (gateway.App, error) {
	return p.g.GetApp(ctx, id)
}

func (p *smokeGateway) AppSecrets(ctx context.Context, id string) (gateway.AppSecrets, error) {
	return p.g.AppSecretsFor(ctx, smokeAgent, id)
}

func (p *smokeGateway) PutAppGenerated(ctx context.Context, id, name string, v []byte) error {
	return p.g.PutAppGenerated(ctx, smokeAgent, id, name, v)
}

func (p *smokeGateway) PutAppOutput(ctx context.Context, id, name string, v []byte) error {
	return p.g.PutAppOutput(ctx, smokeAgent, id, name, v)
}

func (p *smokeGateway) ReportApp(ctx context.Context, id string, st gateway.AppStatus) (gateway.App, error) {
	return p.g.ReportApp(ctx, smokeAgent, id, st)
}

// smokeSnapshots is the engine's Snapshotter, as the agent's: every item
// of the app is backed up before an upgrade or a removal.
type smokeSnapshots struct {
	runner *backup.Runner
	fsys   fs.FS
	mu     sync.Mutex
	taken  int
}

func (b *smokeSnapshots) Snapshot(ctx context.Context, app gateway.App, reason string) (bool, error) {
	all, err := recipes.LoadAll(b.fsys, recipes.BuiltinTypes)
	if err != nil {
		return false, err
	}
	items, err := backup.AppItems(app, all)
	if err != nil {
		return false, err
	}
	for _, it := range items {
		snap, err := b.runner.Backup(ctx, it, reason)
		if err != nil {
			return true, err
		}
		if snap.Bytes == 0 {
			return true, fmt.Errorf("the backup of %s is empty", it.Title)
		}
		b.mu.Lock()
		b.taken++
		b.mu.Unlock()
	}
	return true, nil
}

func (b *smokeSnapshots) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.taken
}

// smokeBackups sets backups up on the cluster with the real runner, a
// fake target and a fresh random repository key. The runner fences the
// backup namespace and starts its I/O pods for real; only the restic pod
// in the backup namespace is not started: its commands run against a
// store in this process (smokeRestic).
func smokeBackups(ctx context.Context, s *smoke, hk *cluster.Kube, work string) *backup.Runner {
	key, err := backup.NewRepoKey()
	if err != nil {
		s.t.Fatal(err)
	}
	r := &backup.Runner{
		Cluster:  &smokeBackupCluster{Kube: hk, sessions: map[string]bool{}, restic: newSmokeRestic()},
		Host:     "smoke-stack",
		Settings: backup.SettingsFile(filepath.Join(work, "backup", "settings.json")),
		Lookup: func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP(smokeEndpointIP)}, nil
		},
		Log: func(line string) { s.t.Log(redact(line)) },
	}
	target := backup.Target{Endpoint: smokeEndpoint, Bucket: "smoke-backups", Region: "us-east-1",
		AccessKeyID: "smokefakeaccesskey", SecretAccessKey: "smoke-fake-secret-key"}
	if _, err := r.Setup(ctx, target, key, "smoke-stack"); err != nil {
		s.fatalf("Backups could not be set up on the cluster: %v", err)
	}
	return r
}

// smokeBackupCluster is the cluster as backups see it, but for the restic
// pod in the backup namespace: it is never started, and its commands run
// in smokeRestic.
type smokeBackupCluster struct {
	*cluster.Kube
	mu       sync.Mutex
	sessions map[string]bool
	restic   *smokeRestic
}

func (c *smokeBackupCluster) session(ns, pod string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return ns == backup.Namespace && c.sessions[pod]
}

func (c *smokeBackupCluster) StartPod(ctx context.Context, pod *corev1.Pod) (string, error) {
	if pod.Namespace == backup.Namespace {
		c.mu.Lock()
		c.sessions[pod.Name] = true
		c.mu.Unlock()
		return pod.Name, nil
	}
	return c.Kube.StartPod(ctx, pod)
}

func (c *smokeBackupCluster) DeletePod(ctx context.Context, ns, name string) error {
	if c.session(ns, name) {
		c.mu.Lock()
		delete(c.sessions, name)
		c.mu.Unlock()
		return nil
	}
	return c.Kube.DeletePod(ctx, ns, name)
}

func (c *smokeBackupCluster) Exec(ctx context.Context, ns, pod, container string, cmd []string, stdin io.Reader, stdout io.Writer) error {
	if c.session(ns, pod) && container == "restic" {
		return c.restic.run(cmd, stdin, stdout)
	}
	return c.Kube.Exec(ctx, ns, pod, container, cmd, stdin, stdout)
}

// smokeExit is a command that exited non-zero, as client-go reports it.
type smokeExit struct {
	code int
	msg  string
}

func (e *smokeExit) Error() string {
	return fmt.Sprintf("command terminated with exit code %d: %s", e.code, e.msg)
}
func (e *smokeExit) ExitStatus() int { return e.code }

// smokeRestic answers the restic commands the runner sends, keeping the
// snapshots in memory: init, cat config, backup --stdin, snapshots, dump
// and forget.
type smokeRestic struct {
	mu     sync.Mutex
	inited bool
	n      int
	snaps  []smokeSnap
}

type smokeSnap struct {
	id, host, item, reason, file string
	data                         []byte
	at                           time.Time
}

func newSmokeRestic() *smokeRestic { return &smokeRestic{} }

func smokeFlag(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func smokeTag(args []string, prefix string) string {
	for i, a := range args {
		if a == "--tag" && i+1 < len(args) && strings.HasPrefix(args[i+1], prefix) {
			return strings.TrimPrefix(args[i+1], prefix)
		}
	}
	return ""
}

func (r *smokeRestic) run(cmd []string, stdin io.Reader, stdout io.Writer) error {
	if len(cmd) < 2 {
		return &smokeExit{1, "no restic command"}
	}
	args := cmd[1:]
	for len(args) > 1 && args[0] == "-o" {
		args = args[2:]
	}
	var in []byte
	if stdin != nil {
		var err error
		if in, err = io.ReadAll(stdin); err != nil {
			return &smokeExit{1, "reading the backup stream failed: " + err.Error()}
		}
	}
	var out bytes.Buffer
	err := r.locked(args, in, &out)
	if _, werr := stdout.Write(out.Bytes()); err == nil {
		err = werr
	}
	return err
}

func (r *smokeRestic) locked(args []string, in []byte, out io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if args[0] == "init" {
		r.inited = true
		return nil
	}
	if !r.inited {
		return &smokeExit{10, "repository does not exist"}
	}
	switch args[0] {
	case "backup":
		r.n++
		sum := sha256.Sum256(append([]byte(strconv.Itoa(r.n)+"\x00"), in...))
		id := hex.EncodeToString(sum[:])
		r.snaps = append(r.snaps, smokeSnap{id: id, host: smokeFlag(args, "--host"), item: smokeTag(args, "item="), reason: smokeTag(args, "reason="),
			file: smokeFlag(args, "--stdin-filename"), data: in, at: time.Now().UTC()})
		fmt.Fprintf(out, "{\"message_type\":\"summary\",\"snapshot_id\":%q,\"total_bytes_processed\":%d}\n", id, len(in))
	case "snapshots":
		item, host := smokeTag(args, "item="), smokeFlag(args, "--host")
		list := []map[string]any{}
		for _, sn := range r.snaps {
			if sn.host == host && (item == "" || sn.item == item) {
				list = append(list, map[string]any{"id": sn.id, "time": sn.at, "paths": []string{"/" + sn.file},
					"tags":    []string{"item=" + sn.item, "reason=" + sn.reason},
					"summary": map[string]any{"total_bytes_processed": len(sn.data)}})
			}
		}
		b, _ := json.Marshal(list)
		out.Write(b)
	case "dump":
		if len(args) < 3 {
			return &smokeExit{1, "dump needs a snapshot and a file"}
		}
		for _, sn := range r.snaps {
			if sn.id == args[1] && "/"+sn.file == args[2] {
				out.Write(sn.data)
				return nil
			}
		}
		return &smokeExit{1, "no such snapshot or file"}
	case "forget":
		if len(args) >= 3 && args[1] == "--prune" {
			drop := map[string]bool{}
			for _, id := range args[2:] {
				drop[id] = true
			}
			kept := r.snaps[:0]
			for _, sn := range r.snaps {
				if !drop[sn.id] {
					kept = append(kept, sn)
				}
			}
			r.snaps = kept
		}
	}
	return nil
}
