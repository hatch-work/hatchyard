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

	// Before the registry is installed there is no seed.
	if code, _, _ := h.do(t, h.operator, "POST", "/api/registry/tokens", body); code != http.StatusConflict {
		t.Errorf("no seed: status %d", code)
	}
	ctx := context.Background()
	h.g.secrets.Put(ctx, registryauth.Bundle, registryauth.SeedSecret, []byte(testRegistrySeed))
	h.g.secrets.Put(ctx, registryauth.Bundle, registryauth.PullPasswordSecret, []byte(testRegistryPull))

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
