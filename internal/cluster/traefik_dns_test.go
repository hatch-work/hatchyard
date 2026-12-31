package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"
)

// testToken looks like a DigitalOcean token and is not one.
const testToken = "dop_v1_0000000000000000000000000000000000000000000000000000000000000000"

func testDNS() *DNSChallenge {
	return &DNSChallenge{Provider: "digitalocean", Token: DNSToken(testToken)}
}

// traefikValuesOf decodes the chart values inside a HelmChartConfig.
func traefikValuesOf(t *testing.T, out []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := sigsyaml.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	vc, _ := dig(t, obj, "spec", "valuesContent").(string)
	var v map[string]any
	if err := sigsyaml.Unmarshal([]byte(vc), &v); err != nil {
		t.Fatalf("valuesContent is not YAML: %v\n%s", err, vc)
	}
	return v
}

func keysOf(m any) []string {
	var out []string
	for k := range m.(map[string]any) {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Off: exactly the settings Hatchyard wrote before DNS-01 existed, and the
// door strip (always on). One resolver, HTTP-01, no environment.
func TestTraefikACMEWithoutDNSIsUnchanged(t *testing.T) {
	out, err := TraefikACME("a@b.com", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := traefikValuesOf(t, out)
	if got := keysOf(v); !slices.Equal(got, []string{"additionalArguments", "certificatesResolvers", "deployment", "metrics", "persistence", "podSecurityContext", "ports", "service", "volumes"}) {
		t.Fatalf("top-level values = %v", got)
	}
	if got := keysOf(v["certificatesResolvers"]); !slices.Equal(got, []string{"letsencrypt"}) {
		t.Fatalf("resolvers = %v", got)
	}
	if got := keysOf(dig(t, v, "certificatesResolvers", "letsencrypt", "acme")); !slices.Equal(got, []string{"email", "httpChallenge", "storage"}) {
		t.Fatalf("letsencrypt acme = %v", got)
	}
	for _, s := range []string{"dns", "env", "DO_AUTH_TOKEN", "letsencrypt-dns"} {
		if strings.Contains(string(out), s) {
			t.Errorf("settings without DNS-01 mention %q:\n%s", s, out)
		}
	}
}

func TestTraefikACMEWithDNS(t *testing.T) {
	out, err := TraefikACME("a@b.com", testDNS(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), testToken) {
		t.Fatalf("the token is in the HelmChartConfig:\n%s", out)
	}
	v := traefikValuesOf(t, out)
	checks := []struct {
		path []string
		want any
	}{
		// The HTTP-01 resolver stays, for names outside the domain.
		{[]string{"certificatesResolvers", "letsencrypt", "acme", "httpChallenge", "entryPoint"}, "web"},
		{[]string{"certificatesResolvers", "letsencrypt", "acme", "storage"}, "/data/acme.json"},
		{[]string{"certificatesResolvers", "letsencrypt-dns", "acme", "email"}, "a@b.com"},
		{[]string{"certificatesResolvers", "letsencrypt-dns", "acme", "storage"}, "/data/acme-dns.json"},
		{[]string{"certificatesResolvers", "letsencrypt-dns", "acme", "dnsChallenge", "provider"}, "digitalocean"},
	}
	for _, c := range checks {
		if got := dig(t, v, c.path...); got != c.want {
			t.Errorf("%s = %v, want %v", strings.Join(c.path, "."), got, c.want)
		}
	}
	if dig(t, v, "certificatesResolvers", "letsencrypt-dns", "acme").(map[string]any)["httpChallenge"] != nil {
		t.Error("the DNS-01 resolver also has an HTTP challenge")
	}
	env, _ := v["env"].([]any)
	if len(env) != 1 {
		t.Fatalf("env = %v", v["env"])
	}
	e := env[0].(map[string]any)
	if e["name"] != "DO_AUTH_TOKEN" || e["value"] != nil {
		t.Fatalf("env = %v", e)
	}
	if dig(t, e, "valueFrom", "secretKeyRef", "name") != "traefik-dns-token" || dig(t, e, "valueFrom", "secretKeyRef", "key") != "token" {
		t.Fatalf("env reference = %v", e)
	}
}

func TestTraefikACMERejectsUnknownProvider(t *testing.T) {
	if _, err := TraefikACME("a@b.com", &DNSChallenge{Provider: "elsewhere", Token: "x"}, nil); err == nil {
		t.Fatal("no error")
	}
}

func TestDNSTokenNeverPrints(t *testing.T) {
	d := testDNS()
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		fmt.Sprintf("%v %+v %#v %s %q", d, d, d, d.Token, d.Token),
		fmt.Sprint(*d), fmt.Errorf("wrapped: %v", d).Error(), string(b),
	} {
		if strings.Contains(s, testToken) || strings.Contains(s, "dop_v1") {
			t.Fatalf("the token was printed: %s", s)
		}
	}
	if string(d.Token) != testToken {
		t.Fatal("string(Token) must give the value")
	}
}

func TestCheckTokenFile(t *testing.T) {
	const p = "/etc/hatchyard/dns-token"
	cases := []struct {
		name      string
		mode      fs.FileMode
		uid, euid int
		haveUID   bool
		windows   bool
		want      string // "" means accepted
	}{
		{"root 600, run as root", 0o600, 0, 0, true, false, ""},
		{"root 400, run as root", 0o400, 0, 0, true, false, ""},
		{"root 600, run as a user", 0o600, 0, 1000, true, false, ""},
		{"own 600, run as that user", 0o600, 1000, 1000, true, false, ""},
		{"group can read", 0o640, 0, 0, true, false, "chmod 600"},
		{"everyone can read", 0o644, 0, 0, true, false, "chmod 600"},
		{"others can write", 0o602, 0, 0, true, false, "chmod 600"},
		{"user's file, run as root", 0o600, 1000, 0, true, false, "chown root:root"},
		{"another user's file", 0o600, 1001, 1000, true, false, "another user"},
		{"a link", fs.ModeSymlink | 0o777, 0, 0, true, false, "is a link"},
		{"a folder", fs.ModeDir | 0o700, 0, 0, true, false, "not a plain file"},
		{"no owner ids", 0o600, 0, 0, false, false, ""},
		{"windows skips the mode", 0o666, 0, 0, false, true, ""},
		{"windows still refuses a link", fs.ModeSymlink, 0, 0, false, true, "is a link"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := checkTokenFile(p, c.mode, c.uid, c.haveUID, c.euid, c.windows)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("err = %v, want it to say %q", err, c.want)
			case err != nil && !strings.Contains(err.Error(), p):
				t.Fatalf("the error does not name the file: %v", err)
			}
		})
	}
}

