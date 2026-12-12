package cli

// The agent's reading of the server, sent with each check-in
// (gateway.CheckinMetrics): how busy the processors were since the last
// reading, memory in use, the one-minute load, how full the root file
// system and the data disk are, and the bytes in and out since the last
// reading. Everything comes from /proc and statfs, so it costs nothing to
// take and needs no tool on the server. A part that cannot be read leaves
// the whole reading out: the check-in goes without it.

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/datadisk"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// metricsReader keeps the counters of the last reading, so the next one
// can say what happened between them.
type metricsReader struct {
	// proc is where /proc is; tests point it at a folder of their own.
	proc string
	// statfs is the size of the file system holding a path and how much of
	// it is used; tests replace it.
	statfs func(path string) (size, used uint64, err error)
	// root and dataMount are the paths whose file systems are measured.
	root, dataMount string

	have      bool
	busy, all uint64
	rx, tx    uint64
	at        time.Time
}

func newMetricsReader() *metricsReader {
	return &metricsReader{proc: "/proc", statfs: fsUsage, root: "/", dataMount: datadisk.DefaultLayout().MountPoint}
}

// read takes a reading at now.
func (m *metricsReader) read(now time.Time) (*gateway.CheckinMetrics, error) {
	busy, all, err := m.cpu()
	if err != nil {
		return nil, err
	}
	mem, err := m.mem()
	if err != nil {
		return nil, err
	}
	load, err := m.load()
	if err != nil {
		return nil, err
	}
	rx, tx, err := m.net()
	if err != nil {
		return nil, err
	}
	rootPct, err := m.diskPct(m.root)
	if err != nil {
		return nil, err
	}
	out := &gateway.CheckinMetrics{CPUPct: -1, MemPct: mem, Load1: load, RootDiskPct: rootPct}
	if m.mounted(m.dataMount) {
		if p, err := m.diskPct(m.dataMount); err == nil {
			out.DataDiskPct = &p
		}
	}
	if m.have && all > m.all && busy >= m.busy {
		out.CPUPct = round1(100 * float64(busy-m.busy) / float64(all-m.all))
	}
	if m.have && rx >= m.rx && tx >= m.tx && now.After(m.at) {
		out.RxBytes, out.TxBytes = rx-m.rx, tx-m.tx
		out.IntervalS = int(now.Sub(m.at).Round(time.Second) / time.Second)
	}
	m.have, m.busy, m.all, m.rx, m.tx, m.at = true, busy, all, rx, tx, now
	if err := gateway.CheckMetrics(out); err != nil {
		return nil, err
	}
	return out, nil
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }

func (m *metricsReader) file(name string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(m.proc, name))
	if err != nil {
		return nil, fmt.Errorf("could not read /proc/%s: %w", name, err)
	}
	return b, nil
}

// cpu is the busy and total time of all processors, from /proc/stat's
// first line: idle and iowait count as not busy.
func (m *metricsReader) cpu() (busy, all uint64, err error) {
	b, err := m.file("stat")
	if err != nil {
		return 0, 0, err
	}
	line, _, _ := bytes.Cut(b, []byte("\n"))
	f := strings.Fields(string(line))
	if len(f) < 5 || f[0] != "cpu" {
		return 0, 0, errors.New("/proc/stat does not start with the cpu line")
	}
	var idle uint64
	for i, s := range f[1:] {
		if i >= 8 { // guest times are already counted in user and nice
			break
		}
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return 0, 0, errors.New("/proc/stat's cpu line has a value that is not a number")
		}
		all += v
		if i == 3 || i == 4 {
			idle += v
		}
	}
	return all - idle, all, nil
}

// mem is the memory in use, in percent: MemTotal less MemAvailable.
func (m *metricsReader) mem() (float64, error) {
	b, err := m.file("meminfo")
	if err != nil {
		return 0, err
	}
	var total, avail uint64
	var haveAvail bool
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			continue
		}
		v, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = v
		case "MemAvailable:":
			avail, haveAvail = v, true
		}
	}
	if total == 0 || !haveAvail || avail > total {
		return 0, errors.New("/proc/meminfo has no MemTotal and MemAvailable")
	}
	return round1(100 * float64(total-avail) / float64(total)), nil
}

// load is the one-minute load average.
func (m *metricsReader) load() (float64, error) {
	b, err := m.file("loadavg")
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, errors.New("/proc/loadavg is empty")
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil || v < 0 {
		return 0, errors.New("/proc/loadavg does not start with a load")
	}
	return math.Round(v*100) / 100, nil
}

// net is the bytes received and sent by every interface but loopback and
// the cluster's own (cni, flannel, veth): traffic between pods on the
// server would count twice.
func (m *metricsReader) net() (rx, tx uint64, err error) {
	b, err := m.file("net/dev")
	if err != nil {
		return 0, 0, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "lo" || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "cni") || strings.HasPrefix(name, "flannel") {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		r, err1 := strconv.ParseUint(f[0], 10, 64)
		t, err2 := strconv.ParseUint(f[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		rx += r
		tx += t
	}
	return rx, tx, nil
}

// mounted reports whether a file system is mounted at dir, from
// /proc/mounts.
func (m *metricsReader) mounted(dir string) bool {
	b, err := m.file("mounts")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[1] == dir {
			return true
		}
	}
	return false
}

func (m *metricsReader) diskPct(dir string) (float64, error) {
	size, used, err := m.statfs(dir)
	if err != nil {
		return 0, fmt.Errorf("could not measure %s: %w", dir, err)
	}
	if size == 0 {
		return 0, nil
	}
	return round1(100 * float64(used) / float64(size)), nil
}

// metricsNow is the agent's reading for a check-in, or nil when it could
// not be taken: the check-in goes without it, and the console shows the
// server with no numbers.
func (a *agent) metricsNow(now time.Time) *gateway.CheckinMetrics {
	if a.metrics == nil {
		a.metrics = newMetricsReader()
	}
	m, err := a.metrics.read(now)
	if err != nil {
		return nil
	}
	return m
}
