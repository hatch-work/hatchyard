package dockerruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/dockerrender"
	"github.com/hatch-work/hatchyard/internal/hyprobe"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

var appIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

func checkApp(appID string) error {
	if !appIDRe.MatchString(appID) {
		return fmt.Errorf("%q is not an app id", appID)
	}
	return nil
}

// Names of an app's objects, as dockerrender makes them.
func appContainer(appID string) string { return "hy-" + appID }
func appNetwork(appID string) string   { return "hy-a-" + appID }
func sharedContainer(in string) string { return "hy-shared-" + in }

// Removed is what a remove left.
type Removed struct {
	// Kept are the volumes kept with the app's data. Docker cannot label
	// a volume after it is made, so the caller records that they are kept.
	Kept []string
}

// Remove takes app appID away: its routes, containers and network go.
// Its volumes are kept unless purge; kept data is never deleted on its
// own. The app's databases on shared instances are the caller's: lock or
// drop them with SharedSQL. Removing an app that is not there is fine.
func (r *Runtime) Remove(ctx context.Context, appID string, purge bool) (Removed, error) {
	if err := checkApp(appID); err != nil {
		return Removed{}, err
	}
	unlock := r.lock(appID)
	defer unlock()
	if r.Proxy != nil {
		if err := r.Proxy.RemoveApp(ctx, appID); err != nil {
			return Removed{}, err
		}
	}
	out, err := r.removeOwner(ctx, appID, appNetwork(appID), purge)
	if err != nil {
		return out, err
	}
	return out, r.forget(ctx, appID)
}

func (r *Runtime) removeOwner(ctx context.Context, owner, network string, purge bool) (Removed, error) {
	cs, err := r.Docker.ListContainers(ctx, map[string]string{dockerguard.LabelApp: owner})
	if err != nil {
		return Removed{}, err
	}
	for _, c := range cs {
		if err := r.Docker.RemoveContainer(ctx, c.ID, true); err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
			return Removed{}, err
		}
	}
	n, err := r.Docker.InspectNetwork(ctx, network)
	switch {
	case err == nil:
		// Caddy and shared instances are on it still.
		for id := range n.Containers {
			if err := r.Docker.DisconnectNetwork(ctx, network, id); err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
				return Removed{}, err
			}
		}
		if err := r.Docker.RemoveNetwork(ctx, network); err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
			return Removed{}, err
		}
	case !errors.Is(err, dockerapi.ErrNotFound):
		return Removed{}, err
	}
	if err := r.Subnets.Release(ctx, owner); err != nil {
		return Removed{}, err
	}
	vols, err := r.Docker.ListVolumes(ctx, map[string]string{dockerguard.LabelApp: owner})
	if err != nil {
		return Removed{}, err
	}
	var out Removed
	for _, v := range vols {
		if !purge {
			out.Kept = append(out.Kept, v.Name)
			continue
		}
		if err := r.Docker.RemoveVolume(ctx, v.Name); err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
			return out, err
		}
	}
	slices.Sort(out.Kept)
	return out, nil
}

// ContainerStatus is one container of an app.
type ContainerStatus struct {
	Name string
	Node string
	Role string
	// State is Docker's: created, running, exited, ...
	State string
	// Health is starting, healthy, unhealthy, or empty without a check.
	Health string
}

// Status is what an app's containers are doing.
type Status struct {
	// State is running (every container runs and none is unhealthy),
	// starting, stopped, failed, or missing (no container).
	State      string
	Containers []ContainerStatus
}

// Status reads app appID's containers.
func (r *Runtime) Status(ctx context.Context, appID string) (Status, error) {
	if err := checkApp(appID); err != nil {
		return Status{}, err
	}
	cs, err := r.Docker.ListContainers(ctx, map[string]string{dockerguard.LabelApp: appID})
	if err != nil {
		return Status{}, err
	}
	var st Status
	for _, c := range cs {
		role := c.Labels[dockerguard.LabelRole]
		if role != dockerguard.RoleApp && role != dockerguard.RoleDependency {
			continue
		}
		name := strings.TrimPrefix(firstName(c.Names), "/")
		if strings.HasSuffix(name, "-prev") {
			continue
		}
		ct, err := r.Docker.InspectContainer(ctx, c.ID)
		if err != nil {
			if errors.Is(err, dockerapi.ErrNotFound) {
				continue
			}
			return Status{}, err
		}
		cst := ContainerStatus{Name: name, Node: c.Labels[dockerguard.LabelNode], Role: role, State: ct.State.Status}
		if ct.State.Health != nil {
			cst.Health = ct.State.Health.Status
		}
		st.Containers = append(st.Containers, cst)
	}
	slices.SortFunc(st.Containers, func(a, b ContainerStatus) int { return strings.Compare(a.Name, b.Name) })
	st.State = summarize(st.Containers)
	return st, nil
}

