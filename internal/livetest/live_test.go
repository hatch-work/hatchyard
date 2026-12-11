//go:build live

// Package livetest installs Hatchyard for real, end to end, the way a
// person and their AI would use it: a k3d cluster on this machine, the
// gateway built from this checkout, then the registry, Gitea, Argo Rollouts
// and ArgoCD from their bundles (no Jenkins: the gateway's build queue
// builds). An AI's client key then creates the demo site's repository and
// ArgoCD application over MCP, pushes the site, waits for the build queue
// to build, scan and hand it over (builds.wait), and
// for ArgoCD to deploy it (argocd.deploy_and_wait), and the site must answer
// over HTTPS. Then a key holding every group calls every tool of every
// installed bundle (tools_test.go): reads on the demo's real data, changes
// and deletes on throwaway resources; coverage_test.go, which runs without
// the build tag, fails when a shipped tool has no call here. Last, one
// bundle is upgraded (hatchyard upgrade gitea), the stack must still
// answer, and the gateway's activity API must show every call. It needs Linux, docker, k3d and the internet
// (images, Helm charts and sslip.io's DNS), and takes about 35 minutes. The
// build tag is the opt-in:
//
//	go test -tags live -timeout 46m ./internal/livetest/ -v
//
// Every step logs "==== STEP n: what" when it starts. When one fails, the
// test says which step, the reason, and then the state of the cluster: the
// pods that are not ready with the end of their logs, the gateway's log and
// the latest warning events.
package livetest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

const (
	clusterName = "hy-live"
	// nodeContainer is the docker container of the cluster's one node.
	nodeContainer = "k3d-" + clusterName + "-server-0"
	domain        = "127.0.0.1.sslip.io"
	gatewayURL    = "https://yard." + domain
	// The image as built from deploy/gateway/Dockerfile, then the same
	// image trusting the test's CA, which is what the cluster runs.
	builtImage = "hatchyard-gateway:live-build"
	liveImage  = "hatchyard-gateway:live"
	tlsSecret  = "hatchyard-live-tls"
	// clientName holds gitea:read only; aiName holds what the demo's AI
	// needs (docs/demo.md, step 3).
	clientName = "live"
	aiName     = "live-ai"
	toolName   = "gitea.repo_search"
	// budget is the whole test's; the workflow's job stops at 50 minutes.
	budget = 44 * time.Minute
)

// stackHosts are the names the stack serves, which the cluster's own DNS
// sends to Traefik (see pointNamesAtTraefik). Jenkins is installed late,
// for its tools, but its name must be there from the start.
var stackHosts = []string{"yard", "gitea", "jenkins", "argocd"}

// secretPattern matches Hatchyard keys, so nothing the test logs shows one.
var secretPattern = regexp.MustCompile(`hy_[A-Za-z0-9_-]+`)

func redact(s string) string { return secretPattern.ReplaceAllString(s, "hy_<hidden>") }