func TestParseToken(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{testToken + "\n", testToken, true},
		{"  " + testToken + "\r\n", testToken, true},
		{"", "", false},
		{"\n\n", "", false},
		{"one two", "", false},
		{testToken + "\n" + testToken, "", false},
		{"tok\x00en", "", false},
		{"tökén", "", false},
		{strings.Repeat("a", 513), "", false},
		{strings.Repeat("a", maxTokenFile+1), "", false},
	} {
		got, err := parseToken("/x", []byte(c.in))
		if c.ok != (err == nil) || string(got) != c.want {
			t.Errorf("parseToken(%q) = %q, %v", c.in, string(got), err)
		}
		if err != nil && strings.Contains(err.Error(), c.in) && c.in != "" && strings.TrimSpace(c.in) != "" {
			t.Errorf("the error shows what is in the file: %v", err)
		}
	}
}

func TestLoadDNSChallenge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dns-token")
	if err := os.WriteFile(path, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := LoadDNSChallenge("digitalocean", path)
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider != "digitalocean" || string(d.Token) != testToken {
		t.Fatalf("got %s %d bytes", d.Provider, len(d.Token))
	}
	if _, err := LoadDNSChallenge("elsewhere", path); err == nil {
		t.Fatal("an unknown provider was taken")
	}
	if _, err := LoadDNSChallenge("digitalocean", filepath.Join(dir, "missing")); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing file: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadDNSChallenge("digitalocean", path)
		if err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Fatalf("a file others can read: %v", err)
		}
		if strings.Contains(err.Error(), testToken) {
			t.Fatal("the error shows the token")
		}
	}
}

