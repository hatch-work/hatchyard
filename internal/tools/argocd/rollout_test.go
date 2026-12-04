package argocd

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

var rolloutNode = map[string]any{"group": "argoproj.io", "version": "v1alpha1", "kind": "Rollout", "name": "site", "namespace": "acme-site"}

func TestDeployAndWaitReportsBlueGreenForARollout(t *testing.T) {
	f, srv := newFake(t, 1)
	f.nodes = []map[string]any{rolloutNode}
	f.manifest = `{"spec":{"strategy":{"blueGreen":{"scaleDownDelaySeconds":900}}}}`
	out, err := deploy(t, srv, deployJSON, 5*time.Second)
	if err != nil || out["blue_green"] != true || !strings.Contains(out["message"].(string), "previous version kept for 15 minutes for instant switch-back") {
		t.Fatalf("out=%v err=%v", out, err)
	}
	_, srv2 := newFake(t, 1)
	out, err = deploy(t, srv2, deployJSON, 5*time.Second)
	if err != nil || out["blue_green"] != nil {
		t.Fatalf("plain deployment: out=%v err=%v", out, err)
	}
}

func TestPromoteAndAbortRunTheRolloutActions(t *testing.T) {
	f, srv := newFake(t, 1)
	f.nodes = []map[string]any{{"group": "apps", "version": "v1", "kind": "Deployment", "name": "x", "namespace": "acme-site"}, rolloutNode}
	for op, want := range map[string]string{"app_promote": "promote-full", "app_abort": "abort"} {
		out, err := invoke(t, srv, op, `{"name":"site"}`)
		if err != nil || out["action"] != want || out["rollout"] != "site" {
			t.Fatalf("%s: out=%v err=%v", op, out, err)
		}
	}
	got := strings.Join(f.actions, " ")
	for _, want := range []string{"promote-full@acme-site/site/Rollout/argoproj.io/v1alpha1", "abort@acme-site/site/Rollout/argoproj.io/v1alpha1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("actions = %v, missing %s", f.actions, want)
		}
	}
}

func TestRolloutOpsValidateAndExplain(t *testing.T) {
	f, srv := newFake(t, 1)
	for _, args := range []string{`{}`, `{"name":"A b"}`, `{"name":"site","rollout":"../x"}`} {
		if _, err := invoke(t, srv, "app_abort", args); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
	if _, err := invoke(t, srv, "app_abort", `{"name":"site"}`); err == nil || !strings.Contains(err.Error(), "no Rollout") {
		t.Fatalf("no rollout: %v", err)
	}
	f.nodes = []map[string]any{rolloutNode, {"group": "argoproj.io", "kind": "Rollout", "name": "other", "namespace": "acme-site"}}
	if _, err := invoke(t, srv, "app_promote", `{"name":"site"}`); err == nil || !strings.Contains(err.Error(), "several Rollouts") {
		t.Fatalf("ambiguous: %v", err)
	}
	if out, err := invoke(t, srv, "app_promote", `{"name":"site","rollout":"other"}`); err != nil || out["rollout"] != "other" {
		t.Fatalf("named: %v %v", out, err)
	}
	if len(f.actions) != 1 || f.actions[0] != "promote-full@acme-site/other/Rollout/argoproj.io/v1alpha1" {
		t.Fatalf("actions = %v", f.actions)
	}
	f.fail = 401
	_, err := invoke(t, srv, "app_abort", `{"name":"site"}`)
	var ue *gateway.UpstreamError
	if !errors.As(err, &ue) || ue.Status != 401 || strings.Contains(ue.Body, "tok-secret") {
		t.Fatalf("401 = %v", err)
	}
}

func TestKeepForReadsTheRolloutsDelay(t *testing.T) {
	f, srv := newFake(t, 1)
	c := &client{exec: &Executor{}, base: srv.URL}
	ref := rolloutRef{Group: "argoproj.io", Version: "v1alpha1", Kind: "Rollout", Name: "site", Namespace: "n"}
	for manifest, want := range map[string]string{
		`{"spec":{"strategy":{"blueGreen":{"scaleDownDelaySeconds":600}}}}`: "10 minutes",
		`{"spec":{"strategy":{"blueGreen":{"scaleDownDelaySeconds":45}}}}`:  "45 seconds",
		`{"spec":{"strategy":{"blueGreen":{}}}}`:                            "30 seconds",
		``:                                                                  "a while (the Rollout's scale-down delay)",
	} {
		f.manifest = manifest
		if got := c.keepFor(context.Background(), "site", ref); got != want {
			t.Errorf("%s: got %q, want %q", manifest, got, want)
		}
	}
}
