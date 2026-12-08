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
	want := []string{"anthropic.api_key", "app.login", "aws.access_key", "generic.api_key", "github.token", "gitlab.token", "openai.api_key", "smtp",
		"social.facebook", "social.instagram", "social.linkedin", "social.mastodon", "social.pinterest", "social.reddit",
		"social.threads", "social.tiktok", "social.x", "social.youtube", "stripe.secret_key"}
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
		{"social.linkedin", map[string]string{"client_id": "86abcdefgh1234", "client_secret": "WPL_AP1.secret"}, true},
		{"social.linkedin", map[string]string{"client_id": "has space", "client_secret": "s"}, false},
		{"social.linkedin", map[string]string{"client_id": "86abcdefgh1234"}, false},
		{"social.youtube", map[string]string{"client_id": "1234-abc.apps.example.test", "client_secret": "secret-value"}, true},
		{"social.facebook", map[string]string{"app_id": "1234567890123", "app_secret": "0123abcd"}, true},
		{"social.facebook", map[string]string{"app_id": "not-digits", "app_secret": "0123abcd"}, false},
		{"social.x", map[string]string{"api_key": "abcDEF123", "api_secret": "s3cret"}, true},
		{"social.mastodon", map[string]string{"url": "https://social.example.test", "client_id": "abc_DEF-123", "client_secret": "s"}, true},
		{"social.mastodon", map[string]string{"url": "http://social.example.test", "client_id": "abc_DEF-123", "client_secret": "s"}, false},
		{"social.mastodon", map[string]string{"url": "https://social.example.test/path", "client_id": "abc_DEF-123", "client_secret": "s"}, false},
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
		"note two lines":   strings.Replace(good, "fields:", "note: \"one\\ntwo\"\nfields:", 1),
		"note too long":    strings.Replace(good, "fields:", "note: "+strings.Repeat("a", MaxNoteLen+1)+"\nfields:", 1),
		"note space":       strings.Replace(good, "fields:", "note: \" one\"\nfields:", 1),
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
