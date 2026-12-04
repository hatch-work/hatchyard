package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
)

// fakeS3 is an in-process S3 on 127.0.0.1 that keeps objects in memory and
// checks every request's Signature Version 4 against the one key it knows.
type fakeS3 struct {
	t       *testing.T
	srv     *httptest.Server
	access  string
	secret  string
	region  string
	mu      sync.Mutex
	objects map[string][]byte
	bucket  string
}

func newFakeS3(t *testing.T) *fakeS3 {
	f := &fakeS3{t: t, access: "AKFAKEACCESS1234", secret: "fake-secret-key-0123456789", region: "fra1", objects: map[string][]byte{}, bucket: "backups"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	if !strings.HasPrefix(f.srv.Listener.Addr().String(), "127.0.0.1:") {
		t.Fatalf("the fake S3 must listen on 127.0.0.1, not %s", f.srv.Listener.Addr())
	}
	t.Cleanup(f.srv.Close)
	return f
}

// target is a target pointing at the fake with its key.
func (f *fakeS3) target() Target {
	return Target{Endpoint: strings.TrimPrefix(f.srv.URL, "http://"), Bucket: f.bucket, Path: "stacks/s1", Region: f.region,
		AccessKeyID: f.access, SecretAccessKey: f.secret, insecure: true}
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if !f.signedOK(r, body) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "<Error><Code>SignatureDoesNotMatch</Code></Error>")
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != f.bucket {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "<Error><Code>NoSuchBucket</Code></Error>")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		f.objects[key] = body
	case http.MethodGet:
		b, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write(b)
	case http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// signedOK recomputes the request's signature from its own signed headers
// with the fake's secret and compares, and checks the payload hash.
func (f *fakeS3) signedOK(r *http.Request, body []byte) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential="+f.access+"/") {
		return false
	}
	sum := sha256.Sum256(body)
	if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
		return false
	}
	date, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil || time.Since(date) > 15*time.Minute {
		return false
	}
	_, signedPart, _ := strings.Cut(auth, "SignedHeaders=")
	signed, _, _ := strings.Cut(signedPart, ",")
	// Rebuild the request with only the signed headers and sign it again.
	re, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	for _, h := range strings.Split(signed, ";") {
		if h != "host" && h != "x-amz-date" && h != "x-amz-content-sha256" {
			re.Header.Set(h, r.Header.Get(h))
		}
	}
	signV4(re, Target{AccessKeyID: f.access, SecretAccessKey: f.secret, Region: f.region}, hex.EncodeToString(sum[:]), date)
	return re.Header.Get("Authorization") == auth
}

// fakeSnap is a snapshot the fake restic keeps.
type fakeSnap struct {
	id, item, reason string
	data             []byte
	lie              int64
	at               time.Time
}

// fakeCluster runs "restic" in memory: backup reads stdin and keeps it as
// a snapshot, snapshots lists them as restic does, dump writes one back.
type fakeCluster struct {
	mu         sync.Mutex
	secrets    map[string]map[string][]byte // ns/name
	policies   []*networkingv1.NetworkPolicy
	pods       []*corev1.Pod
	execs      [][]string
	execStdin  []byte
	dump       []byte // what the app's dump command writes
	execErr    error
	snaps      []fakeSnap
	forgotten  []string
	scaled     []string
	n          int
	failRestic map[string]error // by restic verb
	sizeLie    int64            // added to a backup's reported size
}

func newFakeCluster() *fakeCluster {
	return &fakeCluster{secrets: map[string]map[string][]byte{}, dump: []byte("PGDMP fake dump"), failRestic: map[string]error{}}
}

func (c *fakeCluster) EnsureNamespace(ctx context.Context, ns string) error { return nil }

func (c *fakeCluster) SecretData(ctx context.Context, ns, name string) (map[string][]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.secrets[ns+"/"+name], nil
}

func (c *fakeCluster) PutSecret(ctx context.Context, ns, name string, data map[string][]byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secrets[ns+"/"+name] = data
	return nil
}

func (c *fakeCluster) DeleteSecret(ctx context.Context, ns, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.secrets, ns+"/"+name)
	return nil
}

