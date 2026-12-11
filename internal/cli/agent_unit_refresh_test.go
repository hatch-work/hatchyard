package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// oldAgentUnit is a unit an older hatchyard wrote: the error reporting
// address sits in the unit itself.
func oldAgentUnit(exe, dir string) string {
	return strings.Replace(agentUnit(exe, dir),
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

// A unit from before the start check is rewritten for the same program
// and config folder, and systemd reloaded.
func TestRefreshAgentUnitRewritesAnOlderUnit(t *testing.T) {
	const exe = "/usr/local/lib/hatchyard/hatchyard"
	current := agentUnit(exe, "/etc/hatchyard")
	unit := strings.Replace(current, " /usr/local/lib/hatchyard\n", "\n", 1)
	unit = unit[:strings.Index(unit, "ExecStartPre=")] + unit[strings.Index(unit, "ExecStart=/"):]
	s, unitPath, out, changed := refreshCase(t, "linux", 0, unit)
	b, _ := os.ReadFile(unitPath)
	if !changed || string(b) != current {
		t.Fatalf("changed %v unit:\n%s", changed, b)
	}
	if out != "Updated the installer agent's service settings in "+unitPath+".\n" {
		t.Fatalf("stdout %q", out)
	}
	if len(s.argv) != 1 || strings.Join(s.argv[0], " ") != "systemctl daemon-reload" {
		t.Fatalf("systemctl %v", s.argv)
	}
}

// hatchyard upgrade run by hand moves a program at /usr/local/bin into its
// own folder, links it, and the unit then points at the real file.
func TestMigrateProgramLayout(t *testing.T) {
	_, unitPath := installFakeSystemd(t, "linux", 0)
	root := t.TempDir()
	savedLayout := programLayout
	t.Cleanup(func() { programLayout = savedLayout })
	programLayout.legacy = filepath.Join(root, "bin", "hatchyard")
	programLayout.dir = filepath.Join(root, "lib", "hatchyard")
	os.MkdirAll(filepath.Dir(programLayout.legacy), 0o755)
	if err := os.WriteFile(programLayout.legacy, []byte("the program"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(programLayout.legacy, filepath.Join(root, "probe")); err != nil {
		t.Skipf("links cannot be made here: %v", err)
	}
	agentDeps.executable = func() (string, error) { return programLayout.legacy, nil }
	var out bytes.Buffer
	migrateProgramLayout(IO{Stdout: &out, Stderr: &out})
	target := filepath.Join(programLayout.dir, "hatchyard")
	if out.String() != "Moved hatchyard to "+target+"; "+programLayout.legacy+" now links to it.\n" {
		t.Fatalf("stdout %q", out.String())
	}
	if fi, err := os.Lstat(programLayout.legacy); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is not a link: %v", programLayout.legacy, err)
	}
	if got, _ := os.ReadFile(programLayout.legacy); string(got) != "the program" {
		t.Fatalf("through the link: %q", got)
	}
	if fi, err := os.Stat(target); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("target %v", err)
	}
	if ents, _ := os.ReadDir(programLayout.dir); len(ents) != 1 {
		t.Fatalf("program folder holds %d files", len(ents))
	}
	// Run again: already a link, nothing to do.
	out.Reset()
	migrateProgramLayout(IO{Stdout: &out, Stderr: &out})
	if out.String() != "" {
		t.Fatalf("second run: %q", out.String())
	}

	// The unit names the link; it is rewritten for the real file. That
	// needs Unix paths.
	if !strings.HasPrefix(filepath.ToSlash(root), "/") {
		return
	}
	os.WriteFile(unitPath, []byte(agentUnit(filepath.ToSlash(programLayout.legacy), "/etc/hatchyard")), 0o644)
	out.Reset()
	if !refreshAgentUnit(IO{Stdout: &out, Stderr: &out}) {
		t.Fatalf("not rewritten: %q", out.String())
	}
	if b, _ := os.ReadFile(unitPath); !strings.Contains(string(b), "ExecStart="+filepath.ToSlash(target)+" agent") {
		t.Fatalf("unit:\n%s", b)
	}
}

// A program that is not the one running is not moved.
func TestMigrateProgramLayoutLeavesOtherPrograms(t *testing.T) {
	installFakeSystemd(t, "linux", 0)
	root := t.TempDir()
	savedLayout := programLayout
	t.Cleanup(func() { programLayout = savedLayout })
	programLayout.legacy = filepath.Join(root, "hatchyard")
	programLayout.dir = filepath.Join(root, "lib")
	os.WriteFile(programLayout.legacy, []byte("x"), 0o755)
	agentDeps.executable = func() (string, error) { return filepath.Join(root, "build", "hatchyard"), nil }
	var out bytes.Buffer
	migrateProgramLayout(IO{Stdout: &out, Stderr: &out})
	if out.String() != "" || fileExists(programLayout.dir) {
		t.Fatalf("moved another program: %q", out.String())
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