func TestLiveFullStack(t *testing.T) {
	l := newLive(t)
	if runtime.GOOS != "linux" {
		t.Fatalf("The live test runs on Linux only: it trusts its own certificate authority through SSL_CERT_FILE, which Go honours only on Linux. This machine runs %s.", runtime.GOOS)
	}
	for _, tool := range []string{"docker", "k3d"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("The live test needs %s on the PATH, and it is not there. Install %s, then run the test again.", tool, tool)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	cfgDir := filepath.Join(work, "config")
	bin := filepath.Join(work, "hatchyard")
	kubeconfig := filepath.Join(work, "kubeconfig")
	// A throwaway certificate authority and a certificate for
	// *.127.0.0.1.sslip.io. Made here, never saved anywhere but the temp dir.
	caFile, certPEM, keyPEM := makeCerts(t, work)
	env := []string{"SSL_CERT_FILE=" + caFile}

	l.step("build the hatchyard program and the gateway image from this checkout", func() {
		run(ctx, t, root, nil, "go", "build", "-o", bin, "./cmd/hatchyard")
		run(ctx, t, root, nil, "docker", "build", "-f", "deploy/gateway/Dockerfile", "--build-arg", "VERSION=live", "-t", builtImage, ".")
		// The gateway calls the tools at https://<tool>.127.0.0.1.sslip.io
		// from inside the cluster, so it must trust the test's CA too.
		caCtx := filepath.Join(work, "ca-image")
		if err := os.MkdirAll(caCtx, 0o755); err != nil {
			t.Fatal(err)
		}
		copyFile(t, caFile, filepath.Join(caCtx, "live-ca.pem"))
		writeFile(t, filepath.Join(caCtx, "Dockerfile"), "FROM "+builtImage+"\nCOPY live-ca.pem /tmp/live-ca.pem\nRUN cat /tmp/live-ca.pem >> /etc/ssl/certs/ca-certificates.crt && rm /tmp/live-ca.pem\n")
		run(ctx, t, caCtx, nil, "docker", "build", "-t", liveImage, ".")
	})

	var kube kubernetes.Interface
	var dyn dynamic.Interface
	var hk *cluster.Kube
	l.step("create the k3d cluster", func() {
		_ = exec.Command("k3d", "cluster", "delete", clusterName).Run() // a cluster left by an earlier run
		t.Cleanup(func() {
			out, err := exec.Command("k3d", "cluster", "delete", clusterName).CombinedOutput()
			if err != nil {
				t.Errorf("could not delete the k3d cluster %s: %v\n%s", clusterName, err, out)
			}
		})
		run(ctx, t, root, nil, "k3d", "cluster", "create", clusterName, "--port", "443:443@loadbalancer", "--port", "80:80@loadbalancer", "--wait")
		writeFile(t, kubeconfig, run(ctx, t, root, nil, "k3d", "kubeconfig", "get", clusterName))
		run(ctx, t, root, nil, "k3d", "image", "import", liveImage, "-c", clusterName)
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
				l.diagnose(kube)
			}
		})
	})

	l.step("serve HTTPS with the test certificate and send the stack's names to Traefik inside the cluster", func() {
		// HTTPS without Let's Encrypt: Traefik's default certificate is the
		// test's, and inside the cluster the sslip.io names lead to Traefik.
		useTestCertificate(ctx, t, kube, dyn, certPEM, keyPEM)
		pointNamesAtTraefik(ctx, t, kube)
	})

	l.step("install the gateway (hatchyard up)", func() {
		upOut := run(ctx, t, work, env, bin, "up",
			"--kubeconfig", kubeconfig,
			"--domain", domain,
			"--email", "live@example.com",
			"--gateway-image", liveImage,
			"--config-dir", cfgDir)
		env = append(env, exportLines(t, upOut)...)
		if _, err := os.Stat(filepath.Join(cfgDir, "operator.key")); err != nil {
			t.Fatalf("up did not save the operator key in %s: %v", cfgDir, err)
		}
	})

	// The registry comes first: pointing the node at it restarts the node,
	// and every pod with it, so the fewer pods the faster.
	l.step("install the registry (hatchyard add registry) and point the node's container runtime at it", func() {
		out := run(ctx, t, work, env, bin, "add", "registry")
		if !strings.Contains(out, "registry is ready") {
			t.Fatalf("hatchyard add registry did not say the registry is ready:\n%s", redact(out))
		}
		pointNodeAtRegistry(ctx, t, kube, hk, nodeContainer, work, caFile, cfgDir)
	})

	l.step("install Gitea (hatchyard add gitea)", func() {
		run(ctx, t, work, env, bin, "add", "gitea")
	})

	var clientKey string
	l.step("make a client key and call gitea.repo_search through the gateway over MCP", func() {
		keyOut := run(ctx, t, work, env, bin, "keys", "create", "--name", clientName, "--grant", "gitea:read")
		if clientKey = secretPattern.FindString(keyOut); clientKey == "" {
			t.Fatal("keys create did not print a key")
		}
		callGitea(ctx, t, caFile, clientKey)
	})

	l.step("install Argo Rollouts (hatchyard add rollouts)", func() {
		run(ctx, t, work, env, bin, "add", "rollouts")
	})

	l.step("install ArgoCD (hatchyard add argocd) and let it trust the test's CA for Gitea", func() {
		run(ctx, t, work, env, bin, "add", "argocd")
		trustCAInArgo(ctx, t, kube, hk, caFile)
	})

	l.step("get the stack ready for the demo site (hatchyard demo)", func() {
		run(ctx, t, work, env, bin, "demo")
	})

	l.step("hatchyard status says every tool answers", func() {
		out := run(ctx, t, work, env, bin, "status")
		t.Logf("hatchyard status:\n%s", redact(out))
	})

	var ai *aiClient
	l.step("make the AI's client key (docs/demo.md, step 3) and check it sees the demo's tools", func() {
		keyOut := run(ctx, t, work, env, bin, "keys", "create", "--name", aiName,
			"--grant", "gitea:read,write", "--grant", "builds:read,build", "--grant", "argocd:read,deploy")
		key := secretPattern.FindString(keyOut)
		if key == "" {
			t.Fatal("keys create did not print a key")
		}
		ai = newAI(t, caFile, key)
		ai.mustSee(ctx, "gitea.create_org_repo", "gitea.repo_change_files", "gitea.repo_get_combined_status_by_ref",
			"argocd.app_create", "argocd.deploy_and_wait", "builds.wait", "builds.list", "builds.log")
	})

	l.step("the AI creates the repository yard/site and its ArgoCD application yard-site over MCP", func() {
		createSite(ctx, t, ai)
	})

	marker := "Hatchyard live run " + time.Now().UTC().Format("20060102T150405Z")
	var sha string
	l.step("the AI pushes the demo site to yard/site over MCP (gitea.repo_change_files)", func() {
		sha = pushSite(ctx, t, ai, root, marker)
	})

	l.step("the build queue builds, scans and hands over the push (followed with builds.wait)", func() {
		l.onFailure(func() { logBuild(t, ai) })
		id := waitPipeline(ctx, t, ai, sha)
		logScan(ctx, t, ai, id)
	})

	l.step("ArgoCD deploys the new image (argocd.deploy_and_wait)", func() {
		l.onFailure(func() { logApp(t, ai, siteApp) })
		waitDeploy(ctx, t, ai, sha)
	})

	l.step("the site answers at https://"+cluster.DemoHost(domain)+" with the pushed page", func() {
		checkSite(ctx, t, caFile, marker)
	})

	l.step("install Jenkins for its tools (hatchyard add jenkins), and let it trust the test's CA; from now on Jenkins builds pushes", func() {
		run(ctx, t, work, env, bin, "add", "jenkins")
		trustCAInJenkins(ctx, t, kube, hk, caFile)
	})

	var tools *sweep
	l.step("call every tool of every installed bundle with a key holding every group: reads on real data, changes and deletes on throwaway resources", func() {
		args := []string{"keys", "create", "--name", toolsName}
		for _, g := range toolsGrants {
			args = append(args, "--grant", g)
		}
		keyOut := run(ctx, t, work, env, bin, args...)
		key := secretPattern.FindString(keyOut)
		if key == "" {
			t.Fatal("keys create did not print a key")
		}
		tools = callEveryTool(ctx, t, l, newAI(t, caFile, key), sha)
	})

	l.step("upgrade Gitea (hatchyard upgrade gitea, from the bundle's previous revision)", func() {
		// The stack is current, so make it look one revision behind: what a
		// box sees after a new hatchyard brings a new Gitea bundle.
		in, err := config.LoadInstall(cfgDir)
		if err != nil {
			t.Fatalf("could not read the install's config in %s: %v", cfgDir, err)
		}
		rec := in.Bundles["gitea"]
		rec.Revision--
		in.Bundles["gitea"] = rec
		if err := config.SaveInstall(cfgDir, in); err != nil {
			t.Fatalf("could not write the install's config: %v", err)
		}
		out := run(ctx, t, work, env, bin, "upgrade", "gitea")
		if !strings.Contains(out, "gitea upgraded to") {
			t.Fatalf("hatchyard upgrade gitea did not say it upgraded Gitea:\n%s", redact(out))
		}
	})

	l.step("after the upgrade, Gitea answers over MCP and hatchyard status says every tool answers", func() {
		callGitea(ctx, t, caFile, clientKey)
		run(ctx, t, work, env, bin, "status")
	})

	l.step("hatchyard logs shows every call, allowed and successful", func() {
		checkLogged(ctx, t, work, env, bin, clientName, toolName)
		checkLogged(ctx, t, work, env, bin, aiName, "gitea.create_org_repo", "argocd.app_create", "gitea.repo_change_files", "builds.wait", "argocd.deploy_and_wait")
	})

	l.step("the gateway's activity API (the console dashboard's) has a successful row and numbers for every tool the sweep called", func() {
		checkTracked(ctx, t, tools, caFile, cfgDir)
	})
}

