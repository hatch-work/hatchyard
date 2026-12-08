package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/ports"
)

// The machine sizes up checks before it installs k3s. They come from our
// hosted server with every building block installed and idle: k3s and
// Linux about 1.9 GB, the gateway 76 MB, Gitea 90 MB, Argo CD about 350 MB,
// Jenkins about 605 MB idle (1 to 2 GB while it builds), the registry
// 43 MB, Argo Rollouts 90 MB and Traefik 148 MB. That is about 3.5 GB in use
// when idle, and about 2.5 GB reserved.
//
// The kernel reports a little less memory than the machine has (a "4 GB"
// server shows about 3.8 GB), so the memory limits allow 10% below the
// size they name.
const (
	gib = 1 << 30

	// memRefuse: below it, k3s and the gateway alone do not fit.
	memRefuse = 2 * gib * 9 / 10
	// memMinimum: the gateway and a few apps.
	memMinimum = 4 * gib * 9 / 10
	// memRecommended: every building block, with Jenkins building.
	memRecommended = 8 * gib * 9 / 10

	cpuMinimum     = 2
	cpuRecommended = 4

	// diskRefuse: k3s, its images and the gateway need about this much.
	diskRefuse = 10 * gib
	// diskRecommended: a build alone uses up to 14 GB of scratch space
	// while it runs (docs/builds.md), and images and app data grow.
	diskRecommended = 25 * gib
)

// supportedOS are the systems up is tested on: ID and VERSION_ID from
// /etc/os-release.
var supportedOS = map[string]bool{"ubuntu 22.04": true, "ubuntu 24.04": true}

// httpPorts must be free: Traefik answers on them, and Let's Encrypt
// checks port 80 before it issues a certificate. k3s installs Traefik on
// them in IP mode too, though Hatchyard does not use them there.
var httpPorts = []int{80, 443}

// ipModePorts must also be free in IP mode: the port forwarder opens the
// gateway's and the setup pages' doors on them (internal/ports).
var ipModePorts = []int{ports.GatewayPort, ports.SetupPort}

// hostInfo is how the pre-flight check reads this machine. Tests replace
// it with fakes.
type hostInfo struct {
	// readFile reads /etc/os-release, /proc/meminfo and /proc/net/tcp*.
	readFile func(name string) ([]byte, error)
	// freeBytes is the space free on the file system that holds path.
	freeBytes func(path string) (uint64, error)
	numCPU    func() int
	// exists reports whether path is there.
	exists func(path string) bool
}

func realHost() hostInfo {
	return hostInfo{
		readFile:  os.ReadFile,
		freeBytes: freeDiskBytes,
		numCPU:    runtime.NumCPU,
		exists: func(path string) bool {
			_, err := os.Stat(path)
			return err == nil
		},
	}
}

// k3sDataDirs are where k3s keeps its images and the apps' volumes, the
// first that exists is checked for free space.
var k3sDataDirs = []string{"/var/lib/rancher", "/var/lib", "/"}

// installedK3s is the binary an installed k3s leaves behind.
const installedK3s = "/usr/local/bin/k3s"

// preflight is what the machine check found: problems stop up, warnings
// do not.
type preflight struct {
	problems []string
	warnings []string
}

// checkHost checks the operating system, memory, CPUs, free disk and that
// the ports Hatchyard needs are free: 80 and 443, and in IP mode 8080 and
// 8081 too. allowUntestedOS lets up go on on a system it is not tested on.
func checkHost(h hostInfo, allowUntestedOS, ipMode bool) preflight {
	var p preflight
	p.checkOS(h, allowUntestedOS)
	p.checkMemory(h)
	p.checkCPU(h)
	p.checkDisk(h)
	p.checkPorts(h, ipMode)
	return p
}

func (p *preflight) checkOS(h hostInfo, allow bool) {
	name, key := "an unknown system", ""
	if data, err := h.readFile("/etc/os-release"); err == nil {
		f := osRelease(data)
		key = f["ID"] + " " + f["VERSION_ID"]
		switch {
		case f["PRETTY_NAME"] != "":
			name = f["PRETTY_NAME"]
		case f["ID"] != "":
			name = strings.TrimSpace(f["ID"] + " " + f["VERSION_ID"])
		}
	}
	if supportedOS[key] {
		return
	}
	if allow {
		p.warnings = append(p.warnings, fmt.Sprintf("This machine runs %s. Hatchyard is tested on Ubuntu 22.04 and 24.04 only; going on because of --allow-untested-os. If something fails, try again on Ubuntu 24.04.", name))
		return
	}
	p.problems = append(p.problems, fmt.Sprintf("This machine runs %s, and Hatchyard is tested on Ubuntu 22.04 and 24.04 only. Use one of those, or run again with --allow-untested-os to try anyway.", name))
}

// osRelease parses /etc/os-release: KEY=value lines, the value maybe in
// quotes.
func osRelease(data []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		if uq, err := strconv.Unquote(v); err == nil {
			v = uq
		} else {
			v = strings.Trim(v, `'"`)
		}
		out[k] = v
	}
	return out
}

