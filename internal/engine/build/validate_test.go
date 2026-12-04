package build

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"
)

const (
	okRepo  = "https://github.com/example/app.git"
	okRef   = "2f6c0a3e9d1b4c5a6e7f8091a2b3c4d5e6f70812"
	okImage = "registry.registry.svc.cluster.local:5000/team/app:2f6c0a3e"
)

func okRequest() Request {
	return Request{Repo: okRepo, Ref: okRef, Image: okImage}
}

func TestValidateDefaults(t *testing.T) {
	r, err := Validate(okRequest())
	if err != nil {
		t.Fatal(err)
	}
	if r.ContextDir != "." || r.Dockerfile != "Dockerfile" || r.Timeout != DefaultTimeout {
		t.Errorf("defaults: %+v", r)
	}
	r, err = Validate(Request{Repo: okRepo, Ref: okRef, Image: okImage, ContextDir: "web/"})
	if err != nil {
		t.Fatal(err)
	}
	if r.ContextDir != "web" || r.Dockerfile != "web/Dockerfile" {
		t.Errorf("context web: %+v", r)
	}
}

func TestValidateRepo(t *testing.T) {
	good := []string{
		"https://github.com/example/app.git",
		"https://gitlab.com/group/sub/app",
		"https://codeberg.org/x/y.git",
		"https://github.com:443/example/app.git",
		"https://8.8.8.8/x/y.git",
	}
	for _, u := range good {
		r := okRequest()
		r.Repo = u
		if _, err := Validate(r); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	bad := []string{
		"",
		"http://github.com/example/app.git",
		"git@github.com:example/app.git",
		"ssh://github.com/example/app.git",
		"file:///etc/passwd",
		"https://user:pass@github.com/example/app.git",
		"https://token@github.com/example/app.git",
		"https://github.com:8443/example/app.git",
		"https://github.com/",
		"https://github.com",
		"https://github.com/example/app.git?x=1",
		"https://github.com/example/app.git#frag",
		"https://github.com/example/../app.git",
		"https://localhost/x/y.git",
		"https://127.0.0.1/x/y.git",
		"https://[::1]/x/y.git",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.5/x/y.git",
		"https://192.168.1.1/x/y.git",
		"https://172.16.0.1/x/y.git",
		"https://100.64.0.1/x/y.git",
		"https://[fd00::1]/x/y.git",
		"https://[::ffff:127.0.0.1]/x/y.git",
		"https://gitea.gitea.svc.cluster.local/x/y.git",
		"https://gitea.gitea.svc/x/y.git",
		"https://git.corp/x/y.git",
		"https://printer.local/x/y.git",
		"https://metadata.google.internal/x/y.git",
		"https://gitserver/x/y.git",
		"https://2130706433/x/y.git",
		"https://0x7f.1/x/y.git",
		"https://exa_mple.com/x/y.git",
		"https://github.com/example/app.git;rm -rf",
		"https://github.com/example/$(id).git",
	}
	for _, u := range bad {
		r := okRequest()
		r.Repo = u
		if _, err := Validate(r); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestValidateRef(t *testing.T) {
	for _, ref := range []string{"", "main", "v1.2.3", "HEAD", "2f6c0a3", strings.ToUpper(okRef), okRef + "0", "refs/heads/main", "2f6c0a3e9d1b4c5a6e7f8091a2b3c4d5e6f7081g"} {
		r := okRequest()
		r.Ref = ref
		if _, err := Validate(r); err == nil {
			t.Errorf("ref %q accepted", ref)
		}
	}
}

func TestValidatePaths(t *testing.T) {
	bad := []Request{
		{ContextDir: "/etc"},
		{ContextDir: "../x"},
		{ContextDir: "a/../../x"},
		{ContextDir: "a b"},
		{ContextDir: "$(id)"},
		{Dockerfile: "/Dockerfile"},
		{Dockerfile: "../Dockerfile"},
		{Dockerfile: "docker/"},
		{Dockerfile: "docker/Docker file"},
		{Dockerfile: "x;y"},
	}
	for _, b := range bad {
		r := okRequest()
		r.ContextDir, r.Dockerfile = b.ContextDir, b.Dockerfile
		if _, err := Validate(r); err == nil {
			t.Errorf("context %q dockerfile %q accepted", b.ContextDir, b.Dockerfile)
		}
	}
	r := okRequest()
	r.Dockerfile = "docker/default.Dockerfile"
	if got, err := Validate(r); err != nil || got.Dockerfile != "docker/default.Dockerfile" {
		t.Errorf("got %+v %v", got, err)
	}
}

func TestValidateImage(t *testing.T) {
	bad := []string{
		"",
		"docker.io/library/nginx:1",
		"registry.registry.svc.cluster.local:5000/app:1",
		"registry.registry.svc.cluster.local:5000/team/app",
		"registry.registry.svc.cluster.local:5000/team/App:1",
		"registry.registry.svc.cluster.local:5000/team/app@sha256:" + strings.Repeat("a", 64),
		"registry.registry.svc.cluster.local:5000/team/app:1@sha256:" + strings.Repeat("a", 64),
		"registry.registry.svc.cluster.local:5000/team/app:-bad",
		"registry.registry.svc.cluster.local:5000/team//app:1",
		"registry.registry.svc.cluster.local:5000/team/app/extra:1",
		"registry.registry.svc.cluster.local:5000/team/app/../other:1",
		"registry.registry.svc.cluster.local:5000/../app:1",
		"evil.example/registry.registry.svc.cluster.local:5000/team/app:1",
	}
	for _, img := range bad {
		r := okRequest()
		r.Image = img
		if _, err := Validate(r); err == nil {
			t.Errorf("image %q accepted", img)
		}
	}
}

func TestValidateTimeoutAndToken(t *testing.T) {
	for _, d := range []time.Duration{time.Second, 2 * time.Hour, -time.Minute} {
		r := okRequest()
		r.Timeout = d
		if _, err := Validate(r); err == nil {
			t.Errorf("timeout %s accepted", d)
		}
	}
	for _, tok := range []string{"a b", "line\nbreak", strings.Repeat("x", 2000)} {
		r := okRequest()
		r.GitToken, r.GitTokenHost = tok, "github.com"
		if _, err := Validate(r); err == nil {
			t.Errorf("token %q accepted", tok)
		}
	}
}

// A git token goes only to the host it was given for: the recipe's URL is
// untrusted, and a new revision could point it anywhere.
func TestValidateTokenHost(t *testing.T) {
	ok := []struct{ repo, host string }{
		{okRepo, "github.com"},
		{okRepo, "GitHub.com"},
		{"https://github.com:443/example/app.git", "github.com"},
	}
	for _, c := range ok {
		r := okRequest()
		r.Repo, r.GitToken, r.GitTokenHost = c.repo, "ghp_x", c.host
		if _, err := Validate(r); err != nil {
			t.Errorf("%s for %s: %v", c.repo, c.host, err)
		}
	}
	bad := []struct{ repo, host string }{
		{okRepo, ""},
		{okRepo, "gitlab.com"},
		{"https://attacker.example/x.git", "github.com"},
		{"https://github.com.attacker.example/x.git", "github.com"},
		{"https://api.github.com/x/y.git", "github.com"},
	}
	for _, c := range bad {
		r := okRequest()
		r.Repo, r.GitToken, r.GitTokenHost = c.repo, "ghp_x", c.host
		if _, err := Validate(r); err == nil {
			t.Errorf("token for %q sent to %s", c.host, c.repo)
		}
	}
	r := okRequest()
	r.GitTokenHost = "anything" // no token: the host does not matter
	if _, err := Validate(r); err != nil {
		t.Error(err)
	}
}

func TestCheckResolved(t *testing.T) {
	resolveTo := func(addrs ...string) Resolver {
		return func(context.Context, string) ([]netip.Addr, error) {
			var out []netip.Addr
			for _, a := range addrs {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, nil
		}
	}
	ctx := context.Background()
	if err := CheckResolved(ctx, okRepo, resolveTo("140.82.112.3")); err != nil {
		t.Errorf("public: %v", err)
	}
	for _, a := range []string{"127.0.0.1", "10.43.0.1", "169.254.169.254", "::1", "fd00::1", "::ffff:10.0.0.1"} {
		if err := CheckResolved(ctx, okRepo, resolveTo("140.82.112.3", a)); err == nil {
			t.Errorf("%s accepted", a)
		}
	}
	if err := CheckResolved(ctx, okRepo, resolveTo()); err == nil {
		t.Error("no address accepted")
	}
	fail := func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("nxdomain") }
	if err := CheckResolved(ctx, okRepo, fail); err == nil {
		t.Error("lookup failure accepted")
	}
}

func TestParseDigest(t *testing.T) {
	d := "sha256:" + strings.Repeat("ab", 32)
	for _, in := range []string{d, d + "\n", "  " + d + " \n"} {
		got, err := ParseDigest(in)
		if err != nil || got != d {
			t.Errorf("ParseDigest(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "sha256:", "sha256:" + strings.Repeat("AB", 32), "sha512:" + strings.Repeat("ab", 64),
		strings.Repeat("ab", 32), d + "0", d + "\nextra", "registry/x@" + d} {
		if _, err := ParseDigest(in); err == nil {
			t.Errorf("ParseDigest(%q) accepted", in)
		}
	}
}