// dnsHarness is a k3s cluster with the HelmChartConfig kind and a settled
// Traefik Deployment.
func dnsHarness(t *testing.T, objs ...k8sruntime.Object) *harness {
	t.Helper()
	one := int32(1)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik", Namespace: "kube-system", Generation: 1},
		Spec:       appsv1.DeploymentSpec{Replicas: &one},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
	}
	h := newHarness(t, append([]k8sruntime.Object{dep}, objs...)...)
	m := testMapper().(*meta.DefaultRESTMapper)
	m.Add(schema.GroupVersionKind{Group: "helm.cattle.io", Version: "v1", Kind: "HelmChartConfig"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}, meta.RESTScopeNamespace)
	h.kube.mapper = m
	return h
}

func TestApplyTraefikACMEWithDNS(t *testing.T) {
	h := dnsHarness(t)
	ctx := context.Background()
	var logs []string
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", testDNS(), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	s, err := h.typed.CoreV1().Secrets("kube-system").Get(ctx, "traefik-dns-token", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("no token Secret: %v", err)
	}
	if string(s.Data["token"]) != testToken || s.Labels[ManagedByLabel] != "hatchyard" || s.Type != corev1.SecretTypeOpaque {
		t.Fatalf("Secret = %+v", s.ObjectMeta)
	}
	got := h.applies()
	if len(got) != 1 || got[0].Resource != "helmchartconfigs" {
		t.Fatalf("applied %+v", got)
	}
	body, _ := json.Marshal(got[0].Body)
	if strings.Contains(string(body), testToken) {
		t.Fatal("the token is in the HelmChartConfig")
	}
	if !strings.Contains(string(body), "letsencrypt-dns") {
		t.Fatal("no DNS-01 resolver")
	}
	for _, l := range logs {
		if strings.Contains(l, testToken) {
			t.Fatalf("the token was logged: %q", l)
		}
	}
	// No ConfigMap anywhere holds it.
	cms, _ := h.typed.CoreV1().ConfigMaps("").List(ctx, metav1.ListOptions{})
	for _, cm := range cms.Items {
		for _, v := range cm.Data {
			if strings.Contains(v, testToken) {
				t.Fatalf("ConfigMap %s holds the token", cm.Name)
			}
		}
	}
}

// Only the token changed: the settings are the same, so Traefik restarts
// to read it.
func TestApplyTraefikACMENewTokenRestartsTraefik(t *testing.T) {
	old := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-dns-token", Namespace: "kube-system", Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Data:       map[string][]byte{"token": []byte("old")},
	}
	h := dnsHarness(t, old)
	ctx := context.Background()
	want, err := TraefikACME("a@b.com", testDNS(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := sigsyaml.Unmarshal(want, &obj); err != nil {
		t.Fatal(err)
	}
	existingTraefikValues(h, dig(t, obj, "spec", "valuesContent").(string))
	var logs []string
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", testDNS(), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	s, _ := h.typed.CoreV1().Secrets("kube-system").Get(ctx, "traefik-dns-token", metav1.GetOptions{})
	if string(s.Data["token"]) != testToken {
		t.Fatal("the Secret was not updated")
	}
	if got := lastStamp(t, h); got != secretDataHash(s.Data) || strings.Contains(strings.Join(logs, "\n"), "unchanged") {
		t.Fatalf("Traefik was not restarted to read the new token: stamp %q, logs %q", got, logs)
	}

	// The same token again restarts nothing.
	liveStamped(t, h, testDNS(), secretDataHash(s.Data))
	logs = nil
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", testDNS(), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "unchanged") {
		t.Fatalf("restarted Traefik for an unchanged token: %q", logs)
	}
}

