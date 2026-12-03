package bundles

import (
	"errors"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func fakeSecrets(name string) (string, error) {
	if name == "admin" {
		return "fake-secret-0000", nil
	}
	return "", errors.New("no such secret")
}

func TestRenderHostAndSecret(t *testing.T) {
	d := Data{Domain: "example.test", Host: "git.example.test", Email: "a@example.test", Secrets: fakeSecrets}
	out, err := Render("values.yaml", []byte("host: {{ .Host }}\ndomain: {{ .Domain }}\nemail: {{ .Email }}\npw: {{ .Secret \"admin\" }}\n"), d)
	if err != nil {
		t.Fatal(err)
	}
	want := "host: git.example.test\ndomain: example.test\nemail: a@example.test\npw: fake-secret-0000\n"
	if string(out) != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestRenderURLString(t *testing.T) {
	out, err := Render("health.http", []byte("https://{{ .Host }}/api/healthz"), Data{Host: "git.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "https://git.example.test/api/healthz" {
		t.Fatalf("got %q", out)
	}
}

func TestRenderUnknownSecret(t *testing.T) {
	d := Data{Secrets: fakeSecrets}
	_, err := Render("values.yaml", []byte(`pw: {{ .Secret "nope" }}`), d)
	if err == nil {
		t.Fatal("expected error")
	}
	for _, s := range []string{"nope", "values.yaml"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q should mention %q", err, s)
		}
	}
	if strings.Contains(err.Error(), "fake-secret-0000") {
		t.Errorf("error leaked a secret")
	}
	if _, err := Render("values.yaml", []byte(`pw: {{ .Secret "x" }}`), Data{}); err == nil {
		t.Error("nil Secrets should fail")
	}
}

func TestRenderSetQuoted(t *testing.T) {
	title := "a: \"b\"\n{{x}}"
	d := Data{Set: map[string]string{"title": title}}
	out, err := Render("values.yaml", []byte(`title: {{ .Set "title" "" | quote }}`+"\nother: 1\n"), d)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Title string `yaml:"title"`
		Other int    `yaml:"other"`
	}
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.Title != title || got.Other != 1 {
		t.Fatalf("got %+v from %q", got, out)
	}
}

func TestRenderSetDefault(t *testing.T) {
	out, err := Render("values.yaml", []byte(`size: {{ .Set "size" "10Gi" | quote }}`), Data{})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `size: "10Gi"` {
		t.Fatalf("got %q", out)
	}
}

func TestRenderSetKeyValidation(t *testing.T) {
	for _, k := range []string{"", "1a", "a b", "a:b", "a\nb", "-a", "a/b"} {
		_, err := Render("values.yaml", []byte("a: 1\n"), Data{Set: map[string]string{k: "v"}})
		if err == nil {
			t.Errorf("key %q should be rejected", k)
		} else if k != "" && !strings.Contains(err.Error(), "--set") {
			t.Errorf("error %q should be about --set", err)
		}
	}
	if _, err := Render("values.yaml", []byte("a: 1\n"), Data{Set: map[string]string{"a.b-c_d": "v"}}); err != nil {
		t.Errorf("valid key rejected: %v", err)
	}
}

func TestRenderValuesStayYAML(t *testing.T) {
	d := Data{Set: map[string]string{"x": "a: b: c\n\t- ["}}
	_, err := Render("values.yaml", []byte(`k: {{ .Set "x" "" }}`), d)
	want := "values.yaml did not produce valid YAML after filling in your settings"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v want %q", err, want)
	}
	_, err = Render("setup.yaml", []byte("k: [\n"), Data{})
	if err == nil || !strings.HasPrefix(err.Error(), "setup.yaml did not produce valid YAML") {
		t.Fatalf("got %v", err)
	}
}

func TestRenderYAMLErrorHasNoSecret(t *testing.T) {
	_, err := Render("values.yaml", []byte(`k: [{{ .Secret "admin" }}`), Data{Secrets: fakeSecrets})
	if err == nil || strings.Contains(err.Error(), "fake-secret-0000") {
		t.Fatalf("got %v", err)
	}
}

