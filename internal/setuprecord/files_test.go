package setuprecord

import (
	"os"
	"path/filepath"
	"testing"
)

func put(t *testing.T, root, name, data string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGatherAndPutBack(t *testing.T) {
	old := DefaultPaths("")
	old.Root = t.TempDir()
	old.ConfigDir = filepath.Join(old.Root, "etc", "hatchyard")
	put(t, old.Root, "/etc/hatchyard/hatchyard.yaml", "domain: example.com\n")
	put(t, old.Root, "/etc/hatchyard/operator.key", "hy_op\n")
	put(t, old.Root, "/etc/hatchyard/recovery.key", "hyrk_never\n")
	put(t, old.Root, "/etc/hatchyard/hatchyard.lock", "pid 1\n")
	put(t, old.Root, "/var/lib/rancher/k3s/server/token", "K10tok\n")
	put(t, old.Root, "/var/lib/rancher/k3s/server/tls/server-ca.key", "ca key\n")
	put(t, old.Root, "/var/lib/rancher/k3s/server/tls/etcd/peer.crt", "peer\n")
	put(t, old.Root, "/var/lib/rancher/k3s/server/cred/passwd", "pw\n")
	put(t, old.Root, "/var/lib/rancher/k3s/server/db/state.db", "not gathered\n")
	put(t, old.Root, "/var/lib/rancher/k3s/server/node-token", "not gathered\n")
	put(t, old.Root, "/etc/rancher/node/password", "nodepw\n")
	put(t, old.Root, "/etc/rancher/k3s/registries.yaml", "mirrors: {}\n")
	put(t, old.Root, "/etc/rancher/k3s/k3s.yaml", "kubeconfig, made again by k3s\n")
	put(t, old.Root, "/etc/rancher/k3s/config.yaml.d/50-x.yaml", "node-name: a\n")
	put(t, old.Root, "/etc/rancher/k3s/config.yaml.d/notes.txt", "no\n")
	put(t, old.Root, "/etc/hatchyard-dns/token", "dns\n")

	skip := func(n string) bool { return n == "recovery.key" || filepath.Ext(n) == ".lock" }
	config, host, err := old.Gather(skip, []string{"/etc/hatchyard-dns/token"})
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, e := range config {
		names["config:"+e.Name] = true
	}
	for _, e := range host {
		names[e.Name] = true
	}
	want := []string{"config:hatchyard.yaml", "config:operator.key",
		"/var/lib/rancher/k3s/server/token", "/var/lib/rancher/k3s/server/tls/server-ca.key",
		"/var/lib/rancher/k3s/server/tls/etcd/peer.crt", "/var/lib/rancher/k3s/server/cred/passwd",
		"/etc/rancher/node/password", "/etc/rancher/k3s/registries.yaml",
		"/etc/rancher/k3s/config.yaml.d/50-x.yaml", "/etc/hatchyard-dns/token"}
	for _, w := range want {
		if !names[w] {
			t.Errorf("did not gather %s", w)
		}
	}
	if len(names) != len(want) {
		t.Errorf("gathered %v", names)
	}

	// Into a record and back, on a new machine.
	dir := t.TempDir()
	key := testKey(t)
	rec := filepath.Join(dir, "record")
	if err := Write(rec, key, Header{}, Contents{Config: config, Host: host}); err != nil {
		t.Fatal(err)
	}
	o, err := Open(rec, key, "")
	if err != nil {
		t.Fatal(err)
	}
	nu := DefaultPaths("")
	nu.Root = t.TempDir()
	nu.ConfigDir = filepath.Join(nu.Root, "etc", "hatchyard")
	if err := nu.PutHost(o, []string{"/etc/hatchyard-dns/token"}); err != nil {
		t.Fatal(err)
	}
	if err := nu.PutConfig(o.Config); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"/var/lib/rancher/k3s/server/tls/etcd/peer.crt": "peer\n",
		"/etc/rancher/node/password":                    "nodepw\n",
		"/etc/hatchyard/operator.key":                   "hy_op\n",
		"/etc/hatchyard-dns/token":                      "dns\n",
	} {
		got, err := os.ReadFile(filepath.Join(nu.Root, filepath.FromSlash(name)))
		if err != nil || string(got) != data {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	// Without the DNS token allowed, the record is refused at that file.
	if err := nu.PutHost(o, nil); err == nil {
		t.Fatal("a host file outside the list was put back")
	}
}

func TestAllowed(t *testing.T) {
	p := DefaultPaths("/etc/hatchyard")
	for name, want := range map[string]bool{
		"/var/lib/rancher/k3s/server/token":           true,
		"/var/lib/rancher/k3s/server/tls/a/b.crt":     true,
		"/var/lib/rancher/k3s/server/db/state.db":     false,
		"/var/lib/rancher/k3s/server/tls/../../x":     false,
		"/etc/rancher/k3s/config.yaml.d/x.yaml":       true,
		"/etc/rancher/k3s/config.yaml.d/sub/x.yaml":   false,
		"/etc/rancher/k3s/k3s.yaml":                   false,
		"/etc/shadow":                                 false,
		"/usr/local/bin/k3s":                          false,
		"/etc/systemd/system/k3s.service":             false,
		"/var/lib/rancher/k3s/server/manifests/x.yml": true,
	} {
		if got := p.Allowed(name, nil); got != want {
			t.Errorf("Allowed(%s) = %v", name, got)
		}
	}
}

func TestEtcdIsSeen(t *testing.T) {
	p := DefaultPaths("/etc/hatchyard")
	p.Root = t.TempDir()
	if p.Etcd() {
		t.Fatal("etcd seen on an empty machine")
	}
	put(t, p.Root, "/var/lib/rancher/k3s/server/db/etcd/member/x", "x")
	if !p.Etcd() {
		t.Fatal("etcd not seen")
	}
}
