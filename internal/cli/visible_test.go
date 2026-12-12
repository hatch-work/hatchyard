package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// up --visible-days saves it in policy.yaml next to retain_days and gives
// it to the gateway; more days than are kept is refused.
func TestUpVisibleDays(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	if code, _, errOut := run(t, upArgs(dir, "--visible-days", "7")...); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	pol, err := config.LoadPolicy(filepath.Join(dir, "policy.yaml"))
	if err != nil || pol.Audit.RetainDays != 90 || pol.VisibleDays() != 7 {
		t.Fatalf("policy %+v, %v", pol, err)
	}
	if gw, err := config.ParsePolicy(f.gatewayOpts.Policy); err != nil || gw.VisibleDays() != 7 {
		t.Fatalf("gateway policy %+v, %v", gw, err)
	}
	for _, args := range [][]string{
		{"--visible-days", "91"},
		{"--retain-days", "7", "--visible-days", "8"},
		{"--visible-days", "0"},
	} {
		code, _, errOut := run(t, upArgs(t.TempDir(), args...)...)
		if code != 2 || !strings.Contains(errOut, "--visible-days must be a whole number of days from 1 to") {
			t.Fatalf("%v: exit %d; stderr %q", args, code, errOut)
		}
	}
	installed := t.TempDir()
	if err := config.SaveInstall(installed, &config.Install{Domain: "example.com"}); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, upArgs(installed, "--visible-days", "7")...)
	if code != 2 || !strings.Contains(errOut, "run: hatchyard upgrade --visible-days 7") {
		t.Fatalf("installed: exit %d; stderr %q", code, errOut)
	}
}

// upgrade --visible-days rewrites policy.yaml keeping the rest; lowering
// retain_days under the days shown is refused unless both change together.
func TestUpgradeVisibleDays(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	path := filepath.Join(dir, "policy.yaml")
	if err := os.WriteFile(path, []byte(hostedPolicy), 0o600); err != nil {
		t.Fatal(err)
	}
	upgrade := func(args ...string) (int, string, string) {
		return run(t, append([]string{"upgrade", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir}, args...)...)
	}
	code, out, errOut := upgrade("--visible-days", "30")
	if code != 0 || !strings.Contains(errOut, "Tool call records are shown for 30 days") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	saved, _ := os.ReadFile(path)
	pol, err := config.ParsePolicy(saved)
	if err != nil || pol.Audit.RetainDays != 90 || pol.VisibleDays() != 30 || !strings.Contains(string(saved), "# hosted plan") {
		t.Fatalf("saved %q: %+v, %v", saved, pol, err)
	}
	if string(f.gatewayOpts.Policy) != string(saved) {
		t.Fatalf("gateway policy %q", f.gatewayOpts.Policy)
	}
	applied := f.ensureCalls

	// Under the days shown, alone: refused, nothing changed.
	code, _, errOut = upgrade("--retain-days", "7")
	if code != 1 || !strings.Contains(errOut, "would be shown for 30 days but kept only 7") {
		t.Fatalf("lowered alone: exit %d stderr %q", code, errOut)
	}
	if now, _ := os.ReadFile(path); string(now) != string(saved) || f.ensureCalls != applied {
		t.Fatal("a refused upgrade changed something")
	}
	// Both together: fine.
	if code, out, errOut := upgrade("--retain-days", "7", "--visible-days", "7"); code != 0 {
		t.Fatalf("together: exit %d stdout %q stderr %q", code, out, errOut)
	}
	if pol, err := config.LoadPolicy(path); err != nil || pol.Audit.RetainDays != 7 || pol.VisibleDays() != 7 {
		t.Fatalf("together: %+v, %v", pol, err)
	}
	// Refused before anything is read.
	for _, args := range [][]string{{"--visible-days", "0"}, {"--retain-days", "10", "--visible-days", "11"}} {
		if code, _, errOut := upgrade(args...); code != 2 || !strings.Contains(errOut, "--visible-days must be") {
			t.Fatalf("%v: exit %d stderr %q", args, code, errOut)
		}
	}
	if code, _, errOut := run(t, "upgrade", "gitea", "--visible-days", "7", "--config-dir", dir); code != 2 || !strings.Contains(errOut, "--visible-days is for the gateway") {
		t.Fatalf("with a tool: exit %d stderr %q", code, errOut)
	}
}

// A policy request with all three settings is done in one change, even
// when visible_days goes down while retain_days goes up.
func TestAgentPolicyAllThree(t *testing.T) {
	policy := strings.Replace(hostedPolicy, "90", "7", 1) // the hosted plan before: 7 days kept
	h := policyHarness(t, policy)
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"retain_days": "90", "visible_days": "7", "max_size": "medium"})}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	want := "Tool call records are now kept 90 days instead of 7. Apps may now be up to size medium; apps already bigger keep running at their size."
	if len(finals) != 1 || finals[0].State != "done" || finals[0].Message != want {
		t.Fatalf("finals %+v", finals)
	}
	pol, err := config.LoadPolicy(filepath.Join(h.dir, "policy.yaml"))
	if err != nil || pol.Audit.RetainDays != 90 || pol.VisibleDays() != 7 || pol.MaxSize() != "medium" || h.f.ensureCalls != 1 {
		t.Fatalf("policy %+v, %v; %d applies", pol, err, h.f.ensureCalls)
	}
}

