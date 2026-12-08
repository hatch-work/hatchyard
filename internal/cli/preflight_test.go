package cli

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	ubuntu2404 = "PRETTY_NAME=\"Ubuntu 24.04.3 LTS\"\nNAME=\"Ubuntu\"\nVERSION_ID=\"24.04\"\nID=ubuntu\nID_LIKE=debian\n"
	debian12   = "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nNAME=\"Debian GNU/Linux\"\nVERSION_ID=\"12\"\nID=debian\n"
	// tcpHeader is the first line of /proc/net/tcp.
	tcpHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
)

// meminfo is a /proc/meminfo with MemTotal of gb gigabytes, as the kernel
// shows it: a little under the machine's size.
func meminfo(gb float64) string {
	kb := int64(gb * 1024 * 1024 * 0.96)
	return "MemTotal:       " + strconv.FormatInt(kb, 10) + " kB\nMemFree:          123456 kB\n"
}

// tcpListen is a /proc/net/tcp line listening on port (hex) on all
// addresses.
func tcpListen(hexPort string) string {
	return "   0: 00000000:" + hexPort + " 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 12345 1 0000000000000000 100 0 0 10 0\n"
}

// fakeHost is a machine that passes every check: Ubuntu 24.04, 8 GB, 4
// CPUs, 80 GB free, only SSH listening.
type fakeHost struct {
	files  map[string]string
	free   uint64
	freeAt string
	cpus   int
	have   map[string]bool
}

func goodHost() *fakeHost {
	return &fakeHost{
		files: map[string]string{
			"/etc/os-release": ubuntu2404,
			"/proc/meminfo":   meminfo(8),
			"/proc/net/tcp":   tcpHeader + tcpListen("0016"),
			"/proc/net/tcp6":  tcpHeader,
		},
		free: 80 * gib,
		cpus: 4,
		have: map[string]bool{"/var/lib": true, "/": true},
	}
}

func (f *fakeHost) info() hostInfo {
	return hostInfo{
		readFile: func(name string) ([]byte, error) {
			s, ok := f.files[name]
			if !ok {
				return nil, fs.ErrNotExist
			}
			return []byte(s), nil
		},
		freeBytes: func(path string) (uint64, error) {
			f.freeAt = path
			if f.free == 0 {
				return 0, errors.New("statfs failed")
			}
			return f.free, nil
		},
		numCPU: func() int { return f.cpus },
		exists: func(path string) bool { return f.have[path] },
	}
}

func TestPreflightPassesAGoodMachine(t *testing.T) {
	h := goodHost()
	p := checkHost(h.info(), false, false)
	if len(p.problems) > 0 || len(p.warnings) > 0 {
		t.Fatalf("problems %q, warnings %q", p.problems, p.warnings)
	}
	if h.freeAt != "/var/lib" {
		t.Errorf("free space checked on %q, want /var/lib", h.freeAt)
	}
	h.files["/etc/os-release"] = strings.ReplaceAll(ubuntu2404, "24.04", "22.04")
	if p := checkHost(h.info(), false, false); len(p.problems) > 0 {
		t.Errorf("Ubuntu 22.04: %q", p.problems)
	}
}

func TestPreflightOS(t *testing.T) {
	h := goodHost()
	h.files["/etc/os-release"] = debian12
	p := checkHost(h.info(), false, false)
	if len(p.problems) != 1 || !strings.Contains(p.problems[0], "This machine runs Debian GNU/Linux 12 (bookworm), and Hatchyard is tested on Ubuntu 22.04 and 24.04 only") ||
		!strings.Contains(p.problems[0], "--allow-untested-os") {
		t.Errorf("problems %q", p.problems)
	}
	p = checkHost(h.info(), true, false)
	if len(p.problems) != 0 || len(p.warnings) != 1 || !strings.Contains(p.warnings[0], "going on because of --allow-untested-os") {
		t.Errorf("allowed: problems %q, warnings %q", p.problems, p.warnings)
	}
	for name, release := range map[string]string{
		"older ubuntu": strings.ReplaceAll(ubuntu2404, "24.04", "20.04"),
		"no file":      "",
	} {
		h := goodHost()
		if release == "" {
			delete(h.files, "/etc/os-release")
		} else {
			h.files["/etc/os-release"] = release
		}
		if p := checkHost(h.info(), false, false); len(p.problems) != 1 {
			t.Errorf("%s: problems %q", name, p.problems)
		}
	}
	h = goodHost()
	delete(h.files, "/etc/os-release")
	if p := checkHost(h.info(), false, false); !strings.Contains(p.problems[0], "This machine runs an unknown system") {
		t.Errorf("no os-release: %q", p.problems)
	}
}