// live tracks which step the test is on, so a failure says which one.
type live struct {
	t       *testing.T
	n       int
	current string
	// extra explain a failure of the current step, before the cluster's
	// state is shown. They must not fail the test themselves.
	extra []func()
}

func newLive(t *testing.T) *live {
	l := &live{t: t}
	t.Cleanup(l.summary)
	return l
}

func (l *live) step(name string, fn func()) {
	l.n++
	l.current = fmt.Sprintf("step %d (%s)", l.n, name)
	l.extra = nil
	l.t.Logf("==== STEP %d: %s", l.n, name)
	start := time.Now()
	fn()
	l.t.Logf("==== STEP %d passed in %s", l.n, time.Since(start).Round(time.Second))
}

// onFailure adds an explanation for when the current step fails.
func (l *live) onFailure(f func()) { l.extra = append(l.extra, f) }

func (l *live) where() string {
	if l.current == "" {
		return "the checks before the first step"
	}
	return l.current
}

// diagnose shows why the current step failed: its own explanations, then
// the cluster's state.
func (l *live) diagnose(kube kubernetes.Interface) {
	l.t.Logf("==== FAILED at %s. What the stack looked like:", l.where())
	for _, f := range l.extra {
		f()
	}
	describeCluster(l.t, kube)
}