func TestRenderSecretErrorNotLeaked(t *testing.T) {
	d := Data{Secrets: func(string) (string, error) { return "", errors.New("backend down") }}
	_, err := Render("values.yaml", []byte(`k: {{ .Secret "admin" }}`), d)
	if err == nil || !strings.Contains(err.Error(), "admin") || !strings.Contains(err.Error(), "values.yaml") {
		t.Fatalf("got %v", err)
	}
}

func TestRenderMissingField(t *testing.T) {
	if _, err := Render("values.yaml", []byte(`k: {{ .Nope }}`), Data{}); err == nil {
		t.Fatal("expected error")
	}
}

func TestRenderMultiDocument(t *testing.T) {
	out, err := Render("extra.yaml", []byte("a: 1\n---\nb: {{ .Host | quote }}\n"), Data{Host: "h.test"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `b: "h.test"`) {
		t.Fatalf("got %q", out)
	}
}

// The quoting contract: user values only stay inside their YAML scalar when
// they go through quote.
func TestRenderQuoteContract(t *testing.T) {
	in := "x\nevil: 1"
	d := Data{Set: map[string]string{"v": in}}

	out, err := Render("values.yaml", []byte(`k: {{ .Set "v" "" }}`), d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := yaml.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["evil"]; !ok {
		t.Fatalf("expected the unquoted value to inject a key, got %v", m)
	}

	out, err = Render("values.yaml", []byte(`k: {{ .Set "v" "" | quote }}`), d)
	if err != nil {
		t.Fatal(err)
	}
	m = nil
	if err := yaml.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 || m["k"] != in {
		t.Fatalf("got %v", m)
	}
}

func TestCheckTemplateQuoting(t *testing.T) {
	cases := []struct {
		name, tmpl string
		rules      int
		line       int
	}{
		{"quoted set", `a: {{ .Set "k" "d" | quote }}`, 0, 0},
		{"quoted secret and email", "a: {{ .Secret \"s\" | quote }}\nb: {{ .Email | quote }}", 0, 0},
		{"unquoted set", "a: 1\nb: {{ .Set \"k\" \"d\" }}", 1, 2},
		{"unquoted secret", `a: {{ .Secret "s" }}`, 1, 1},
		{"unquoted email", `a: {{ .Email }}`, 1, 1},
		{"host unquoted ok", "a: {{ .Host }}\nb: {{ .Domain }}", 0, 0},
		{"inside if", "{{ if .Host }}\na: {{ .Secret \"s\" }}\n{{ end }}", 1, 2},
		{"quote not last", `a: {{ .Secret "s" | quote | printf "%s" }}`, 1, 1},
		{"quoted shared", `a: {{ .Shared "gitea" "ci-token" | quote }}`, 0, 0},
		{"unquoted shared", "a: 1\nb: {{ .Shared \"gitea\" \"ci-token\" }}", 1, 2},
	}
	for _, c := range cases {
		vs := CheckTemplateQuoting("values.yaml", []byte(c.tmpl))
		if len(vs) != c.rules {
			t.Errorf("%s: got %v", c.name, vs)
			continue
		}
		if c.rules == 1 {
			v := vs[0]
			if v.Rule != "unquoted-template-value" || v.Line != c.line || v.File != "values.yaml" ||
				!strings.Contains(v.Msg, "must end with | quote so the value cannot change the YAML") {
				t.Errorf("%s: bad violation %+v", c.name, v)
			}
		}
	}
}

func TestRenderShared(t *testing.T) {
	val := "tok: \"x\"\nevil: 1"
	var asked []string
	d := Data{Shared: func(bundle, name string) (string, error) {
		asked = append(asked, bundle+"/"+name)
		return val, nil
	}}
	out, err := Render("values.yaml", []byte(`tok: {{ .Shared "gitea" "ci-token" | quote }}`+"\n"), d)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["tok"] != val {
		t.Fatalf("got %v from %q", got, out)
	}
	if len(asked) != 1 || asked[0] != "gitea/ci-token" {
		t.Errorf("Shared was asked for %v", asked)
	}
}

func TestRenderSharedNil(t *testing.T) {
	d := Data{Secrets: fakeSecrets}
	_, err := Render("values.yaml", []byte(`tok: {{ .Shared "gitea" "ci-token" | quote }}`), d)
	if err == nil {
		t.Fatal("expected error")
	}
	for _, s := range []string{"values.yaml", "shared secret gitea/ci-token is not available here"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q should mention %q", err, s)
		}
	}

	// A failing lookup names the secret but never a value.
	d.Shared = func(bundle, name string) (string, error) { return "", errors.New("not installed") }
	_, err = Render("values.yaml", []byte("pw: {{ .Secret \"admin\" | quote }}\ntok: {{ .Shared \"gitea\" \"ci-token\" | quote }}"), d)
	if err == nil || !strings.Contains(err.Error(), "gitea/ci-token") || strings.Contains(err.Error(), "fake-secret-0000") {
		t.Fatalf("got %v", err)
	}
}

func TestCheckTemplateQuotingShared(t *testing.T) {
	if vs := CheckTemplateQuoting("values.yaml", []byte(`a: {{ .Shared "gitea" "ci-token" | quote }}`)); len(vs) != 0 {
		t.Errorf("quoted: got %v", vs)
	}
	vs := CheckTemplateQuoting("values.yaml", []byte("a: 1\nb: {{ .Shared \"gitea\" \"ci-token\" }}\n"))
	if len(vs) != 1 || vs[0].Rule != "unquoted-template-value" || vs[0].Line != 2 {
		t.Fatalf("unquoted: got %v", vs)
	}
}

func TestRenderPolicyAndIngressClass(t *testing.T) {
	policy := func(p string) (string, error) {
		if p == "scans.block_on" {
			return "high", nil
		}
		return "", errors.New("unknown policy setting " + p)
	}
	tmpl := []byte("class: {{ .IngressClass }}\nblock: {{ .Policy \"scans.block_on\" | quote }}\n")
	out, err := Render("values.yaml", tmpl, Data{IngressClass: "nginx-public", Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	if want := "class: nginx-public\nblock: \"high\"\n"; string(out) != want {
		t.Errorf("got %q want %q", out, want)
	}
	// The class defaults to traefik.
	out, err = Render("values.yaml", []byte("class: {{ .IngressClass }}\n"), Data{})
	if err != nil || string(out) != "class: traefik\n" {
		t.Errorf("default class: got %q, %v", out, err)
	}
	// It is printed unquoted, so anything but a DNS label is refused.
	for _, bad := range []string{"Traefik", "a b", "x\ny: 1", "-a", strings.Repeat("a", 64), "a.b"} {
		if _, err := Render("values.yaml", []byte("class: {{ .IngressClass }}\n"), Data{IngressClass: bad}); err == nil {
			t.Errorf("ingress class %q was accepted", bad)
		}
	}
	// An unknown path is an error that names it.
	_, err = Render("values.yaml", []byte(`x: {{ .Policy "scans.nope" | quote }}`), Data{Policy: policy})
	if err == nil || !strings.Contains(err.Error(), "scans.nope") {
		t.Errorf("unknown path: got %v", err)
	}
	if _, err := Render("values.yaml", []byte(`x: {{ .Policy "scans.block_on" | quote }}`), Data{}); err == nil {
		t.Error("a nil Policy should fail")
	}
}

func TestCheckTemplateQuotingPolicy(t *testing.T) {
	if vs := CheckTemplateQuoting("values.yaml", []byte(`a: {{ .Policy "scans.block_on" | quote }}`)); len(vs) != 0 {
		t.Errorf("quoted Policy reported: %v", vs)
	}
	vs := CheckTemplateQuoting("values.yaml", []byte("a: 1\nb: {{ .Policy \"scans.block_on\" }}\n"))
	if len(vs) != 1 || vs[0].Line != 2 {
		t.Errorf("unquoted Policy: got %v, want one violation on line 2", vs)
	}
	if vs := CheckTemplateQuoting("ingress.yaml", []byte("c: {{ .IngressClass }}\n")); len(vs) != 0 {
		t.Errorf("IngressClass is validated, so it needs no quote: %v", vs)
	}
}