func TestPreflightMemory(t *testing.T) {
	cases := []struct {
		gb      float64
		problem string
		warning string
	}{
		{1, "has 1.0 GB of memory, and Hatchyard needs at least 2 GB", ""},
		{2, "", "The gateway fits, but apps may not start: 4 GB is the minimum"},
		{4, "", "enough for the gateway and apps. To run every building block"},
		{8, "", ""},
		{16, "", ""},
	}
	for _, c := range cases {
		h := goodHost()
		h.files["/proc/meminfo"] = meminfo(c.gb)
		p := checkHost(h.info(), false, false)
		if got := strings.Join(p.problems, "\n"); c.problem == "" && got != "" || !strings.Contains(got, c.problem) {
			t.Errorf("%v GB: problems %q, want %q", c.gb, got, c.problem)
		}
		if got := strings.Join(p.warnings, "\n"); c.warning == "" && got != "" || !strings.Contains(got, c.warning) {
			t.Errorf("%v GB: warnings %q, want %q", c.gb, got, c.warning)
		}
	}
	h := goodHost()
	h.files["/proc/meminfo"] = "MemFree: 12 kB\n"
	if p := checkHost(h.info(), false, false); len(p.problems) != 0 || len(p.warnings) != 1 || !strings.Contains(p.warnings[0], "Could not tell how much memory") {
		t.Errorf("no MemTotal: problems %q, warnings %q", p.problems, p.warnings)
	}
}

func TestPreflightCPU(t *testing.T) {
	for cpus, want := range map[int]string{1: "has 1 CPU. Hatchyard needs at least 2", 2: "has 2 CPUs: enough for the gateway and apps", 3: "has 3 CPUs", 4: "", 16: ""} {
		h := goodHost()
		h.cpus = cpus
		p := checkHost(h.info(), false, false)
		got := strings.Join(p.warnings, "\n")
		if len(p.problems) > 0 || want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%d CPUs: problems %q, warnings %q, want %q", cpus, p.problems, got, want)
		}
	}
}

func TestPreflightDisk(t *testing.T) {
	cases := []struct {
		free             uint64
		problem, warning string
	}{
		{5 * gib, "Only 5.0 GB of disk space is free on /var/lib, and Hatchyard needs at least 10 GB", ""},
		{12 * gib, "", "12.0 GB of disk space is free on /var/lib: enough to start"},
		{25 * gib, "", ""},
	}
	for _, c := range cases {
		h := goodHost()
		h.free = c.free
		p := checkHost(h.info(), false, false)
		if got := strings.Join(p.problems, "\n"); c.problem == "" && got != "" || !strings.Contains(got, c.problem) {
			t.Errorf("%d free: problems %q", c.free, got)
		}
		if got := strings.Join(p.warnings, "\n"); c.warning == "" && got != "" || !strings.Contains(got, c.warning) {
			t.Errorf("%d free: warnings %q", c.free, got)
		}
	}
	// k3s's own folder when it is there.
	h := goodHost()
	h.have["/var/lib/rancher"] = true
	checkHost(h.info(), false, false)
	if h.freeAt != "/var/lib/rancher" {
		t.Errorf("checked %q, want /var/lib/rancher", h.freeAt)
	}
	h = goodHost()
	h.free = 0
	if p := checkHost(h.info(), false, false); len(p.problems) != 0 || !strings.Contains(strings.Join(p.warnings, "\n"), "Could not tell how much disk space is free on /var/lib") {
		t.Errorf("statfs failed: problems %q, warnings %q", p.problems, p.warnings)
	}
}

func TestPreflightPorts(t *testing.T) {
	h := goodHost()
	h.files["/proc/net/tcp"] += tcpListen("0050")
	// Port 443 only in IPv6; a connection from port 443 (state 01) is not
	// a listener.
	h.files["/proc/net/tcp6"] += "   0: 00000000000000000000000000000000:01BB 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0\n"
	p := checkHost(h.info(), false, false)
	if len(p.problems) != 2 || !strings.Contains(p.problems[0], "Port 80 is already in use on this machine") ||
		!strings.Contains(p.problems[0], "sudo ss -ltnp 'sport = :80'") || !strings.Contains(p.problems[1], "Port 443 is already in use") {
		t.Errorf("problems %q", p.problems)
	}

	h = goodHost()
	h.files["/proc/net/tcp"] += "   1: 0100007F:1F90 0100007F:0050 01 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0\n"
	if p := checkHost(h.info(), false, false); len(p.problems) != 0 {
		t.Errorf("a connection to port 80 counted as a listener: %q", p.problems)
	}

	// A second run, after k3s is installed: its Traefik holds the ports.
	h = goodHost()
	h.files["/proc/net/tcp"] += tcpListen("0050")
	h.have[installedK3s] = true
	if p := checkHost(h.info(), false, false); len(p.problems) != 0 {
		t.Errorf("with k3s installed: %q", p.problems)
	}

	h = goodHost()
	delete(h.files, "/proc/net/tcp")
	delete(h.files, "/proc/net/tcp6")
	if p := checkHost(h.info(), false, false); len(p.problems) != 0 || !strings.Contains(strings.Join(p.warnings, "\n"), "Could not tell whether ports 80 and 443 are free") {
		t.Errorf("no tables: problems %q, warnings %q", p.problems, p.warnings)
	}
}

