package cli

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

func sampleCalls() []gateway.Call {
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	return []gateway.Call{
		{At: at, KeyName: "claude", Tool: "gitea_list_repos", Status: gateway.Status("ok")},
		{At: at.Add(-time.Minute), KeyName: "claude", Tool: "gitea_create_issue", Status: gateway.Status("refused")},
	}
}

func TestStatusAllHealthy(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, twoBundles())
	f.gw.calls = sampleCalls()
	code, out, errOut := run(t, "status", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d, stdout %q stderr %q", code, out, errOut)
	}
	for _, want := range []string{
		"BUILDING BLOCK", "VERSION", "HOST", "HEALTH",
		"gitea", "1.22.6", "gitea.example.com", "healthy",
		"argocd", "3.1.0", "argocd.example.com",
		"Gateway: https://yard.example.com healthy",
		"TIME", "CLIENT", "TOOL", "RESULT",
		"gitea_list_repos", "refused",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, out)
		}
	}
	if f.gw.filter.Limit != 5 {
		t.Fatalf("calls asked with %+v, want Limit 5", f.gw.filter)
	}
	if strings.Index(out, "argocd") > strings.Index(out, "gitea ") {
		t.Fatalf("rows not sorted:\n%s", out)
	}
	if f.connected {
		t.Fatal("status connected to the cluster; it only needs the web addresses")
	}
	assertNoKey(t, out, errOut)
}

func TestStatusPartialFailureStillPrints(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, twoBundles())
	f.ops.health["gitea"] = &bundles.NotAnsweringError{Bundle: "gitea", Host: "gitea.example.com"}
	f.gw.healthErr = errors.New("the gateway could not be reached: connection refused")
	f.gw.callsErr = errors.New("connection refused")
	code, out, errOut := run(t, "status", "--config-dir", dir)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	for _, want := range []string{
		"argocd", "healthy",
		"gitea", "does not answer at https://gitea.example.com",
		"Gateway: https://yard.example.com the gateway could not be reached: connection refused",
		"the gateway could not list recent calls: connection refused",
		"public IP address",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout lacks %q:\n%s\nstderr %s", want, out, errOut)
		}
	}
	assertNoKey(t, out, errOut)
}

func TestStatusNothingInstalled(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{})
	code, out, _ := run(t, "status", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "No tools installed yet. Add one with: hatchyard add gitea") || !strings.Contains(out, "No calls yet.") {
		t.Fatalf("exit %d stdout %q", code, out)
	}
}

func TestStatusCallsFailureHint(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, twoBundles())
	f.gw.callsErr = errors.New("the gateway answered 503")
	code, out, _ := run(t, "status", "--config-dir", dir)
	if code != 1 || !strings.Contains(out, "the gateway could not list recent calls: the gateway answered 503") {
		t.Fatalf("exit %d stdout %q", code, out)
	}
	if strings.Contains(out, "public IP") {
		t.Fatalf("a calls failure got the DNS hint: %q", out)
	}
}
