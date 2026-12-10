//go:build live

// The HA trial is a measurement, not a check of shipped behaviour: it
// changes nothing in Hatchyard, and it fails only when its own setup
// cannot be built. On a three-node k3d cluster (one server, two agents) it
// tries two ways of keeping data safe across machines, and kills a node
// hard to see what happens:
//
//   - Longhorn, with two replicas of every volume, as the default storage
//     class, so the apps' volumes and Hatchyard's own MySQL live on it;
//   - CloudNativePG (CNPG): a PostgreSQL cluster of a primary and a standby
//     on the two agents. listmonk and Umami are moved onto it after they
//     are installed (see repointApp): their database is copied there, the
//     host in their settings is changed from Hatchyard's shared PostgreSQL
//     to the CNPG read-write Service, and a NetworkPolicy lets them reach
//     it. Ghost stays on Hatchyard's MySQL; only its volume, and MySQL's
//     own volume, are on Longhorn.
//
// Each round it moves the apps (and Hatchyard's database pods) onto the
// agent that holds the CNPG primary, writes known data, starts a writer
// that inserts a row every 200ms through the CNPG read-write Service from
// the server node, then kills the agent's container (docker kill). It
// measures, from the kill: each app's time until its address answers
// below 500 again (asked every 2s through the ingress), CNPG's failover
// (the operator's switch of primary, and the first write that succeeds),
// and then whether any row or file was lost. It starts the node again,
// waits until Longhorn has rebuilt its replicas and CNPG has two instances
// again, and repeats. Last it reports what Longhorn and CNPG cost per node
// (metrics-server, and the disk they use).
//
// Longhorn does not run in k3d out of the box (k3d's FAQ says so): its
// node containers have no iscsiadm, and the kernel's iSCSI initiator only
// works in the host's network namespace. How this test makes it run is in
// longhornHow below; if Longhorn still cannot attach a volume, the test
// stops there and says why.
//
// It needs Linux, docker, k3d, kubectl, helm, sudo, nsenter and the
// runner's open-iscsi (iscsid running), and the internet. The workflow
// ha-trial.yml prepares the runner. By hand:
//
//	go test -tags live -timeout 165m -run '^TestHATrial$' ./internal/livetest/ -v
//
// Settings, from the environment (the workflow's inputs):
//
//	HY_TRIAL_ROUNDS       kills, 1 to 6 (3)
//	HY_TRIAL_CNPG_STORAGE local-path or longhorn, the CNPG instances' storage (local-path)
//	HY_TRIAL_CNPG_SYNC    async or sync (async): sync waits for the standby on every commit while it is connected
//	HY_TRIAL_TOLERATION   seconds before pods leave a node that stopped answering, 10 to 300 (30; Kubernetes' own default is 300)
//	HY_TRIAL_BIND_DEV     true to bind the runner's /dev into the nodes (false)
//	HY_TRIAL_DATA_DIR     where the nodes' Longhorn disks live on the runner (/mnt/hy-trial)
//	HATCHYARD_HA_OUT      folder for the result as JSON (ha-trial.json)
package livetest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
	"github.com/hatch-work/hatchyard/internal/templates"
)

const (
	haCluster = "hy-ha"
	haServer  = "k3d-" + haCluster + "-server-0"
	// haBudget is the whole test's; go test's limit is 165 minutes and the
	// workflow's job stops at 175.
	haBudget = 155 * time.Minute

	haLonghornVersion = "1.12.2"
	haCNPGVersion     = "1.30.2"
	haCNPGManifest    = "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v" + haCNPGVersion + "/cnpg-" + haCNPGVersion + ".yaml"

	// The CNPG cluster: its namespace, name and read-write Service.
	haDBNS   = "hy-trial-db"
	haDBName = "trialdb"
	haDBHost = haDBName + "-rw." + haDBNS + ".svc"
	// haDBLabel marks the agents CNPG may run on.
	haDBLabel = "hy-trial/db"

	// haFakeISCSId is a copy of sleep, started in each node's PID
	// namespace but in the runner's mount and network namespaces; see
	// longhornHow.
	haFakeISCSId = "/usr/local/lib/hy-trial/iscsid"

	haKitInstall = "mk"
	haKumaName   = "kuma"
	haKumaHost   = "kuma-trial." + domain

	// haRecoverLimit is how long after a kill the test waits for each app
	// before it starts the node again; haSettleLimit how long, after the
	// node is back, for Longhorn and CNPG to be whole again.
	haRecoverLimit = 15 * time.Minute
	haSettleLimit  = 20 * time.Minute
)

var haAgents = []string{"k3d-" + haCluster + "-agent-0", "k3d-" + haCluster + "-agent-1"}

var (
	cnpgClusters = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	lhVolumes    = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
	lhReplicas   = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "replicas"}
)

// longhornHow says, for the report, how Longhorn is made to run in k3d.
const longhornHow = `Longhorn's v1 engine serves each volume as an iSCSI target from its instance-manager pod, and logs in to it with iscsiadm. It finds iscsiadm by looking for a process named iscsid in the node's /proc and entering that process's mount and network namespaces (go-iscsi-helper). The k3d node image has no iscsiadm, and the kernel's iSCSI initiator works only in the runner's own network namespace, so:

1. The runner has open-iscsi from apt, with iscsid running and the iscsi_tcp module loaded.
2. In each node container's PID namespace runs a process named iscsid (a copy of sleep, started with nsenter --pid) that stays in the runner's mount and network namespaces. Longhorn finds it and runs iscsiadm as the runner's, which talks to the runner's iscsid.
3. The runner has a route to each node's pod network (10.42.N.0/24 via the node container's address), so its iSCSI initiator reaches the targets in the instance-manager pods.
4. Longhorn makes /dev/longhorn/<volume> itself from the device numbers in /sys, so the nodes keep their own /dev (HY_TRIAL_BIND_DEV=true binds the runner's instead).
5. Each node's /var/lib/longhorn is a shared bind mount of its own folder on the runner's disk, and each node's root is made rshared (mount --make-rshared /), as Longhorn's Bidirectional mounts need. Steps 2 and 5 are done again after every restart of a node.

Longhorn's own settings: 2 replicas (default class and default-replica-count), node-down-pod-deletion-policy delete-both-statefulset-and-deployment-pod (otherwise a pod on a dead node keeps its volume attached for good), scheduling on cordoned nodes allowed (the test cordons nodes to place pods), storage minimum 10%.`

// repointHow says, for the report, how apps are moved onto CNPG.
const repointHow = `After Hatchyard installs listmonk and Umami (each with a database and login of its own on Hatchyard's shared PostgreSQL), for each: its workload is scaled to 0; the same login (same name and password) and database are made in the CNPG cluster; the database is copied with pg_dump from the shared PostgreSQL and pg_restore into CNPG; in the app's own Secret and ConfigMap the host postgres.hatchyard-data.svc is replaced with the CNPG read-write Service (` + haDBHost + `); a NetworkPolicy (hy-trial-cnpg) is added in the app's namespace to let it reach port 5432 in ` + haDBNS + ` (Hatchyard's own policy lets it reach only the shared database); then it is scaled back to 1. Nothing in Hatchyard knows: an upgrade or reinstall of the app would point it back. Hatchyard's shared PostgreSQL keeps running, unused by them.`

func TestHATrial(t *testing.T) {
	cfg := haSettingsFromEnv(t)
	rep := &haReport{Date: time.Now().UTC().Format("2006-01-02"), Commit: os.Getenv("GITHUB_SHA"), Settings: cfg,
		LonghornVersion: haLonghornVersion, CNPGVersion: haCNPGVersion, LonghornHow: longhornHow, RepointHow: repointHow}
	l := &live{t: t}
	t.Cleanup(func() { rep.finish(t, l) })
	if runtime.GOOS != "linux" {
		t.Fatalf("The HA trial runs on Linux only (docker, k3d, nsenter and the runner's iSCSI initiator). This machine runs %s.", runtime.GOOS)
	}
	for _, tool := range []string{"docker", "k3d", "kubectl", "helm", "sudo", "nsenter", "ip", "iscsiadm"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("The HA trial needs %s on the PATH, and it is not there. The workflow ha-trial.yml installs what it needs; by hand, install %s and run the test again.", tool, tool)
		}
	}
	if out, err := exec.Command("pgrep", "-x", "iscsid").CombinedOutput(); err != nil {
		t.Fatalf("The runner's iscsid is not running (%v %s). Longhorn's volumes are iSCSI devices logged in by it. Install open-iscsi and start it (sudo systemctl start iscsid), then run the test again.", err, strings.TrimSpace(string(out)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), haBudget)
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
	h := &haRun{t: t, ctx: ctx, cfg: cfg, rep: rep, kubeconfig: kubeconfig, caFile: caFile, iscsid: map[string]*exec.Cmd{}}

	recs, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatalf("The recipes built into this checkout do not load: %v", err)
	}
	tmpls, err := templates.LoadShipped(templatesfs.FS, recs, recipes.BuiltinTypes)
	if err != nil {
		t.Fatalf("The templates built into this checkout do not load: %v", err)
	}
	if tmpls["marketing-kit"] == nil || recs["uptime-kuma"] == nil {
		t.Fatal("The Marketing kit template or the uptime-kuma recipe is no longer shipped; update this trial to the templates and recipes in this checkout.")
	}

	l.step("build the hatchyard program and the gateway image from this checkout", func() {
		buildLiveImages(ctx, t, root, work, bin, caFile)
	})

	var tr *tmplRun
	var agent *agentProc
	tmplRep := &tmplReport{}
	l.step("create a k3d cluster of one server and two agents, with each node's Longhorn disk on the runner and its root shared", func() {
		h.createCluster(root)
		t.Cleanup(func() {
			if t.Failed() && h.kube != nil {
				if tr != nil {
					tmplDiagnose(t, l, h.kube, tr, agent, tmplRep)
				} else {
					l.diagnose(h.kube)
				}
			}
		})
	})

	l.step("measure what the nodes use before Longhorn and CNPG", func() {
		h.stage("empty cluster")
	})

	l.step("install Longhorn "+haLonghornVersion+" with 2 replicas as the default storage class, and check that a volume attaches", func() {
		h.installLonghorn()
		h.stage("after Longhorn")
	})

	l.step("install the CloudNativePG operator "+haCNPGVersion+" and a cluster of a primary and a standby on the two agents", func() {
		h.installCNPG()
		h.stage("after CNPG")
	})

	l.step("let Traefik count requests per service, serve HTTPS with the test certificate, and send the stack's names to Traefik", func() {
		countTraefikRequests(ctx, t, h.kube, h.dyn)
		useTestCertificate(ctx, t, h.kube, h.dyn, certPEM, keyPEM)
		pointNamesAtTraefik(ctx, t, h.kube)
	})

	l.step("install the gateway (hatchyard up) and start the installer agent", func() {
		upOut := run(ctx, t, work, env, bin, "up",
			"--kubeconfig", kubeconfig,
			"--domain", domain,
			"--email", "live@example.com",
			"--gateway-image", liveImage,
			"--config-dir", cfgDir)
		env = append(env, exportLines(t, upOut)...)
		agent = startAgent(t, work, env, bin)
		opKey, err := os.ReadFile(filepath.Join(cfgDir, "operator.key"))
		if err != nil {
			t.Fatalf("up did not save the operator key in %s: %v", cfgDir, err)
		}
		gw := client.New(gatewayURL, strings.TrimSpace(string(opKey)), client.WithHTTPClient(testHTTP(t, caFile, time.Minute)))
		tr = &tmplRun{t: t, ctx: ctx, gw: gw, kube: h.kube, dyn: h.dyn, caFile: caFile, rep: tmplRep, recs: recs, requires: blockRequires(t), start: time.Now()}
		tr.afterBlock = func(b string) {
			if b == "registry" {
				t.Fatal("The Marketing kit now needs the registry, which this trial does not set up on a cluster of several nodes; teach the trial to point every node at it.")
			}
		}
		h.gw = gw
	})

	l.step("install the Marketing kit (Ghost, listmonk, Umami) and Uptime Kuma through the gateway's install queue", func() {
		tr.installStack(tmpls["marketing-kit"], haKitInstall)
		h.installKuma(tr, recs["uptime-kuma"])
		rep.Installs = append(rep.Installs, tmplRep.Running...)
		h.collectApps(recs)
	})

	l.step("move listmonk's and Umami's databases onto the CNPG cluster and point the apps at it", func() {
		for _, a := range h.apps {
			if a.db != nil {
				h.repointApp(a)
			}
		}
	})

	l.step("give Uptime Kuma a test-only address (it stays private until its setup is done), and check every app answers", func() {
		h.kumaIngress()
		for _, a := range h.apps {
			h.waitAnswers(a, 10*time.Minute)
		}
	})

	l.step("keep the platform (DNS, Traefik, metrics, the CNPG operator, Argo Rollouts, the gateway) on the server node", func() {
		h.pinPlatform()
	})

	l.step("write known data: 1000 rows in each CNPG app database, a 4 MiB file in Uptime Kuma's and Ghost's volumes", func() {
		h.writeKnownData()
	})

	l.step("measure what Longhorn and CNPG cost per node", func() {
		h.measureCost()
	})

	for i := 1; i <= cfg.Rounds; i++ {
		if left := time.Until(deadlineOf(ctx)); left < 40*time.Minute {
			rep.Notes = append(rep.Notes, fmt.Sprintf("Stopped after %d of %d rounds: %s left of the test's time, too little for another.", i-1, cfg.Rounds, left.Round(time.Minute)))
			break
		}
		l.step(fmt.Sprintf("round %d: kill the agent holding the CNPG primary and the apps, measure the recovery, check the data, start it again", i), func() {
			h.round(i)
		})
	}
	rep.Passed = !t.Failed()
}

