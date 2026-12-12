// Package hyprobe is hy-probe, the small static program every app
// container of the Docker edition mounts read-only at /.hatchyard/probe
// (section 3.8 of docs/specs/2026-12-12-docker-edition.md). The runner has
// no network and shares none with apps, so health checks and bootstrap
// requests run inside the app's own container, through this program:
//
//	hy-probe http <port> <path> <host>   health check: GET of the container's own address
//	hy-probe tcp <port>                  health check: a TCP connect to it
//	hy-probe request <url>               one GET of url; the answer on stdout
//	hy-probe call <url>                  one request of a setup step: JSON in on stdin, JSON out
//
// Each does one thing with a short timeout and exits 0 (it worked) or 1.
// It takes nothing else: no flags, no environment, no shell. It is built
// with the standard library only, so it runs in any image.
package hyprobe

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Timeouts. Docker's own health check timeout is the recipe's interval,
// at most 5 seconds; these stay under it.
const (
	CheckTimeout   = 4 * time.Second
	RequestTimeout = 10 * time.Second
	// MaxBody caps what request prints of an answer.
	MaxBody = 1 << 20
)

var (
	pathRe = regexp.MustCompile(`^/[^\s#]{0,400}$`)
	hostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

// Env is what the program reads of the world; tests replace it.
type Env struct {
	// OwnAddr is the container's own address (not loopback): its first
	// IPv4 interface address.
	OwnAddr func() (netip.Addr, error)
	// Client makes HTTP requests.
	Client *http.Client
	// Dial opens a TCP connection.
	Dial func(network, addr string, timeout time.Duration) (net.Conn, error)
	// Stdin is what call reads its request from.
	Stdin io.Reader
}

// DefaultEnv is the real world.
func DefaultEnv() Env {
	tr := &http.Transport{
		Proxy:                 nil, // never through a proxy from the environment
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   CheckTimeout,
		ResponseHeaderTimeout: RequestTimeout,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	return Env{
		OwnAddr: ownAddr,
		Client: &http.Client{
			Transport: tr,
			// One request: a redirect is an answer, not a second request.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		Dial: net.DialTimeout,
	}
}

// ownAddr is the first IPv4 address of a non-loopback interface that is
// up, or 127.0.0.1 when there is none (a container without a network).
func ownAddr() (netip.Addr, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return netip.Addr{}, err
	}
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			p, err := netip.ParsePrefix(a.String())
			if err == nil && p.Addr().Is4() && !p.Addr().IsLoopback() {
				return p.Addr(), nil
			}
		}
	}
	return netip.AddrFrom4([4]byte{127, 0, 0, 1}), nil
}

const usage = "usage: hy-probe http <port> <path> <host> | hy-probe tcp <port> | hy-probe request <url> | hy-probe call <url>"

// Main runs hy-probe with args (without the program name) and returns its
// exit code.
func Main(args []string, env Env, stdout, stderr io.Writer) int {
	if err := run(args, env, stdout); err != nil {
		fmt.Fprintln(stderr, "hy-probe:", err)
		return 1
	}
	return 0
}

func run(args []string, env Env, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", usage)
	}
	switch args[0] {
	case "http":
		if len(args) != 4 {
			return fmt.Errorf("%s", usage)
		}
		port, err := parsePort(args[1])
		if err != nil {
			return err
		}
		if !pathRe.MatchString(args[2]) {
			return fmt.Errorf("%q is not a path", args[2])
		}
		if !hostRe.MatchString(args[3]) {
			return fmt.Errorf("%q is not a host name", args[3])
		}
		a, err := env.OwnAddr()
		if err != nil {
			return err
		}
		u := "http://" + netip.AddrPortFrom(a, uint16(port)).String() + args[2]
		code, _, err := get(env, u, args[3], CheckTimeout, nil)
		if err != nil {
			return err
		}
		// The Kubernetes rule: 200 to 399 is healthy.
		if code < 200 || code >= 400 {
			return fmt.Errorf("%s answered %d", args[2], code)
		}
		return nil
	case "tcp":
		if len(args) != 2 {
			return fmt.Errorf("%s", usage)
		}
		port, err := parsePort(args[1])
		if err != nil {
			return err
		}
		a, err := env.OwnAddr()
		if err != nil {
			return err
		}
		c, err := env.Dial("tcp", netip.AddrPortFrom(a, uint16(port)).String(), CheckTimeout)
		if err != nil {
			return err
		}
		return c.Close()
	case "request":
		if len(args) != 2 {
			return fmt.Errorf("%s", usage)
		}
		u, err := url.Parse(args[1])
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
			return fmt.Errorf("%q is not an http or https address", args[1])
		}
		code, _, err := get(env, u.String(), "", RequestTimeout, stdout)
		if err != nil {
			return err
		}
		if code >= 400 {
			return fmt.Errorf("the answer was %d", code)
		}
		return nil
	case "call":
		if len(args) != 2 {
			return fmt.Errorf("%s", usage)
		}
		return call(env, args[1], env.Stdin, stdout)
	}
	return fmt.Errorf("%s", usage)
}

func parsePort(s string) (int, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != s {
		return 0, fmt.Errorf("%q is not a port", s)
	}
	return p, nil
}

// get does one GET of u. With out set, it writes the status line and the
// body (at most MaxBody) to out.
func get(env Env, u, host string, timeout time.Duration, out io.Writer) (int, int64, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return 0, 0, err
	}
	if host != "" {
		req.Host = host
	}
	req.Header.Set("User-Agent", "hy-probe")
	c := *env.Client
	c.Timeout = timeout
	resp, err := c.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return resp.StatusCode, 0, nil
	}
	fmt.Fprintf(out, "%d %s\n", resp.StatusCode, strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode))))
	n, err := io.Copy(out, io.LimitReader(resp.Body, MaxBody))
	return resp.StatusCode, n, err
}