// lastStamp is the DNS credential stamp of the last Traefik settings
// applied.
func lastStamp(t *testing.T, h *harness) string {
	t.Helper()
	var last any
	for _, a := range h.applies() {
		if a.Resource == "helmchartconfigs" {
			last = a.Body
		}
	}
	if last == nil {
		t.Fatal("no Traefik settings were applied")
	}
	b, _ := json.Marshal(last)
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: obj}
	return dnsStampOf(u)
}

// liveStamped makes Traefik's live settings those of dns stamped with
// stamp ("" for none).
func liveStamped(t *testing.T, h *harness, dns *DNSChallenge, stamp string) {
	t.Helper()
	c := *dns
	c.stamp = stamp
	out, err := TraefikACME("a@b.com", &c, nil)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := sigsyaml.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	existingTraefikValues(h, dig(t, obj, "spec", "valuesContent").(string))
}

// I1: a run saved a new credential and stopped before Traefik restarted.
// The next run, which brings no credential of its own, sees that the
// Secret no longer matches Traefik's stamp and restarts it.
func TestApplyTraefikACMERestartsAfterAnInterruptedRotation(t *testing.T) {
	ctx := context.Background()
	c := testConsoleCred()
	oldData := map[string][]byte{"endpoint": []byte(c.Endpoint), "username": []byte(c.Username), "password": []byte("the-revoked-password")}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-acme-console", Namespace: "kube-system", Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Data:       map[string][]byte{"endpoint": []byte(c.Endpoint), "username": []byte(c.Username), "password": []byte(testConsolePass)},
	}
	h := dnsHarness(t, secret)
	liveStamped(t, h, ConsoleDNSChallenge(nil), secretDataHash(oldData))
	var logs []string
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", ConsoleDNSChallenge(nil), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if got := lastStamp(t, h); got != secretDataHash(secret.Data) || strings.Contains(strings.Join(logs, "\n"), "unchanged") {
		t.Fatalf("Traefik kept the revoked password: stamp %q, logs %q", got, logs)
	}
	if strings.Contains(strings.Join(logs, "\n"), testConsolePass) {
		t.Fatal("the password was logged")
	}
}

// A Traefik set up before the stamp, running its settings, is not
// restarted only to stamp it; a changed Secret stamps it.
func TestApplyTraefikACMEStampsAnOldTraefikOnlyOnChange(t *testing.T) {
	ctx := context.Background()
	ours := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-dns-token", Namespace: "kube-system", Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Data:       map[string][]byte{"token": []byte(testToken)},
	}
	h := dnsHarness(t, ours)
	liveStamped(t, h, testDNS(), "")
	var logs []string
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", testDNS(), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "unchanged") || lastStamp(t, h) != "" {
		t.Fatalf("restarted an old Traefik only to stamp it: %q", logs)
	}
	fresh := &DNSChallenge{Provider: "digitalocean", Token: DNSToken("dop_v1_" + strings.Repeat("2", 64))}
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", fresh, func(string) {}); err != nil {
		t.Fatal(err)
	}
	s, _ := h.typed.CoreV1().Secrets("kube-system").Get(ctx, "traefik-dns-token", metav1.GetOptions{})
	if lastStamp(t, h) != secretDataHash(s.Data) {
		t.Fatal("a new token did not stamp and restart Traefik")
	}
}

// A Secret of that name Hatchyard did not make is never overwritten.
func TestApplyTraefikACMEKeepsForeignSecret(t *testing.T) {
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-dns-token", Namespace: "kube-system"},
		Data:       map[string][]byte{"token": []byte("theirs")},
	}
	h := dnsHarness(t, foreign)
	err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", testDNS(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "did not make it") {
		t.Fatalf("err = %v", err)
	}
	if len(h.applies()) != 0 {
		t.Fatal("changed Traefik's settings anyway")
	}
}

// testConsolePass looks like a console ACME password and is not one.
const testConsolePass = "cOnSoLePaSsWoRd0000000000000000000000000000"

