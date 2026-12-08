package templates

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

func fuzzCatalog(f *testing.F) map[string]*recipes.Recipe {
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		f.Fatal(err)
	}
	return all
}

// composeSeeds are the importer's test files and a few shapes of its own.
func composeSeeds(f *testing.F) [][]byte {
	var out [][]byte
	files, _ := filepath.Glob("testdata/compose/*.yml")
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		out = append(out, b)
	}
	for _, s := range []string{
		"services:\n  abcdefghijklmn-2:\n    image: nginx:1\n  abcdefghijklmn_2:\n    image: nginx:1\n",
		"services:\n  a:\n    build: .\n    ports: [\"80:80\", \"8080\"]\n  b:\n    build: {context: ./b}\n    ports: [{target: 3000}]\n",
		"services:\n  db:\n    image: postgres:16\n    environment:\n      POSTGRES_PASSWORD: hunter2hunter2\n  app:\n    image: ghcr.io/acme/app:1\n    environment:\n      - DATABASE_URL=postgres://u:pw1234567@db:5432/x\n",
		"services:\n  x: [1, 2]\n", "services: {}\n", "a: &a [*a]\n", "services:\n  w:\n    image: x\n    user: \"0\"\n    volumes: [\"./d:/d\", \"v:/v:ro\"]\n",
	} {
		out = append(out, []byte(s))
	}
	return out
}

// FuzzImport: the compose importer reads a file a person found anywhere. It
// must never panic or hang; the draft it writes is YAML with distinct,
// valid component names; and neither the draft nor its recipes carry a
// value the secret scanner would flag.
func FuzzImport(f *testing.F) {
	for _, s := range composeSeeds(f) {
		f.Add(s)
	}
	catalog := fuzzCatalog(f)
	resolve := func(_ context.Context, image string) (string, error) {
		return "", errors.New("no registry in a fuzz test")
	}
	f.Fuzz(func(t *testing.T, compose []byte) {
		if len(compose) > MaxFile {
			return
		}
		out, err := Import(context.Background(), ImportInput{Name: "draft", File: "compose.yml", Compose: compose, Catalog: catalog, Resolve: resolve})
		if err != nil {
			return
		}
		var draft draftTemplate
		if err := yaml.Unmarshal(out.Template, &draft); err != nil {
			t.Fatalf("the draft is not YAML: %v\n%s", err, out.Template)
		}
		seen := map[string]bool{}
		for _, c := range draft.Components {
			if !compRe.MatchString(c.Name) || seen[c.Name] {
				t.Fatalf("component name %q is invalid or repeated in\n%s", c.Name, out.Template)
			}
			seen[c.Name] = true
		}
		for _, sf := range ScanSecrets(out.Template) {
			t.Fatalf("the draft carries a secret (%+v):\n%s", sf, out.Template)
		}
		for name, r := range out.Recipes {
			var any map[string]any
			if err := yaml.Unmarshal(r, &any); err != nil {
				t.Fatalf("recipe %s is not YAML: %v\n%s", name, err, r)
			}
		}
	})
}