// --- settings ---

type haSettings struct {
	Rounds      int    `json:"rounds"`
	CNPGStorage string `json:"cnpg_storage"`
	CNPGSync    string `json:"cnpg_sync"`
	Toleration  int    `json:"toleration_seconds"`
	BindDev     bool   `json:"bind_dev"`
	DataDir     string `json:"-"`
}

func haSettingsFromEnv(t *testing.T) haSettings {
	t.Helper()
	s := haSettings{Rounds: 3, CNPGStorage: "local-path", CNPGSync: "async", Toleration: 30, DataDir: "/mnt/hy-trial"}
	num := func(name string, lo, hi int, dst *int) {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			return
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			t.Fatalf("%s is %q; it must be a whole number from %d to %d.", name, v, lo, hi)
		}
		*dst = n
	}
	num("HY_TRIAL_ROUNDS", 1, 6, &s.Rounds)
	num("HY_TRIAL_TOLERATION", 10, 300, &s.Toleration)
	switch v := strings.TrimSpace(os.Getenv("HY_TRIAL_CNPG_STORAGE")); v {
	case "":
	case "local-path", "longhorn":
		s.CNPGStorage = v
	default:
		t.Fatalf("HY_TRIAL_CNPG_STORAGE is %q; it must be local-path or longhorn.", v)
	}
	switch v := strings.TrimSpace(os.Getenv("HY_TRIAL_CNPG_SYNC")); v {
	case "":
	case "async", "sync":
		s.CNPGSync = v
	default:
		t.Fatalf("HY_TRIAL_CNPG_SYNC is %q; it must be async or sync.", v)
	}
	switch v := strings.TrimSpace(os.Getenv("HY_TRIAL_BIND_DEV")); v {
	case "", "false":
	case "true":
		s.BindDev = true
	default:
		t.Fatalf("HY_TRIAL_BIND_DEV is %q; it must be true or false.", v)
	}
	if v := strings.TrimSpace(os.Getenv("HY_TRIAL_DATA_DIR")); v != "" {
		if !regexp.MustCompile(`^/[A-Za-z0-9._/-]{1,100}$`).MatchString(v) || strings.Contains(v, "..") {
			t.Fatalf("HY_TRIAL_DATA_DIR is %q; it must be an absolute path of letters, digits, dots, dashes and slashes.", v)
		}
		s.DataDir = v
	}
	return s
}

func deadlineOf(ctx context.Context) time.Time {
	d, ok := ctx.Deadline()
	if !ok {
		return time.Now().Add(24 * time.Hour)
	}
	return d
}

// --- the run ---

type haRun struct {
	t          *testing.T
	ctx        context.Context
	cfg        haSettings
	rep        *haReport
	kubeconfig string
	caFile     string
	kube       kubernetes.Interface
	dyn        dynamic.Interface
	gw         *client.Client
	apps       []*haApp
	// hidden are values never to show (database passwords).
	hidden []string
	// iscsid are the fake iscsid processes, by node.
	iscsid map[string]*exec.Cmd
	mu     sync.Mutex
}

// haApp is one app the trial watches.
type haApp struct {
	Name      string `json:"name"`
	Recipe    string `json:"recipe"`
	Namespace string `json:"namespace"`
	URL       string `json:"url"`
	Probe     string `json:"probe"`
	Database  string `json:"database"`
	Volume    string `json:"volume,omitempty"`
	method    string
	body      string
	db        *haDB
	// files are the trial's files in the volume, with their sha256.
	files map[string]string
	// rows is the trial table's count and checksum.
	rows string
}

type haDB struct{ Name, User, Password string }

func (h *haRun) hide(s string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, x := range h.hidden {
		if x != "" {
			s = strings.ReplaceAll(s, x, "<hidden>")
		}
	}
	return redact(s)
}

// kc runs kubectl on the trial's cluster. Its output and errors are shown
// with every known password hidden.
func (h *haRun) kc(stdin io.Reader, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(h.ctx, 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+h.kubeconfig)
	cmd.Stdin = stdin
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return h.hide(out.String()), fmt.Errorf("kubectl %s: %v: %s", h.hide(strings.Join(args, " ")), err, h.hide(strings.TrimSpace(errb.String())))
	}
	return out.String(), nil
}

func (h *haRun) mustKC(args ...string) string {
	h.t.Helper()
	out, err := h.kc(nil, args...)
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *haRun) apply(manifest string) error {
	_, err := h.kc(strings.NewReader(manifest), "apply", "-f", "-")
	return err
}

