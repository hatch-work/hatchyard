package cli

import (
	"slices"
	"strings"
	"testing"
)

// An ordinary upgrade asks only to keep the private network up to date:
// it never turns it on, so Traefik is not restarted for it.
func TestUpgradeKeepsPrivateNetworkWithoutTurningItOn(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if !slices.Equal(f.privateNet, []bool{false}) {
		t.Fatalf("private network steps %v, want one that does not turn it on", f.privateNet)
	}
}

func TestUpgradePrivateNetworkTurnsItOn(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	code, _, errOut := run(t, "upgrade", "--private-network", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if !slices.Equal(f.privateNet, []bool{true}) {
		t.Fatalf("private network steps %v", f.privateNet)
	}
}

func TestUpgradePrivateNetworkRefusals(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	code, _, errOut := run(t, "upgrade", "gitea", "--private-network", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "without a tool name") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	// Not Hatchyard's k3s: refused before anything changes.
	dir = t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut = run(t, "upgrade", "--private-network", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "k3s") || f.ensureCalls != 0 || len(f.privateNet) != 0 {
		t.Fatalf("exit %d ensure %d steps %v stderr %q", code, f.ensureCalls, f.privateNet, errOut)
	}
}

func TestUpgradePrivateNetworkFailureSaysHowToRetry(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	f.privateNetErr = errTest("the tunnel's key could not be saved")
	code, _, errOut := run(t, "upgrade", "--private-network", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "hatchyard upgrade --private-network") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }

// A fresh setup gets the private network at install.
func TestUpFreshSetsUpPrivateNetwork(t *testing.T) {
	f := installFakeUp(t)
	code, _, errOut := run(t, upArgs(t.TempDir())...)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if !slices.Equal(f.privateNet, []bool{true}) {
		t.Fatalf("private network steps %v", f.privateNet)
	}
}
