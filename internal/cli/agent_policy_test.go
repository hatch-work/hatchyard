package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

const testRunningImage = "ghcr.io/hatch-work/hatchyard:v0.3.6"

// policyRequest is a {kind: policy} request as the gateway hands it out.
func policyRequest(id string, set map[string]string) gateway.InstallRequest {
	r := agentRequest(id, gateway.PolicyAction, gateway.PolicyBundle)
	r.Kind, r.Set = "policy", set
	return r
}

// policyHarness is the agent harness with a policy file and a running
// gateway image.
func policyHarness(t *testing.T, policy string) *agentHarness {
	t.Helper()
	h := newAgentHarness(t, nil)
	if policy != "" {
		if err := os.WriteFile(filepath.Join(h.dir, "policy.yaml"), []byte(policy), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	saved := moveDeps.gatewayImage
	t.Cleanup(func() { moveDeps.gatewayImage = saved })
	moveDeps.gatewayImage = func(ctx context.Context, k *cluster.Kube) (string, error) { return testRunningImage, nil }
	installDeps.gatewaySentryDSN = func(ctx context.Context, k *cluster.Kube) (string, error) {
		return "https://abc@o1.ingest.example.com/42", nil
	}
	return h
}

const hostedPolicy = "# hosted plan\nscans:\n    block_on: high\naudit:\n    retain_days: 90\n"

// The agent rewrites policy.yaml keeping the rest, re-applies the gateway
// with the image and settings it runs, waits for it, and says in plain
// words what changed.
func TestAgentPolicyLowersRetainDays(t *testing.T) {
	h := policyHarness(t, hostedPolicy)
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"retain_days": "7"})}
	h.q.wantFinals = 1
	code, out, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	want := "Tool call records are now kept 7 days; records older than 7 days will be moved to the call archive, as usage metadata only."
	if len(finals) != 1 || finals[0].id != "p1" || finals[0].State != "done" || finals[0].Message != want {
		t.Fatalf("finals %+v", finals)
	}
	saved, err := os.ReadFile(filepath.Join(h.dir, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	pol, err := config.ParsePolicy(saved)
	if err != nil || pol.Audit.RetainDays != 7 || pol.Scans.BlockOn != "high" || !strings.Contains(string(saved), "# hosted plan") {
		t.Fatalf("saved %q: %+v, %v", saved, pol, err)
	}
	o := h.f.gatewayOpts
	if h.f.ensureCalls != 1 || string(o.Policy) != string(saved) || o.Image != testRunningImage || o.SentryDSN == "" || o.Domain != "example.com" {
		t.Fatalf("gateway applied %d times with %+v", h.f.ensureCalls, o)
	}
	if h.f.waitedFor != "https://yard.example.com" {
		t.Fatalf("waited for %q", h.f.waitedFor)
	}
	if !strings.Contains(out, want) {
		t.Fatalf("stdout %q", out)
	}
	assertNoKey(t, out, errOut, finals[0].Message)
}

// Raising it deletes nothing and says so.
func TestAgentPolicyRaisesRetainDays(t *testing.T) {
	h := policyHarness(t, "") // no file yet: the default, 90 days
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"retain_days": "365"})}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].State != "done" || finals[0].Message != "Tool call records are now kept 365 days instead of 90." {
		t.Fatalf("finals %+v", finals)
	}
	pol, err := config.LoadPolicy(filepath.Join(h.dir, "policy.yaml"))
	if err != nil || pol.Audit.RetainDays != 365 || h.f.ensureCalls != 1 {
		t.Fatalf("policy %+v, %v; %d applies", pol, err, h.f.ensureCalls)
	}
}

// The same number changes nothing and restarts nothing.
func TestAgentPolicySameRetainDaysIsANoOp(t *testing.T) {
	policy := strings.Replace(hostedPolicy, "90", "7", 1)
	h := policyHarness(t, policy)
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"retain_days": "7"})}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].State != "done" || finals[0].Message != "Already 7 days; nothing changed." {
		t.Fatalf("finals %+v", finals)
	}
	if h.f.ensureCalls != 0 || h.f.connected {
		t.Fatalf("the gateway was touched: %d applies, connected %v", h.f.ensureCalls, h.f.connected)
	}
	saved, _ := os.ReadFile(filepath.Join(h.dir, "policy.yaml"))
	if string(saved) != policy {
		t.Fatalf("policy rewritten: %q", saved)
	}
}

