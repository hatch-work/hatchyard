package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
)

// exitErr is a command that exited non-zero, as client-go reports it.
type exitErr struct {
	code int
	msg  string
}

func (e *exitErr) Error() string {
	return fmt.Sprintf("command terminated with exit code %d: %s", e.code, e.msg)
}
func (e *exitErr) ExitStatus() int { return e.code }

// fakeSnap is a snapshot the fake restic keeps.
type fakeSnap struct {
	id, host, item, reason, file string
	data                         []byte
	lie                          int64
	at                           time.Time
}

// fakeCluster runs "restic" in memory in the backup namespace's session
// pods, tar in the I/O pods over a fake file system, and the apps' dump
// and restore commands.
type fakeCluster struct {
	mu        sync.Mutex
	secrets   map[string]map[string][]byte // ns/name
	policies  []*networkingv1.NetworkPolicy
	livePols  map[string]bool // ns/name
	fences    []string
	reach     []string // what WhoCanReach answers
	pods      []*corev1.Pod
	live      map[string]*corev1.Pod // ns/name
	execs     [][]string
	execStdin []byte
	dump      []byte // what the app's dump command writes
	execErr   error
	// repoKey is the key the repository was made with ("" none yet).
	repoKey    string
	snaps      []fakeSnap
	forgotten  []string
	forgetErr  error
	scaled     []string
	scaleErr   error
	n          int
	failRestic map[string]error // by restic verb
	sizeLie    int64            // added to a backup's reported size
	// settings is the box's settings file.
	settings memSettings
	pauseErr error
	// files is the volumes' contents: "<claim>/<path>" -> data.
	files map[string]string
}

func newFakeCluster() *fakeCluster {
	return &fakeCluster{secrets: map[string]map[string][]byte{}, dump: []byte("PGDMP fake dump"), failRestic: map[string]error{},
		live: map[string]*corev1.Pod{}, livePols: map[string]bool{}, files: map[string]string{}}
}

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
	c.livePols[np.Namespace+"/"+np.Name] = true
	return nil
}

func (c *fakeCluster) DeleteNetworkPolicy(ctx context.Context, ns, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.livePols, ns+"/"+name)
	return nil
}

func (c *fakeCluster) FenceNamespace(ctx context.Context, ns string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fences = append(c.fences, ns)
	return nil
}

func (c *fakeCluster) WhoCanReach(ctx context.Context, ns string, trusted []string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reach, nil
}

func (c *fakeCluster) PodFor(ctx context.Context, ns, selector string) (string, error) {
	return "pod-of-" + strings.ReplaceAll(selector, "=", "-"), nil
}

func (c *fakeCluster) StartPod(ctx context.Context, pod *corev1.Pod) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pods = append(c.pods, pod)
	c.live[pod.Namespace+"/"+pod.Name] = pod
	return pod.Name, nil
}

func (c *fakeCluster) DeletePod(ctx context.Context, ns, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.live, ns+"/"+name)
	return nil
}

