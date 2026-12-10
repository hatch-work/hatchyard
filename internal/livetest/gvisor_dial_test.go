//go:build live

package livetest

// How the gVisor test reaches an app's pod for its first-run setup.
//
// The agent reaches a pod in gVisor at the pod's own address, from the
// server it runs on (internal/cluster/apprequest.go): port-forward cannot
// enter gVisor's sandbox. Here the cluster is a k3d node in Docker, and the
// pod network lives inside that node, so the test does what the agent does
// from inside the node: it runs this test binary again, as a relay, in the
// node's network namespace (sudo nsenter --net), and speaks to the pod
// through the relay's standard input and output. The connection to the pod
// then starts on the node, as the agent's does on a server, and the app's
// NetworkPolicy treats it the same way.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

// gvRelayArg, as the first argument, makes this test binary the relay.
const gvRelayArg = "-hatchyard-pod-relay"

func init() {
	if len(os.Args) == 4 && os.Args[1] == gvRelayArg {
		os.Exit(podRelay(os.Args[2], os.Args[3]))
	}
}

// podRelay connects to ip:port and copies standard input to it and its
// answer to standard output. The first line it writes says how the
// connection went: ok, refused, unreachable, timeout or failed.
func podRelay(ip, port string) int {
	a, err := netip.ParseAddr(ip)
	n, perr := strconv.Atoi(port)
	if err != nil || perr != nil || n < 1 || n > 65535 {
		fmt.Println("failed")
		return 2
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(a.String(), port), 10*time.Second)
	if err != nil {
		var ne net.Error
		switch {
		case errors.Is(err, syscall.ECONNREFUSED):
			fmt.Println("refused")
		case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
			fmt.Println("unreachable")
		case errors.As(err, &ne) && ne.Timeout():
			fmt.Println("timeout")
		default:
			fmt.Println("failed")
		}
		return 1
	}
	defer c.Close()
	if _, err := os.Stdout.WriteString("ok\n"); err != nil {
		return 1
	}
	go func() {
		_, _ = io.Copy(c, os.Stdin)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	_, _ = io.Copy(os.Stdout, c)
	return 0
}

// nodeDialer reaches a pod's address from inside the k3d node, through the
// relay. It needs sudo without a password, and nsenter.
func nodeDialer(ctx context.Context, s *smoke) cluster.PodDialer {
	for _, tool := range []string{"sudo", "nsenter"} {
		if _, err := exec.LookPath(tool); err != nil {
			s.fatalf("The gVisor test needs %s on the PATH to reach the app from inside the k3d node, and it is not there.", tool)
		}
	}
	if out, err := exec.CommandContext(ctx, "sudo", "-n", "true").CombinedOutput(); err != nil {
		s.fatalf("The gVisor test needs sudo without a password, to reach the app from inside the k3d node's network: %v %s", err, strings.TrimSpace(string(out)))
	}
	pid := strings.TrimSpace(s.cmd(ctx, "", "docker", "inspect", "-f", "{{.State.Pid}}", gvNode))
	if n, err := strconv.Atoi(pid); err != nil || n < 2 {
		s.fatalf("docker did not give the process id of the k3d node %s (it said %q).", gvNode, pid)
	}
	exe, err := os.Executable()
	if err != nil {
		s.fatalf("could not find this test binary, to run it as the relay into the k3d node: %v", err)
	}
	return func(ctx context.Context, ip string, port int) (io.ReadWriteCloser, error) {
		cmd := exec.Command("sudo", "-n", "nsenter", "--target", pid, "--net", "--", exe, gvRelayArg, ip, strconv.Itoa(port))
		in, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		r := &relayStream{cmd: cmd, in: in, out: bufio.NewReader(out)}
		type first struct {
			line string
			err  error
		}
		got := make(chan first, 1)
		go func() {
			l, err := r.out.ReadString('\n')
			got <- first{strings.TrimSpace(l), err}
		}()
		var f first
		select {
		case f = <-got:
		case <-ctx.Done():
			r.Close()
			return nil, ctx.Err()
		}
		switch {
		case f.err != nil:
			r.Close()
			return nil, fmt.Errorf("the relay into the k3d node stopped: %v", f.err)
		case f.line == "ok":
			return r, nil
		}
		r.Close()
		switch f.line {
		case "refused":
			return nil, syscall.ECONNREFUSED
		case "unreachable":
			return nil, syscall.EHOSTUNREACH
		case "timeout":
			return nil, context.DeadlineExceeded
		}
		return nil, errors.New("the relay into the k3d node could not connect")
	}
}

// relayStream is the relay's standard input and output.
type relayStream struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func (r *relayStream) Read(p []byte) (int, error)  { return r.out.Read(p) }
func (r *relayStream) Write(p []byte) (int, error) { return r.in.Write(p) }

// Close ends the relay: its input closes, and it stops once the app's
// answer ends. It is killed if it is still there a few seconds later.
func (r *relayStream) Close() error {
	_ = r.in.Close()
	done := make(chan struct{})
	go func() {
		_ = r.cmd.Wait()
		close(done)
	}()
	go func() {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = r.cmd.Process.Kill()
		}
	}()
	return nil
}
