package credtypes

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestBuiltinTypesLoad(t *testing.T) {
	r, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"anthropic.api_key", "anthropic.ask_key", "app.login", "aws.access_key", "generic.api_key", "github.token", "gitlab.token", "openai.api_key", "smtp", "stripe.secret_key"}
	var got []string
	for _, ty := range r.All() {
		got = append(got, ty.Name)
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("types = %v, want %v", got, want)
	}
	smtp, _ := r.Get("smtp")
	if len(smtp.Fields) != 4 {
		t.Fatalf("smtp fields = %+v", smtp.Fields)
	}
	if f, _ := smtp.Field("password"); !f.Secret {
		t.Fatal("the smtp password is not secret")
	}
	if f, _ := smtp.Field("host"); f.Secret {
		t.Fatal("the smtp host is secret")
	}
}

func TestBuiltinPatterns(t *testing.T) {
	r, _ := Builtin()
	cases := []struct {
		typ    string
		values map[string]string
		ok     bool
	}{
		{"github.token", map[string]string{"token": "ghp_" + strings.Repeat("a", 36)}, true},
		{"github.token", map[string]string{"token": "not a token"}, false},
		{"openai.api_key", map[string]string{"key": "sk-" + strings.Repeat("b", 40)}, true},
		{"anthropic.api_key", map[string]string{"key": "sk-ant-" + strings.Repeat("c", 40)}, true},
		{"anthropic.api_key", map[string]string{"key": "sk-" + strings.Repeat("c", 40)}, false},
		{"stripe.secret_key", map[string]string{"key": "sk_test_" + strings.Repeat("d", 24)}, true},
		{"gitlab.token", map[string]string{"token": "glpat-" + strings.Repeat("e", 20)}, true},
		{"smtp", map[string]string{"host": "smtp.example.test", "port": "587", "user": "mailer", "password": "pw"}, true},
		{"smtp", map[string]string{"host": "smtp.example.test", "port": "587", "user": "mailer"}, false},
		{"smtp", map[string]string{"host": "smtp.example.test", "port": "x", "user": "mailer", "password": "pw"}, false},
		{"aws.access_key", map[string]string{"id": "AKIA" + strings.Repeat("A", 16), "secret": strings.Repeat("s", 40), "region": "eu-west-1"}, true},
		{"aws.access_key", map[string]string{"id": "AKIA" + strings.Repeat("A", 16), "secret": strings.Repeat("s", 40), "region": "eu-west-1", "extra": "x"}, false},
		{"generic.api_key", map[string]string{"name": "Mail service", "value": "anything"}, true},
		{"generic.api_key", map[string]string{"name": "Mail service", "value": "two\nlines"}, false},
	}
	for _, c := range cases {
		ty, ok := r.Get(c.typ)
		if !ok {
			t.Fatalf("no type %s", c.typ)
		}
		err := ty.Check(c.values)
		if (err == nil) != c.ok {
			t.Errorf("%s %v: err %v, want ok=%v", c.typ, c.values, err, c.ok)
		}
		if err != nil {
			for _, v := range c.values {
				if len(v) > 3 && strings.Contains(err.Error(), v) {
					t.Errorf("the error repeats a value: %v", err)
				}
			}
		}
	}
}

func TestLoadRefusesBadTypes(t *testing.T) {
	good := "name: x.key\ntitle: X\nhelp: https://example.test/\nfields:\n  - name: v\n    title: V\n    secret: true\n"
	cases := map[string]string{
		"wrong file name":  good,
		"bad name":         strings.Replace(good, "x.key", "X Key", 1),
		"no title":         strings.Replace(good, "title: X\n", "", 1),
		"http help":        strings.Replace(good, "https://", "http://", 1),
		"no secret":        strings.Replace(good, "secret: true", "secret: false", 1),
		"bad pattern":      good + "    pattern: '^[$'\n",
		"unanchored":       good + "    pattern: 'abc'\n",
		"unknown key":      good + "extra: 1\n",
		"duplicate fields": good + "  - name: v\n    title: V\n",
		"no fields":        "name: x.key\ntitle: X\nhelp: https://example.test/\n",
	}
	for name, body := range cases {
		file := "x.key.yaml"
		if name == "wrong file name" {
			file = "y.key.yaml"
		}
		if _, err := Load(fstest.MapFS{file: {Data: []byte(body)}}); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	if _, err := Load(fstest.MapFS{"x.key.yaml": {Data: []byte(good)}}); err != nil {
		t.Fatalf("the good type: %v", err)
	}
}
