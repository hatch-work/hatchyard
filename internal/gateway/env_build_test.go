package gateway

import (
	"context"
	"fmt"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// A build of the app's repository is offered the live settings: plain ones
// with their values, secret ones by name only. Other repositories and
// components get none.
func TestBuildSettings(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	a, err := h.g.GetApp(ctx, h.id)
	if err != nil {
		t.Fatal(err)
	}
	repo := h.g.changeAppRepo(a)
	if repo == "" {
		t.Fatal("the app has no repository")
	}
	if got, err := h.g.BuildSettings(ctx, repo, ""); err != nil || len(got) != 0 {
		t.Fatalf("before a save: %+v %v", got, err)
	}
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{
		"API_URL":           {Value: strp("https://api.example.com")},
		"STRIPE_SECRET_KEY": {Value: strp(envSecretValue)},
	}}); err != nil {
		t.Fatal(err)
	}
	got, err := h.g.BuildSettings(ctx, repo, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []BuildSetting{
		{Name: "API_URL", Value: "https://api.example.com", HasValue: true},
		{Name: "STRIPE_SECRET_KEY", Secret: true, HasValue: true},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	noValue(t, "the build's settings", fmt.Sprint(got), envSecretValue)
	if got, err := h.g.BuildSettings(ctx, repo, "web"); err != nil || len(got) != 2 {
		t.Fatalf("by component: %+v %v", got, err)
	}
	for _, c := range [][2]string{{"other/repo", ""}, {repo, "nope"}} {
		if got, err := h.g.BuildSettings(ctx, c[0], c[1]); err != nil || len(got) != 0 {
			t.Fatalf("%v: %+v %v", c, got, err)
		}
	}
}