func testConsoleCred() *ConsoleACME {
	return &ConsoleACME{Endpoint: "https://console.example.test/api/acme", Username: "acme-" + strings.Repeat("ab", 16), Password: DNSToken(testConsolePass), Zone: "ws.example.com"}
}

// The console: the same DNS-01 resolver and storage, with lego's httpreq
// provider, and its three settings from the console's Secret by reference.
func TestTraefikACMEWithConsole(t *testing.T) {
	out, err := TraefikACME("a@b.com", ConsoleDNSChallenge(testConsoleCred()), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{testConsolePass, testConsoleCred().Username, "console.example.test", "DO_AUTH_TOKEN", "traefik-dns-token"} {
		if strings.Contains(string(out), s) {
			t.Fatalf("the HelmChartConfig has %q:\n%s", s, out)
		}
	}
	v := traefikValuesOf(t, out)
	if got := dig(t, v, "certificatesResolvers", "letsencrypt-dns", "acme", "dnsChallenge", "provider"); got != "httpreq" {
		t.Fatalf("provider = %v", got)
	}
	if got := dig(t, v, "certificatesResolvers", "letsencrypt-dns", "acme", "storage"); got != "/data/acme-dns.json" {
		t.Fatalf("storage = %v", got)
	}
	if got := dig(t, v, "certificatesResolvers", "letsencrypt", "acme", "storage"); got != "/data/acme.json" {
		t.Fatalf("the HTTP-01 resolver's storage = %v", got)
	}
	env, _ := v["env"].([]any)
	want := map[string]string{"HTTPREQ_ENDPOINT": "endpoint", "HTTPREQ_USERNAME": "username", "HTTPREQ_PASSWORD": "password"}
	if len(env) != len(want) {
		t.Fatalf("env = %v", v["env"])
	}
	for _, x := range env {
		e := x.(map[string]any)
		name, _ := e["name"].(string)
		if e["value"] != nil || dig(t, e, "valueFrom", "secretKeyRef", "name") != "traefik-acme-console" || dig(t, e, "valueFrom", "secretKeyRef", "key") != want[name] {
			t.Fatalf("env %v", e)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Fatalf("missing env %v", want)
	}
}

// A new credential goes into Hatchyard's Secret before Traefik's settings
// change; switching from DigitalOcean drops the token Secret. The password
// is in no log line and no setting.
func TestApplyTraefikACMEWithConsole(t *testing.T) {
	do := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-dns-token", Namespace: "kube-system", Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Data:       map[string][]byte{"token": []byte(testToken)},
	}
	h := dnsHarness(t, do)
	ctx := context.Background()
	var logs []string
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", ConsoleDNSChallenge(testConsoleCred()), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	s, err := h.typed.CoreV1().Secrets("kube-system").Get(ctx, "traefik-acme-console", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("no console Secret: %v", err)
	}
	c := testConsoleCred()
	if string(s.Data["endpoint"]) != c.Endpoint || string(s.Data["username"]) != c.Username || string(s.Data["password"]) != testConsolePass ||
		s.Labels[ManagedByLabel] != "hatchyard" || string(s.Data["zone"]) != c.Zone || len(s.Data) != 4 {
		t.Fatalf("Secret = %+v", s.ObjectMeta)
	}
	if _, err := h.typed.CoreV1().Secrets("kube-system").Get(ctx, "traefik-dns-token", metav1.GetOptions{}); err == nil {
		t.Fatal("the DigitalOcean token Secret is still there")
	}
	body, _ := json.Marshal(h.applies())
	if strings.Contains(string(body), testConsolePass) || !strings.Contains(string(body), "httpreq") {
		t.Fatalf("applied %s", body)
	}
	for _, l := range logs {
		if strings.Contains(l, testConsolePass) {
			t.Fatalf("the password was logged: %q", l)
		}
	}
	st, err := h.kube.ConsoleACMESecret(ctx)
	if err != nil || !st.Present || st.Endpoint != c.Endpoint {
		t.Fatalf("state %+v, %v", st, err)
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", c, c, st), testConsolePass) {
		t.Fatal("the credential prints its password")
	}
}