// The gateway is away while its new pod starts: the agent keeps trying
// its report past the usual five tries, and the request ends done.
func TestAgentPolicyReportsAfterTheGatewayRestarts(t *testing.T) {
	h := policyHarness(t, hostedPolicy)
	inner := installDeps.ensureGateway
	installDeps.ensureGateway = func(ctx context.Context, k *cluster.Kube, o cluster.GatewayOpts) (string, bool, error) {
		h.q.mu.Lock()
		h.q.downReports = 8 // more than agentReportTries
		h.q.mu.Unlock()
		return inner(ctx, k, o)
	}
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"retain_days": "7"})}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].State != "done" || !strings.Contains(finals[0].Message, "kept 7 days") {
		t.Fatalf("finals %+v", finals)
	}
	h.q.mu.Lock()
	down := h.q.downSeen
	h.q.mu.Unlock()
	if down != 8 {
		t.Fatalf("%d reports met the restarting gateway, want 8", down)
	}
	// The waits are bounded: they back off to a minute each.
	h.mu.Lock()
	var total time.Duration
	for _, d := range h.sleeps {
		if d > agentBackoffMax {
			t.Fatalf("waited %v at once", d)
		}
		total += d
	}
	h.mu.Unlock()
	if total > agentRestartPatience+agentBackoffMax {
		t.Fatalf("waited %v in all", total)
	}
}

// A gateway that never comes back does not hold the agent: it gives up
// once the waits pass agentRestartPatience, and says so.
func TestAgentPolicyReportGivesUpInBoundedTime(t *testing.T) {
	h := policyHarness(t, hostedPolicy)
	inner := installDeps.ensureGateway
	installDeps.ensureGateway = func(ctx context.Context, k *cluster.Kube, o cluster.GatewayOpts) (string, bool, error) {
		h.q.mu.Lock()
		h.q.downReports = 1000
		h.q.mu.Unlock()
		return inner(ctx, k, o)
	}
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"retain_days": "7"})}
	h.q.stopAfterNext = 2 // the next poll after the request stops the agent
	_, _, errOut := h.run(t)
	if !strings.Contains(errOut, "could not report request p1 as done") || !strings.Contains(errOut, "acknowledged without running again") {
		t.Fatalf("stderr %q", errOut)
	}
	h.mu.Lock()
	var total time.Duration
	for _, d := range h.sleeps {
		total += d
	}
	h.mu.Unlock()
	if total < agentRestartPatience || total > agentRestartPatience+agentBackoffMax {
		t.Fatalf("waited %v in all", total)
	}
	b, _ := os.ReadFile(filepath.Join(h.dir, "agent-done.json"))
	if !strings.Contains(string(b), `"p1"`) {
		t.Fatalf("p1 not recorded: %q", b)
	}
}

// The agent checks the request as the gateway does, and refuses anything
// else without touching the policy or the gateway.
func TestAgentPolicyRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		req  func() gateway.InstallRequest
		want string
	}{
		"zero":       {func() gateway.InstallRequest { return policyRequest("p1", map[string]string{"retain_days": "0"}) }, "from 1 to 3650"},
		"too many":   {func() gateway.InstallRequest { return policyRequest("p1", map[string]string{"retain_days": "3651"}) }, "from 1 to 3650"},
		"not number": {func() gateway.InstallRequest { return policyRequest("p1", map[string]string{"retain_days": "07"}) }, "whole number"},
		"extra key": {func() gateway.InstallRequest {
			return policyRequest("p1", map[string]string{"retain_days": "7", "block_on": "low"})
		}, "takes only retain_days"},
		"action": {func() gateway.InstallRequest {
			r := policyRequest("p1", map[string]string{"retain_days": "7"})
			r.Action = "add"
			return r
		}, `The action "add" is not one a policy request has`},
		"app": {func() gateway.InstallRequest {
			r := policyRequest("p1", map[string]string{"retain_days": "7"})
			r.App = "0123456789abcdef0123456789abcdef"
			return r
		}, "and nothing else"},
		"bundle": {func() gateway.InstallRequest {
			r := policyRequest("p1", map[string]string{"retain_days": "7"})
			r.Bundle = "gitea"
			return r
		}, "and nothing else"},
	} {
		t.Run(name, func(t *testing.T) {
			h := policyHarness(t, hostedPolicy)
			h.q.pending = []gateway.InstallRequest{tc.req()}
			h.q.wantFinals = 1
			assertRefused(t, h, tc.want)
			if h.f.ensureCalls != 0 || h.f.connected {
				t.Fatal("a refused request touched the gateway")
			}
			saved, _ := os.ReadFile(filepath.Join(h.dir, "policy.yaml"))
			if string(saved) != hostedPolicy {
				t.Fatalf("policy rewritten: %q", saved)
			}
		})
	}
}