func firstName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func summarize(cs []ContainerStatus) string {
	if len(cs) == 0 {
		return "missing"
	}
	state := "running"
	for _, c := range cs {
		switch {
		case c.State == "exited" || c.State == "dead" || c.Health == "unhealthy":
			if c.State == "exited" && c.Role == dockerguard.RoleApp && state != "failed" {
				state = "stopped"
				continue
			}
			return "failed"
		case c.State != "running" || c.Health == "starting":
			if state == "running" {
				state = "starting"
			}
		}
	}
	return state
}

// Logs are the last lines of app appID's own container.
func (r *Runtime) Logs(ctx context.Context, appID string, lines int) (string, error) {
	if err := checkApp(appID); err != nil {
		return "", err
	}
	return r.Docker.LogTail(ctx, appContainer(appID), lines)
}

// ControlOp is a change of an app's run state.
type ControlOp string

// The ops.
const (
	Restart ControlOp = "restart"
	Stop    ControlOp = "stop"
	Start   ControlOp = "start"
)

// Control restarts, stops or starts app appID's own container. Its
// dependencies keep running.
func (r *Runtime) Control(ctx context.Context, appID string, op ControlOp) error {
	if err := checkApp(appID); err != nil {
		return err
	}
	unlock := r.lock(appID)
	defer unlock()
	c := appContainer(appID)
	var err error
	switch op {
	case Restart:
		err = r.Docker.RestartContainer(ctx, c, r.stopGrace())
	case Stop:
		err = r.Docker.StopContainer(ctx, c, r.stopGrace())
	case Start:
		err = r.Docker.StartContainer(ctx, c)
	default:
		return fmt.Errorf("%q is not restart, stop or start", op)
	}
	if err != nil {
		return err
	}
	// What should run after a reboot follows what was asked.
	return r.record(ctx, appID, func(a *AppRecord) { a.Running = op != Stop })
}

// exec is the runtime's one way to run a command in a container, and the
// module's one call of dockerapi.ExecAllowed (a test in dockerapi holds it
// there). The client refuses any argument list but its fixed shapes.
func (r *Runtime) exec(ctx context.Context, container string, argv []string, stdin io.Reader, stdout io.Writer) (int, string, error) {
	return r.Docker.ExecAllowed(ctx, container, argv, stdin, stdout)
}

// MaxAnswer caps what AppRequest returns.
const MaxAnswer = 1 << 20

// AppRequest is one GET of port and path on app appID's own container,
// made from inside it with hy-probe (section 3.8): bootstrap steps and
// setup checks. ok is false when the app answered 400 or above, or not at
// all; answer is the status line and the body.
func (r *Runtime) AppRequest(ctx context.Context, appID string, port int, path string) (answer string, ok bool, err error) {
	if err := checkApp(appID); err != nil {
		return "", false, err
	}
	u, err := dockerapi.ProbeRequestURL(port, path)
	if err != nil {
		return "", false, err
	}
	var out bytes.Buffer
	code, stderr, err := r.exec(ctx, appContainer(appID), []string{dockerguard.ProbeBinary, "request", u}, nil, &limited{w: &out, n: MaxAnswer})
	if err != nil {
		return "", false, err
	}
	if code != 0 && out.Len() == 0 {
		return strings.TrimSpace(stderr), false, nil
	}
	return out.String(), code == 0, nil
}

// AppCall sends one request of the app's first-run setup to port and
// path on app appID's own container, made from inside it with hy-probe
// call: the request on stdin, the answer, whatever its status, as JSON on
// stdout. The body read back is at most maxBody.
func (r *Runtime) AppCall(ctx context.Context, appID string, port int, path string, c hyprobe.Call, maxBody int64) (hyprobe.Answer, error) {
	if err := checkApp(appID); err != nil {
		return hyprobe.Answer{}, err
	}
	u, err := dockerapi.ProbeRequestURL(port, path)
	if err != nil {
		return hyprobe.Answer{}, err
	}
	in, err := json.Marshal(c)
	if err != nil {
		return hyprobe.Answer{}, err
	}
	var out bytes.Buffer
	// Base64 makes the body a third longer; the JSON around it is small.
	code, stderr, err := r.exec(ctx, appContainer(appID), []string{dockerguard.ProbeBinary, "call", u}, bytes.NewReader(in), &limited{w: &out, n: 2 * MaxAnswer})
	if err != nil {
		return hyprobe.Answer{}, err
	}
	if code != 0 {
		return hyprobe.Answer{}, fmt.Errorf("the app could not be reached: %s", strings.TrimSpace(strings.TrimPrefix(stderr, "hy-probe:")))
	}
	var a hyprobe.Answer
	if err := json.Unmarshal(out.Bytes(), &a); err != nil {
		return hyprobe.Answer{}, fmt.Errorf("hy-probe's answer could not be read: %v", err)
	}
	if maxBody > 0 && int64(len(a.Body)) > maxBody {
		a.Body = a.Body[:maxBody]
	}
	return a, nil
}