func (h *haRun) sudo(args ...string) (string, error) {
	out, err := exec.CommandContext(h.ctx, "sudo", args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("sudo %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// wait retries check every 3s until it returns nil, or returns its last
// error after limit.
func (h *haRun) wait(limit time.Duration, check func() error) error {
	until := time.Now().Add(limit)
	for {
		err := check()
		if err == nil {
			return nil
		}
		if time.Now().After(until) || h.ctx.Err() != nil {
			return err
		}
		sleep(h.ctx, 3*time.Second)
	}
}

func (h *haRun) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	h.t.Log("NOTE: " + s)
	h.rep.Notes = append(h.rep.Notes, s)
}

// --- the cluster ---

func (h *haRun) nodes() []string { return append([]string{haServer}, haAgents...) }

func (h *haRun) createCluster(root string) {
	t, ctx := h.t, h.ctx
	_ = exec.Command("k3d", "cluster", "delete", haCluster).Run() // a cluster left by an earlier run
	t.Cleanup(func() {
		for _, c := range h.iscsid {
			_ = c.Process.Kill()
		}
		out, err := exec.Command("k3d", "cluster", "delete", haCluster).CombinedOutput()
		if err != nil {
			t.Errorf("could not delete the k3d cluster %s: %v\n%s", haCluster, err, out)
		}
	})
	// The nodes' Longhorn disks, on the runner, under a mount that is
	// shared, as a shared bind mount needs.
	for _, n := range h.nodes() {
		if _, err := h.sudo("mkdir", "-p", filepath.Join(h.cfg.DataDir, n, "longhorn")); err != nil {
			t.Fatalf("could not make the nodes' Longhorn folders: %v", err)
		}
	}
	if _, err := h.sudo("mount", "--make-rshared", "/"); err != nil {
		t.Fatalf("could not make the runner's root mount shared: %v", err)
	}
	if out, err := exec.Command("findmnt", "-no", "TARGET", "-T", h.cfg.DataDir).Output(); err == nil {
		if m := strings.TrimSpace(string(out)); m != "" && m != "/" {
			if _, err := h.sudo("mount", "--make-rshared", m); err != nil {
				t.Fatalf("could not make %s shared: %v", m, err)
			}
		}
	}
	if _, err := h.sudo("install", "-D", "-m", "0755", "/usr/bin/sleep", haFakeISCSId); err != nil {
		t.Fatalf("could not make the stand-in iscsid process: %v", err)
	}
	tol := strconv.Itoa(h.cfg.Toleration)
	args := []string{"cluster", "create", haCluster, "--servers", "1", "--agents", "2",
		"--port", "443:443@loadbalancer", "--port", "80:80@loadbalancer", "--wait", "--timeout", "8m",
		"--k3s-arg", "--kube-apiserver-arg=default-not-ready-toleration-seconds=" + tol + "@server:0",
		"--k3s-arg", "--kube-apiserver-arg=default-unreachable-toleration-seconds=" + tol + "@server:0"}
	filters := map[string]string{haServer: "server:0", haAgents[0]: "agent:0", haAgents[1]: "agent:1"}
	for _, n := range h.nodes() {
		args = append(args, "--volume", filepath.Join(h.cfg.DataDir, n, "longhorn")+":/var/lib/longhorn:shared@"+filters[n])
	}
	if h.cfg.BindDev {
		args = append(args, "--volume", "/dev:/dev@all")
	}
	run(ctx, t, root, nil, "k3d", args...)
	writeFile(t, h.kubeconfig, run(ctx, t, root, nil, "k3d", "kubeconfig", "get", haCluster))
	run(ctx, t, root, nil, "k3d", "image", "import", liveImage, "-c", haCluster)
	rest, err := clientcmd.BuildConfigFromFlags("", h.kubeconfig)
	if err != nil {
		t.Fatalf("could not read the k3d kubeconfig: %v", err)
	}
	h.kube = kubernetes.NewForConfigOrDie(rest)
	h.dyn = dynamic.NewForConfigOrDie(rest)
	v, err := h.kube.Discovery().ServerVersion()
	if err != nil {
		t.Fatalf("could not read the cluster's Kubernetes version: %v", err)
	}
	h.rep.K3s = v.GitVersion
	for _, n := range h.nodes() {
		// A killed node must stay down until the test starts it.
		if _, err := docker(ctx, "update", "--restart=no", n); err != nil {
			t.Fatal(err)
		}
		if err := h.prepareNode(n); err != nil {
			t.Fatalf("could not prepare the node %s for Longhorn: %v", n, err)
		}
	}
	if err := h.routePods(); err != nil {
		t.Fatalf("could not route the runner to the nodes' pod networks: %v", err)
	}
	for _, a := range haAgents {
		h.mustKC("label", "node", a, haDBLabel+"=true", "--overwrite")
	}
}

// prepareNode does on a running node what Longhorn needs and a restart
// undoes: a shared root, and the stand-in iscsid in its PID namespace.
func (h *haRun) prepareNode(node string) error {
	if _, err := docker(h.ctx, "exec", node, "mount", "--make-rshared", "/"); err != nil {
		return err
	}
	out, err := docker(h.ctx, "inspect", "-f", "{{.State.Pid}}", node)
	if err != nil {
		return err
	}
	pid := strings.TrimSpace(out)
	if n, err := strconv.Atoi(pid); err != nil || n <= 1 {
		return fmt.Errorf("docker says the node's process is %q", pid)
	}
	if old := h.iscsid[node]; old != nil {
		_ = old.Process.Kill()
	}
	// nsenter --pid forks: the child lives in the node's PID namespace
	// (so Longhorn sees it in the node's /proc) but keeps the runner's
	// mount and network namespaces. It dies with the node.
	cmd := exec.Command("sudo", "nsenter", "--target", pid, "--pid", "--", haFakeISCSId, "infinity")
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	h.iscsid[node] = cmd
	return h.wait(30*time.Second, func() error {
		out, err := docker(h.ctx, "exec", node, "sh", "-c", "for p in /proc/[0-9]*; do cat $p/comm 2>/dev/null; done | grep -x iscsid")
		if err != nil {
			return fmt.Errorf("the stand-in iscsid does not show in the node's /proc yet: %v", err)
		}
		if strings.TrimSpace(out) == "" {
			return errors.New("the stand-in iscsid does not show in the node's /proc yet")
		}
		return nil
	})
}

// routePods routes each node's pod network from the runner through the
// node's container, so the runner's iSCSI initiator reaches Longhorn's
// targets.
func (h *haRun) routePods() error {
	nodes, err := h.kube.CoreV1().Nodes().List(h.ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, n := range nodes.Items {
		if n.Spec.PodCIDR == "" {
			return fmt.Errorf("the node %s has no pod network yet", n.Name)
		}
		if _, _, err := net.ParseCIDR(n.Spec.PodCIDR); err != nil {
			return fmt.Errorf("the node %s's pod network %q is not a network: %v", n.Name, n.Spec.PodCIDR, err)
		}
		out, err := docker(h.ctx, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", n.Name)
		if err != nil {
			return err
		}
		fields := strings.Fields(out)
		if len(fields) == 0 || net.ParseIP(fields[0]) == nil {
			return fmt.Errorf("docker gives no address for the node %s: %q", n.Name, out)
		}
		if _, err := h.sudo("ip", "route", "replace", n.Spec.PodCIDR, "via", fields[0]); err != nil {
			return err
		}
	}
	return nil
}

// --- Longhorn ---

func (h *haRun) installLonghorn() {
	t := h.t
	installOut, err := exec.CommandContext(h.ctx, "helm", "upgrade", "--install", "longhorn", "longhorn",
		"--repo", "https://charts.longhorn.io", "--version", haLonghornVersion,
		"--namespace", "longhorn-system", "--create-namespace", "--kubeconfig", h.kubeconfig,
		"--set", "persistence.defaultClass=true",
		"--set", "persistence.defaultClassReplicaCount=2",
		"--set", "longhornUI.replicas=0").CombinedOutput()
	if err != nil {
		out, _ := exec.CommandContext(h.ctx, "helm", "status", "longhorn", "-n", "longhorn-system", "--kubeconfig", h.kubeconfig).CombinedOutput()
		h.longhornFails(fmt.Sprintf("helm could not install Longhorn %s: %v\n%s\n%s", haLonghornVersion, err, installOut, out))
	}
	if _, err := h.kc(nil, "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-manager", "--timeout=12m"); err != nil {
		h.longhornFails("Longhorn's manager did not start on every node: " + err.Error())
	}
	if err := h.wait(10*time.Minute, func() error {
		_, err := h.kc(nil, "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-csi-plugin", "--timeout=30s")
		return err
	}); err != nil {
		h.longhornFails("Longhorn's CSI plugin did not start on every node: " + err.Error())
	}
	settings := []struct{ name, value string }{
		{"default-replica-count", "2"},
		{"node-down-pod-deletion-policy", "delete-both-statefulset-and-deployment-pod"},
		{"disable-scheduling-on-cordoned-node", "false"},
		{"storage-minimal-available-percentage", "10"},
	}
	for _, s := range settings {
		h.longhornSetting(s.name, s.value)
	}
	if _, err := h.kc(nil, "patch", "storageclass", "local-path", "-p", `{"metadata":{"annotations":{"storageclass.kubernetes.io/is-default-class":"false"}}}`); err != nil {
		t.Fatalf("could not take the default mark off local-path: %v", err)
	}
	if err := h.wait(3*time.Minute, func() error {
		out, err := h.kc(nil, "get", "storageclass", "longhorn", "-o", `jsonpath={.metadata.annotations.storageclass\.kubernetes\.io/is-default-class} {.parameters.numberOfReplicas}`)
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) != "true 2" {
			return fmt.Errorf("the longhorn storage class says %q (default, replicas)", out)
		}
		return nil
	}); err != nil {
		h.longhornFails("Longhorn's storage class is not the default with 2 replicas: " + err.Error())
	}
	h.longhornSmoke()
	h.rep.LonghornRuns = true
}

// longhornSetting sets one of Longhorn's settings, as a plain value or,
// where the version keeps one per data engine, as JSON for both.
func (h *haRun) longhornSetting(name, value string) {
	var last error
	err := h.wait(3*time.Minute, func() error {
		for _, v := range []string{value, `{"v1":"` + value + `","v2":"` + value + `"}`} {
			patch, _ := json.Marshal(map[string]string{"value": v})
			if _, last = h.kc(nil, "-n", "longhorn-system", "patch", "settings.longhorn.io", name, "--type=merge", "-p", string(patch)); last == nil {
				return nil
			}
		}
		return last
	})
	if err != nil {
		h.longhornFails(fmt.Sprintf("Longhorn did not take its setting %s=%s: %v", name, value, err))
	}
	out, _ := h.kc(nil, "-n", "longhorn-system", "get", "settings.longhorn.io", name, "-o", "jsonpath={.value}")
	h.t.Logf("Longhorn setting %s is %s.", name, out)
}

// longhornSmoke makes a volume of the default class and a pod that writes
// to it: if this does not work, nothing after it can.
func (h *haRun) longhornSmoke() {
	ns := "hy-trial-lh-check"
	manifest := `apiVersion: v1
kind: Namespace
metadata: {name: ` + ns + `}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: check, namespace: ` + ns + `}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Gi}}
---
apiVersion: v1
kind: Pod
metadata: {name: check, namespace: ` + ns + `}
spec:
  containers:
  - name: check
    image: docker.io/library/busybox:1.37
    command: [sh, -c, "echo hello > /data/hello && sync && cat /data/hello && sleep 3600"]
    volumeMounts: [{name: data, mountPath: /data}]
  volumes:
  - name: data
    persistentVolumeClaim: {claimName: check}
`
	if err := h.apply(manifest); err != nil {
		h.longhornFails("could not make the check volume: " + err.Error())
	}
	start := time.Now()
	err := h.wait(10*time.Minute, func() error {
		p, err := h.kube.CoreV1().Pods(ns).Get(h.ctx, "check", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if !podHealthy(*p) {
			return errors.New(podLine(*p))
		}
		return nil
	})
	if err != nil {
		h.longhornFails("A pod with a Longhorn volume did not start within 10 minutes: " + err.Error())
	}
	h.t.Logf("A Longhorn volume attached and took a write %s after it was asked for.", time.Since(start).Round(time.Second))
	if err := h.wait(5*time.Minute, func() error {
		vols, err := h.volumes()
		if err != nil {
			return err
		}
		for _, v := range vols {
			if v.Namespace == ns && v.Robustness != "healthy" {
				return fmt.Errorf("the check volume is %s with replicas on %s", v.Robustness, strings.Join(v.ReplicaNodes, ", "))
			}
			if v.Namespace == ns && len(v.ReplicaNodes) != 2 {
				return fmt.Errorf("the check volume has replicas on %v, not on two nodes", v.ReplicaNodes)
			}
		}
		return nil
	}); err != nil {
		h.longhornFails("The check volume did not get two healthy replicas on two nodes: " + err.Error())
	}
	h.rep.LonghornAttachSeconds = int(time.Since(start).Seconds())
	if _, err := h.kc(nil, "delete", "namespace", ns, "--wait=false"); err != nil {
		h.t.Log(err)
	}
}

// longhornFails stops the test: Longhorn cannot run in k3d here. The
// reason, and what Longhorn says of its nodes, go in the report.
func (h *haRun) longhornFails(why string) {
	h.t.Helper()
	var b strings.Builder
	b.WriteString(why)
	b.WriteString("\n\nLonghorn's nodes and their conditions:\n")
	out, _ := h.kc(nil, "-n", "longhorn-system", "get", "nodes.longhorn.io", "-o",
		`jsonpath={range .items[*]}{.metadata.name}: {range .status.conditions[*]}{.type}={.status} ({.reason}: {.message}); {end}{"\n"}{end}`)
	b.WriteString(out)
	b.WriteString("\nLonghorn's pods:\n")
	out, _ = h.kc(nil, "-n", "longhorn-system", "get", "pods", "-o", "wide")
	b.WriteString(out)
	for _, sel := range []string{"app=longhorn-manager", "longhorn.io/component=instance-manager", "app=longhorn-csi-plugin"} {
		out, _ = h.kc(nil, "-n", "longhorn-system", "logs", "-l", sel, "--all-containers", "--prefix", "--tail=25")
		fmt.Fprintf(&b, "\nThe end of the logs of %s:\n%s", sel, out)
	}
	out, _ = h.kc(nil, "get", "events", "-A", "--field-selector", "type=Warning", "--sort-by=.lastTimestamp")
	b.WriteString("\nWarning events:\n" + lastLines(out, 30))
	h.rep.LonghornRuns = false
	h.rep.LonghornWhy = truncate(b.String(), 20000)
	h.t.Fatalf("Longhorn could not run in k3d on this runner, so the trial stops here. %s", b.String())
}

type haVolume struct {
	Name         string   `json:"name"`
	Namespace    string   `json:"namespace"`
	PVC          string   `json:"pvc"`
	Robustness   string   `json:"robustness"`
	State        string   `json:"state"`
	AttachedTo   string   `json:"attached_to,omitempty"`
	ReplicaNodes []string `json:"replica_nodes"`
	ActualBytes  int64    `json:"actual_bytes"`
}

// volumes lists Longhorn's volumes with the nodes their replicas are on.
func (h *haRun) volumes() ([]haVolume, error) {
	vl, err := h.dyn.Resource(lhVolumes).Namespace("longhorn-system").List(h.ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	rl, err := h.dyn.Resource(lhReplicas).Namespace("longhorn-system").List(h.ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	on := map[string][]string{}
	for _, r := range rl.Items {
		vol, _, _ := unstructured.NestedString(r.Object, "spec", "volumeName")
		node, _, _ := unstructured.NestedString(r.Object, "spec", "nodeID")
		failed, _, _ := unstructured.NestedString(r.Object, "spec", "failedAt")
		if failed == "" && node != "" {
			on[vol] = append(on[vol], node)
		}
	}
	var out []haVolume
	for _, v := range vl.Items {
		x := haVolume{Name: v.GetName(), ReplicaNodes: on[v.GetName()]}
		x.Namespace, _, _ = unstructured.NestedString(v.Object, "status", "kubernetesStatus", "namespace")
		x.PVC, _, _ = unstructured.NestedString(v.Object, "status", "kubernetesStatus", "pvcName")
		x.Robustness, _, _ = unstructured.NestedString(v.Object, "status", "robustness")
		x.State, _, _ = unstructured.NestedString(v.Object, "status", "state")
		x.AttachedTo, _, _ = unstructured.NestedString(v.Object, "status", "currentNodeID")
		x.ActualBytes, _, _ = unstructured.NestedInt64(v.Object, "status", "actualSize")
		sort.Strings(x.ReplicaNodes)
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Namespace+out[i].PVC < out[j].Namespace+out[j].PVC })
	return out, nil
}

// --- CNPG ---

func (h *haRun) installCNPG() {
	t := h.t
	if _, err := h.kc(nil, "apply", "--server-side", "-f", haCNPGManifest); err != nil {
		t.Fatalf("could not install the CloudNativePG operator: %v", err)
	}
	if _, err := h.kc(nil, "-n", "cnpg-system", "rollout", "status", "deployment/cnpg-controller-manager", "--timeout=6m"); err != nil {
		t.Fatalf("The CloudNativePG operator did not start: %v", err)
	}
	sync := ""
	if h.cfg.CNPGSync == "sync" {
		// preferred: a commit waits for the standby while it is
		// connected, and goes on without it when it is gone.
		sync = `
  postgresql:
    synchronous:
      method: any
      number: 1
      dataDurability: preferred`
	}
	manifest := `apiVersion: v1
kind: Namespace
metadata: {name: ` + haDBNS + `}
---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: ` + haDBName + `, namespace: ` + haDBNS + `}
spec:
  instances: 2
  primaryUpdateStrategy: unsupervised
  storage:
    size: 2Gi
    storageClass: ` + h.cfg.CNPGStorage + `
  resources:
    requests: {cpu: 100m, memory: 256Mi}
    limits: {memory: 512Mi}
  affinity:
    enablePodAntiAffinity: true
    podAntiAffinityType: required
    topologyKey: kubernetes.io/hostname
    nodeSelector:
      ` + haDBLabel + `: "true"` + sync + `
`
	// The operator's webhook answers a little after its pod is ready.
	if err := h.wait(4*time.Minute, func() error { return h.apply(manifest) }); err != nil {
		t.Fatalf("The CNPG cluster was not taken: %v", err)
	}
	start := time.Now()
	if err := h.wait(12*time.Minute, h.cnpgHealthy); err != nil {
		t.Fatalf("The CNPG cluster did not get a primary and a standby within 12 minutes: %v", err)
	}
	h.rep.CNPGReadySeconds = int(time.Since(start).Seconds())
	st := h.cnpgStatus()
	t.Logf("CNPG runs: primary %s on %s; %d instances ready; image %s.", st.Primary, h.podNode(haDBNS, st.Primary), st.Ready, st.Image)
}

type haCNPGStatus struct {
	Primary, Target, Phase, Image string
	Ready                         int64
	Instances                     []string
}

func (h *haRun) cnpgStatus() haCNPGStatus {
	u, err := h.dyn.Resource(cnpgClusters).Namespace(haDBNS).Get(h.ctx, haDBName, metav1.GetOptions{})
	if err != nil {
		return haCNPGStatus{Phase: "unreadable: " + err.Error()}
	}
	var s haCNPGStatus
	s.Primary, _, _ = unstructured.NestedString(u.Object, "status", "currentPrimary")
	s.Target, _, _ = unstructured.NestedString(u.Object, "status", "targetPrimary")
	s.Phase, _, _ = unstructured.NestedString(u.Object, "status", "phase")
	s.Image, _, _ = unstructured.NestedString(u.Object, "status", "image")
	if s.Image == "" {
		s.Image, _, _ = unstructured.NestedString(u.Object, "spec", "imageName")
	}
	s.Ready, _, _ = unstructured.NestedInt64(u.Object, "status", "readyInstances")
	s.Instances, _, _ = unstructured.NestedStringSlice(u.Object, "status", "instanceNames")
	return s
}

func (h *haRun) cnpgHealthy() error {
	s := h.cnpgStatus()
	if s.Ready != 2 || s.Primary == "" || s.Primary != s.Target || !strings.Contains(strings.ToLower(s.Phase), "healthy") {
		return fmt.Errorf("CNPG says %q, %d instances ready, primary %q (target %q)", s.Phase, s.Ready, s.Primary, s.Target)
	}
	return nil
}

func (h *haRun) podNode(ns, name string) string {
	p, err := h.kube.CoreV1().Pods(ns).Get(h.ctx, name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	return p.Spec.NodeName
}

// psql runs SQL (given on stdin, so no value of it is shown in a process
// list) as the superuser on the CNPG primary.
func (h *haRun) psql(db, sql string) (string, error) {
	pod := h.cnpgStatus().Primary
	if pod == "" {
		return "", errors.New("CNPG has no primary")
	}
	out, err := h.kc(strings.NewReader(sql), "exec", "-i", "-n", haDBNS, pod, "-c", "postgres", "--",
		"psql", "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", db)
	return strings.TrimSpace(out), err
}

// --- the apps ---

// installKuma installs Uptime Kuma the way the console's app page does.
// It stays private ("needs-setup") until a person makes its admin, which
// the trial does not do: its address comes from kumaIngress.
func (h *haRun) installKuma(tr *tmplRun, rec *recipes.Recipe) {
	t, ctx := h.t, h.ctx
	app, err := h.gw.CreateApp(ctx, gateway.AppInput{Name: haKumaName, Recipe: rec.Name, Size: "small", CreatedBy: tmplRequestedBy})
	if err != nil {
		t.Fatalf("The gateway did not record the app %s: %v", haKumaName, err)
	}
	tr.pushValues(app, rec, nil, nil)
	start := time.Now()
	q := tr.queue(gateway.InstallInput{Kind: "recipe", Action: "add", App: app.ID}, "install the app "+haKumaName)
	tr.waitRequest(q.ID, "install the app "+haKumaName, appLimit)
	waitFor(ctx, t, 10*time.Minute, haKumaName+"'s record to say it runs or waits for its setup", func() error {
		a, err := h.gw.App(ctx, app.ID)
		if err != nil {
			return err
		}
		switch a.State {
		case "running", "needs-setup":
			return nil
		case "failed":
			t.Fatalf("%s failed: %s", a.Name, redact(a.Message))
		}
		return fmt.Errorf("it is %s", a.State)
	})
	tr.ran(haKumaName, "uptime-kuma, on its own", start)
}

// collectApps finds the four apps, their addresses, probes and data.
func (h *haRun) collectApps(recs map[string]*recipes.Recipe) {
	t, ctx := h.t, h.ctx
	apps, err := h.gw.ListApps(ctx)
	if err != nil {
		t.Fatalf("could not list the gateway's apps: %v", err)
	}
	for _, a := range apps {
		x := &haApp{Name: a.Name, Recipe: a.Recipe, Namespace: a.Namespace, method: http.MethodGet}
		if len(a.Hosts) > 0 {
			x.URL = "https://" + a.Hosts[0] + "/"
		}
		switch a.Recipe {
		case "listmonk":
			x.URL += "health"
			x.Database = "CloudNativePG (moved from Hatchyard's shared PostgreSQL)"
			x.db = &haDB{}
		case "umami":
			// A sign-in with a wrong password answers 401 only when the
			// database answers: Umami's own heartbeat does not touch it.
			x.URL += "api/auth/login"
			x.method = http.MethodPost
			x.body = `{"username":"hy-trial-probe","password":"not-the-password"}`
			x.Database = "CloudNativePG (moved from Hatchyard's shared PostgreSQL)"
			x.db = &haDB{}
		case "ghost":
			x.Database = "Hatchyard's shared MySQL, on a Longhorn volume (no CNPG for MySQL)"
		case "uptime-kuma":
			x.URL = "https://" + haKumaHost + "/"
			x.Database = "none: SQLite in its volume"
		default:
			continue
		}
		if rec := recs[a.Recipe]; rec != nil && len(rec.Run.Volumes) > 0 {
			x.Volume = rec.Run.Volumes[0].Path
		}
		if a.Recipe == "listmonk" {
			x.Volume = "" // its uploads folder; the trial writes files only to Ghost's and Kuma's
		}
		x.Probe = x.method + " " + strings.TrimPrefix(x.URL, "https://")
		if a.Sleep != "" && a.Sleep != "never" {
			if err := h.gw.SetAppSleep(ctx, a.ID, "never"); err != nil {
				h.note("%s may sleep after %s and the gateway would not keep it awake (%v); a sleep during the trial would count as down.", a.Name, a.Sleep, err)
			}
		}
		h.apps = append(h.apps, x)
	}
	sort.Slice(h.apps, func(i, j int) bool { return h.apps[i].Recipe < h.apps[j].Recipe })
	if len(h.apps) != 4 {
		var names []string
		for _, a := range h.apps {
			names = append(names, a.Recipe)
		}
		t.Fatalf("The trial expects Ghost, listmonk, Umami and Uptime Kuma, and found %s.", strings.Join(names, ", "))
	}
	for _, a := range h.apps {
		if a.URL == "" || strings.HasPrefix(a.URL, "health") {
			t.Fatalf("%s has no address.", a.Name)
		}
		h.rep.Apps = append(h.rep.Apps, *a)
	}
}

// repointApp moves one app's database from Hatchyard's shared PostgreSQL
// onto CNPG; see repointHow.
func (h *haRun) repointApp(a *haApp) {
	t, ctx := h.t, h.ctx
	oldHost := shareddb.Postgres.Host()
	vals := map[string]string{}
	secrets, err := h.kube.CoreV1().Secrets(a.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/managed-by=hatchyard"})
	if err != nil {
		t.Fatal(err)
	}
	cms, err := h.kube.CoreV1().ConfigMaps(a.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/managed-by=hatchyard"})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secrets.Items {
		for k, v := range s.Data {
			vals[k] = string(v)
		}
	}
	for _, c := range cms.Items {
		for k, v := range c.Data {
			vals[k] = v
		}
	}
	db := a.db
	switch a.Recipe {
	case "umami":
		u, err := url.Parse(vals["DATABASE_URL"])
		if err != nil || u.User == nil {
			t.Fatalf("Umami's DATABASE_URL is not a database address Hatchyard makes.")
		}
		db.User = u.User.Username()
		db.Password, _ = u.User.Password()
		db.Name = strings.TrimPrefix(u.Path, "/")
		if u.Hostname() != oldHost && !strings.HasPrefix(u.Hostname(), oldHost+".") {
			t.Fatalf("Umami's database is not on Hatchyard's shared PostgreSQL (%s), so the trial does not know how to move it.", oldHost)
		}
	case "listmonk":
		db.User, db.Password, db.Name = vals["LISTMONK_db__user"], vals["LISTMONK_db__password"], vals["LISTMONK_db__database"]
		if host := vals["LISTMONK_db__host"]; host != oldHost && !strings.HasPrefix(host, oldHost+".") {
			t.Fatalf("listmonk's database is not on Hatchyard's shared PostgreSQL (%s), so the trial does not know how to move it.", oldHost)
		}
	}
	if !shareddb.ValidName(db.Name) || !shareddb.ValidName(db.User) || !regexp.MustCompile(`^[A-Za-z0-9]{16,128}$`).MatchString(db.Password) {
		t.Fatalf("%s's database name, login or password is not of the form Hatchyard makes, so the trial does not put it into SQL.", a.Name)
	}
	h.mu.Lock()
	h.hidden = append(h.hidden, db.Password)
	h.mu.Unlock()

	h.scaleApp(a, 0)
	sql := fmt.Sprintf("CREATE ROLE %q LOGIN PASSWORD '%s';\nCREATE DATABASE %q OWNER %q;\n", db.User, db.Password, db.Name, db.User)
	if _, err := h.psql("postgres", sql); err != nil {
		t.Fatalf("could not make %s's login and database in CNPG: %v", a.Name, err)
	}
	if err := h.copyDatabase(db); err != nil {
		t.Fatalf("could not copy %s's database into CNPG: %v", a.Name, err)
	}
	for _, s := range secrets.Items {
		changed := false
		for k, v := range s.Data {
			if strings.Contains(string(v), oldHost) {
				s.Data[k] = []byte(strings.ReplaceAll(string(v), oldHost, haDBHost))
				changed = true
			}
		}
		if changed {
			if _, err := h.kube.CoreV1().Secrets(a.Namespace).Update(ctx, &s, metav1.UpdateOptions{}); err != nil {
				t.Fatalf("could not point %s's Secret at CNPG: %v", a.Name, err)
			}
		}
	}
	for _, c := range cms.Items {
		changed := false
		for k, v := range c.Data {
			if strings.Contains(v, oldHost) {
				c.Data[k] = strings.ReplaceAll(v, oldHost, haDBHost)
				changed = true
			}
		}
		if changed {
			if _, err := h.kube.CoreV1().ConfigMaps(a.Namespace).Update(ctx, &c, metav1.UpdateOptions{}); err != nil {
				t.Fatalf("could not point %s's ConfigMap at CNPG: %v", a.Name, err)
			}
		}
	}
	np := `apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: hy-trial-cnpg, namespace: ` + a.Namespace + `}
spec:
  podSelector: {}
  policyTypes: [Egress]
  egress:
  - to:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: ` + haDBNS + `}}
    ports: [{port: 5432, protocol: TCP}]
`
	if err := h.apply(np); err != nil {
		t.Fatalf("could not let %s reach CNPG: %v", a.Name, err)
	}
	h.scaleApp(a, 1)
	h.waitAnswers(a, 10*time.Minute)
	t.Logf("%s now keeps its data in CNPG (%s).", a.Name, haDBHost)
}

// copyDatabase pipes pg_dump in Hatchyard's shared PostgreSQL into
// pg_restore on the CNPG primary.
func (h *haRun) copyDatabase(db *haDB) error {
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Minute)
	defer cancel()
	in := shareddb.Postgres
	dump := exec.CommandContext(ctx, "kubectl", "exec", "-n", shareddb.Namespace, "deploy/"+in.Name, "--",
		"pg_dump", "--format=custom", "--username="+in.Superuser, "--dbname="+db.Name)
	restore := exec.CommandContext(ctx, "kubectl", "exec", "-i", "-n", haDBNS, h.cnpgStatus().Primary, "-c", "postgres", "--",
		"pg_restore", "--no-owner", "--no-privileges", "--role="+db.User, "--username=postgres", "--dbname="+db.Name)
	for _, c := range []*exec.Cmd{dump, restore} {
		c.Env = append(os.Environ(), "KUBECONFIG="+h.kubeconfig)
	}
	pipe, err := dump.StdoutPipe()
	if err != nil {
		return err
	}
	restore.Stdin = pipe
	var dumpErr, restoreErr strings.Builder
	dump.Stderr, restore.Stderr = &dumpErr, &restoreErr
	if err := restore.Start(); err != nil {
		return err
	}
	if err := dump.Run(); err != nil {
		_ = restore.Wait()
		return fmt.Errorf("pg_dump: %v: %s", err, h.hide(dumpErr.String()))
	}
	if err := restore.Wait(); err != nil {
		// pg_restore goes on past an error and says so at the end; the
		// app's own start (listmonk --install --idempotent, Umami's
		// migrations) makes what is missing, and the app must answer.
		h.note("pg_restore of %s reported errors (%v); the app makes what is missing at its start: %s", db.Name, err, lastLines(h.hide(restoreErr.String()), 8))
	}
	return nil
}

// workloads names the app's Deployments and Argo Rollouts.
func (h *haRun) workloads(ns string) []string {
	var out []string
	for _, kind := range []string{"deployments", "rollouts.argoproj.io"} {
		o, err := h.kc(nil, "get", kind, "-n", ns, "-o", "name")
		if err != nil {
			continue
		}
		out = append(out, strings.Fields(o)...)
	}
	return out
}

func (h *haRun) scaleApp(a *haApp, n int) {
	t := h.t
	ws := h.workloads(a.Namespace)
	if len(ws) == 0 {
		t.Fatalf("%s has no Deployment or Rollout in %s.", a.Name, a.Namespace)
	}
	for _, w := range ws {
		h.mustKC("scale", "-n", a.Namespace, w, "--replicas="+strconv.Itoa(n))
	}
	if n == 0 {
		if err := h.wait(5*time.Minute, func() error {
			pods, err := h.kube.CoreV1().Pods(a.Namespace).List(h.ctx, metav1.ListOptions{})
			if err != nil {
				return err
			}
			for _, p := range pods.Items {
				if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
					return fmt.Errorf("%s still runs", p.Name)
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("%s did not stop: %v", a.Name, err)
		}
	}
}

// kumaIngress gives Uptime Kuma an address for the trial alone: the
// recipe keeps it private until a person has made its admin.
func (h *haRun) kumaIngress() {
	t := h.t
	var kuma *haApp
	for _, a := range h.apps {
		if a.Recipe == "uptime-kuma" {
			kuma = a
		}
	}
	svcs, err := h.kube.CoreV1().Services(kuma.Namespace).List(h.ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	name, port := "", int32(0)
	for _, s := range svcs.Items {
		for _, p := range s.Spec.Ports {
			if p.Name == "http" {
				name, port = s.Name, p.Port
			}
		}
	}
	if name == "" {
		t.Fatalf("Uptime Kuma has no Service with an http port in %s.", kuma.Namespace)
	}
	ing := fmt.Sprintf(`apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: hy-trial-kuma
  namespace: %s
  annotations: {traefik.ingress.kubernetes.io/router.entrypoints: websecure}
spec:
  ingressClassName: traefik
  rules:
  - host: %s
    http:
      paths:
      - {path: /, pathType: Prefix, backend: {service: {name: %s, port: {number: %d}}}}
  tls:
  - hosts: [%s]
`, kuma.Namespace, haKumaHost, name, port, haKumaHost)
	if err := h.apply(ing); err != nil {
		t.Fatalf("could not give Uptime Kuma a test address: %v", err)
	}
}

func (h *haRun) httpClient() *http.Client {
	hc := testHTTP(h.t, h.caFile, 5*time.Second)
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return hc
}

// probe asks the app's address once: good is an answer below 500.
func (h *haRun) probe(hc *http.Client, a *haApp) (bool, string) {
	var body io.Reader
	if a.body != "" {
		body = strings.NewReader(a.body)
	}
	req, err := http.NewRequestWithContext(h.ctx, a.method, a.URL, body)
	if err != nil {
		return false, err.Error()
	}
	if a.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false, err.Error()
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode >= 500 {
		return false, fmt.Sprintf("answered %d", resp.StatusCode)
	}
	return true, fmt.Sprintf("answered %d", resp.StatusCode)
}

func (h *haRun) waitAnswers(a *haApp, limit time.Duration) {
	hc := h.httpClient()
	if err := h.wait(limit, func() error {
		ok, why := h.probe(hc, a)
		if !ok {
			return errors.New(why)
		}
		return nil
	}); err != nil {
		h.t.Fatalf("%s does not answer at %s below 500: %v", a.Name, a.Probe, err)
	}
}

// --- placing pods ---

// pinPlatform moves the platform's own pods onto the server node, so a
// round measures the apps and their data, not the loss of DNS, the
// ingress or the CNPG operator.
func (h *haRun) pinPlatform() {
	for _, a := range haAgents {
		h.mustKC("cordon", a)
	}
	defer func() {
		for _, a := range haAgents {
			if _, err := h.kc(nil, "uncordon", a); err != nil {
				h.t.Error(err)
			}
		}
	}()
	nss := h.platformNamespaces()
	for _, ns := range nss {
		ds, err := h.kc(nil, "get", "deployments", "-n", ns, "-o", "name")
		if err != nil || strings.TrimSpace(ds) == "" {
			continue
		}
		for _, d := range strings.Fields(ds) {
			h.mustKC("rollout", "restart", "-n", ns, d)
		}
		for _, d := range strings.Fields(ds) {
			if _, err := h.kc(nil, "rollout", "status", "-n", ns, d, "--timeout=8m"); err != nil {
				h.t.Fatalf("%s did not come back on the server node: %v", d, err)
			}
		}
	}
	pods, err := h.kube.CoreV1().Pods("").List(h.ctx, metav1.ListOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	var off []string
	for _, p := range pods.Items {
		if !contains(nss, p.Namespace) {
			continue
		}
		if p.DeletionTimestamp == nil && p.Spec.NodeName != haServer && !isDaemonPod(p) && p.Status.Phase == corev1.PodRunning {
			off = append(off, p.Namespace+"/"+p.Name+" on "+p.Spec.NodeName)
		}
	}
	if len(off) > 0 {
		h.note("Platform pods not on the server node, which a kill may take with it: %s.", strings.Join(off, ", "))
	}
}

// platformNamespaces are the namespaces of the platform's own pods:
// k3s's, the CNPG operator's, Argo Rollouts' (wherever its block put it)
// and the gateway's.
func (h *haRun) platformNamespaces() []string {
	out := []string{"kube-system", "cnpg-system", "hatchyard"}
	list, err := h.kube.CoreV1().Namespaces().List(h.ctx, metav1.ListOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	for _, ns := range list.Items {
		if strings.Contains(ns.Name, "rollouts") && !contains(out, ns.Name) {
			out = append(out, ns.Name)
		}
	}
	return out
}

func isDaemonPod(p corev1.Pod) bool {
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

// moveNamespaces are the namespaces placed on the victim: the apps' and
// Hatchyard's shared databases'.
func (h *haRun) moveNamespaces() []string {
	out := []string{shareddb.Namespace}
	for _, a := range h.apps {
		out = append(out, a.Namespace)
	}
	return out
}

// place moves the apps and Hatchyard's database pods onto node, and says
// what runs there.
func (h *haRun) place(node string) []string {
	t := h.t
	var others []string
	for _, n := range h.nodes() {
		if n != node {
			others = append(others, n)
		}
	}
	for _, n := range others {
		h.mustKC("cordon", n)
	}
	defer func() {
		for _, n := range others {
			if _, err := h.kc(nil, "uncordon", n); err != nil {
				t.Error(err)
			}
		}
	}()
	for _, ns := range h.moveNamespaces() {
		if h.allOn(ns, node) == nil {
			continue
		}
		h.mustKC("delete", "pods", "-n", ns, "--all", "--wait=false")
	}
	var on []string
	for _, ns := range h.moveNamespaces() {
		if err := h.wait(10*time.Minute, func() error { return h.allOn(ns, node) }); err != nil {
			h.note("Not everything in %s could be placed on %s: %v", ns, node, err)
			continue
		}
		on = append(on, ns)
	}
	for _, a := range h.apps {
		h.waitAnswers(a, 10*time.Minute)
	}
	return on
}

// allOn reports whether every pod of ns runs, ready, on node.
func (h *haRun) allOn(ns, node string) error {
	pods, err := h.kube.CoreV1().Pods(ns).List(h.ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	n := 0
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		n++
		if p.DeletionTimestamp != nil {
			return fmt.Errorf("%s is stopping", p.Name)
		}
		if p.Spec.NodeName != node {
			return fmt.Errorf("%s is on %q", p.Name, p.Spec.NodeName)
		}
		if !podHealthy(p) {
			return errors.New(podLine(p))
		}
	}
	if n == 0 {
		return errors.New("no pod runs")
	}
	return nil
}

// appPod is the app's running pod.
func (h *haRun) appPod(a *haApp) (string, error) {
	pods, err := h.kube.CoreV1().Pods(a.Namespace).List(h.ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	for _, p := range pods.Items {
		if p.DeletionTimestamp == nil && podHealthy(p) && p.Status.Phase == corev1.PodRunning {
			return p.Name, nil
		}
	}
	return "", fmt.Errorf("%s has no ready pod", a.Name)
}

// --- data ---

const haRowsSQL = `CREATE TABLE IF NOT EXISTS hy_trial_rows (id int PRIMARY KEY, payload text NOT NULL);
INSERT INTO hy_trial_rows SELECT g, md5(g::text) FROM generate_series(1, 1000) g ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS hy_trial_stream (round int, n int, PRIMARY KEY (round, n));
`

const haRowsCheck = `SELECT count(*) || ' ' || md5(string_agg(payload, ',' ORDER BY id)) FROM hy_trial_rows;`

// haFileScript writes 4 MiB of random bytes as $1/hy-trial-$2.bin, syncs
// it to disk and prints its sha256.
const haFileScript = `f="$1/hy-trial-$2.bin"; head -c 4194304 /dev/urandom > "$f" && sync && sha256sum "$f"`

func (h *haRun) writeKnownData() {
	t := h.t
	for _, a := range h.apps {
		if a.db != nil {
			grant := fmt.Sprintf("GRANT ALL ON hy_trial_stream TO %q;\n", a.db.User)
			if _, err := h.psql(a.db.Name, haRowsSQL+grant); err != nil {
				t.Fatalf("could not write the trial rows into %s's database: %v", a.Name, err)
			}
			rows, err := h.psql(a.db.Name, haRowsCheck)
			if err != nil {
				t.Fatal(err)
			}
			a.rows = rows
			t.Logf("%s's database holds the trial rows: %s.", a.Name, rows)
		}
		if a.Volume != "" {
			if err := h.writeFile(a, "0"); err != nil {
				t.Fatalf("could not write the trial file into %s's volume: %v", a.Name, err)
			}
		}
	}
	// The writer's login: listmonk's.
	for _, a := range h.apps {
		if a.Recipe == "listmonk" {
			sec := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "hy-trial-writer", Namespace: haDBNS},
				StringData: map[string]string{"PGHOST": haDBHost, "PGUSER": a.db.User, "PGPASSWORD": a.db.Password,
					"PGDATABASE": a.db.Name, "PGCONNECT_TIMEOUT": "2", "PGSSLMODE": "disable"},
			}
			if _, err := h.kube.CoreV1().Secrets(haDBNS).Create(h.ctx, sec, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func (h *haRun) writeFile(a *haApp, label string) error {
	pod, err := h.appPod(a)
	if err != nil {
		return err
	}
	out, err := h.kc(nil, "exec", "-n", a.Namespace, pod, "--", "sh", "-c", haFileScript, "sh", a.Volume, label)
	if err != nil {
		return err
	}
	f := strings.Fields(out)
	if len(f) != 2 || len(f[0]) != 64 {
		return fmt.Errorf("sha256sum said %q", out)
	}
	if a.files == nil {
		a.files = map[string]string{}
	}
	a.files[f[1]] = f[0]
	return nil
}

// haCheck is one check of known data after a kill.
type haCheck struct {
	App  string `json:"app"`
	What string `json:"what"`
	OK   bool   `json:"ok"`
	Note string `json:"note,omitempty"`
}

// checkData checks the trial rows and files of every app that answers.
func (h *haRun) checkData() []haCheck {
	var out []haCheck
	for _, a := range h.apps {
		if a.db != nil {
			got, err := h.psql(a.db.Name, haRowsCheck)
			c := haCheck{App: a.Name, What: "1000 trial rows (count and checksum)", OK: err == nil && got == a.rows}
			if err != nil {
				c.Note = "could not read: " + err.Error()
			} else if got != a.rows {
				c.Note = fmt.Sprintf("was %q, now %q", a.rows, got)
			}
			out = append(out, c)
		}
		if a.Volume != "" && len(a.files) > 0 {
			var names []string
			for f := range a.files {
				names = append(names, f)
			}
			sort.Strings(names)
			c := haCheck{App: a.Name, What: fmt.Sprintf("%d trial files of 4 MiB (sha256)", len(names)), OK: true}
			pod, err := h.appPod(a)
			var got string
			if err == nil {
				got, err = h.kc(nil, append([]string{"exec", "-n", a.Namespace, pod, "--", "sh", "-c", `sha256sum "$@"`, "sh"}, names...)...)
			}
			if err != nil {
				c.OK, c.Note = false, "could not read: "+err.Error()
			} else {
				sums := map[string]string{}
				for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
					if f := strings.Fields(line); len(f) == 2 {
						sums[f[1]] = f[0]
					}
				}
				var bad []string
				for _, n := range names {
					if sums[n] != a.files[n] {
						bad = append(bad, filepath.Base(n))
					}
				}
				if len(bad) > 0 {
					c.OK, c.Note = false, "changed or missing: "+strings.Join(bad, ", ")
				}
			}
			out = append(out, c)
		}
	}
	return out
}

// --- the writer ---

const haWriterScript = `i=0
while :; do
  i=$((i+1))
  if psql -X -q -v ON_ERROR_STOP=1 -c "INSERT INTO hy_trial_stream (round, n) VALUES ($ROUND, $i)" >/dev/null 2>&1; then
    echo "ok $i $(date +%s%3N)"
  else
    echo "fail $i $(date +%s%3N)"
  fi
  sleep 0.2
done`

func (h *haRun) startWriter(round int) string {
	name := fmt.Sprintf("hy-trial-writer-%d", round)
	script, _ := json.Marshal(haWriterScript)
	pod := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s}
spec:
  nodeName: %s
  restartPolicy: Never
  containers:
  - name: writer
    image: %s
    command: [sh, -c, %s]
    env: [{name: ROUND, value: "%d"}]
    envFrom: [{secretRef: {name: hy-trial-writer}}]
`, name, haDBNS, haServer, h.cnpgStatus().Image, script, round)
	if err := h.apply(pod); err != nil {
		h.t.Fatalf("could not start the writer: %v", err)
	}
	if err := h.wait(3*time.Minute, func() error {
		lines := h.writerLog(name)
		for _, l := range lines {
			if l.ok {
				return nil
			}
		}
		return fmt.Errorf("no write has succeeded yet (%d tried)", len(lines))
	}); err != nil {
		h.t.Fatalf("The writer could not write through %s: %v", haDBHost, err)
	}
	return name
}

type haWrite struct {
	ok bool
	n  int
	at time.Time
}

func (h *haRun) writerLog(pod string) []haWrite {
	out, err := h.kc(nil, "logs", "-n", haDBNS, pod)
	if err != nil {
		return nil
	}
	var ws []haWrite
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 {
			continue
		}
		n, err1 := strconv.Atoi(f[1])
		ms, err2 := strconv.ParseInt(f[2], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		ws = append(ws, haWrite{ok: f[0] == "ok", n: n, at: time.UnixMilli(ms)})
	}
	return ws
}

// --- a round ---

// haRound is one kill and what followed.
type haRound struct {
	N             int        `json:"round"`
	Victim        string     `json:"killed_node"`
	VictimServer  bool       `json:"killed_node_was_server"`
	OnVictim      []string   `json:"namespaces_on_killed_node"`
	ReplicaOnDead []string   `json:"volumes_with_a_replica_on_killed_node"`
	OldPrimary    string     `json:"old_primary"`
	NewPrimary    string     `json:"new_primary,omitempty"`
	FailoverS     float64    `json:"cnpg_switch_seconds"`
	FirstWriteS   float64    `json:"first_write_after_kill_seconds"`
	Apps          []haBack   `json:"apps"`
	WritesAcked   int        `json:"writes_acknowledged"`
	WritesLost    int        `json:"writes_acknowledged_but_missing"`
	LostSample    []int      `json:"lost_sample,omitempty"`
	ChecksDown    []haCheck  `json:"checks_while_node_down"`
	ChecksAfter   []haCheck  `json:"checks_after_settle"`
	NodeBackS     float64    `json:"node_ready_after_start_seconds"`
	SettledS      float64    `json:"settled_after_start_seconds"`
	Volumes       []haVolume `json:"volumes_before_kill"`
	Notes         []string   `json:"notes,omitempty"`
}

// haBack is one app's recovery in a round.
type haBack struct {
	App      string  `json:"app"`
	From     string  `json:"node_before"`
	To       string  `json:"node_after,omitempty"`
	Seconds  float64 `json:"seconds"` // from the kill to the first answer below 500; -1: not within the limit
	WentDown bool    `json:"went_down"`
	// AfterNodeBack is, for an app not back within the limit, the time
	// from the node's start to its first good answer.
	AfterNodeBack float64 `json:"after_node_start_seconds,omitempty"`
	Last          string  `json:"last_answer,omitempty"`
}

func (h *haRun) round(n int) {
	t, ctx := h.t, h.ctx
	r := haRound{N: n}
	defer func() { h.rep.Rounds = append(h.rep.Rounds, r) }()

	if err := h.wait(5*time.Minute, h.cnpgHealthy); err != nil {
		t.Fatalf("CNPG is not whole before round %d: %v", n, err)
	}
	st := h.cnpgStatus()
	r.OldPrimary = st.Primary
	r.Victim = h.podNode(haDBNS, st.Primary)
	r.VictimServer = r.Victim == haServer
	t.Logf("Round %d: the CNPG primary %s is on %s, which this round kills.", n, st.Primary, r.Victim)
	r.OnVictim = h.place(r.Victim)
	from := map[string]string{}
	for _, a := range h.apps {
		if p, err := h.appPod(a); err == nil {
			from[a.Name] = h.podNode(a.Namespace, p)
		}
	}
	// The standby must have everything before the kill, or a loss could
	// be the lag's and not the failover's.
	if err := h.wait(2*time.Minute, func() error {
		out, err := h.psql("postgres", "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming' AND replay_lsn = pg_current_wal_lsn();")
		if err != nil {
			return err
		}
		if out != "1" {
			return fmt.Errorf("%s standby streams with nothing left to replay", out)
		}
		return nil
	}); err != nil {
		r.Notes = append(r.Notes, "The standby was not caught up before the kill: "+err.Error())
	}
	for _, a := range h.apps {
		if a.Volume != "" {
			if err := h.writeFile(a, strconv.Itoa(n)); err != nil {
				r.Notes = append(r.Notes, fmt.Sprintf("could not write round %d's file into %s: %v", n, a.Name, err))
			}
		}
	}
	writer := h.startWriter(n)
	sleep(ctx, 10*time.Second)
	if vols, err := h.volumes(); err == nil {
		r.Volumes = vols
		for _, v := range vols {
			for _, rn := range v.ReplicaNodes {
				if rn == r.Victim {
					r.ReplicaOnDead = append(r.ReplicaOnDead, v.Namespace+"/"+v.PVC)
				}
			}
		}
	}

	// The kill, and the watchers.
	type appResult struct {
		i int
		b haBack
	}
	results := make(chan appResult, len(h.apps))
	cnpgDone := make(chan haCNPGSwitch, 1)
	t0 := time.Now()
	if _, err := docker(ctx, "kill", r.Victim); err != nil {
		t.Fatalf("could not kill %s: %v", r.Victim, err)
	}
	t.Logf("Round %d: killed %s at %s.", n, r.Victim, t0.UTC().Format("15:04:05"))
	for i, a := range h.apps {
		go func(i int, a *haApp) {
			results <- appResult{i, h.watchApp(a, t0, haRecoverLimit)}
		}(i, a)
	}
	go func() { cnpgDone <- h.watchCNPG(st.Primary, t0, haRecoverLimit) }()
	backs := make([]haBack, len(h.apps))
	for range h.apps {
		res := <-results
		res.b.From = from[h.apps[res.i].Name]
		backs[res.i] = res.b
	}
	sw := <-cnpgDone
	r.FailoverS, r.NewPrimary = sw.seconds, sw.primary
	if sw.seconds < 0 {
		r.Notes = append(r.Notes, "CNPG did not switch to a new primary within "+haRecoverLimit.String()+": "+sw.last)
	}

	// The data, while the node is down.
	sleep(ctx, 20*time.Second)
	r.ChecksDown = h.checkData()
	ws := h.writerLog(writer)
	r.FirstWriteS = -1
	for _, w := range ws {
		if w.ok && w.at.After(t0) {
			// The first success after the writes started failing.
			failed := false
			for _, x := range ws {
				if !x.ok && x.at.After(t0) && x.at.Before(w.at) {
					failed = true
				}
			}
			if failed {
				r.FirstWriteS = w.at.Sub(t0).Seconds()
				break
			}
		}
	}
	if r.FirstWriteS < 0 {
		var anyFail bool
		for _, w := range ws {
			if !w.ok && w.at.After(t0) {
				anyFail = true
			}
		}
		if !anyFail {
			r.FirstWriteS = 0
			r.Notes = append(r.Notes, "No write failed after the kill.")
		}
	}
	// Its log is read before it stops: a write acknowledged after the
	// read is not counted, so it cannot count as lost.
	if _, err := h.kc(nil, "delete", "pod", "-n", haDBNS, writer, "--wait=true", "--timeout=60s"); err != nil {
		r.Notes = append(r.Notes, "could not stop the writer: "+err.Error())
	}
	acked := map[int]bool{}
	for _, w := range ws {
		if w.ok {
			acked[w.n] = true
		}
	}
	r.WritesAcked = len(acked)
	present := map[int]bool{}
	for _, a := range h.apps {
		if a.Recipe != "listmonk" {
			continue
		}
		out, err := h.psql(a.db.Name, fmt.Sprintf("SELECT n FROM hy_trial_stream WHERE round = %d;", n))
		if err != nil {
			r.Notes = append(r.Notes, "could not read the writer's rows: "+err.Error())
			break
		}
		for _, line := range strings.Fields(out) {
			if v, err := strconv.Atoi(line); err == nil {
				present[v] = true
			}
		}
	}
	for v := range acked {
		if !present[v] {
			r.WritesLost++
			if len(r.LostSample) < 20 {
				r.LostSample = append(r.LostSample, v)
			}
		}
	}
	sort.Ints(r.LostSample)

	// The node comes back.
	tBack := time.Now()
	if _, err := docker(ctx, "start", r.Victim); err != nil {
		t.Fatalf("could not start %s again: %v", r.Victim, err)
	}
	if err := h.wait(2*time.Minute, func() error { return h.prepareNode(r.Victim) }); err != nil {
		t.Fatalf("could not prepare %s for Longhorn after its start: %v", r.Victim, err)
	}
	if err := h.wait(5*time.Minute, func() error {
		nd, err := h.kube.CoreV1().Nodes().Get(ctx, r.Victim, metav1.GetOptions{})
		if err != nil {
			return err
		}
		for _, c := range nd.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				return nil
			}
		}
		return errors.New("not Ready")
	}); err != nil {
		t.Fatalf("%s did not become Ready after its start: %v", r.Victim, err)
	}
	r.NodeBackS = time.Since(tBack).Seconds()
	if err := h.routePods(); err != nil {
		t.Fatalf("could not route the runner to the pod networks again: %v", err)
	}
	// Apps not back within the limit: the time from the node's start.
	for i := range backs {
		if backs[i].Seconds >= 0 {
			continue
		}
		b := h.watchApp(h.apps[i], tBack, 10*time.Minute)
		backs[i].AfterNodeBack = b.Seconds
		if b.Seconds < 0 {
			backs[i].AfterNodeBack = -1
		}
	}
	for i, a := range h.apps {
		if p, err := h.appPod(a); err == nil {
			backs[i].To = h.podNode(a.Namespace, p)
		}
	}
	r.Apps = backs
	err := h.wait(haSettleLimit, func() error {
		if err := h.cnpgHealthy(); err != nil {
			return err
		}
		vols, err := h.volumes()
		if err != nil {
			return err
		}
		for _, v := range vols {
			if v.State == "attached" && v.Robustness != "healthy" {
				return fmt.Errorf("the volume of %s/%s is %s", v.Namespace, v.PVC, v.Robustness)
			}
		}
		hc := h.httpClient()
		for _, a := range h.apps {
			if ok, why := h.probe(hc, a); !ok {
				return fmt.Errorf("%s %s", a.Name, why)
			}
		}
		return nil
	})
	r.SettledS = time.Since(tBack).Seconds()
	if err != nil {
		r.Notes = append(r.Notes, fmt.Sprintf("Not whole %s after the node's start: %v", haSettleLimit, err))
		h.note("Round %d did not settle: %v", n, err)
	}
	r.ChecksAfter = h.checkData()
	for _, b := range backs {
		t.Logf("Round %d: %s back after %.0fs (went down: %v; %s -> %s).", n, b.App, b.Seconds, b.WentDown, b.From, b.To)
	}
	t.Logf("Round %d: CNPG switched in %.0fs; first write after %.0fs; %d writes acknowledged, %d of them missing.", n, r.FailoverS, r.FirstWriteS, r.WritesAcked, r.WritesLost)
	if err != nil {
		t.Fatalf("Round %d: the cluster did not get whole again, so another round would measure something else: %v", n, err)
	}
}

// watchApp asks the app's address every 2s from t0 and returns when it
// answers below 500 after it stopped, or after 20s of good answers (it
// kept answering), or at limit.
func (h *haRun) watchApp(a *haApp, t0 time.Time, limit time.Duration) haBack {
	hc := h.httpClient()
	b := haBack{App: a.Name, Seconds: -1}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		ok, why := h.probe(hc, a)
		now := time.Now()
		b.Last = why
		switch {
		case !ok:
			b.WentDown = true
		case b.WentDown:
			b.Seconds = now.Sub(t0).Seconds()
			return b
		case now.Sub(t0) > 20*time.Second:
			b.Seconds = 0
			return b
		}
		if now.Sub(t0) > limit || h.ctx.Err() != nil {
			return b
		}
		select {
		case <-tick.C:
		case <-h.ctx.Done():
		}
	}
}

type haCNPGSwitch struct {
	seconds float64
	primary string
	last    string
}

// watchCNPG reads the CNPG cluster every second until its primary is
// another instance and the operator has finished the switch.
func (h *haRun) watchCNPG(old string, t0 time.Time, limit time.Duration) haCNPGSwitch {
	for {
		s := h.cnpgStatus()
		if s.Primary != "" && s.Primary != old && s.Primary == s.Target {
			return haCNPGSwitch{seconds: time.Since(t0).Seconds(), primary: s.Primary}
		}
		if time.Since(t0) > limit || h.ctx.Err() != nil {
			return haCNPGSwitch{seconds: -1, last: fmt.Sprintf("%s, primary %q, target %q", s.Phase, s.Primary, s.Target)}
		}
		sleep(h.ctx, time.Second)
	}
}

// --- cost ---

type haNodeUse struct {
	Node string `json:"node"`
	CPUm int64  `json:"cpu_m"`
	MemB int64  `json:"memory_bytes"`
}

type haStage struct {
	When  string      `json:"when"`
	Nodes []haNodeUse `json:"nodes"`
	Note  string      `json:"note,omitempty"`
}

type haNodeCost struct {
	Node          string `json:"node"`
	LonghornPods  int    `json:"longhorn_pods"`
	LonghornCPUm  int64  `json:"longhorn_cpu_m"`
	LonghornMemB  int64  `json:"longhorn_memory_bytes"`
	LonghornDiskB int64  `json:"longhorn_disk_bytes"`
	CNPGRole      string `json:"cnpg,omitempty"`
	CNPGCPUm      int64  `json:"cnpg_cpu_m"`
	CNPGMemB      int64  `json:"cnpg_memory_bytes"`
	CNPGDiskB     int64  `json:"cnpg_data_bytes"`
}

type haCost struct {
	Nodes          []haNodeCost `json:"nodes"`
	VolumesBytes   int64        `json:"longhorn_volumes_actual_bytes"`
	VolumeCount    int          `json:"longhorn_volumes"`
	StandbyCPUm    int64        `json:"standby_cpu_m"`
	StandbyMemB    int64        `json:"standby_memory_bytes"`
	StandbyDiskB   int64        `json:"standby_data_bytes"`
	OperatorCPUm   int64        `json:"cnpg_operator_cpu_m"`
	OperatorMemB   int64        `json:"cnpg_operator_memory_bytes"`
	LonghornByComp []haCompUse  `json:"longhorn_by_component"`
}

type haCompUse struct {
	Component string `json:"component"`
	Pods      int    `json:"pods"`
	CPUm      int64  `json:"cpu_m"`
	MemB      int64  `json:"memory_bytes"`
}

// stage reads what each node uses, from metrics-server.
func (h *haRun) stage(when string) {
	s := haStage{When: when}
	err := h.wait(4*time.Minute, func() error {
		list, err := h.dyn.Resource(nodeMetrics).List(h.ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		if len(list.Items) < 3 {
			return fmt.Errorf("metrics-server has %d of 3 nodes", len(list.Items))
		}
		s.Nodes = nil
		for _, n := range list.Items {
			cpu, mem := usageOf(n.Object, "usage")
			s.Nodes = append(s.Nodes, haNodeUse{Node: n.GetName(), CPUm: cpu, MemB: mem})
		}
		sort.Slice(s.Nodes, func(i, j int) bool { return s.Nodes[i].Node < s.Nodes[j].Node })
		return nil
	})
	if err != nil {
		s.Note = "not read: " + err.Error()
	}
	h.rep.Stages = append(h.rep.Stages, s)
}

type haPodUse struct {
	ns, name, node string
	cpu, mem       int64
}

func (h *haRun) podUsage() ([]haPodUse, error) {
	pods, err := h.kube.CoreV1().Pods("").List(h.ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	nodeOf := map[string]string{}
	for _, p := range pods.Items {
		nodeOf[p.Namespace+"/"+p.Name] = p.Spec.NodeName
	}
	list, err := h.dyn.Resource(podMetrics).Namespace("").List(h.ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []haPodUse
	for _, p := range list.Items {
		u := haPodUse{ns: p.GetNamespace(), name: p.GetName(), node: nodeOf[p.GetNamespace()+"/"+p.GetName()]}
		cs, _, _ := unstructured.NestedSlice(p.Object, "containers")
		for _, c := range cs {
			if m, ok := c.(map[string]any); ok {
				c1, m1 := usageOf(m, "usage")
				u.cpu += c1
				u.mem += m1
			}
		}
		out = append(out, u)
	}
	return out, nil
}

// longhornComponent names what a Longhorn pod is, from its name.
func longhornComponent(pod string) string {
	for _, c := range []string{"longhorn-manager", "instance-manager", "engine-image", "longhorn-csi-plugin", "csi-attacher", "csi-provisioner", "csi-resizer", "csi-snapshotter", "longhorn-driver-deployer", "longhorn-ui"} {
		if strings.HasPrefix(pod, c) {
			return c
		}
	}
	return "other"
}

func (h *haRun) measureCost() {
	t := h.t
	sleep(h.ctx, 60*time.Second) // let metrics-server see the settled pods
	var use []haPodUse
	if err := h.wait(3*time.Minute, func() error {
		var err error
		use, err = h.podUsage()
		if err != nil {
			return err
		}
		for _, u := range use {
			if u.ns == haDBNS {
				return nil
			}
		}
		return errors.New("metrics-server has no sample of the CNPG instances yet")
	}); err != nil {
		h.note("Could not read the pods' use from metrics-server: %v", err)
	}
	st := h.cnpgStatus()
	c := haCost{}
	byNode := map[string]*haNodeCost{}
	for _, n := range h.nodes() {
		byNode[n] = &haNodeCost{Node: n}
	}
	comps := map[string]*haCompUse{}
	for _, u := range use {
		nc := byNode[u.node]
		if nc == nil {
			continue
		}
		switch u.ns {
		case "longhorn-system":
			nc.LonghornPods++
			nc.LonghornCPUm += u.cpu
			nc.LonghornMemB += u.mem
			k := longhornComponent(u.name)
			if comps[k] == nil {
				comps[k] = &haCompUse{Component: k}
			}
			comps[k].Pods++
			comps[k].CPUm += u.cpu
			comps[k].MemB += u.mem
		case "cnpg-system":
			c.OperatorCPUm += u.cpu
			c.OperatorMemB += u.mem
			nc.CNPGCPUm += u.cpu
			nc.CNPGMemB += u.mem
		case haDBNS:
			if !strings.HasPrefix(u.name, haDBName+"-") {
				continue
			}
			nc.CNPGCPUm += u.cpu
			nc.CNPGMemB += u.mem
			role := "standby"
			if u.name == st.Primary {
				role = "primary"
			} else {
				c.StandbyCPUm += u.cpu
				c.StandbyMemB += u.mem
			}
			nc.CNPGRole = role
			if out, err := h.kc(nil, "exec", "-n", haDBNS, u.name, "-c", "postgres", "--", "du", "-sb", "/var/lib/postgresql/data"); err == nil {
				if f := strings.Fields(out); len(f) > 0 {
					b, _ := strconv.ParseInt(f[0], 10, 64)
					nc.CNPGDiskB = b
					if role == "standby" {
						c.StandbyDiskB = b
					}
				}
			}
		}
	}
	for _, n := range h.nodes() {
		if out, err := h.sudo("du", "-sb", filepath.Join(h.cfg.DataDir, n, "longhorn")); err == nil {
			if f := strings.Fields(out); len(f) > 0 {
				byNode[n].LonghornDiskB, _ = strconv.ParseInt(f[0], 10, 64)
			}
		}
		c.Nodes = append(c.Nodes, *byNode[n])
	}
	for _, x := range comps {
		c.LonghornByComp = append(c.LonghornByComp, *x)
	}
	sort.Slice(c.LonghornByComp, func(i, j int) bool { return c.LonghornByComp[i].MemB > c.LonghornByComp[j].MemB })
	if vols, err := h.volumes(); err == nil {
		c.VolumeCount = len(vols)
		for _, v := range vols {
			c.VolumesBytes += v.ActualBytes
		}
	}
	h.rep.Cost = &c
	h.stage("with Longhorn, CNPG, Hatchyard and the four apps")
	t.Logf("Cost per node: %+v", c.Nodes)
}

// --- the report ---

type haReport struct {
	Date                  string        `json:"date"`
	Commit                string        `json:"commit,omitempty"`
	K3s                   string        `json:"k3s,omitempty"`
	LonghornVersion       string        `json:"longhorn"`
	CNPGVersion           string        `json:"cloudnative_pg"`
	Settings              haSettings    `json:"settings"`
	Passed                bool          `json:"passed"`
	FailedAt              string        `json:"failed_at,omitempty"`
	LonghornRuns          bool          `json:"longhorn_runs"`
	LonghornWhy           string        `json:"longhorn_failure,omitempty"`
	LonghornAttachSeconds int           `json:"longhorn_first_volume_seconds,omitempty"`
	CNPGReadySeconds      int           `json:"cnpg_cluster_ready_seconds,omitempty"`
	LonghornHow           string        `json:"how_longhorn_runs"`
	RepointHow            string        `json:"how_apps_use_cnpg"`
	Installs              []tmplRunning `json:"installs"`
	Apps                  []haApp       `json:"apps"`
	Stages                []haStage     `json:"node_use"`
	Cost                  *haCost       `json:"cost,omitempty"`
	Rounds                []haRound     `json:"rounds"`
	Notes                 []string      `json:"notes,omitempty"`
}

func (rep *haReport) finish(t *testing.T, l *live) {
	rep.Passed = !t.Failed()
	if !rep.Passed {
		rep.FailedAt = l.where()
	}
	md := rep.markdown()
	t.Log("\n" + md)
	if !rep.Passed && os.Getenv("GITHUB_ACTIONS") == "true" {
		esc := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
		fmt.Printf("::error title=HA trial stopped::%s\n", esc.Replace("The HA trial stopped at "+rep.FailedAt+". The reason is in the job summary and in the test log."))
	}
	if p := os.Getenv("GITHUB_STEP_SUMMARY"); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
			fmt.Fprintln(f, md)
			f.Close()
		}
	}
	if dir := os.Getenv("HATCHYARD_HA_OUT"); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Logf("could not make %s: %v", dir, err)
			return
		}
		b, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(filepath.Join(dir, "ha-trial.json"), append(b, '\n'), 0o644); err != nil {
			t.Logf("could not write the result: %v", err)
		}
	}
}

func mib(b int64) string { return fmt.Sprintf("%.0f MiB", float64(b)/float64(1<<20)) }

func secs(s float64) string {
	if s < 0 {
		return "not within the limit"
	}
	return fmt.Sprintf("%.0fs", s)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func cell(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "|", "/"), "\n", " ") }

func (rep *haReport) markdown() string {
	var b strings.Builder
	result := "finished"
	if !rep.Passed {
		result = "stopped at " + cell(rep.FailedAt)
	}
	fmt.Fprintf(&b, "### HA trial: %s\n\n", result)
	fmt.Fprintf(&b, "A measurement on a k3d cluster of one server and two agents (k3s %s): Longhorn %s with 2 replicas for the apps' volumes, and CloudNativePG %s (a primary and a standby on the two agents, storage %s, replication %s) for listmonk's and Umami's databases. Pods leave a node that stopped answering after %ds (Kubernetes' default is 300s). Each round kills the agent that holds the CNPG primary and the apps, with docker kill.\n\n",
		rep.K3s, rep.LonghornVersion, rep.CNPGVersion, rep.Settings.CNPGStorage, rep.Settings.CNPGSync, rep.Settings.Toleration)
	if !rep.LonghornRuns {
		b.WriteString("#### Longhorn did not run in k3d on this runner\n\n")
		if rep.LonghornWhy == "" {
			b.WriteString("The trial stopped before Longhorn was tried.\n\n")
		} else {
			b.WriteString("```\n" + rep.LonghornWhy + "\n```\n\n")
		}
	}
	if len(rep.Rounds) > 0 {
		b.WriteString("#### Time until each app answers below 500 again, from the kill\n\n| App | Data | Each round | p50 | Longest |\n|---|---|---|---|---|\n")
		for _, a := range rep.Apps {
			var each []string
			var xs []float64
			for _, r := range rep.Rounds {
				for _, x := range r.Apps {
					if x.App != a.Name {
						continue
					}
					s := secs(x.Seconds)
					if x.Seconds < 0 && x.AfterNodeBack > 0 {
						s += fmt.Sprintf(" (%.0fs after the node's start)", x.AfterNodeBack)
					}
					if x.Seconds == 0 {
						s = "kept answering"
					}
					each = append(each, s)
					if x.Seconds >= 0 {
						xs = append(xs, x.Seconds)
					}
				}
			}
			p50, _, top := percentiles(xs)
			ps, tops := "-", "-"
			if len(xs) > 0 {
				ps, tops = fmt.Sprintf("%.0fs", p50), fmt.Sprintf("%.0fs", top)
			}
			fmt.Fprintf(&b, "| %s (%s) | %s | %s | %s | %s |\n", a.Name, a.Recipe, cell(a.Database), strings.Join(each, ", "), ps, tops)
		}
		b.WriteString("\n#### CNPG and the data, per round\n\n| Round | Killed | CNPG switch | First write | Writes acknowledged / lost | Rows and files while down | After settling | Node Ready / settled after its start |\n|---|---|---|---|---|---|---|---|\n")
		var sw, fw []float64
		for _, r := range rep.Rounds {
			fmt.Fprintf(&b, "| %d | %s | %s | %s | %d / %d | %s | %s | %.0fs / %.0fs |\n", r.N, r.Victim, secs(r.FailoverS), secs(r.FirstWriteS),
				r.WritesAcked, r.WritesLost, checksText(r.ChecksDown), checksText(r.ChecksAfter), r.NodeBackS, r.SettledS)
			if r.FailoverS >= 0 {
				sw = append(sw, r.FailoverS)
			}
			if r.FirstWriteS >= 0 {
				fw = append(fw, r.FirstWriteS)
			}
		}
		if len(sw) > 0 {
			p, _, top := percentiles(sw)
			fmt.Fprintf(&b, "\nCNPG's switch of primary: p50 %.0fs, longest %.0fs.", p, top)
		}
		if len(fw) > 0 {
			p, _, top := percentiles(fw)
			fmt.Fprintf(&b, " First successful write after the kill: p50 %.0fs, longest %.0fs.", p, top)
		}
		b.WriteString("\n\n<details><summary>Per round: what was on the killed node, and notes</summary>\n\n")
		for _, r := range rep.Rounds {
			fmt.Fprintf(&b, "- Round %d: killed %s (the server node: %v); placed there: %s; volumes with a replica there: %s; primary %s -> %s.\n",
				r.N, r.Victim, r.VictimServer, listOrNone(r.OnVictim), listOrNone(r.ReplicaOnDead), r.OldPrimary, dash(r.NewPrimary))
			for _, x := range r.Apps {
				fmt.Fprintf(&b, "  - %s: %s -> %s, %s (last: %s)\n", x.App, dash(x.From), dash(x.To), secs(x.Seconds), cell(x.Last))
			}
			for _, c := range append(append([]haCheck(nil), r.ChecksDown...), r.ChecksAfter...) {
				if !c.OK {
					fmt.Fprintf(&b, "  - Data check failed: %s, %s: %s\n", c.App, c.What, cell(c.Note))
				}
			}
			if len(r.LostSample) > 0 {
				fmt.Fprintf(&b, "  - Acknowledged writes missing (first %d): %v\n", len(r.LostSample), r.LostSample)
			}
			for _, n := range r.Notes {
				fmt.Fprintf(&b, "  - %s\n", cell(n))
			}
		}
		b.WriteString("\n</details>\n\n")
	}
	if rep.Cost != nil {
		c := rep.Cost
		b.WriteString("#### What Longhorn and CNPG cost (metrics-server, at rest with the four apps)\n\n| Node | Longhorn pods | Longhorn CPU | Longhorn memory | Longhorn disk | CNPG on it | CNPG CPU | CNPG memory | CNPG data |\n|---|---|---|---|---|---|---|---|---|\n")
		for _, n := range c.Nodes {
			fmt.Fprintf(&b, "| %s | %d | %dm | %s | %s | %s | %dm | %s | %s |\n", n.Node, n.LonghornPods, n.LonghornCPUm, mib(n.LonghornMemB), mib(n.LonghornDiskB), dash(n.CNPGRole), n.CNPGCPUm, mib(n.CNPGMemB), mib(n.CNPGDiskB))
		}
		fmt.Fprintf(&b, "\nThe standby alone: %dm CPU, %s memory, %s of data. The CNPG operator: %dm CPU, %s memory. Longhorn holds %d volumes, %s written (each kept twice).\n\n",
			c.StandbyCPUm, mib(c.StandbyMemB), mib(c.StandbyDiskB), c.OperatorCPUm, mib(c.OperatorMemB), c.VolumeCount, mib(c.VolumesBytes))
		b.WriteString("<details><summary>Longhorn by component, and the nodes' use at each stage</summary>\n\n| Component | Pods | CPU | Memory |\n|---|---|---|---|\n")
		for _, x := range c.LonghornByComp {
			fmt.Fprintf(&b, "| %s | %d | %dm | %s |\n", x.Component, x.Pods, x.CPUm, mib(x.MemB))
		}
		b.WriteString("\n| Stage | Node | CPU | Memory |\n|---|---|---|---|\n")
		for _, s := range rep.Stages {
			if s.Note != "" {
				fmt.Fprintf(&b, "| %s | - | %s | - |\n", s.When, cell(s.Note))
			}
			for _, n := range s.Nodes {
				fmt.Fprintf(&b, "| %s | %s | %dm | %s |\n", s.When, n.Node, n.CPUm, mib(n.MemB))
			}
		}
		b.WriteString("\n</details>\n\n")
	}
	b.WriteString("#### How it was set up\n\n<details><summary>Longhorn in k3d, and the apps on CNPG</summary>\n\n")
	b.WriteString(rep.LonghornHow + "\n\n" + rep.RepointHow + "\n\n")
	fmt.Fprintf(&b, "CNPG's instances use %s storage. ", rep.Settings.CNPGStorage)
	if rep.Settings.CNPGStorage == "local-path" {
		b.WriteString("Each instance already holds a full copy kept by PostgreSQL's own replication, so a second copy by Longhorn under it would double the writes and the disk for no more safety; CNPG's documentation recommends local storage for the same reason. Ghost uses MySQL, which CNPG does not run: its data stays in Hatchyard's shared MySQL, whose volume is on Longhorn, and only the volume's survival is measured for it.\n\n")
	} else {
		b.WriteString("Longhorn keeps two copies of each instance's volume under PostgreSQL's own two copies (four in all). Ghost uses MySQL, which CNPG does not run: its data stays in Hatchyard's shared MySQL, whose volume is on Longhorn.\n\n")
	}
	b.WriteString("The platform (DNS, Traefik, metrics-server, the CNPG operator, Argo Rollouts, the gateway) was moved onto the server node first, so a round measures the apps and their data. Uptime Kuma was given a test-only address: Hatchyard keeps it private until a person makes its admin. Install times:\n\n")
	for _, r := range rep.Installs {
		fmt.Fprintf(&b, "- %s (%s): %ds\n", r.Name, r.What, r.Seconds)
	}
	b.WriteString("\n</details>\n\n")
	b.WriteString("#### The single server node\n\n")
	b.WriteString("Every round killed an agent. The cluster has one k3s server, and with it one copy of the cluster's state (k3s keeps it in SQLite on that node) and the only Kubernetes API. If the server node dies, the apps already running on the agents keep serving from them, but nothing can change: no pod is replaced, CNPG's operator (on the server here) cannot fail over, Longhorn cannot move a volume, and nothing is rescheduled until the server comes back; if its disk is lost, the cluster's state is lost with it. Taking that point away needs three server nodes with k3s's embedded etcd (k3s server --cluster-init on the first, the others joining it with the same token), an odd number so two can outvote one, a fixed address for the API in front of them (a load balancer or a virtual IP), and etcd snapshots kept off the nodes. Each server then also uses about 0.5 to 1 GB of memory and a fast disk for etcd, and etcd wants low latency between them. On k3d this is k3d cluster create --servers 3; the trial does not measure it.\n\n")
	if len(rep.Notes) > 0 {
		b.WriteString("#### Notes\n\n")
		for _, n := range rep.Notes {
			fmt.Fprintf(&b, "- %s\n", cell(n))
		}
	}
	return b.String()
}

func checksText(cs []haCheck) string {
	if len(cs) == 0 {
		return "-"
	}
	bad := 0
	for _, c := range cs {
		if !c.OK {
			bad++
		}
	}
	if bad == 0 {
		return fmt.Sprintf("all %d intact", len(cs))
	}
	return fmt.Sprintf("%d of %d FAILED", bad, len(cs))
}