func (p *preflight) checkMemory(h hostInfo) {
	data, err := h.readFile("/proc/meminfo")
	total, ok := memTotal(data)
	if err != nil || !ok {
		p.warnings = append(p.warnings, "Could not tell how much memory this machine has, so it was not checked. Hatchyard needs at least 4 GB; 8 GB with every building block.")
		return
	}
	have := sizeText(total)
	switch {
	case total < memRefuse:
		p.problems = append(p.problems, fmt.Sprintf("This machine has %s of memory, and Hatchyard needs at least 2 GB just for Kubernetes and the gateway. Use a machine with 4 GB or more (8 GB to run every building block).", have))
	case total < memMinimum:
		p.warnings = append(p.warnings, fmt.Sprintf("This machine has %s of memory. The gateway fits, but apps may not start: 4 GB is the minimum for the gateway and apps, and 8 GB to run every building block.", have))
	case total < memRecommended:
		p.warnings = append(p.warnings, fmt.Sprintf("This machine has %s of memory: enough for the gateway and apps. To run every building block (Gitea, Jenkins, Argo CD) with builds, use 8 GB; Jenkins alone takes 1 to 2 GB while it builds.", have))
	}
}

// memTotal reads MemTotal from /proc/meminfo, in bytes.
func memTotal(data []byte) (uint64, bool) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 || f[0] != "MemTotal:" {
			continue
		}
		kb, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil || kb == 0 {
			return 0, false
		}
		if len(f) > 2 && f[2] != "kB" {
			return 0, false
		}
		return kb * 1024, true
	}
	return 0, false
}

func (p *preflight) checkCPU(h hostInfo) {
	n := h.numCPU()
	switch {
	case n < cpuMinimum:
		p.warnings = append(p.warnings, fmt.Sprintf("This machine has %d CPU. Hatchyard needs at least 2 for the gateway and apps, and 4 to run every building block with builds; expect it to be slow.", n))
	case n < cpuRecommended:
		p.warnings = append(p.warnings, fmt.Sprintf("This machine has %d CPUs: enough for the gateway and apps. To run every building block with builds, use 4.", n))
	}
}

func (p *preflight) checkDisk(h hostInfo) {
	dir := k3sDataDirs[len(k3sDataDirs)-1]
	for _, d := range k3sDataDirs {
		if h.exists(d) {
			dir = d
			break
		}
	}
	free, err := h.freeBytes(dir)
	if err != nil {
		p.warnings = append(p.warnings, fmt.Sprintf("Could not tell how much disk space is free on %s, so it was not checked. Hatchyard needs at least 10 GB free; 25 GB or more with builds.", dir))
		return
	}
	have := sizeText(free)
	switch {
	case free < diskRefuse:
		p.problems = append(p.problems, fmt.Sprintf("Only %s of disk space is free on %s, and Hatchyard needs at least 10 GB for Kubernetes, its images and the gateway. Free some space or use a bigger disk, then run again.", have, dir))
	case free < diskRecommended:
		p.warnings = append(p.warnings, fmt.Sprintf("%s of disk space is free on %s: enough to start. A build uses up to 14 GB while it runs, and images and app data grow, so 25 GB or more is better.", have, dir))
	}
}

// checkPorts looks in /proc/net/tcp and tcp6 for a program listening on
// port 80 or 443, or in IP mode 8080 or 8081. When k3s is already
// installed (a second run of up), its own Traefik and Hatchyard's port
// forwarder hold them, so they are not checked.
func (p *preflight) checkPorts(h hostInfo, ipMode bool) {
	if h.exists(installedK3s) {
		return
	}
	busy := map[int]bool{}
	read := false
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := h.readFile(f)
		if err != nil {
			continue
		}
		read = true
		for _, port := range listeningPorts(data) {
			busy[port] = true
		}
	}
	if !read {
		if ipMode {
			p.warnings = append(p.warnings, fmt.Sprintf("Could not tell whether ports 80, 443, %d and %d are free, so they were not checked. Hatchyard answers on %d and %d, and Kubernetes' web server takes 80 and 443.", ports.GatewayPort, ports.SetupPort, ports.GatewayPort, ports.SetupPort))
			return
		}
		p.warnings = append(p.warnings, "Could not tell whether ports 80 and 443 are free, so they were not checked. Hatchyard needs both for HTTPS.")
		return
	}
	for _, port := range httpPorts {
		if !busy[port] {
			continue
		}
		why := "Hatchyard needs ports 80 and 443 for HTTPS and its certificates"
		if ipMode {
			why = "the Kubernetes Hatchyard installs runs its web server on ports 80 and 443, even without a domain"
		}
		p.problems = append(p.problems, fmt.Sprintf("Port %d is already in use on this machine, and %s. See what uses it with: sudo ss -ltnp 'sport = :%d'. Stop that program (a web server such as nginx: sudo systemctl disable --now nginx), then run again.", port, why, port))
	}
	if !ipMode {
		return
	}
	for _, port := range ipModePorts {
		if busy[port] {
			p.problems = append(p.problems, fmt.Sprintf("Port %d is already in use on this machine, and without a domain Hatchyard answers on ports %d (the gateway) and %d (setup pages). See what uses it with: sudo ss -ltnp 'sport = :%d'. Stop that program or move it to another port, then run again.", port, ports.GatewayPort, ports.SetupPort, port))
		}
	}
}

// listeningPorts reads the local ports in state LISTEN (0A) from a
// /proc/net/tcp or tcp6 table.
func listeningPorts(data []byte) []int {
	var out []int
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 4 || f[3] != "0A" {
			continue
		}
		i := strings.LastIndexByte(f[1], ':')
		if i < 0 {
			continue
		}
		port, err := strconv.ParseUint(f[1][i+1:], 16, 16)
		if err != nil {
			continue
		}
		out = append(out, int(port))
	}
	return out
}

// sizeText is a size in GB with one decimal, as people read it.
func sizeText(b uint64) string {
	return strconv.FormatFloat(float64(b)/gib, 'f', 1, 64) + " GB"
}