type limited struct {
	w io.Writer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := min(l.n, len(p))
		if _, err := l.w.Write(p[:k]); err != nil {
			return 0, err
		}
		l.n -= k
	}
	return len(p), nil
}

// SharedAdmin returns shared instance name's administrator values, made
// once and kept (Admins).
func (r *Runtime) SharedAdmin(ctx context.Context, name string) (shareddb.Admin, error) {
	if r.Admins == nil {
		return shareddb.Admin{}, errors.New("this runner keeps no administrator values for shared databases")
	}
	return r.Admins.SharedAdmin(ctx, name)
}

// RouteHosts are the hosts Caddy routes for apps now, each with its
// owner's id.
func (r *Runtime) RouteHosts(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	if r.Proxy == nil {
		return out, nil
	}
	routes, err := r.Proxy.Routes(ctx)
	if err != nil {
		return nil, err
	}
	for _, rt := range routes {
		out[rt.Host] = rt.App
	}
	// The hosts of apps that run with no route yet (setup not done) are
	// theirs too.
	if r.Desired != nil {
		m, err := r.Desired.Apps(ctx)
		if err != nil {
			return nil, err
		}
		for owner, rec := range m {
			for _, h := range rec.Hosts {
				if _, ok := out[h]; !ok {
					out[h] = owner
				}
			}
		}
	}
	return out, nil
}

// EnsureShared makes shared database instance in run from res
// (shareddb.Instance.Resolve's result), on a home network of its own with
// no way out. A running instance of the same spec is left alone.
func (r *Runtime) EnsureShared(ctx context.Context, in shareddb.Instance, res *recipes.Resolved) error {
	set, err := dockerrender.RenderShared(in, res)
	if err != nil {
		return err
	}
	owner := dockerrender.SharedApp(in.Name)
	unlock := r.lock(owner)
	defer unlock()
	t := newTarget(owner, set, []*recipes.Resolved{res})
	t.internal = true
	if err := r.apply(ctx, t); err != nil {
		return err
	}
	return r.record(ctx, owner, func(a *AppRecord) { a.Running = true })
}

// literalRe finds the quoted values of SQL Hatchyard made, to hide them
// in an error.
var literalRe = regexp.MustCompile(`'([A-Za-z0-9]{12,64})'`)

// SharedSQL runs sql (from shareddb: ProvisionSQL, LockSQL, DropSQL) as
// the administrator of shared instance name, with the instance's own fixed
// command, the SQL on its stdin.
func (r *Runtime) SharedSQL(ctx context.Context, name, sql string) error {
	in, ok := shareddb.ByName(name)
	if !ok {
		return fmt.Errorf("there is no shared database instance %q", name)
	}
	code, stderr, err := r.exec(ctx, sharedContainer(in.Name), in.ExecCommand(), strings.NewReader(sql), io.Discard)
	if err != nil {
		return err
	}
	if code != 0 {
		for _, m := range literalRe.FindAllStringSubmatch(sql, -1) {
			stderr = strings.ReplaceAll(stderr, m[1], "[hidden]")
		}
		return fmt.Errorf("the shared %s refused the change (exit code %d): %s", in.Title, code, strings.TrimSpace(stderr))
	}
	return nil
}

// RemoveShared takes shared instance name away, as Remove does an app.
// The caller makes sure no app holds a database on it.
func (r *Runtime) RemoveShared(ctx context.Context, name string, purge bool) (Removed, error) {
	in, ok := shareddb.ByName(name)
	if !ok {
		return Removed{}, fmt.Errorf("there is no shared database instance %q", name)
	}
	owner := dockerrender.SharedApp(in.Name)
	unlock := r.lock(owner)
	defer unlock()
	out, err := r.removeOwner(ctx, owner, sharedContainer(in.Name), purge)
	if err != nil {
		return out, err
	}
	return out, r.forget(ctx, owner)
}