func (c *fakeCluster) ApplyNetworkPolicy(ctx context.Context, np *networkingv1.NetworkPolicy) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.policies = append(c.policies, np)
	return nil
}

func (c *fakeCluster) PodFor(ctx context.Context, ns, selector string) (string, error) {
	return "pod-of-" + strings.ReplaceAll(selector, "=", "-"), nil
}

func (c *fakeCluster) Exec(ctx context.Context, ns, pod, container string, cmd []string, stdin io.Reader, stdout io.Writer) error {
	c.mu.Lock()
	c.execs = append(c.execs, cmd)
	err := c.execErr
	dump := c.dump
	c.mu.Unlock()
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		c.mu.Lock()
		c.execStdin = b
		c.mu.Unlock()
		return err
	}
	if err != nil {
		stdout.Write(dump[:len(dump)/2]) // half a dump, then the failure
		return err
	}
	_, werr := stdout.Write(dump)
	return werr
}

func tagValue(args []string, prefix string) string {
	for i, a := range args {
		if a == "--tag" && i+1 < len(args) && strings.HasPrefix(args[i+1], prefix) {
			return strings.TrimPrefix(args[i+1], prefix)
		}
	}
	return ""
}

func (c *fakeCluster) RunPod(ctx context.Context, pod *corev1.Pod, stdin io.Reader, stdout io.Writer) error {
	c.mu.Lock()
	c.pods = append(c.pods, pod)
	args := pod.Spec.Containers[0].Args
	fail := c.failRestic[args[0]]
	c.mu.Unlock()
	var in []byte
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	if fail != nil {
		return fail
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch args[0] {
	case "backup":
		c.n++
		id := fmt.Sprintf("%064x", c.n)
		data := in
		if stdin == nil {
			data = []byte(strings.Join(args, " ")) // a files backup: the paths stand in for the data
		}
		c.snaps = append(c.snaps, fakeSnap{id: id, item: tagValue(args, "item="), reason: tagValue(args, "reason="), data: data, lie: c.sizeLie, at: time.Date(2026, 12, 5, 10, c.n, 0, 0, time.UTC)})
		fmt.Fprintf(stdout, "{\"message_type\":\"status\",\"percent_done\":1}\n{\"message_type\":\"summary\",\"snapshot_id\":%q,\"total_bytes_processed\":%d}\n", id, int64(len(data))+c.sizeLie)
	case "snapshots":
		item := tagValue(args, "item=")
		var list []map[string]any
		for _, s := range c.snaps {
			if s.item == item {
				list = append(list, map[string]any{"id": s.id, "time": s.at, "tags": []string{"item=" + s.item, "reason=" + s.reason},
					"summary": map[string]any{"total_bytes_processed": int64(len(s.data)) + s.lie}})
			}
		}
		b, _ := json.Marshal(list)
		stdout.Write(b)
	case "dump":
		for _, s := range c.snaps {
			if s.id == args[len(args)-2] || (args[1] == "--archive" && s.id == args[3]) {
				stdout.Write(s.data)
				return nil
			}
		}
		return errors.New("no such snapshot")
	case "forget":
		if len(args) == 3 && args[1] == "--prune" {
			c.forgotten = append(c.forgotten, args[2])
		}
	}
	return nil
}

func (c *fakeCluster) ScaleDown(ctx context.Context, ns, selector string) (map[string]int32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scaled = append(c.scaled, "down "+ns+" "+selector)
	return map[string]int32{"app": 1}, nil
}

func (c *fakeCluster) ScaleTo(ctx context.Context, ns string, replicas map[string]int32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scaled = append(c.scaled, fmt.Sprintf("up %s %v", ns, replicas))
	return nil
}

// lastPod is the newest pod run with restic verb.
func (c *fakeCluster) lastPod(t *testing.T, verb string) *corev1.Pod {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.pods) - 1; i >= 0; i-- {
		if c.pods[i].Spec.Containers[0].Args[0] == verb {
			return c.pods[i]
		}
	}
	t.Fatalf("no %s pod was run", verb)
	return nil
}

type fakeGatewayDB struct{ data []byte }

func (g fakeGatewayDB) BackupDB(ctx context.Context, w io.Writer) error {
	_, err := io.Copy(w, bytes.NewReader(g.data))
	return err
}
