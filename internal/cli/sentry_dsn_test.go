package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

const keepDSN = "https://abc123@o1.ingest.example.com/42"

func TestAgentUnitHasNoDSN(t *testing.T) {
	u := agentUnit("/usr/local/bin/hatchyard", "/etc/hatchyard")
	if strings.Contains(u, "SENTRY") || strings.Contains(u, keepDSN) {
		t.Fatalf("the unit holds the DSN:\n%s", u)
	}
	if !strings.Contains(u, "\nEnvironmentFile=-"+systemdArg(filepath.Join("/etc/hatchyard", "agent.env"))+"\n") {
		t.Fatalf("the unit does not read the env file:\n%s", u)
	}
}

// agent install writes the DSN to a root-only env file, not to the unit.
func TestAgentInstallWritesDSNToEnvFile(t *testing.T) {
	_, unit := installFakeSystemd(t, "linux", 0)
	dir := t.TempDir()
	writeK3sInstall(t, dir)
	t.Setenv("HATCHYARD_SENTRY_DSN", keepDSN)
	if code, _, errOut := run(t, "agent", "install", "--config-dir", dir); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, err := os.ReadFile(filepath.Join(dir, "agent.env"))
	if err != nil || string(b) != "HATCHYARD_SENTRY_DSN="+keepDSN+"\n" {
		t.Fatalf("env file %q, %v", b, err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "agent.env")); fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("env file mode %v", fi.Mode())
	}
	u, _ := os.ReadFile(unit)
	if strings.Contains(string(u), "abc123") {
		t.Fatal("the unit holds the DSN")
	}
}

// Unset keeps the DSN the agent has; set but empty turns reporting off.
func TestAgentInstallKeepsOrRemovesDSN(t *testing.T) {
	s, _ := installFakeSystemd(t, "linux", 0)
	dir := t.TempDir()
	writeK3sInstall(t, dir)
	envFile := filepath.Join(dir, "agent.env")
	t.Setenv("HATCHYARD_SENTRY_DSN", keepDSN)
	run(t, "agent", "install", "--config-dir", dir)

	unsetDSN(t)
	if code, _, errOut := run(t, "agent", "install", "--config-dir", dir); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if b, _ := os.ReadFile(envFile); string(b) != "HATCHYARD_SENTRY_DSN="+keepDSN+"\n" {
		t.Fatalf("a rerun without the variable dropped the DSN: %q", b)
	}

	t.Setenv("HATCHYARD_SENTRY_DSN", "")
	s.argv = nil
	if code, _, errOut := run(t, "agent", "install", "--config-dir", dir); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if fileExists(envFile) {
		t.Fatal("an empty HATCHYARD_SENTRY_DSN did not turn reporting off")
	}
	if !strings.Contains(strings.Join(flat(s.argv), " "), "restart") {
		t.Fatalf("the agent was not restarted: %v", s.argv)
	}
}

func flat(a [][]string) []string {
	var out []string
	for _, x := range a {
		out = append(out, strings.Join(x, " "))
	}
	return out
}

// A unit written by the earlier version holds the DSN on an Environment=
// line; a rerun moves it to the env file.
func TestAgentInstallMigratesDSNFromOldUnit(t *testing.T) {
	_, unit := installFakeSystemd(t, "linux", 0)
	dir := t.TempDir()
	writeK3sInstall(t, dir)
	old := "[Service]\nEnvironment=XDG_CACHE_HOME=/var/cache\nEnvironment=\"HATCHYARD_SENTRY_DSN=https://abc123@o1.ingest.example.com/4%%2F\"\n"
	if err := os.WriteFile(unit, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	unsetDSN(t)
	if code, _, errOut := run(t, "agent", "install", "--config-dir", dir); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "agent.env"))
	if string(b) != "HATCHYARD_SENTRY_DSN=https://abc123@o1.ingest.example.com/4%2F\n" {
		t.Fatalf("env file %q", b)
	}
	if u, _ := os.ReadFile(unit); strings.Contains(string(u), "abc123") {
		t.Fatal("the new unit still holds the DSN")
	}
}

func TestCurrentAgentDSNRefusesUnsafeValue(t *testing.T) {
	if got := currentAgentDSN(filepath.Join(t.TempDir(), "none"), "Environment=HATCHYARD_SENTRY_DSN=http://abc123@e.example.com/1\n"); got != "" {
		t.Fatalf("reused %q", got)
	}
}

// upgrade: unset keeps the running gateway's DSN, empty removes it, a value
// replaces it.
func TestUpgradeGatewayDSN(t *testing.T) {
	for name, tc := range map[string]struct {
		env   *string
		want  string
		reads int
	}{
		"unset keeps":  {env: nil, want: keepDSN, reads: 1},
		"empty drops":  {env: ptrStr(""), want: ""},
		"set replaces": {env: ptrStr("https://new@o2.ingest.example.com/7"), want: "https://new@o2.ingest.example.com/7"},
	} {
		t.Run(name, func(t *testing.T) {
			f := installFakes(t)
			reads := 0
			installDeps.gatewaySentryDSN = func(ctx context.Context, k *cluster.Kube) (string, error) {
				reads++
				return keepDSN, nil
			}
			if tc.env == nil {
				unsetDSN(t)
			} else {
				t.Setenv("HATCHYARD_SENTRY_DSN", *tc.env)
			}
			dir := t.TempDir()
			writeInstall(t, dir, nil)
			code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
			if code != 0 || f.gatewayOpts.SentryDSN != tc.want || reads != tc.reads {
				t.Fatalf("exit %d, DSN %q (want %q), reads %d; stderr %q", code, f.gatewayOpts.SentryDSN, tc.want, reads, errOut)
			}
		})
	}
}

func TestUpgradeGatewayRefusesUnsafeStoredDSN(t *testing.T) {
	f := installFakes(t)
	installDeps.gatewaySentryDSN = func(ctx context.Context, k *cluster.Kube) (string, error) {
		return "http://abc123@e.example.com/1", nil
	}
	unsetDSN(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code == 0 || f.ensureCalls != 0 || strings.Contains(errOut, "abc123") {
		t.Fatalf("exit %d, ensure calls %d, stderr %q", code, f.ensureCalls, errOut)
	}
}

// up passes HATCHYARD_SENTRY_DSN to the gateway.
func TestUpPassesDSNToGateway(t *testing.T) {
	f := installFakeUp(t)
	t.Setenv("HATCHYARD_SENTRY_DSN", keepDSN)
	if code, _, errOut := run(t, upArgs(t.TempDir())...); code != 0 || f.gatewayOpts.SentryDSN != keepDSN {
		t.Fatalf("exit %d, DSN %q, stderr %q", code, f.gatewayOpts.SentryDSN, errOut)
	}
}

func ptrStr(s string) *string { return &s }

// unsetDSN makes HATCHYARD_SENTRY_DSN unset for this test, restoring it after.
func unsetDSN(t *testing.T) {
	t.Helper()
	t.Setenv("HATCHYARD_SENTRY_DSN", "")
	os.Unsetenv("HATCHYARD_SENTRY_DSN")
}