// In IP mode the doors' ports 8080 and 8081 must be free too, and 80 and
// 443 still, which k3s's Traefik takes.
func TestPreflightPortsIPMode(t *testing.T) {
	h := goodHost()
	h.files["/proc/net/tcp"] += tcpListen("1F90")
	h.files["/proc/net/tcp6"] += "   0: 00000000000000000000000000000000:1F91 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0\n"
	// With a domain, 8080 and 8081 are not Hatchyard's.
	if p := checkHost(h.info(), false, false); len(p.problems) != 0 {
		t.Errorf("domain mode: %q", p.problems)
	}
	p := checkHost(h.info(), false, true)
	if len(p.problems) != 2 || !strings.Contains(p.problems[0], "Port 8080 is already in use") ||
		!strings.Contains(p.problems[0], "sudo ss -ltnp 'sport = :8080'") || !strings.Contains(p.problems[1], "Port 8081 is already in use") {
		t.Errorf("problems %q", p.problems)
	}

	h = goodHost()
	h.files["/proc/net/tcp"] += tcpListen("01BB")
	p = checkHost(h.info(), false, true)
	if len(p.problems) != 1 || !strings.Contains(p.problems[0], "Port 443 is already in use") || !strings.Contains(p.problems[0], "even without a domain") {
		t.Errorf("443 in IP mode: %q", p.problems)
	}

	// A second run: the port forwarder holds them.
	h = goodHost()
	h.files["/proc/net/tcp"] += tcpListen("1F90")
	h.have[installedK3s] = true
	if p := checkHost(h.info(), false, true); len(p.problems) != 0 {
		t.Errorf("with k3s installed: %q", p.problems)
	}

	h = goodHost()
	delete(h.files, "/proc/net/tcp")
	delete(h.files, "/proc/net/tcp6")
	if p := checkHost(h.info(), false, true); len(p.problems) != 0 || !strings.Contains(strings.Join(p.warnings, "\n"), "ports 80, 443, 8080 and 8081") {
		t.Errorf("no tables: problems %q, warnings %q", p.problems, p.warnings)
	}
}

func TestOSRelease(t *testing.T) {
	f := osRelease([]byte("# comment\nID=ubuntu\nVERSION_ID='24.04'\nPRETTY_NAME=\"Ubuntu \\\"Noble\\\"\"\nBAD\n"))
	if f["ID"] != "ubuntu" || f["VERSION_ID"] != "24.04" || f["PRETTY_NAME"] != `Ubuntu "Noble"` || len(f) != 3 {
		t.Errorf("%q", f)
	}
}

// up checks the machine before it installs anything, and stops on a
// problem with every reason at once.
func TestUpStopsOnPreflightProblems(t *testing.T) {
	f := installFakeUp(t)
	h := goodHost()
	h.files["/proc/meminfo"] = meminfo(1)
	h.files["/proc/net/tcp"] += tcpListen("0050")
	h.free = 3 * gib
	upDeps.host = h.info()
	dir := filepath.Join(t.TempDir(), "conf")
	code, _, errOut := run(t, upArgs(dir)...)
	if code != 1 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"has 1.0 GB of memory", "Only 3.0 GB of disk space is free", "Port 80 is already in use", "Nothing was installed."} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the config folder was made: %v", err)
	}
}

// up --ip checks the ports IP mode opens.
func TestUpIPModeStopsOnBusyDoor(t *testing.T) {
	f := installFakeUp(t)
	h := goodHost()
	h.files["/proc/net/tcp"] += tcpListen("1F91")
	upDeps.host = h.info()
	code, _, errOut := run(t, ipUpArgs(t.TempDir(), "--ip", "203.0.113.10")...)
	if code != 1 || !strings.Contains(errOut, "Port 8081 is already in use") || !strings.Contains(errOut, "Nothing was installed.") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}
}

// Warnings are printed and up goes on; an untested system needs the flag.
func TestUpPreflightWarningsAndUntestedOS(t *testing.T) {
	f := installFakeUp(t)
	h := goodHost()
	h.files["/etc/os-release"] = debian12
	h.cpus = 2
	upDeps.host = h.info()
	code, _, errOut := run(t, upArgs(filepath.Join(t.TempDir(), "a"))...)
	if code != 1 || !strings.Contains(errOut, "--allow-untested-os") || f.called("ensureK3s") {
		t.Fatalf("exit %d, k3s %v: %s", code, f.called("ensureK3s"), errOut)
	}
	code, _, errOut = run(t, upArgs(filepath.Join(t.TempDir(), "b"), "--allow-untested-os")...)
	if code != 0 || !f.called("ensureK3s") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"Warning: This machine runs Debian GNU/Linux 12", "Warning: This machine has 2 CPUs"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
}

// With --kubeconfig the cluster is not on this machine: no check.
func TestUpKubeconfigSkipsPreflight(t *testing.T) {
	installFakeUp(t)
	h := goodHost()
	h.files["/proc/meminfo"] = meminfo(1)
	upDeps.host = h.info()
	code, _, errOut := run(t, upArgs(filepath.Join(t.TempDir(), "c"), "--kubeconfig", "/home/me/.kube/config")...)
	if code != 0 || strings.Contains(errOut, "memory") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}
