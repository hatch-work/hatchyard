package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registryauth"
)

const (
	testRegistrySeed = "Seed0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWX"
	testRegistryPull = "PullPassword0123456789abcdef"
)

func TestRegistryTokens(t *testing.T) {
	h := newAPIHarness(t)
	body := RegistryTokenRequest{Repository: "team/app", Actions: []string{"push", "pull"}, TTLSeconds: 600}

	ctx := context.Background()
	h.g.secrets.Put(ctx, registryauth.Bundle, registryauth.SeedSecret, []byte(testRegistrySeed))
	h.g.secrets.Put(ctx, registryauth.Bundle, registryauth.PullPasswordSecret, []byte(testRegistryPull))

	// The seed is reserved: no route returns or replaces it.
	for _, m := range []string{"GET", "PUT", "DELETE"} {
		if code, _, raw := h.do(t, h.operator, m, "/api/secrets/registry/token-seed", map[string]string{"value": "x"}); code != http.StatusForbidden {
			t.Errorf("%s seed: %d %s", m, code, raw)
		}
	}
	if v, _ := h.g.secrets.Get(ctx, registryauth.Bundle, registryauth.SeedSecret); string(v) != testRegistrySeed {
		t.Error("the seed was changed through the API")
	}
	// The certificate is handed out instead.
	code, m, _ := h.do(t, h.operator, "GET", "/api/registry/cert", nil)
	want, _ := registryauth.CertPEM(testRegistrySeed)
	if code != 200 || m["cert"] != want {
		t.Errorf("cert: %d", code)
	}

	code, m, raw := h.do(t, h.operator, "POST", "/api/registry/tokens", body)
	if code != 200 {
		t.Fatalf("status %d: %s", code, raw)
	}
	v, err := registryauth.Verify(testRegistrySeed, m["token"].(string), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Access) != 1 || v.Access[0].Name != "team/app" || len(v.Access[0].Actions) != 2 || time.Until(v.Expires) > 11*time.Minute {
		t.Errorf("token = %+v", v)
	}

	for _, bad := range []RegistryTokenRequest{
		{Repository: "team/app", Actions: []string{"delete"}, TTLSeconds: 60},
		{Repository: "team/app", Actions: []string{"*"}, TTLSeconds: 60},
		{Repository: "app", Actions: []string{"pull"}, TTLSeconds: 60},
		{Repository: "team/app", Actions: []string{"pull"}, TTLSeconds: 86400},
		{Repository: "team/app", TTLSeconds: 60},
	} {
		if code, _, _ := h.do(t, h.operator, "POST", "/api/registry/tokens", bad); code != http.StatusBadRequest {
			t.Errorf("%+v: status %d", bad, code)
		}
	}
	if code, _, _ := h.do(t, h.reader, "POST", "/api/registry/tokens", body); code != http.StatusForbidden {
		t.Errorf("a non-operator key minted a token: %d", code)
	}

	// The realm: the pull user gets pull only, with no gateway key.
	req, _ := http.NewRequest("GET", h.srv.URL+registryauth.TokenPath+"?service="+registryauth.Service+"&scope=repository:team/app:pull,push", nil)
	req.SetBasicAuth(registryauth.PullUser, testRegistryPull)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Token string }
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 {
		t.Fatalf("realm status %d", resp.StatusCode)
	}
	v, err = registryauth.Verify(testRegistrySeed, out.Token, time.Now())
	if err != nil || len(v.Access) != 1 || len(v.Access[0].Actions) != 1 || v.Access[0].Actions[0] != "pull" {
		t.Errorf("realm token = %+v, %v", v, err)
	}
	req.SetBasicAuth(registryauth.PullUser, "wrong")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong password: %d", resp2.StatusCode)
	}
}

func TestBuildTokensNeedTheRegistryPushGrant(t *testing.T) {
	h := newAPIHarness(t)
	ctx := context.Background()
	h.g.secrets.Put(ctx, registryauth.Bundle, registryauth.SeedSecret, []byte(testRegistrySeed))
	if err := h.g.RegisterBundle(ctx, Bundle{Name: "registry", Scopes: map[string][]string{"push": {}}, GrantOnly: []string{"push"}}); err != nil {
		t.Fatal(err)
	}
	ci, _, err := h.g.CreateKey(ctx, "registry-ci", []string{RegistryPushGrant})
	if err != nil {
		t.Fatal(err)
	}
	body := RegistryTokenRequest{Repository: "acme/site", Actions: []string{"push", "pull"}, TTLSeconds: 2700, Subject: "someone-else"}
	code, m, raw := h.do(t, ci, "POST", "/api/registry/build-tokens", body)
	if code != 200 {
		t.Fatalf("status %d: %s", code, raw)
	}
	v, err := registryauth.Verify(testRegistrySeed, m["token"].(string), time.Now())
	if err != nil || len(v.Access) != 1 || v.Access[0].Name != "acme/site" || len(v.Access[0].Actions) != 2 || time.Until(v.Expires) > 46*time.Minute {
		t.Fatalf("token = %+v, %v", v, err)
	}
	for _, bad := range []RegistryTokenRequest{
		{Repository: "acme/site", Actions: []string{"push"}, TTLSeconds: 60},
		{Repository: "acme/site", Actions: []string{"pull", "delete"}, TTLSeconds: 60},
		{Repository: "acme/site", Actions: []string{"pull"}, TTLSeconds: 7200},
		{Repository: "site", Actions: []string{"pull"}, TTLSeconds: 60},
	} {
		if code, _, _ := h.do(t, ci, "POST", "/api/registry/build-tokens", bad); code != http.StatusBadRequest {
			t.Errorf("%+v: status %d", bad, code)
		}
	}
	// The grant opens this route only: not the operator token route, and a
	// key without it gets nothing here.
	if code, _, _ := h.do(t, ci, "POST", "/api/registry/tokens", body); code != http.StatusForbidden {
		t.Errorf("the CI key reached the operator route: %d", code)
	}
	if code, _, _ := h.do(t, h.reader, "POST", "/api/registry/build-tokens", body); code != http.StatusForbidden {
		t.Errorf("a key without the grant got a token: %d", code)
	}
}
