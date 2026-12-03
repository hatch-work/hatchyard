package gitea

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/tools/openapi"
)

// fixture is the OpenAPI document Gitea 1.22.6 serves at /swagger.v1.json.
func fixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/swagger.v1.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func manifest(t *testing.T) *bundles.Manifest {
	t.Helper()
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := c.Get("gitea")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// fakeSecret is what every generated secret renders as in these tests, so a
// literal secret in the output can be spotted.
func fakeSecret(name string) string { return "FAKE-SECRET-" + name }

// render fills in a bundle file with test values and returns its documents
// decoded as JSON objects.
func render(t *testing.T, file string) []map[string]any {
	t.Helper()
	tmpl, err := fs.ReadFile(bundlesfs.FS, "gitea/"+file)
	if err != nil {
		t.Fatal(err)
	}
	out, err := bundles.Render(file, tmpl, bundles.Data{
		Domain: "example.com", Host: "gitea.example.com", Email: "me@example.com",
		Secrets: func(name string) (string, error) { return fakeSecret(name), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var d map[string]any
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
	return docs
}

// object finds the one document of kind in docs and decodes it into into.
func object(t *testing.T, docs []map[string]any, kind string, into any) {
	t.Helper()
	var found []map[string]any
	for _, d := range docs {
		if d["kind"] == kind {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one %s, found %d", kind, len(found))
	}
	b, err := json.Marshal(found[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, into); err != nil {
		t.Fatal(err)
	}
}

func TestGiteaIncludeResolves(t *testing.T) {
	m := manifest(t)
	if m.Tools.OpenAPI == nil {
		t.Fatal("the gitea manifest has no tools.openapi")
	}
	ops, err := openapi.Generate(fixture(t), m.Tools.OpenAPI.Include)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != len(m.Tools.OpenAPI.Include) {
		t.Fatalf("generated %d tools for %d operations", len(ops), len(m.Tools.OpenAPI.Include))
	}
}

func TestGiteaEveryIncludedToolScoped(t *testing.T) {
	m := manifest(t)
	if m.Tools.OpenAPI == nil {
		t.Fatal("the gitea manifest has no tools.openapi")
	}
	scoped := map[string]bool{}
	for _, tools := range m.Scopes {
		for _, tool := range tools {
			scoped[tool] = true
		}
	}
	for _, op := range m.Tools.OpenAPI.Include {
		if !scoped[openapi.SnakeCase(op)] {
			t.Errorf("%s (%s) is in no scope, so it would never be exposed", op, openapi.SnakeCase(op))
		}
	}
	for _, s := range []string{"read", "write", "admin"} {
		if len(m.Scopes[s]) == 0 {
			t.Errorf("scope %s is empty", s)
		}
	}
}

func TestGiteaSharesAndOutputs(t *testing.T) {
	m := manifest(t)
	if m.Setup == nil {
		t.Fatal("the gitea manifest has no setup job")
	}
	want := []string{"api-token", "ci-token", "argocd-token"}
	if got := slices.Sorted(slices.Values(m.Setup.Outputs)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("setup.outputs = %v, want %v", m.Setup.Outputs, want)
	}
	var secrets []string
	for _, s := range m.Secrets {
		secrets = append(secrets, s.Name)
	}
	if !slices.Contains(secrets, "webhook-token") {
		t.Errorf("webhook-token is not a declared secret: %v", secrets)
	}
	for _, s := range m.Shares {
		if !slices.Contains(m.Setup.Outputs, s) && !slices.Contains(secrets, s) {
			t.Errorf("shares lists %s, which is neither an output nor a secret", s)
		}
	}
	for _, s := range []string{"ci-token", "argocd-token", "webhook-token"} {
		if !slices.Contains(m.Shares, s) {
			t.Errorf("shares does not list %s: %v", s, m.Shares)
		}
	}
	for _, s := range []string{"api-token", "admin-password"} {
		if slices.Contains(m.Shares, s) {
			t.Errorf("shares lists the admin credential %s", s)
		}
	}
}

// onlyCreateSecrets fails unless rules are exactly create on secrets.
func onlyCreateSecrets(t *testing.T, rules []rbacv1.PolicyRule) {
	t.Helper()
	if len(rules) != 1 {
		t.Fatalf("the Role has %d rules, want 1: %+v", len(rules), rules)
	}
	r := rules[0]
	if !slices.Equal(r.Verbs, []string{"create"}) || !slices.Equal(r.Resources, []string{"secrets"}) ||
		!slices.Equal(r.APIGroups, []string{""}) || len(r.ResourceNames) != 0 || len(r.NonResourceURLs) != 0 {
		t.Errorf("the Role rule is %+v, want only create on secrets in the core group", r)
	}
}

func TestGiteaSetupJobLeastPrivilege(t *testing.T) {
	docs := render(t, "setup.yaml")
	var role rbacv1.Role
	object(t, docs, "Role", &role)
	onlyCreateSecrets(t, role.Rules)
	for _, d := range docs {
		if k := d["kind"]; k == "ClusterRole" || k == "ClusterRoleBinding" {
			t.Errorf("setup.yaml has a %s; the job needs only its namespace", k)
		}
	}
	var rb rbacv1.RoleBinding
	object(t, docs, "RoleBinding", &rb)
	if rb.RoleRef.Kind != "Role" || rb.RoleRef.Name != role.Name {
		t.Errorf("the RoleBinding points at %+v, want Role %s", rb.RoleRef, role.Name)
	}
	var sa corev1.ServiceAccount
	object(t, docs, "ServiceAccount", &sa)
	if len(rb.Subjects) != 1 || rb.Subjects[0].Kind != "ServiceAccount" || rb.Subjects[0].Name != sa.Name {
		t.Errorf("the RoleBinding subjects are %+v, want only ServiceAccount %s", rb.Subjects, sa.Name)
	}
	var job batchv1.Job
	object(t, docs, "Job", &job)
	if job.Spec.Template.Spec.ServiceAccountName != sa.Name {
		t.Errorf("the Job runs as %q, want %s", job.Spec.Template.Spec.ServiceAccountName, sa.Name)
	}
}

func TestGiteaSetupJobHardening(t *testing.T) {
	docs := render(t, "setup.yaml")
	var role rbacv1.Role
	object(t, docs, "Role", &role)
	onlyCreateSecrets(t, role.Rules)

	var job batchv1.Job
	object(t, docs, "Job", &job)
	pod := job.Spec.Template.Spec
	if pod.HostNetwork || pod.HostPID || pod.HostIPC {
		t.Error("the Job shares a host namespace")
	}
	for _, v := range pod.Volumes {
		if v.HostPath != nil {
			t.Errorf("volume %s is a hostPath", v.Name)
		}
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 2 {
		t.Errorf("backoffLimit = %v, want 2", job.Spec.BackoffLimit)
	}
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 600 {
		t.Errorf("activeDeadlineSeconds = %v, want 600", job.Spec.ActiveDeadlineSeconds)
	}
	if job.Spec.TTLSecondsAfterFinished != nil {
		t.Error("ttlSecondsAfterFinished is set; the installer deletes the Job")
	}
	psc := pod.SecurityContext
	if psc == nil || psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot {
		t.Error("the pod does not set runAsNonRoot")
	}
	if psc == nil || psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Error("the pod does not use seccomp RuntimeDefault")
	}
	containers := append(slices.Clone(pod.InitContainers), pod.Containers...)
	if len(containers) == 0 {
		t.Fatal("the Job has no containers")
	}
	secrets := []string{fakeSecret("admin-password"), fakeSecret("webhook-token")}
	for _, c := range containers {
		if !strings.HasPrefix(c.Image, "docker.io/curlimages/curl:") || !strings.Contains(c.Image, "@sha256:") {
			t.Errorf("container %s image %q is not curlimages/curl pinned by tag and digest", c.Name, c.Image)
		}
		sc := c.SecurityContext
		if sc == nil {
			t.Errorf("container %s has no securityContext", c.Name)
			continue
		}
		if sc.Privileged != nil && *sc.Privileged {
			t.Errorf("container %s is privileged", c.Name)
		}
		if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
			t.Errorf("container %s allows privilege escalation", c.Name)
		}
		if sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(sc.Capabilities.Add) != 0 {
			t.Errorf("container %s does not drop ALL capabilities: %+v", c.Name, sc.Capabilities)
		}
		for _, e := range c.Env {
			for _, s := range secrets {
				if strings.Contains(e.Value, s) {
					t.Errorf("env %s holds a literal secret; read it with secretKeyRef", e.Name)
				}
			}
			if hasTokenQuery(e.Value) {
				t.Errorf("env %s = %q carries a token in a URL query", e.Name, e.Value)
			}
		}
		for _, a := range append(slices.Clone(c.Command), c.Args...) {
			for _, s := range secrets {
				if strings.Contains(a, s) {
					t.Errorf("container %s has a literal secret in its command", c.Name)
				}
			}
			if strings.Contains(a, "set -x") || strings.Contains(a, "curl -v") || strings.Contains(a, " --verbose") {
				t.Errorf("container %s may print secrets: it uses set -x or curl -v", c.Name)
			}
			if hasTokenQuery(a) {
				t.Errorf("container %s puts a token in a URL query", c.Name)
			}
		}
	}

	// The secrets reach the Job only through the Secret it reads.
	var sec corev1.Secret
	object(t, docs, "Secret", &sec)
	for key, want := range map[string]string{"admin-password": fakeSecret("admin-password"), "webhook-token": fakeSecret("webhook-token")} {
		if sec.StringData[key] != want {
			t.Errorf("Secret %s key %s is not the generated %s", sec.Name, key, key)
		}
	}
	refs := map[string]bool{}
	for _, c := range containers {
		for _, e := range c.Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && e.ValueFrom.SecretKeyRef.Name == sec.Name {
				refs[e.ValueFrom.SecretKeyRef.Key] = true
			}
		}
	}
	if !refs["admin-password"] || !refs["webhook-token"] {
		t.Errorf("the Job does not read admin-password and webhook-token through secretKeyRef: %v", refs)
	}
}

// hasTokenQuery reports whether s puts a token in a URL query, where it
// would land in access logs.
func hasTokenQuery(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "?token=") || strings.Contains(s, "&token=") ||
		strings.Contains(s, "access_token=") || strings.Contains(s, "?sudo=")
}

func TestGiteaIngress(t *testing.T) {
	m := manifest(t)
	if !slices.Contains(m.Install.Manifests, "ingress.yaml") {
		t.Fatalf("install.manifests = %v, want ingress.yaml", m.Install.Manifests)
	}
	raw, err := fs.ReadFile(bundlesfs.FS, "gitea/ingress.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "{{ .Host }}") {
		t.Error("ingress.yaml does not take its host from {{ .Host }}")
	}
	if !strings.Contains(string(raw), "ingressClassName: {{ .IngressClass }}") {
		t.Error("ingress.yaml does not take its class from {{ .IngressClass }}")
	}
	var ing networkingv1.Ingress
	object(t, render(t, "ingress.yaml"), "Ingress", &ing)
	if ing.APIVersion != "networking.k8s.io/v1" {
		t.Errorf("apiVersion = %s", ing.APIVersion)
	}
	if ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != "traefik" {
		t.Errorf("ingressClassName = %v, want the default traefik", ing.Spec.IngressClassName)
	}
	for k, v := range map[string]string{
		"traefik.ingress.kubernetes.io/router.tls.certresolver": "letsencrypt",
		"traefik.ingress.kubernetes.io/router.entrypoints":      "websecure",
	} {
		if ing.Annotations[k] != v {
			t.Errorf("annotation %s = %q, want %q", k, ing.Annotations[k], v)
		}
	}
	if len(ing.Spec.TLS) != 1 || !slices.Equal(ing.Spec.TLS[0].Hosts, []string{"gitea.example.com"}) {
		t.Errorf("tls = %+v, want hosts [gitea.example.com]", ing.Spec.TLS)
	}
	if len(ing.Spec.Rules) != 1 || ing.Spec.Rules[0].Host != "gitea.example.com" {
		t.Fatalf("rules = %+v", ing.Spec.Rules)
	}
	paths := ing.Spec.Rules[0].HTTP.Paths
	if len(paths) != 1 || paths[0].Backend.Service == nil || paths[0].Backend.Service.Name != "gitea-http" ||
		paths[0].Backend.Service.Port.Number != 3000 {
		t.Errorf("backend = %+v, want gitea-http:3000", paths)
	}
}

// TestGiteaValues checks the chart values the bundle depends on: the admin
// account, SQLite with no bundled database or cache, its own Ingress, and
// the public address.
func TestGiteaValues(t *testing.T) {
	docs := render(t, "values.yaml")
	if len(docs) != 1 {
		t.Fatalf("values.yaml has %d documents", len(docs))
	}
	v := docs[0]
	get := func(path ...string) any {
		var cur any = v
		for _, p := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil
			}
			cur = m[p]
		}
		return cur
	}
	for _, c := range []struct {
		path []string
		want any
	}{
		{[]string{"gitea", "admin", "username"}, "hatchyard-admin"},
		{[]string{"gitea", "admin", "password"}, fakeSecret("admin-password")},
		{[]string{"gitea", "config", "server", "ROOT_URL"}, "https://gitea.example.com"},
		{[]string{"gitea", "config", "database", "DB_TYPE"}, "sqlite3"},
		{[]string{"image", "tag"}, "1.22.6"},
		{[]string{"ingress", "enabled"}, false},
		{[]string{"persistence", "enabled"}, true},
		{[]string{"postgresql", "enabled"}, false},
		{[]string{"postgresql-ha", "enabled"}, false},
		{[]string{"redis", "enabled"}, false},
		{[]string{"redis-cluster", "enabled"}, false},
	} {
		if got := get(c.path...); got != c.want {
			t.Errorf("%s = %v, want %v", strings.Join(c.path, "."), got, c.want)
		}
	}
}

// jenkinsHook is where the org webhook delivers: the Jenkins service inside
// the cluster, not its public host.
const jenkinsHook = "http://jenkins.jenkins.svc.cluster.local:8080/generic-webhook-trigger/invoke"

// setupScript returns the rendered setup Job's container and its script.
func setupScript(t *testing.T) (corev1.Container, string) {
	t.Helper()
	var job batchv1.Job
	object(t, render(t, "setup.yaml"), "Job", &job)
	cs := job.Spec.Template.Spec.Containers
	if len(cs) != 1 {
		t.Fatalf("the Job has %d containers, want 1", len(cs))
	}
	return cs[0], strings.Join(append(slices.Clone(cs[0].Command), cs[0].Args...), "\n")
}

func TestGiteaWebhookInCluster(t *testing.T) {
	c, _ := setupScript(t)
	var hook string
	n := 0
	for _, e := range c.Env {
		if e.Name == "JENKINS_WEBHOOK_URL" {
			hook = e.Value
			n++
		}
	}
	if n != 1 || hook != jenkinsHook {
		t.Fatalf("JENKINS_WEBHOOK_URL = %q (set %d times), want %s once", hook, n, jenkinsHook)
	}
	u, err := url.Parse(hook)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(hook, "?") || u.RawQuery != "" || u.User != nil {
		t.Errorf("the webhook URL %q carries a query or credentials", hook)
	}
	raw, err := fs.ReadFile(bundlesfs.FS, "gitea/setup.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(raw), u.Hostname()); got != 1 {
		t.Errorf("setup.yaml names %s %d times; define it once, in JENKINS_WEBHOOK_URL", u.Hostname(), got)
	}

	values := render(t, "values.yaml")[0]
	allowed, _ := values["gitea"].(map[string]any)["config"].(map[string]any)["webhook"].(map[string]any)["ALLOWED_HOST_LIST"].(string)
	hosts := strings.Split(allowed, ",")
	slices.Sort(hosts)
	if want := []string{"external", u.Hostname()}; !slices.Equal(hosts, want) {
		t.Errorf("webhook.ALLOWED_HOST_LIST = %q, want exactly %v", allowed, want)
	}
}

// The setup job must not leave tokens behind: it checks that it can write
// its output before making any, deletes this run's tokens when it fails, and
// revokes the earlier ones once the new ones are handed over.
func TestGiteaSetupScriptRevokesTokens(t *testing.T) {
	_, script := setupScript(t)
	first := func(s string) int {
		i := strings.Index(script, s)
		if i < 0 {
			t.Errorf("the setup script has no %q", s)
		}
		return i
	}
	guard := first("setup: generated secrets must be letters and digits only")
	preflight := first("dryRun=All")
	trap := first("trap cleanup EXIT")
	firstToken := first("token \"$W/auth-hatchyard-admin\" hatchyard-admin api-token")
	output := first("wrote the tokens to hatchyard-setup-output")
	revoke := first("revoke hatchyard-admin api-token")
	first("-X DELETE")
	if !(guard < preflight && preflight < firstToken && trap < firstToken && firstToken < output && output < revoke) {
		t.Errorf("want guard < preflight, trap < first token < output < revoke; got guard %d preflight %d trap %d token %d output %d revoke %d",
			guard, preflight, trap, firstToken, output, revoke)
	}
}
