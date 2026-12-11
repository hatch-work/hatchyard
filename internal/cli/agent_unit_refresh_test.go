package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// oldAgentUnit is the unit an older hatchyard wrote: the config folder is
// the only one the service may write, and the error reporting address
// sits in the unit itself.
func oldAgentUnit(exe, dir string) string {
	return strings.Replace(strings.Replace(agentUnit(exe, dir), " /usr/local/bin\n", "\n", 1),
		"EnvironmentFile=", "Environment=\"HATCHYARD_SENTRY_DSN=https://abc@o1.ingest.example.com/42\"\nEnvironmentFile=", 1)
}

func refreshCase(t *testing.T, goos string, euid int, unit string) (*fakeSystemd, string, string, bool) {
	t.Helper()
	s, unitPath := installFakeSystemd(t, goos, euid)
	if unit != "" {
		if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	changed := refreshAgentUnit(IO{Stdout: &out, Stderr: &out})
	return s, unitPath, out.String(), changed
}

// An older unit is rewritten for the same program and config folder, and
// systemd reloaded.
func TestRefreshAgentUnitRewritesAnOlderUnit(t *testing.T) {
	unit := strings.Replace(agentUnit("/usr/local/bin/hatchyard", "/etc/hatchyard"), " /usr/local/bin\n", "\n", 1)
	s, unitPath, out, changed := refreshCase(t, "linux", 0, unit)
	b, _ := os.ReadFile(unitPath)
	if !changed || string(b) != agentUnit("/usr/local/bin/hatchyard", "/etc/hatchyard") || !strings.Contains(string(b), "ReadWritePaths=/etc/hatchyard /usr/local/bin") {
		t.Fatalf("changed %v unit:\n%s", changed, b)
	}
	if out != "Updated the installer agent's service settings in "+unitPath+".\n" {
		t.Fatalf("stdout %q", out)
	}
	if len(s.argv) != 1 || strings.Join(s.argv[0], " ") != "systemctl daemon-reload" {
		t.Fatalf("systemctl %v", s.argv)
	}
}

// An older unit's error reporting address moves to the env file, so the
// rewrite does not lose it.
func TestRefreshAgentUnitKeepsTheErrorReportingAddress(t *testing.T) {
	dir := t.TempDir()
	cfgDir := "/etc/hatchyard"
	unit := oldAgentUnit("/usr/local/bin/hatchyard", cfgDir)
	// The config folder of the test is where the env file goes.
	unit = strings.ReplaceAll(unit, cfgDir, filepath.ToSlash(dir))
	if !strings.HasPrefix(filepath.ToSlash(dir), "/") {
		// On Windows a temporary folder is not an absolute Unix path; the
		// parse refuses it, which another test covers.
		t.Skip("needs Unix paths")
	}
	s, unitPath, out, changed := refreshCase(t, "linux", 0, unit)
	b, _ := os.ReadFile(unitPath)
	if !changed || string(b) != agentUnit("/usr/local/bin/hatchyard", filepath.ToSlash(dir)) {
		t.Fatalf("changed %v unit:\n%s", changed, b)
	}
	if out != "Updated the installer agent's service settings in "+unitPath+".\n" {
		t.Fatalf("stdout %q", out)
	}
	if len(s.argv) != 1 || strings.Join(s.argv[0], " ") != "systemctl daemon-reload" {
		t.Fatalf("systemctl %v", s.argv)
	}
	if env, _ := os.ReadFile(filepath.Join(dir, agentEnvFile)); string(env) != "HATCHYARD_SENTRY_DSN=https://abc@o1.ingest.example.com/42\n" {
		t.Fatalf("env file %q", env)
	}
}

// The program and folder are read from the unit, quoted ones included,
// and a unit already as hatchyard writes it is left alone.
func TestRefreshAgentUnitLeavesACurrentUnit(t *testing.T) {
	unit := agentUnit("/opt/hatch yard/bin/hatchyard", "/etc/hatchyard")
	s, unitPath, out, changed := refreshCase(t, "linux", 0, unit)
	b, _ := os.ReadFile(unitPath)
	if changed || out != "" || len(s.argv) != 0 || string(b) != unit {
		t.Fatalf("changed %v stdout %q systemctl %v", changed, out, s.argv)
	}
}

// A unit hatchyard did not write that way is left alone, with the command
// to run.
func TestRefreshAgentUnitLeavesAUnitItCannotRead(t *testing.T) {
	for name, unit := range map[string]string{
		"edited ExecStart": strings.Replace(agentUnit("/usr/local/bin/hatchyard", "/etc/hatchyard"), " agent --config-dir", " agent --verbose --config-dir", 1),
		"no ExecStart":     "[Service]\nUser=root\n",
		"relative program": "[Service]\nExecStart=hatchyard agent --config-dir /etc/hatchyard\n",
		"open quote":       "[Service]\nExecStart=\"/usr/local/bin/hatch yard agent --config-dir /etc/hatchyard\n",
		"two ExecStart":    "[Service]\nExecStart=/usr/local/bin/hatchyard agent --config-dir /etc/hatchyard\nExecStart=/bin/true\n",
	} {
		s, unitPath, out, changed := refreshCase(t, "linux", 0, unit)
		b, _ := os.ReadFile(unitPath)
		if changed || len(s.argv) != 0 || string(b) != unit ||
			out != "The installer agent's service settings in "+unitPath+" are not in the form hatchyard writes, so they were left as they are. To bring them up to date, run: sudo hatchyard agent install\n" {
			t.Fatalf("%s: changed %v stdout %q", name, changed, out)
		}
	}
}

// Without root, on another system, or with no unit, nothing is done.
func TestRefreshAgentUnitNeedsRootLinuxAndAUnit(t *testing.T) {
	old := oldAgentUnit("/usr/local/bin/hatchyard", "/etc/hatchyard")
	for name, c := range map[string]struct {
		goos string
		euid int
		unit string
	}{
		"not root": {"linux", 1000, old},
		"darwin":   {"darwin", 0, old},
		"no unit":  {"linux", 0, ""},
	} {
		s, unitPath, out, changed := refreshCase(t, c.goos, c.euid, c.unit)
		b, _ := os.ReadFile(unitPath)
		if changed || out != "" || len(s.argv) != 0 || string(b) != c.unit {
			t.Fatalf("%s: changed %v stdout %q", name, changed, out)
		}
	}
}

func TestSystemdWordsReadsWhatSystemdArgWrites(t *testing.T) {
	for _, w := range []string{"/usr/local/bin/hatchyard", "/opt/a b/c", `/x/"q"`, `/x/back\slash`, "/x/100%", "/x/$HOME", "/x/semi;colon"} {
		got, ok := systemdWords(systemdArg(w) + " agent")
		if !ok || len(got) != 2 || got[0] != w || got[1] != "agent" {
			t.Errorf("%q: %q %v", w, got, ok)
		}
	}
}
