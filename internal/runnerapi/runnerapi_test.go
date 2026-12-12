package runnerapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerruntime"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

const appA = "0123456789abcdef0123456789abcdef"

type fakeRT struct {
	mu  sync.Mutex
	ops []string
}

func (f *fakeRT) Status(_ context.Context, id string) (dockerruntime.Status, error) {
	if id != appA {
		return dockerruntime.Status{}, fmt.Errorf("no such container: %w", dockerapi.ErrNotFound)
	}
	return dockerruntime.Status{State: "running", Containers: []dockerruntime.ContainerStatus{
		{Name: "hy-" + appA, Role: "app", State: "running"},
		{Name: "hy-" + appA + "-d-db", Role: "dependency", State: "running"},
	}}, nil
}

func (f *fakeRT) Logs(_ context.Context, id string, lines int) (string, error) {
	return fmt.Sprintf("line one\nlast %d lines\n", lines), nil
}

func (f *fakeRT) Control(_ context.Context, id string, op dockerruntime.ControlOp) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, string(op))
	return nil
}

func serve(t *testing.T, allow bool) (*Client, *fakeRT) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "rt.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	rt := &fakeRT{}
	s := &Server{RT: rt, AllowPeer: func(net.Conn) bool { return allow }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return New(sock), rt
}

func TestRuntimeSocket(t *testing.T) {
	c, rt := serve(t, true)
	ctx := context.Background()
	st, err := c.Status(ctx, appA)
	if err != nil || st.State != "running" || len(st.Containers) != 2 {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, err := c.Status(ctx, strings.Repeat("e", 32)); !errors.Is(err, dockerapi.ErrNotFound) {
		t.Errorf("a missing app: %v", err)
	}
	if out, err := c.Logs(ctx, appA, 99999); err != nil || !strings.Contains(out, "last 5000 lines") {
		t.Errorf("logs %q %v", out, err)
	}
	for _, op := range []dockerruntime.ControlOp{dockerruntime.Restart, dockerruntime.Stop, dockerruntime.Start} {
		if err := c.Control(ctx, appA, op); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(rt.ops, ",") != "restart,stop,start" {
		t.Errorf("ops %v", rt.ops)
	}
	if err := c.Control(ctx, appA, "exec"); err == nil {
		t.Error("an op that is not one was run")
	}
	if _, err := c.Logs(ctx, "../../containers", 1); err == nil {
		t.Error("a path as an app id")
	}
	if _, err := c.do(ctx, "GET", "/v1/apps/x/logs", nil); err == nil {
		t.Error("the server took a bad id")
	}

	// The gateway's log source: the app's own container stands for its pod.
	logs := AppLogs{C: c}
	pods, err := logs.AppPods(ctx, "", appA, "app")
	if err != nil || len(pods) != 1 || pods[0].Name != "hy-"+appA || !pods[0].Running {
		t.Fatalf("pods %+v %v", pods, err)
	}
	if pods, err := logs.AppPods(ctx, "", strings.Repeat("e", 32), "app"); err != nil || len(pods) != 0 {
		t.Errorf("missing app pods %v %v", pods, err)
	}
	rc, err := logs.PodLog(ctx, "", appA, "hy-"+appA, gateway.PodLogOptions{Tail: 10})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	if !strings.Contains(string(b), "last 10 lines") {
		t.Errorf("log %q", b)
	}
	if _, err := logs.PodLog(ctx, "", appA, "hy-shared-postgres", gateway.PodLogOptions{}); err == nil {
		t.Error("another container's log through an app")
	}
}

// While the egress rules are not in place, no app is started or restarted;
// stopping one still works.
func TestRuntimeSocketBlocked(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "rt.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	rt := &fakeRT{}
	var mu sync.Mutex
	why := "the egress rules are not in place"
	s := &Server{RT: rt, AllowPeer: func(net.Conn) bool { return true }, Blocked: func() string {
		mu.Lock()
		defer mu.Unlock()
		return why
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	c := New(sock)
	for _, op := range []dockerruntime.ControlOp{dockerruntime.Start, dockerruntime.Restart} {
		if err := c.Control(context.Background(), appA, op); err == nil || !strings.Contains(err.Error(), "egress rules") {
			t.Errorf("%s while blocked: %v", op, err)
		}
	}
	if err := c.Control(context.Background(), appA, dockerruntime.Stop); err != nil {
		t.Errorf("stop while blocked: %v", err)
	}
	mu.Lock()
	why = ""
	mu.Unlock()
	if err := c.Control(context.Background(), appA, dockerruntime.Start); err != nil {
		t.Errorf("start once the rules are back: %v", err)
	}
	if strings.Join(rt.ops, ",") != "stop,start" {
		t.Errorf("ops %v", rt.ops)
	}
}

func TestRuntimeSocketRefusesPeers(t *testing.T) {
	c, rt := serve(t, false)
	if _, err := c.Status(context.Background(), appA); err == nil {
		t.Error("a refused peer was served")
	}
	if err := c.Control(context.Background(), appA, dockerruntime.Stop); err == nil || len(rt.ops) != 0 {
		t.Error("a refused peer stopped an app")
	}
}