func (c *fakeCluster) Exec(ctx context.Context, ns, pod, container string, cmd []string, stdin io.Reader, stdout io.Writer) error {
	c.mu.Lock()
	c.execs = append(c.execs, cmd)
	p := c.live[ns+"/"+pod]
	c.mu.Unlock()
	switch container {
	case "restic":
		if p == nil {
			return errors.New("no such pod")
		}
		return c.restic(p, resticArgs(cmd), stdin, stdout)
	case "io":
		if p == nil {
			return errors.New("no such pod")
		}
		return c.tar(p, cmd, stdin, stdout)
	}
	c.mu.Lock()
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

func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func tagValue(args []string, prefix string) string {
	for i, a := range args {
		if a == "--tag" && i+1 < len(args) && strings.HasPrefix(args[i+1], prefix) {
			return strings.TrimPrefix(args[i+1], prefix)
		}
	}
	return ""
}

// podKey is the repository key the session pod's Secret holds.
func (c *fakeCluster) podKey(p *corev1.Pod) string {
	for _, e := range p.Spec.Containers[0].Env {
		if e.Name == envPassword && e.ValueFrom != nil {
			return string(c.secrets[p.Namespace+"/"+e.ValueFrom.SecretKeyRef.Name][envPassword])
		}
	}
	return ""
}

func (c *fakeCluster) restic(p *corev1.Pod, args []string, stdin io.Reader, stdout io.Writer) error {
	var in []byte
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	// The output is written after the lock is let go: its reader may
	// take the lock too.
	var out bytes.Buffer
	err := c.resticLocked(p, args, in, &out)
	if _, werr := stdout.Write(out.Bytes()); err == nil {
		err = werr
	}
	return err
}

func (c *fakeCluster) resticLocked(p *corev1.Pod, args []string, in []byte, stdout io.Writer) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fail := c.failRestic[args[0]]; fail != nil {
		return fail
	}
	key := c.podKey(p)
	if args[0] == "init" {
		if c.repoKey != "" {
			return &exitErr{1, "repository master key and config already initialized"}
		}
		c.repoKey = key
		return nil
	}
	if c.repoKey == "" {
		return &exitErr{resticNoRepo, "repository does not exist"}
	}
	if key != c.repoKey {
		return &exitErr{resticWrongKey, "wrong password or no key found"}
	}
	switch args[0] {
	case "cat":
	case "backup":
		c.n++
		id := fmt.Sprintf("%064x", c.n)
		c.snaps = append(c.snaps, fakeSnap{id: id, host: flagValue(args, "--host"), item: tagValue(args, "item="), reason: tagValue(args, "reason="),
			file: flagValue(args, "--stdin-filename"), data: in, lie: c.sizeLie, at: time.Date(2026, 12, 5, 10, c.n, 0, 0, time.UTC)})
		fmt.Fprintf(stdout, "{\"message_type\":\"status\",\"percent_done\":1}\n{\"message_type\":\"summary\",\"snapshot_id\":%q,\"total_bytes_processed\":%d}\n", id, int64(len(in))+c.sizeLie)
	case "snapshots":
		item, host := tagValue(args, "item="), flagValue(args, "--host")
		list := []map[string]any{}
		for _, s := range c.snaps {
			if s.host == host && (item == "" || s.item == item) {
				list = append(list, map[string]any{"id": s.id, "time": s.at, "paths": []string{"/" + s.file},
					"tags":    []string{"item=" + s.item, "reason=" + s.reason},
					"summary": map[string]any{"total_bytes_processed": int64(len(s.data)) + s.lie}})
			}
		}
		b, _ := json.Marshal(list)
		stdout.Write(b)
	case "dump":
		for _, s := range c.snaps {
			if s.id == args[1] && "/"+s.file == args[2] {
				stdout.Write(s.data)
				return nil
			}
		}
		return &exitErr{1, "no such snapshot or file"}
	case "forget":
		if len(args) >= 3 && args[1] == "--prune" {
			if c.forgetErr != nil {
				return c.forgetErr
			}
			for _, id := range args[2:] {
				c.forgotten = append(c.forgotten, id)
				for i, s := range c.snaps {
					if s.id == id {
						c.snaps = append(c.snaps[:i], c.snaps[i+1:]...)
						break
					}
				}
			}
		}
	}
	return nil
}

// dirClaims maps an I/O pod's /data/<dir> mounts to their claims.
func dirClaims(p *corev1.Pod) (map[string]string, map[string]bool) {
	claims := map[string]string{}
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			claims[v.Name] = v.PersistentVolumeClaim.ClaimName
		}
	}
	out, ro := map[string]string{}, map[string]bool{}
	for _, m := range p.Spec.Containers[0].VolumeMounts {
		if cl, ok := claims[m.Name]; ok {
			dir := strings.TrimPrefix(m.MountPath, dataDir+"/")
			out[dir] = cl
			ro[dir] = m.ReadOnly
		}
	}
	return out, ro
}

