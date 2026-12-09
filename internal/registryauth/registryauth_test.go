package registryauth

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testSeed = "Seed0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWX"

func TestCertIsDeterministic(t *testing.T) {
	a, err := CertPEM(testSeed)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := CertPEM(testSeed)
	if a != b {
		t.Error("the same seed gave two certificates; a re-render would restart the registry")
	}
	c, _ := CertPEM(testSeed + "x")
	if a == c {
		t.Error("two seeds gave one certificate")
	}
}

// The token verifies the way distribution's token auth does: the x5c
// certificate chains to the rootcertbundle (any key usage), and its key
// signed the token.
func TestTokenVerifiesLikeTheRegistry(t *testing.T) {
	now := time.Now()
	tok, err := Issue(testSeed, "build", []Access{{Type: "repository", Name: "team/app", Actions: []string{"pull", "push"}}}, 10*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, _ := CertPEM(testSeed)
	block, _ := pem.Decode([]byte(certPEM))
	root, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	hdrRaw, _ := base64.RawURLEncoding.DecodeString(parts[0])
	var hdr struct {
		Alg string   `json:"alg"`
		X5c []string `json:"x5c"`
	}
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil || hdr.Alg != "EdDSA" || len(hdr.X5c) != 1 {
		t.Fatalf("header = %s", hdrRaw)
	}
	der, _ := base64.StdEncoding.DecodeString(hdr.X5c[0])
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		t.Fatalf("the x5c certificate does not chain to the root: %v", err)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	if !ed25519.Verify(leaf.PublicKey.(ed25519.PublicKey), []byte(parts[0]+"."+parts[1]), sig) {
		t.Fatal("the signature does not verify with the x5c key")
	}
	v, err := Verify(testSeed, tok, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []Access{{Type: "repository", Name: "team/app", Actions: []string{"pull", "push"}}}
	if v.Subject != "build" || !reflect.DeepEqual(v.Access, want) {
		t.Errorf("verified = %+v", v)
	}
	if _, err := Verify(testSeed, tok, now.Add(11*time.Minute)); err == nil {
		t.Error("an expired token verified")
	}
	if _, err := Verify(testSeed+"x", tok, now); err == nil {
		t.Error("another key verified the token")
	}
}

func TestIssueRefuses(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		seed string
		a    []Access
		ttl  time.Duration
	}{
		{"short", nil, time.Minute},
		{testSeed, nil, 3 * time.Hour},
		{testSeed, []Access{{Type: "repository", Name: "team/app", Actions: []string{"delete"}}}, time.Minute},
		{testSeed, []Access{{Type: "repository", Name: "team/app", Actions: []string{"*"}}}, time.Minute},
		{testSeed, []Access{{Type: "registry", Name: "catalog", Actions: []string{"*"}}}, time.Minute},
		{testSeed, []Access{{Type: "repository", Name: "app", Actions: []string{"pull"}}}, time.Minute},
		{testSeed, []Access{{Type: "repository", Name: "team/app/extra", Actions: []string{"pull"}}}, time.Minute},
		{testSeed, []Access{{Type: "repository", Name: "Team/App", Actions: []string{"pull"}}}, time.Minute},
	} {
		if _, err := Issue(c.seed, "x", c.a, c.ttl, now); err == nil {
			t.Errorf("%+v issued", c)
		}
	}
}

func TestPullScopes(t *testing.T) {
	got := PullScopes([]string{
		"repository:team/app:pull,push",
		"repository:team/other:push",
		"repository:team/three:pull registry:catalog:*",
		"repository:../x:pull",
		"repository:team/app:delete,pull,*",
	})
	want := []Access{
		{Type: "repository", Name: "team/app", Actions: []string{"pull"}},
		{Type: "repository", Name: "team/three", Actions: []string{"pull"}},
		{Type: "repository", Name: "team/app", Actions: []string{"pull"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestHandler(t *testing.T) {
	const pw = "PullPassword0123456789abcdef"
	refused := 0
	h := &Handler{
		Secret: func(_ context.Context, name string) ([]byte, error) {
			switch name {
			case SeedSecret:
				return []byte(testSeed), nil
			case PullPasswordSecret:
				return []byte(pw), nil
			}
			return nil, errors.New("no such secret")
		},
		Refused: func(*http.Request, string) { refused++ },
	}
	get := func(user, pass, query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", TokenPath+"?"+query, nil)
		if user != "" {
			r.SetBasicAuth(user, pass)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	q := "service=" + Service + "&scope=repository:team/app:pull,push"
	if w := get("pull", pw, q); w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	} else {
		var out struct{ Token string }
		json.NewDecoder(w.Body).Decode(&out)
		v, err := Verify(testSeed, out.Token, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(v.Access) != 1 || !reflect.DeepEqual(v.Access[0].Actions, []string{"pull"}) {
			t.Errorf("the pull user got %+v", v.Access)
		}
	}
	for _, c := range []struct {
		user, pass, query string
		code              int
	}{
		{"pull", "wrong", q, 401},
		{"push", pw, q, 401},
		{"", "", q, 401},
		{"pull", pw, "service=other&scope=repository:team/app:pull", 400},
	} {
		if w := get(c.user, c.pass, c.query); w.Code != c.code {
			t.Errorf("%+v: status %d", c, w.Code)
		}
	}
	if refused != 4 {
		t.Errorf("refused %d, want 4 audited", refused)
	}
}

func TestValidRepository(t *testing.T) {
	for _, ok := range []string{"yard/site", "yard/site--c-web", "a.b/c__d", "team/app-1"} {
		if !ValidRepository(ok) {
			t.Errorf("%s refused", ok)
		}
	}
	for _, bad := range []string{"site", "a/b/c", "Yard/site", "yard/-site", "yard/site-", "yard/a___b", "yard/a..b", "yard/site:1"} {
		if ValidRepository(bad) {
			t.Errorf("%s accepted", bad)
		}
	}
}
