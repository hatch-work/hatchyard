package bundles

import (
	"net/url"
	"strings"
	"testing"
)

// FuzzAPIBaseURL: the API description comes from the app's own server, and
// the base URL built from it is where every generated tool call goes, with
// the bundle's secret in a header. Whatever the description says, an
// accepted base URL is https, on exactly the host the description was read
// from, and its path starts with "/" (or is empty).
func FuzzAPIBaseURL(f *testing.F) {
	for _, s := range []string{
		swaggerDoc,
		`{"swagger":"2.0","basePath":"/api/v1"}`,
		`{"swagger":"2.0","basePath":"/api/v1?x=1"}`,
		`{"swagger":"2.0","basePath":".evil.example"}`,
		`{"swagger":"2.0","basePath":"@evil.example"}`,
		`{"swagger":"2.0","basePath":":8443/api"}`,
		`{"openapi":"3.0.3","servers":[{"url":"https://other.example/api/v3"}]}`,
		`{"openapi":"3.0.3","servers":[{"url":"/api/v3"}]}`,
		`{"openapi":"3.0.3","servers":[{"url":"x.evil.example/api"}]}`,
		"openapi: 3.0.3\nservers:\n  - url: /api\n",
		`{}`, ``, `[`,
	} {
		f.Add(s)
	}
	spec, _ := url.Parse("https://git.example.com/swagger.v1.json")
	f.Fuzz(func(t *testing.T, doc string) {
		base, err := apiBaseURL(spec, []byte(doc))
		if err != nil {
			return
		}
		u, perr := url.Parse(base)
		if perr != nil {
			t.Fatalf("base %q does not parse: %v", base, perr)
		}
		if u.Scheme != "https" || u.Host != spec.Host || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			t.Fatalf("description %q gives base %q (host %q), not on %s", doc, base, u.Host, spec.Host)
		}
		rest := strings.TrimPrefix(base, "https://"+spec.Host)
		if rest == base || (rest != "" && rest[0] != '/') {
			t.Fatalf("description %q gives base %q", doc, base)
		}
	})
}