// Lowering visible_days alone says so; the same number changes nothing.
func TestAgentPolicyVisibleDays(t *testing.T) {
	h := policyHarness(t, hostedPolicy)
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"visible_days": "7"})}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].State != "done" || finals[0].Message != "Tool call records are now shown for 7 days; older ones are kept but not shown." {
		t.Fatalf("finals %+v", finals)
	}

	h = policyHarness(t, hostedPolicy+"    visible_days: 7\n")
	h.q.pending = []gateway.InstallRequest{policyRequest("p1", map[string]string{"visible_days": "7"})}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if finals := h.q.finalUpdates(); len(finals) != 1 || finals[0].Message != "Already 7 days shown; nothing changed." || h.f.ensureCalls != 0 {
		t.Fatalf("same: finals %+v, %d applies", finals, h.f.ensureCalls)
	}
}

// More days shown than kept is refused: in the request itself before
// anything runs, or against policy.yaml when the request runs.
func TestAgentPolicyVisibleDaysRefused(t *testing.T) {
	for _, tc := range []struct {
		policy string
		set    map[string]string
		want   string
	}{
		{hostedPolicy, map[string]string{"retain_days": "7", "visible_days": "8"}, "Nothing was run."},
		{hostedPolicy, map[string]string{"visible_days": "07"}, "whole number"},
		{hostedPolicy, map[string]string{"visible_days": "91"}, "would be shown for 91 days but kept only 90"},
		{hostedPolicy + "    visible_days: 30\n", map[string]string{"retain_days": "7"}, "would be shown for 30 days but kept only 7"},
	} {
		h := policyHarness(t, tc.policy)
		h.q.pending = []gateway.InstallRequest{policyRequest("p1", tc.set)}
		h.q.wantFinals = 1
		assertRefused(t, h, tc.want)
		if h.f.ensureCalls != 0 {
			t.Fatalf("%v: a refused request touched the gateway", tc.set)
		}
		if saved, _ := os.ReadFile(filepath.Join(h.dir, "policy.yaml")); string(saved) != tc.policy {
			t.Fatalf("%v: policy rewritten: %q", tc.set, saved)
		}
	}
}

// serve reads visible_days from the policy (or --visible-days), refuses
// more days shown than kept, and GET /api/install says both.
func TestServeVisibleDays(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, bytes.Repeat([]byte{8}, 32), 0o600)
	var stdout, stderr bytes.Buffer
	code := Run([]string{"serve", "--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--policy", filepath.Join(dir, "absent.yaml"),
		"--retain-days", "7", "--visible-days", "8", "--listen", "127.0.0.1:0"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "--visible-days must be") {
		t.Fatalf("over: exit=%d stderr=%q", code, stderr.String())
	}
	policy := filepath.Join(dir, "policy.yaml")
	os.WriteFile(policy, []byte("audit:\n  retain_days: 90\n  visible_days: 7\n"), 0o600)
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", sha256Hex("hy_x"))
	addr := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runServeContext(ctx, []string{"--master-key-file", keyFile, "--db", filepath.Join(dir, "g2.db"), "--policy", policy, "--listen", addr}, IO{Stdout: &stdout, Stderr: &stderr})
	}()
	waitForHealth(t, "http://"+addr)
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/install", nil)
	req.Header.Set("Authorization", "Bearer hy_x")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var info gateway.InstallInfo
	json.NewDecoder(resp.Body).Decode(&info)
	resp.Body.Close()
	if resp.StatusCode != 200 || info.RetainDays != 90 || info.VisibleDays != 7 {
		t.Fatalf("%d %+v", resp.StatusCode, info)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
}

// visible_days from the policy file over a --retain-days given to serve
// is lowered to the days kept, with a warning, so the gateway starts.
func TestServeClampsVisibleDaysFromTheFile(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, bytes.Repeat([]byte{8}, 32), 0o600)
	policy := filepath.Join(dir, "policy.yaml")
	os.WriteFile(policy, []byte("audit:\n  retain_days: 90\n  visible_days: 30\n"), 0o600)
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", sha256Hex("hy_x"))
	addr := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runServeContext(ctx, []string{"--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--policy", policy, "--retain-days", "7", "--listen", addr}, IO{Stdout: &stdout, Stderr: &stderr})
	}()
	waitForHealth(t, "http://"+addr)
	// /healthz can answer before the bootstrap key is in place on a busy
	// machine, so ask for the install until it answers 200.
	var info gateway.InstallInfo
	status := 0
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		req, _ := http.NewRequest("GET", "http://"+addr+"/api/install", nil)
		req.Header.Set("Authorization", "Bearer hy_x")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			continue
		}
		status = resp.StatusCode
		if status == http.StatusOK {
			json.NewDecoder(resp.Body).Decode(&info)
		}
		resp.Body.Close()
		if status == http.StatusOK {
			break
		}
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if status != http.StatusOK {
		t.Fatalf("GET /api/install answered %d", status)
	}
	if info.RetainDays != 7 || info.VisibleDays != 7 {
		t.Fatalf("%+v", info)
	}
	if !strings.Contains(stderr.String(), "more than the 7 days kept") {
		t.Fatalf("no warning: %q", stderr.String())
	}
}