// Another hatchyard command holding the installer lock fails the request
// plainly, as for other kinds, and changes nothing.
func TestAgentPolicyLockBusy(t *testing.T) {
	h := policyHarness(t, hostedPolicy)
	unlock, err := fileLock(h.dir)(bundles.InstallLock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"retain_days": "7"})}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].State != "failed" || !strings.Contains(finals[0].Message, "another hatchyard command is running") {
		t.Fatalf("finals %+v", finals)
	}
	if h.f.ensureCalls != 0 {
		t.Fatal("the gateway was touched")
	}
}

// max_size is saved as apps.max_size, alone or with retain_days, and the
// gateway restarts with it; the message says what changed.
func TestAgentPolicySetsMaxSize(t *testing.T) {
	h := policyHarness(t, hostedPolicy)
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"max_size": "small", "retain_days": "7"})}
	h.q.wantFinals = 1
	code, out, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	want := "Tool call records are now kept 7 days; records older than 7 days will be moved to the call archive, as usage metadata only. Apps may now be up to size small; apps already bigger keep running at their size."
	if len(finals) != 1 || finals[0].State != "done" || finals[0].Message != want {
		t.Fatalf("finals %+v", finals)
	}
	saved, _ := os.ReadFile(filepath.Join(h.dir, "policy.yaml"))
	pol, err := config.ParsePolicy(saved)
	if err != nil || pol.Apps.MaxSize != "small" || pol.Audit.RetainDays != 7 || !strings.Contains(string(saved), "# hosted plan") {
		t.Fatalf("saved %q: %+v, %v", saved, pol, err)
	}
	if h.f.ensureCalls != 1 || string(h.f.gatewayOpts.Policy) != string(saved) {
		t.Fatalf("gateway applied %d times", h.f.ensureCalls)
	}
	if !strings.Contains(out, "Saved apps.max_size: small") {
		t.Fatalf("stdout %q", out)
	}
}

// Raising max_size says so; the same size, or large on a policy without
// one, changes nothing and restarts nothing.
func TestAgentPolicyMaxSizeRaiseAndNoOp(t *testing.T) {
	h := policyHarness(t, hostedPolicy+"apps:\n    max_size: small\n")
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"max_size": "large"})}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].Message != "Apps may now be up to size large instead of small." || h.f.ensureCalls != 1 {
		t.Fatalf("finals %+v, %d applies", finals, h.f.ensureCalls)
	}

	for _, policy := range []string{hostedPolicy, hostedPolicy + "apps:\n    max_size: large\n"} {
		h := policyHarness(t, policy)
		h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"max_size": "large", "retain_days": "90"})}
		h.q.wantFinals = 1
		if code, _, errOut := h.run(t); code != 0 {
			t.Fatalf("exit %d; stderr %q", code, errOut)
		}
		finals := h.q.finalUpdates()
		if len(finals) != 1 || finals[0].Message != "Already 90 days and apps up to size large; nothing changed." {
			t.Fatalf("finals %+v", finals)
		}
		if h.f.ensureCalls != 0 || h.f.connected {
			t.Fatal("the gateway was touched")
		}
		if saved, _ := os.ReadFile(filepath.Join(h.dir, "policy.yaml")); string(saved) != policy {
			t.Fatalf("policy rewritten: %q", saved)
		}
	}
}

// A bad max_size is refused without touching the policy or the gateway.
func TestAgentPolicyMaxSizeRefused(t *testing.T) {
	for _, set := range []map[string]string{{"max_size": "huge"}, {"max_size": ""}, {"max_size": "small", "retain_days": "0"}, {}} {
		h := policyHarness(t, hostedPolicy)
		h.q.pending = []gateway.InstallRequest{policyRequest("p1", set)}
		h.q.wantFinals = 1
		assertRefused(t, h, "Nothing was run.")
		if h.f.ensureCalls != 0 || h.f.connected {
			t.Fatalf("%v: a refused request touched the gateway", set)
		}
		if saved, _ := os.ReadFile(filepath.Join(h.dir, "policy.yaml")); string(saved) != hostedPolicy {
			t.Fatalf("%v: policy rewritten: %q", set, saved)
		}
	}
}
