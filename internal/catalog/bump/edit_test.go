package bump

import (
	"strings"
	"testing"
)

func TestSetScalarKeepsStyleAndComments(t *testing.T) {
	in := "name: x\nversion: \"1.2\"   # quoted\nrevision: 4\nother: 'a'\ninstall:\n  helm:\n    version: 8.3.0 # chart\n"
	out, err := setScalar([]byte(in), "1.3", false, "version")
	if err != nil {
		t.Fatal(err)
	}
	out, err = setScalar(out, "1", true, "revision")
	if err != nil {
		t.Fatal(err)
	}
	out, err = setScalar(out, "10.1.0", false, "install", "helm", "version")
	if err != nil {
		t.Fatal(err)
	}
	out, err = setScalar(out, "b", false, "other")
	if err != nil {
		t.Fatal(err)
	}
	want := "name: x\nversion: \"1.3\"   # quoted\nrevision: 1\nother: 'b'\ninstall:\n  helm:\n    version: 10.1.0 # chart\n"
	if string(out) != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
	// A plain version YAML would read as a number is quoted.
	out, err = setScalar([]byte("version: 3.1.0\n"), "3.2", false, "version")
	if err != nil || string(out) != "version: \"3.2\"\n" {
		t.Errorf("got %q %v", out, err)
	}
	if _, err := setScalar([]byte("a: 1\n"), "2", false, "b"); err == nil {
		t.Error("a missing field gave no error")
	}
	if _, err := setScalar([]byte("version: |\n  1.0\n"), "2", false, "version"); err == nil {
		t.Error("a block scalar was edited")
	}
}

func TestLocate(t *testing.T) {
	d1 := "sha256:" + strings.Repeat("a", 64)
	d2 := "sha256:" + strings.Repeat("b", 64)
	cases := []struct {
		name, data, image, want, err string
	}{
		{"full", "image: registry:3.1.3@" + d1 + "\n", "docker.io/library/registry", "3.1.3", ""},
		{"dockerfile", "FROM jenkins/jenkins:2.580.3-lts-jdk21@" + d1 + "\n", "docker.io/jenkins/jenkins", "2.580.3-lts-jdk21", ""},
		{"wrong tag", "image: registry:3.1.2@" + d1 + "\n", "docker.io/library/registry", "3.1.3", "pins docker.io/library/registry at tag 3.1.2"},
		{"twice", "a: registry:3.1.3@" + d1 + "\nb: registry:3.1.3@" + d2 + "\n", "docker.io/library/registry", "3.1.3", "twice"},
		{"other image", "image: postgres:3.1.3@" + d1 + "\n", "docker.io/library/registry", "3.1.3", "does not pin"},
		{"split inline", "image:\n  registry: quay.io\n  repository: argoproj/argo-rollouts\n  tag: \"v1.10.2@" + d1 + "\"\n", "quay.io/argoproj/argo-rollouts", "v1.10.2", ""},
		{"split digest line", "image:\n  repository: gitea/gitea\n  tag: \"1.22.6\"\n  digest: " + d1 + "\n", "docker.io/gitea/gitea", "1.22.6", ""},
		{"split no digest", "image:\n  repository: gitea/gitea\n  tag: \"1.22.6\"\n", "docker.io/gitea/gitea", "1.22.6", "no single digest"},
	}
	for _, c := range cases {
		p, err := locate([]byte(c.data), "f.yaml", c.image, c.want)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: want error %q, got %v", c.name, c.err, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if p.digest != d1 {
			t.Errorf("%s: digest %s", c.name, p.digest)
		}
		out := string(repin([]byte(c.data), p, "9.9.9", d2))
		if !strings.Contains(out, "9.9.9") || !strings.Contains(out, d2) || strings.Contains(out, d1) {
			t.Errorf("%s: repin gave %q", c.name, out)
		}
	}
}

func TestMentions(t *testing.T) {
	data := "a: 1.22.6\n# ships 1.22.6, not 1.22.60\nc: 11.22.6\n"
	if got := mentions([]byte(data), "1.22.6"); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Errorf("got %v", got)
	}
}

func TestDropKeyRemovesOneKeyInAnyStyle(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"flow", "listing:\n  icon: i.svg\n  scan: { scanner: trivy, high: 2 }\n  docs_url: x\n\n# next\nupdate: 1\n",
			"listing:\n  icon: i.svg\n  docs_url: x\n\n# next\nupdate: 1\n"},
		{"block, last", "listing:\n  icon: i.svg\n  scan:\n    scanner: trivy\n    high: 2\n# next\nupdate: 1\n",
			"listing:\n  icon: i.svg\n# next\nupdate: 1\n"},
		{"block, then blank", "listing:\n  icon: i.svg\n  scan:\n    high: 2\n\nupdate: 1\n", "listing:\n  icon: i.svg\n\nupdate: 1\n"},
	} {
		out, ok, err := dropKey([]byte(c.in), "listing", "scan")
		if err != nil || !ok || string(out) != c.want {
			t.Errorf("%s: ok %v err %v\ngot\n%s\nwant\n%s", c.name, ok, err, out, c.want)
		}
	}
	in := "listing:\n  icon: i.svg\n"
	if out, ok, err := dropKey([]byte(in), "listing", "scan"); err != nil || ok || string(out) != in {
		t.Errorf("no scan: %v %v %q", ok, err, out)
	}
}