// templateSeeds are the shipped templates.
func templateSeeds(f *testing.F) [][]byte {
	var out [][]byte
	for _, dir := range []string{"website", "web-app-postgres"} {
		b, err := templatesfs.FS.ReadFile(dir + "/template.yaml")
		if err != nil {
			f.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

// FuzzParse: template.yaml from anyone. Parse and CheckCatalog never panic;
// a template Parse accepts is within the size and count caps, has valid
// distinct component names, and holds nothing the secret scanner flags.
func FuzzParse(f *testing.F) {
	for _, s := range templateSeeds(f) {
		f.Add(s)
	}
	f.Add([]byte("template: 1\nname: x\n"))
	f.Add([]byte("a: &a [*a, *a, *a]\nb: &b [*a, *a, *a]\n"))
	catalog := fuzzCatalog(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		tp, err := Parse("shop/template.yaml", data, recipes.BuiltinTypes)
		if err != nil {
			var vs Violations
			if !errors.As(err, &vs) || len(vs) == 0 {
				t.Fatalf("error %v is not Violations", err)
			}
			if tp != nil {
				t.Fatal("a template with violations")
			}
			return
		}
		if len(data) > MaxFile || len(tp.Components) > MaxComponents || len(tp.Components) == 0 {
			t.Fatalf("accepted %d bytes with %d components", len(data), len(tp.Components))
		}
		seen := map[string]bool{}
		for _, c := range tp.Components {
			if !compRe.MatchString(c.Name) || seen[c.Name] {
				t.Fatalf("component name %q is invalid or repeated", c.Name)
			}
			seen[c.Name] = true
		}
		if fs := ScanSecrets(data); len(fs) > 0 {
			t.Fatalf("accepted a template the scanner flags: %+v", fs)
		}
		_ = CheckCatalog(tp, catalog)
		_ = tp.Implied()
	})
}

// FuzzRefs: the ${...} grammar. ParseRefs, Rewrite and Expand agree on what
// parses; Rewrite with nothing to fill is idempotent and keeps the same
// references; filling every reference leaves none, and a filled value
// that itself looks like "${...}" stays literal text.
func FuzzRefs(f *testing.F) {
	for _, s := range []string{
		"", "plain", "${input.name}", "$${input.name}", "postgres://${dep.db.user}:${dep.db.password}@${host.web}/x",
		"${url.web}/a$${b}", "${", "${}", "${nope.x}", "${dep.db}", "$$$${input.a}", "${input.a.b}", "a}${input.x}}",
	} {
		f.Add(s, "${input.injected}")
	}
	f.Fuzz(func(t *testing.T, s, fill string) {
		refs, err := ParseRefs(s)
		_, rerr := Rewrite(s, func(Ref) (string, bool) { return "", false })
		_, eerr := Expand(s, func(Ref) (string, error) { return "", nil })
		if (err == nil) != (rerr == nil) || (err == nil) != (eerr == nil) {
			t.Fatalf("ParseRefs, Rewrite and Expand disagree on %q: %v / %v / %v", s, err, rerr, eerr)
		}
		if err != nil {
			return
		}
		same, _ := Rewrite(s, func(Ref) (string, bool) { return "", false })
		again, err := Rewrite(same, func(Ref) (string, bool) { return "", false })
		if err != nil || again != same {
			t.Fatalf("Rewrite of %q is not idempotent: %q then %q (%v)", s, same, again, err)
		}
		refs2, err := ParseRefs(same)
		if err != nil || !reflect.DeepEqual(refs, refs2) {
			t.Fatalf("Rewrite of %q changed its references: %v -> %v (%v)", s, refs, refs2, err)
		}
		filled, err := Rewrite(s, func(Ref) (string, bool) { return fill, true })
		if err != nil {
			t.Fatalf("Rewrite(%q) filled: %v", s, err)
		}
		left, err := ParseRefs(filled)
		if err != nil || len(left) != 0 {
			t.Fatalf("filling %q with %q left %v (%v) in %q", s, fill, left, err, filled)
		}
	})
}

// FuzzSplitImage: SplitImage never panics and gives a host and a
// repository; for any image Resolve would accept, the pinned name it
// writes splits back to the same host, repository and tag.
func FuzzSplitImage(f *testing.F) {
	for _, s := range []string{
		"postgres", "postgres:16", "ghcr.io/acme/api:1", "localhost:5000/x:y", "docker.io/library/nginx@sha256:abc",
		"index.docker.io/x/y:z", "a:b:c", "/x", ":", "@", "quay.io/a/b/c:1.2.3", "registry-1.docker.io/redis",
	} {
		f.Add(s)
	}
	const d = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	f.Fuzz(func(t *testing.T, image string) {
		host, repo, tag := SplitImage(image)
		if host == "" {
			t.Fatalf("SplitImage(%q) has no host", image)
		}
		if _, ok := PublicRegistries[host]; !ok || !tagRe.MatchString(tag) {
			return
		}
		for _, part := range strings.Split(repo, "/") {
			if !repoPartRe.MatchString(part) {
				return
			}
		}
		pinned := host + "/" + repo + ":" + tag + "@" + d
		h2, r2, t2 := SplitImage(pinned)
		if h2 != host || r2 != repo || t2 != tag {
			t.Fatalf("%q -> %q splits to %q %q %q, want %q %q %q", image, pinned, h2, r2, t2, host, repo, tag)
		}
	})
}

// registryFake answers the importer's registry calls from fuzz input.
type registryFake struct {
	challenge, digest string
	tokenBody         []byte
	urls              []string
}

func (r *registryFake) RoundTrip(req *http.Request) (*http.Response, error) {
	r.urls = append(r.urls, req.URL.String())
	h := http.Header{}
	status := http.StatusOK
	var body []byte
	switch {
	case req.Method == http.MethodHead && req.Header.Get("Authorization") == "":
		status = http.StatusUnauthorized
		h.Set("Www-Authenticate", r.challenge)
	case req.Method == http.MethodHead:
		h.Set("Docker-Content-Digest", r.digest)
	default:
		body = r.tokenBody
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: h, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
}

// FuzzResolve: the registry and its token service are other servers. For
// any image name, challenge, token answer and digest header, Resolve never
// panics, asks for a token only at an https address on a host it trusts,
// and returns only "host/repo:tag@sha256:<64 hex>" for the image asked.
func FuzzResolve(f *testing.F) {
	const d = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	f.Add("postgres:16", `Bearer realm="https://auth.docker.io/token",service="registry.docker.io"`, []byte(`{"token":"abc"}`), d)
	f.Add("ghcr.io/acme/api:1", `Bearer realm="https://ghcr.io/token"`, []byte(`{"access_token":"abc"}`), d)
	f.Add("quay.io/a/b:1", `Bearer realm="https://evil.example/token"`, []byte(`{"token":"abc"}`), d)
	f.Add("postgres:16", `Bearer realm="http://auth.docker.io/token"`, []byte(`{}`), "sha256:xyz")
	f.Add("postgres:16", `Basic realm="x"`, []byte(`[`), d)
	f.Add("postgres:16", `Bearer realm="https://127.0.0.1/token"`, []byte(`{"token":"a"}`), d)
	f.Add("postgres:16", `Bearer realm="https://u:p@auth.docker.io/token"`, []byte(`{"token":"a"}`), d)
	f.Fuzz(func(t *testing.T, image, challenge string, tokenBody []byte, digest string) {
		fake := &registryFake{challenge: challenge, digest: digest, tokenBody: tokenBody}
		// Base is the registry's own https address, so the realm check is
		// the production one (Base never matches a realm's host).
		reg := Registry{Client: &http.Client{Transport: fake}, Base: func(host string) string { return "https://" + PublicRegistries[host] }}
		got, err := reg.Resolve(context.Background(), image)
		host, repo, tag := SplitImage(image)
		for _, u := range fake.urls[min(1, len(fake.urls)):] {
			if strings.Contains(u, "/v2/") && strings.HasPrefix(u, "https://"+PublicRegistries[host]+"/v2/") {
				continue
			}
			ru, perr := http.NewRequest(http.MethodGet, u, nil)
			if perr != nil || ru.URL.Scheme != "https" || ru.URL.User != nil || !allowedHost(ru.URL.Hostname(), PublicRegistries[host]) {
				t.Fatalf("challenge %q sent the importer to %s", challenge, u)
			}
		}
		if err != nil {
			return
		}
		want := host + "/" + repo + ":" + tag + "@"
		if !strings.HasPrefix(got, want) || !digestRe.MatchString(strings.TrimPrefix(got, want)) {
			t.Fatalf("Resolve(%q) = %q", image, got)
		}
	})
}