// Without a new credential the cluster's own is used, and there must be
// one: none refuses before Traefik changes. Keeping it restarts nothing; a
// new one with the same settings restarts Traefik, even when it was saved
// already (PutConsoleACME): the Secret no longer matches Traefik's stamp.
func TestApplyTraefikACMEConsoleKeepsOrNeedsTheSecret(t *testing.T) {
	ctx := context.Background()
	h := dnsHarness(t)
	err := ApplyTraefikACME(ctx, h.kube, "a@b.com", ConsoleDNSChallenge(nil), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "hatchyard upgrade --dns-provider console") {
		t.Fatalf("no Secret: %v", err)
	}
	if len(h.applies()) != 0 {
		t.Fatal("changed Traefik without a credential")
	}

	c := testConsoleCred()
	ours := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-acme-console", Namespace: "kube-system", Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Data:       map[string][]byte{"endpoint": []byte(c.Endpoint), "username": []byte(c.Username), "password": []byte(testConsolePass)},
	}
	h = dnsHarness(t, ours)
	liveStamped(t, h, ConsoleDNSChallenge(nil), secretDataHash(ours.Data))
	var logs []string
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", ConsoleDNSChallenge(nil), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "unchanged") {
		t.Fatalf("restarted Traefik for the credential it has: %q", logs)
	}
	fresh := testConsoleCred()
	fresh.Password = DNSToken(strings.Repeat("n", 43))
	if err := h.kube.PutConsoleACME(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	logs = nil
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", ConsoleDNSChallenge(fresh), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	s, _ := h.typed.CoreV1().Secrets("kube-system").Get(ctx, "traefik-acme-console", metav1.GetOptions{})
	if lastStamp(t, h) != secretDataHash(s.Data) || strings.Contains(strings.Join(logs, "\n"), "unchanged") {
		t.Fatal("Traefik was not restarted to read the new credential")
	}
	if string(s.Data["password"]) != string(fresh.Password) {
		t.Fatal("the Secret does not hold the new credential")
	}

	// Turning wildcard certificates off drops the console's Secret too.
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if st, err := h.kube.ConsoleACMESecret(ctx); err != nil || st.Present {
		t.Fatalf("after off: %+v %v", st, err)
	}
}

// A console Secret Hatchyard did not make is never read as its own.
func TestConsoleACMESecretForeign(t *testing.T) {
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "traefik-acme-console", Namespace: "kube-system"},
		Data: map[string][]byte{"endpoint": []byte("x"), "username": []byte("y"), "password": []byte("z")}}
	h := dnsHarness(t, foreign)
	if _, err := h.kube.ConsoleACMESecret(context.Background()); err == nil || !strings.Contains(err.Error(), "did not make it") {
		t.Fatalf("err = %v", err)
	}
	if _, err := LoadDNSChallenge("console", "/etc/hatchyard/dns-token"); err == nil {
		t.Fatal("the console took a token file")
	}
}

// Turning DNS-01 off removes Hatchyard's token Secret, and only that.
func TestApplyTraefikACMEOffRemovesToken(t *testing.T) {
	ours := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-dns-token", Namespace: "kube-system", Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Data:       map[string][]byte{"token": []byte(testToken)},
	}
	h := dnsHarness(t, ours)
	ctx := context.Background()
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.typed.CoreV1().Secrets("kube-system").Get(ctx, "traefik-dns-token", metav1.GetOptions{}); err == nil {
		t.Fatal("the token Secret is still there")
	}

	foreign := ours.DeepCopy()
	foreign.Labels = nil
	h = dnsHarness(t, foreign)
	if err := ApplyTraefikACME(ctx, h.kube, "a@b.com", nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.typed.CoreV1().Secrets("kube-system").Get(ctx, "traefik-dns-token", metav1.GetOptions{}); err != nil {
		t.Fatal("removed a Secret Hatchyard did not make")
	}
}