// excluded is busybox tar's --exclude: a relative pattern matches at any
// component boundary, and a match covers what is under it.
func excluded(name string, patterns []string) bool {
	parts := strings.Split(name, "/")
	for _, pat := range patterns {
		np := len(strings.Split(pat, "/"))
		for start := range parts {
			for end := start + 1; end <= len(parts); end++ {
				if end-start != np {
					continue
				}
				if ok, _ := path.Match(pat, strings.Join(parts[start:end], "/")); ok {
					return true
				}
			}
		}
	}
	return false
}

func (c *fakeCluster) tar(p *corev1.Pod, cmd []string, stdin io.Reader, stdout io.Writer) error {
	if cmd[0] != "tar" || cmd[4] != "-C" || cmd[5] != dataDir {
		return &exitErr{1, "not a tar command the fake knows"}
	}
	dirs, ro := dirClaims(p)
	var excludes, members []string
	for i := 6; i < len(cmd); i++ {
		switch cmd[i] {
		case "--exclude":
			excludes = append(excludes, cmd[i+1])
			i++
		case "-o":
		default:
			members = append(members, cmd[i])
		}
	}
	under := func(name string) bool {
		for _, m := range members {
			if name == m || strings.HasPrefix(name, m+"/") {
				return true
			}
		}
		return false
	}
	toFile := func(name string) (string, bool) {
		dir, rest, _ := strings.Cut(name, "/")
		cl, ok := dirs[dir]
		return cl + "/" + rest, ok
	}
	switch cmd[1] {
	case "-c":
		c.mu.Lock()
		var names []string
		for dir, cl := range dirs {
			for f := range c.files {
				if rest, ok := strings.CutPrefix(f, cl+"/"); ok {
					names = append(names, dir+"/"+rest)
				}
			}
		}
		sort.Strings(names)
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, n := range names {
			if !under(n) || excluded(n, excludes) {
				continue
			}
			f, _ := toFile(n)
			data := c.files[f]
			tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(data))})
			tw.Write([]byte(data))
		}
		tw.Close()
		c.mu.Unlock()
		_, err := stdout.Write(buf.Bytes())
		return err
	case "-x":
		tr := tar.NewReader(stdin)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return &exitErr{1, "short read"}
			}
			b, _ := io.ReadAll(tr)
			if !under(h.Name) {
				continue
			}
			dir, _, _ := strings.Cut(h.Name, "/")
			f, ok := toFile(h.Name)
			if !ok || ro[dir] {
				return &exitErr{1, "cannot create " + h.Name + ": read-only file system"}
			}
			c.mu.Lock()
			c.files[f] = string(b)
			c.mu.Unlock()
		}
	}
	return &exitErr{1, "unknown tar mode"}
}

func (c *fakeCluster) ScaleDown(ctx context.Context, ns, selector string) (map[string]int32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scaled = append(c.scaled, "down "+ns+" "+selector)
	return map[string]int32{"Deployment/app": 1}, c.scaleErr
}

func (c *fakeCluster) ScaleTo(ctx context.Context, ns string, replicas map[string]int32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scaled = append(c.scaled, fmt.Sprintf("up %s %v", ns, replicas))
	return nil
}

// lastExec is the newest command run whose first argument is first (the
// restic binary's verb when first is a restic verb).
func (c *fakeCluster) lastExec(t *testing.T, first string) []string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.execs) - 1; i >= 0; i-- {
		e := c.execs[i]
		if e[0] == first || (e[0] == resticBin && len(e) > 3 && e[3] == first) {
			return e
		}
	}
	t.Fatalf("no %s command was run", first)
	return nil
}

// lastPod is the newest pod started in ns.
func (c *fakeCluster) lastPod(t *testing.T, ns string) *corev1.Pod {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.pods) - 1; i >= 0; i-- {
		if c.pods[i].Namespace == ns {
			return c.pods[i]
		}
	}
	t.Fatalf("no pod was started in %s", ns)
	return nil
}

type fakeGatewayDB struct{ data []byte }

func (g fakeGatewayDB) BackupDB(ctx context.Context, w io.Writer) error {
	_, err := io.Copy(w, bytes.NewReader(g.data))
	return err
}