// summary repeats which step failed as the test's last words, as a GitHub
// Actions error (shown on the run's page) and in the job summary.
func (l *live) summary() {
	if !l.t.Failed() {
		return
	}
	msg := "The live test failed at " + l.where() + ". The reason is in the test log at the line \"==== FAILED\", followed by the pods that were not ready, their logs and the cluster's warning events."
	l.t.Log(msg)
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		esc := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
		fmt.Printf("::error title=Live test failed::%s\n", esc.Replace(msg))
	}
	if p := os.Getenv("GITHUB_STEP_SUMMARY"); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
			fmt.Fprintf(f, "### Live test failed\n\n%s\n", msg)
			f.Close()
		}
	}
}

// run runs a command in dir with env added to this process's, and returns
// its stdout. It fails the test, with the command's output, if the command
// fails. Output is redacted before it is shown.
func run(ctx context.Context, t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	t.Logf("running: %s %s", filepath.Base(name), strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err := cmd.Run()
	if err != nil {
		why := ""
		if ctx.Err() != nil {
			why = fmt.Sprintf(" The test's time (%s) ran out.", budget)
		}
		t.Fatalf("%s %s failed after %s: %v.%s\nstdout:\n%s\nstderr:\n%s", filepath.Base(name), strings.Join(args, " "), time.Since(start).Round(time.Second), err, why, redact(stdout.String()), redact(stderr.String()))
	}
	t.Logf("done in %s", time.Since(start).Round(time.Second))
	return stdout.String()
}

// exportLines turns the "export NAME=value" lines up prints into
// environment entries.
func exportLines(t *testing.T, out string) []string {
	t.Helper()
	var env []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "export ")
		if !ok {
			continue
		}
		name, value, ok := strings.Cut(rest, "=")
		if !ok {
			continue
		}
		env = append(env, name+"="+strings.Trim(value, "'"))
	}
	if len(env) == 0 {
		t.Fatalf("up printed no export lines:\n%s", redact(out))
	}
	return env
}

