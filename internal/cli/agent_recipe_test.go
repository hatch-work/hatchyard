package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/engine"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

const (
	testAppID       = "0123456789abcdef0123456789abcdef"
	fakeAgentKeyVal = "hy_AGENTKEYagentkeyAGENTKEYagentkey0123456789"
)

type fakeRunner struct {
	got []gateway.InstallRequest
	res engine.Result
	err error
	log func(string)
}

func (f *fakeRunner) Run(ctx context.Context, req gateway.InstallRequest) (engine.Result, error) {
	f.got = append(f.got, req)
	f.log("Applying status (uptime-kuma 2.5.13)… with " + fakeAgentKeyVal)
	return f.res, f.err
}

func recipeRequest(id, action string) gateway.InstallRequest {
	return gateway.InstallRequest{ID: id, InstallID: testInstallID, Nonce: "n-" + id, Kind: "recipe", Action: action, App: testAppID,
		Recipe: "uptime-kuma@2.5.13", Set: map[string]string{}, CreatedAt: time.Now()}
}

func useFakeRunner(t *testing.T, f *fakeRunner) *[]string {
	t.Helper()
	saved := newRecipeRunner
	t.Cleanup(func() { newRecipeRunner = saved })
	var keys []string
	newRecipeRunner = func(cfg *config.Install, opKey, agentKey string, log func(string)) (recipeRunner, error) {
		keys = append(keys, opKey, agentKey)
		f.log = log
		return f, nil
	}
	return &keys
}

func TestAgentRunsARecipeRequest(t *testing.T) {
	h := newAgentHarness(t, nil)
	if err := os.WriteFile(filepath.Join(h.dir, agentKeyFile), []byte(fakeAgentKeyVal+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{res: engine.Result{URLs: []string{"https://status.example.com"}}}
	keys := useFakeRunner(t, f)
	h.q.pending = []gateway.InstallRequest{recipeRequest("r1", "add")}
	h.q.wantFinals = 1
	code, out, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if len(f.got) != 1 || f.got[0].App != testAppID {
		t.Fatalf("runner got %+v", f.got)
	}
	if k := *keys; len(k) != 2 || k[0] != fakeOperatorKey || k[1] != fakeAgentKeyVal {
		t.Fatal("the runner did not get both keys")
	}
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].State != "done" || !strings.Contains(finals[0].Message, "https://status.example.com") {
		t.Fatalf("finals %+v", finals)
	}
	for _, s := range []string{out, errOut, finals[0].Message} {
		if strings.Contains(s, fakeAgentKeyVal) {
			t.Fatalf("the agent key was shown: %q", s)
		}
	}
	assertNoKey(t, out, errOut)
	if len(h.f.ops.calls) != 0 {
		t.Fatalf("bundle installer called: %v", h.f.ops.calls)
	}
}

func TestAgentRunsPublishAndSaysWhenAnAppStaysPrivate(t *testing.T) {
	h := newAgentHarness(t, nil)
	os.WriteFile(filepath.Join(h.dir, agentKeyFile), []byte(fakeAgentKeyVal), 0o600)
	f := &fakeRunner{res: engine.Result{Private: true}}
	useFakeRunner(t, f)
	h.q.pending = []gateway.InstallRequest{recipeRequest("r1", "add"), recipeRequest("r2", "publish")}
	h.q.wantFinals = 2
	h.run(t)
	finals := h.q.finalUpdates()
	if len(finals) != 2 || finals[0].State != "done" || !strings.Contains(finals[0].Message, "stays private") {
		t.Fatalf("finals %+v", finals)
	}
	if len(f.got) != 2 || f.got[1].Action != "publish" {
		t.Fatalf("runner got %+v", f.got)
	}
}

func TestAgentRecipeFailureIsReported(t *testing.T) {
	h := newAgentHarness(t, nil)
	os.WriteFile(filepath.Join(h.dir, agentKeyFile), []byte(fakeAgentKeyVal), 0o600)
	useFakeRunner(t, &fakeRunner{err: errors.New("status.example.com is already served by another app or tool")})
	h.q.pending = []gateway.InstallRequest{recipeRequest("r1", "add")}
	h.q.wantFinals = 1
	h.run(t)
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].State != "failed" || !strings.Contains(finals[0].Message, "already served") {
		t.Fatalf("finals %+v", finals)
	}
}

func TestAgentRecipeNeedsTheAgentKey(t *testing.T) {
	h := newAgentHarness(t, nil)
	t.Setenv("HATCHYARD_AGENT_KEY", "")
	f := &fakeRunner{}
	useFakeRunner(t, f)
	h.q.pending = []gateway.InstallRequest{recipeRequest("r1", "add")}
	h.q.wantFinals = 1
	h.run(t)
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].State != "failed" || !strings.Contains(finals[0].Message, "no agent key") || !strings.Contains(finals[0].Message, "hatchyard upgrade") {
		t.Fatalf("finals %+v", finals)
	}
	if len(f.got) != 0 {
		t.Fatal("ran without the agent key")
	}
}

func TestAgentRefusesBadRecipeRequests(t *testing.T) {
	bad := recipeRequest("r1", "add")
	bad.App = "../../etc"
	withSet := recipeRequest("r2", "add")
	withSet.Set = map[string]string{"x": "y"}
	purge := recipeRequest("r3", "add")
	purge.Purge = true
	kind := recipeRequest("r4", "add")
	kind.Kind = "helm"
	h := newAgentHarness(t, nil)
	os.WriteFile(filepath.Join(h.dir, agentKeyFile), []byte(fakeAgentKeyVal), 0o600)
	f := &fakeRunner{}
	useFakeRunner(t, f)
	h.q.pending = []gateway.InstallRequest{bad, withSet, purge, kind}
	h.q.wantFinals = 4
	h.run(t)
	finals := h.q.finalUpdates()
	if len(finals) != 4 {
		t.Fatalf("finals %+v", finals)
	}
	for _, f := range finals {
		if f.State != "failed" || !strings.Contains(f.Message, "nothing was run") && !strings.Contains(f.Message, "Nothing was run") {
			t.Fatalf("final %+v", f)
		}
	}
	if len(f.got) != 0 {
		t.Fatal("a refused request ran")
	}
}
