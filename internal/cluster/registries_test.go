package cluster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	sigsyaml "sigs.k8s.io/yaml"
)

const testPull = "PullPassword0123456789abcdef"

func parseRegistries(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := sigsyaml.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMergeRegistriesFresh(t *testing.T) {
	out, err := MergeRegistries(nil, "10.43.12.7", testPull)
	if err != nil {
		t.Fatal(err)
	}
	m := parseRegistries(t, out)
	mirror := m["mirrors"].(map[string]any)[RegistryHost].(map[string]any)
	eps := mirror["endpoint"].([]any)
	if len(eps) != 1 || eps[0] != "http://10.43.12.7:5000" {
		t.Errorf("endpoint = %v", eps)
	}
	auth := m["configs"].(map[string]any)["10.43.12.7:5000"].(map[string]any)["auth"].(map[string]any)
	if auth["username"] != "pull" || auth["password"] != testPull {
		t.Errorf("auth = %v", auth)
	}
}

func TestMergeRegistriesKeepsOthersAndDropsOldEndpoint(t *testing.T) {
	existing := []byte(`mirrors:
  docker.io:
    endpoint: ["https://mirror.example.com"]
  ` + RegistryHost + `:
    endpoint: ["http://10.43.0.99:5000"]
configs:
  mirror.example.com:
    auth: {username: a, password: b}
  10.43.0.99:5000:
    auth: {username: pull, password: old}
`)
	out, err := MergeRegistries(existing, "10.43.12.7", testPull)
	if err != nil {
		t.Fatal(err)
	}
	m := parseRegistries(t, out)
	mirrors := m["mirrors"].(map[string]any)
	configs := m["configs"].(map[string]any)
	if _, ok := mirrors["docker.io"]; !ok {
		t.Error("another mirror was dropped")
	}
	if _, ok := configs["mirror.example.com"]; !ok {
		t.Error("another registry's credential was dropped")
	}
	if _, ok := configs["10.43.0.99:5000"]; ok {
		t.Error("the old endpoint's credential was kept")
	}
	if _, ok := configs["10.43.12.7:5000"]; !ok {
		t.Error("the new endpoint has no credential")
	}
	// Running again changes nothing.
	again, err := MergeRegistries(out, "10.43.12.7", testPull)
	if err != nil || string(again) != string(out) {
		t.Errorf("not stable: %v\n%s\n%s", err, out, again)
	}
}

func TestMergeRegistriesRefuses(t *testing.T) {
	for _, c := range []struct{ file, ip, pw string }{
		{"", "not-an-ip", testPull},
		{"", "0.0.0.0", testPull},
		{"", "10.43.0.1", "short"},
		{"", "10.43.0.1", "has space in it 1234567"},
		{"mirrors: [1, 2]", "10.43.0.1", testPull},
		{"{{{", "10.43.0.1", testPull},
	} {
		if _, err := MergeRegistries([]byte(c.file), c.ip, c.pw); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

func TestNodeRegistryConfigure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k3s", "registries.yaml")
	restarts, readies := 0, 0
	n := &NodeRegistry{
		Path:    path,
		Restart: func(context.Context) error { restarts++; return nil },
		Ready:   func(context.Context) error { readies++; return nil },
	}
	ctx := context.Background()
	if err := n.Configure(ctx, "10.43.12.7", testPull); err != nil {
		t.Fatal(err)
	}
	if restarts != 1 || readies != 1 {
		t.Errorf("restarts %d readies %d", restarts, readies)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("mode %v: the file holds a credential", mode)
	}
	// Unchanged: no write, no restart.
	if err := n.Configure(ctx, "10.43.12.7", testPull); err != nil {
		t.Fatal(err)
	}
	if restarts != 1 {
		t.Errorf("restarted for an unchanged file")
	}
	// A new cluster IP restarts again.
	if err := n.Configure(ctx, "10.43.12.8", testPull); err != nil {
		t.Fatal(err)
	}
	if restarts != 2 {
		t.Errorf("restarts = %d", restarts)
	}
	n.Restart = func(context.Context) error { return errors.New("no systemd") }
	err = n.Configure(ctx, "10.43.12.9", testPull)
	if err == nil || !strings.Contains(err.Error(), "systemctl restart k3s") {
		t.Errorf("err = %v", err)
	}
	if strings.Contains(err.Error(), testPull) {
		t.Error("the password is in the error")
	}
}

func TestRegistryClusterIP(t *testing.T) {
	ctx := context.Background()
	k := &Kube{typed: fake.NewClientset()}
	if _, err := k.RegistryClusterIP(ctx); err == nil {
		t.Error("no Service, no error")
	}
	k = &Kube{typed: fake.NewClientset(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: RegistryService, Namespace: RegistryNamespace},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.43.5.6"},
	})}
	ip, err := k.RegistryClusterIP(ctx)
	if err != nil || ip != "10.43.5.6" {
		t.Errorf("ip = %q, %v", ip, err)
	}
}