// checkLogged fails unless hatchyard logs shows a successful call of each
// tool by the client.
func checkLogged(ctx context.Context, t *testing.T, work string, env []string, bin, client string, tools ...string) {
	t.Helper()
	logs := run(ctx, t, work, env, bin, "logs", "--client", client, "--since", "1h")
	for _, tool := range tools {
		found := false
		for _, line := range strings.Split(logs, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 4 && contains(fields, tool) && contains(fields, "ok") {
				found = true
			}
		}
		if !found {
			t.Fatalf("hatchyard logs does not show a successful %s call by %s:\n%s", tool, client, redact(logs))
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// waitFor retries check every few seconds until it returns nil or the
// timeout passes.
func waitFor(ctx context.Context, t *testing.T, timeout time.Duration, what string, check func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("gave up waiting for %s after %s: %v", what, timeout, err)
		}
		sleep(ctx, 3*time.Second)
	}
}

// clusterAnswerLimit is how long a new cluster's API may take to answer
// after k3d reports it created: on a busy CI runner the API sometimes
// does not answer at once.
const clusterAnswerLimit = 2 * time.Minute

// clusterConnect is cluster.Connect; a test replaces it.
var clusterConnect = cluster.Connect

// connectCluster connects Hatchyard's cluster client, trying again every
// few seconds for up to limit while the API does not answer yet, and
// returns the last error after that.
func connectCluster(kubeconfig string, limit time.Duration) (*cluster.Kube, error) {
	deadline := time.Now().Add(limit)
	for {
		hk, _, err := clusterConnect(kubeconfig)
		if err == nil || !time.Now().Before(deadline) {
			return hk, err
		}
		time.Sleep(clusterRetryEvery)
	}
}

// clusterRetryEvery is the wait between connectCluster's tries.
var clusterRetryEvery = 3 * time.Second

// sleep waits d, or less when ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// httpsGet reads url with the test's CA trusted, and returns the status
// code and at most 64 KiB of the body.
func httpsGet(ctx context.Context, hc *http.Client, url string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for b.Len() < 64<<10 {
		n, rerr := resp.Body.Read(buf)
		b.Write(buf[:n])
		if rerr != nil {
			break
		}
	}
	return resp.StatusCode, b.String(), nil
}

func ptr[T any](v T) *T { return &v }

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestConnectClusterRetries(t *testing.T) {
	defer func(c func(string) (*cluster.Kube, string, error), e time.Duration) {
		clusterConnect, clusterRetryEvery = c, e
	}(clusterConnect, clusterRetryEvery)
	clusterRetryEvery = time.Millisecond
	tries := 0
	clusterConnect = func(string) (*cluster.Kube, string, error) {
		tries++
		if tries < 3 {
			return nil, "", errors.New("the Kubernetes API does not answer")
		}
		return &cluster.Kube{}, "", nil
	}
	if hk, err := connectCluster("kubeconfig", time.Minute); err != nil || hk == nil || tries != 3 {
		t.Fatalf("answers on the third try: %v %v, %d tries", hk, err, tries)
	}
	clusterConnect = func(string) (*cluster.Kube, string, error) {
		return nil, "", errors.New("the Kubernetes API does not answer")
	}
	if _, err := connectCluster("kubeconfig", 20*time.Millisecond); err == nil || err.Error() != "the Kubernetes API does not answer" {
		t.Fatalf("never answers: want the last error, got %v", err)
	}
}
